package noderoll

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

const (
	// SyncLimit is how long Attach waits for the caches of the watches
	// to fill.
	SyncLimit = 10 * time.Second
	// watchPodRefresh is the least time between two reads of the pods of
	// the same draining nodes while the observer watches. See drainCache.
	watchPodRefresh = 3 * time.Second
	// watchProofLimit is how long the cache of the node watch counts as
	// current with no sign that the API answers: an event of the watch,
	// or a list. After it, a snapshot lists the nodes. See proveNodes.
	watchProofLimit = 15 * time.Second
	// watchProofTimeout bounds that list. On a network that went silent,
	// a request would wait for its connection to be given up.
	watchProofTimeout = 10 * time.Second
)

// syncLimiter returns the context that bounds the first sync of the
// caches.
type syncLimiter func(parent context.Context) (context.Context, context.CancelFunc)

// syncLimit returns the limit of the first sync: SyncLimit on the timer
// of the options.
func (o AttachOptions) syncLimit() syncLimiter {
	afterFunc := o.AfterFunc
	if afterFunc == nil {
		afterFunc = func(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop }
	}
	return func(parent context.Context) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(parent)
		stop := afterFunc(SyncLimit, cancel)
		return ctx, func() {
			stop()
			cancel()
		}
	}
}

// informerSet is the caches of two watches: the nodes of one nodegroup,
// and the Warning events of the cluster.
//
// The pods have no watch. Its cache would hold every pod of the cluster,
// and filling it is what times out on a large cluster. The observer lists
// the pods of each draining node.
type informerSet struct {
	nodes     corelisters.NodeLister
	events    corelisters.EventLister
	factories []informers.SharedInformerFactory
	stop      context.CancelFunc
	// nodesWatch and eventsWatch say whether each watch broke since it
	// last delivered an event. The cache of a broken watch keeps its last
	// content while the reflector retries, so the observer lists instead.
	nodesWatch, eventsWatch watchHealth
}

type watchState uint8

const (
	quietWatch watchState = iota
	activeWatch
	brokenWatch
)

// watchHealth records whether a watch broke. A reflector retries without
// end, and a lister never returns an error, so a cache whose watch broke
// would serve its last content as current: when the API goes away
// mid-roll, the panel would freeze with no error.
//
// A reflector does not report every break. On a network that goes silent,
// it retries its requests and calls no error handler. So consume reports
// whether the watch delivered anything, and the observer lists when it
// did not for watchProofLimit.
type watchHealth struct {
	mu    sync.Mutex
	state watchState
	// delivery, when set, gets a value after each event, without
	// blocking: a test waits on it.
	delivery chan<- struct{}
}

// failed is the watch error handler of an informer. A watch that the
// server closed, or whose resource version expired, is not broken: the
// reflector lists again at once, as client-go's DefaultWatchErrorHandler
// treats them. Every error still goes to that handler.
func (w *watchHealth) failed(ctx context.Context, r *cache.Reflector, err error) {
	cache.DefaultWatchErrorHandler(ctx, r, err)
	if errors.Is(err, io.EOF) || apierrors.IsResourceExpired(err) || apierrors.IsGone(err) {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.state = brokenWatch
}

// delivered records that the watch delivered an event: a reflector that
// listed again after an error replaces its cache, which delivers an update
// for each object.
func (w *watchHealth) delivered() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.state = activeWatch
	select {
	case w.delivery <- struct{}{}:
	default:
	}
}

// consume checks trust and consumes activity in one critical section.
func (w *watchHealth) consume() watchState {
	w.mu.Lock()
	defer w.mu.Unlock()
	state := w.state
	if state == activeWatch {
		w.state = quietWatch
	}
	return state
}

// lags records that the cache of the watch does not hold what a list
// returned. The next event of the watch clears it.
func (w *watchHealth) lags() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.state = brokenWatch
}

// ok reports whether the cache of the watch is current.
func (w *watchHealth) ok() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state != brokenWatch
}

// watch sets the error handler of an informer and the event handler that
// clears it. Both are set before the informer starts, so neither fails.
func (w *watchHealth) watch(informer cache.SharedIndexInformer) {
	_ = informer.SetWatchErrorHandlerWithContext(w.failed)
	_, _ = informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { w.delivered() },
		UpdateFunc: func(any, any) { w.delivered() },
		DeleteFunc: func(any) { w.delivered() },
	})
}

// listThenWatch is a client whose informers fill their caches with a list
// and then watch, and not with a streaming list (WatchList). client-go
// asks it through this method.
//
// The reflector of client-go v0.37 starts a streaming list again at once,
// with no wait, when the stream ends before its bookmark. A server or a
// proxy that cuts such a stream gets thousands of watch requests a second
// (test/kwok has the case). A list that fails is retried with a backoff.
// The caches here are small, the nodes of one nodegroup and the Warning
// events, so a streaming list saves nothing.
type listThenWatch struct{ kubernetes.Interface }

// IsWatchListSemanticsUnSupported reports that the informers of the
// client must not use a streaming list.
func (listThenWatch) IsWatchListSemanticsUnSupported() bool { return true }

// startInformers starts the two watches and waits for their caches to
// fill, as long as limit allows. It returns nil when they do not fill:
// the watches are stopped, and the observer lists.
func startInformers(ctx context.Context, client kubernetes.Interface, nodegroup string, limit syncLimiter) *informerSet {
	stopCtx, cancel := context.WithCancel(ctx)
	client = listThenWatch{client}
	nodeFactory := informers.NewSharedInformerFactoryWithOptions(client, 0,
		informers.WithTweakListOptions(func(lo *metav1.ListOptions) {
			lo.LabelSelector = LabelNodegroup + "=" + nodegroup
		}))
	// A factory applies its options to every informer that it makes, and
	// only a node has the nodegroup label. So the events have a factory of
	// their own.
	eventFactory := informers.NewSharedInformerFactoryWithOptions(client, 0,
		informers.WithTweakListOptions(func(lo *metav1.ListOptions) {
			lo.FieldSelector = warningFieldSelector
		}))
	nodes := nodeFactory.Core().V1().Nodes()
	events := eventFactory.Core().V1().Events()
	synced := []cache.InformerSynced{nodes.Informer().HasSynced, events.Informer().HasSynced}
	set := &informerSet{
		nodes:     nodes.Lister(),
		events:    events.Lister(),
		factories: []informers.SharedInformerFactory{nodeFactory, eventFactory},
		stop:      cancel,
	}
	set.nodesWatch.watch(nodes.Informer())
	set.eventsWatch.watch(events.Informer())
	nodeFactory.Start(stopCtx.Done())
	eventFactory.Start(stopCtx.Done())

	syncCtx, done := limit(stopCtx)
	defer done()
	if !cache.WaitForCacheSync(syncCtx.Done(), synced...) {
		set.shutdown()
		return nil
	}
	return set
}

// shutdown stops the watches and waits for their goroutines to end.
func (s *informerSet) shutdown() {
	s.stop()
	for _, f := range s.factories {
		f.Shutdown()
	}
}
