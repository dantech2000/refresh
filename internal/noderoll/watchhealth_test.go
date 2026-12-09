package noderoll

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"github.com/dantech2000/refresh/internal/fleet/fleettest"
)

// reflector returns a reflector for the error handler of a watch, which
// names it in its log.
func reflector() *cache.Reflector {
	return cache.NewReflector(&cache.ListWatch{}, &corev1.Node{}, cache.NewStore(cache.MetaNamespaceKeyFunc), 0)
}

// A watch is broken by an error that the reflector retries, and not by
// one that only makes it list again. An event clears it.
func TestWatchHealth(t *testing.T) {
	gone := schema.GroupResource{Resource: "nodes"}
	tests := []struct {
		name   string
		err    error
		broken bool
	}{
		{name: "closed by the server", err: io.EOF},
		{name: "an expired resource version", err: apierrors.NewResourceExpired("too old resource version")},
		{name: "gone", err: &apierrors.StatusError{ErrStatus: metav1.Status{Reason: metav1.StatusReasonGone, Code: 410}}},
		{name: "connection refused", err: fmt.Errorf("dial tcp 10.0.0.1:443: %w", syscall.ECONNREFUSED), broken: true},
		{name: "forbidden", err: apierrors.NewForbidden(gone, "", errors.New("expired credentials")), broken: true},
		{name: "unexpected EOF", err: io.ErrUnexpectedEOF, broken: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var w watchHealth
			w.failed(testContext(t), reflector(), tt.err)
			if got := !w.ok(); got != tt.broken {
				t.Fatalf("broken = %t, want %t", got, tt.broken)
			}
			w.delivered()
			if !w.ok() {
				t.Error("an event did not clear the error")
			}
		})
	}
}

// When the watch of the nodes breaks after the first sync, the observer
// lists the nodes, so a snapshot fails while the API does not answer and
// does not show the last content of the cache as current. Once the watch
// delivers again, the snapshots come from the cache.
func TestObserver_ListsWhileTheWatchIsBroken(t *testing.T) {
	w := kubeWorld()
	srv, client := serve(t, w, nil)
	obs, err := Attach(testContext(t), client, ng, Identity{}, AttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer obs.Close()
	obs.now = w.Now
	changed := cacheChanges(t, obs)
	waitForSnapshot(t, obs, changed, func(s Snapshot) bool { return s.Total == 2 })
	lists := len(requests(srv, fleettest.KubeListNodes))

	obs.inf.nodesWatch.failed(testContext(t), reflector(), fmt.Errorf("dial tcp: %w", syscall.ECONNREFUSED))
	w.SetFault(fleettest.KubeListNodes, fleettest.Fault{Deny: true})
	if _, err := obs.Snapshot(testContext(t)); err == nil {
		t.Fatal("a snapshot with a broken watch and a list that fails has no error")
	}
	w.SetFault(fleettest.KubeListNodes, fleettest.Fault{})
	if s := snapshot(t, obs); s.Total != 2 {
		t.Fatalf("the snapshot from the list = %+v, want the two nodes", s)
	}
	if got := len(requests(srv, fleettest.KubeListNodes)) - lists; got != 2 {
		t.Fatalf("%d lists of the nodes with a broken watch, want 2", got)
	}

	// An event arrives through the watch: the cache is current again.
	delivered := deliveries(obs)
	w.Edit(func(s *fleettest.State) {
		c := s.Cluster(region, "prod")
		c.Nodes = append(c.Nodes, &fleettest.Node{Name: "a-3", Nodegroup: ng, ImageID: newAMI})
	})
	select {
	case <-delivered:
	case <-testContext(t).Done():
		t.Fatal("the watch delivered no event")
	}
	lists = len(requests(srv, fleettest.KubeListNodes))
	if s := snapshot(t, obs); s.Total != 3 {
		t.Errorf("the snapshot from the cache = %+v, want the three nodes", s)
	}
	if got := len(requests(srv, fleettest.KubeListNodes)) - lists; got != 0 {
		t.Errorf("%d lists of the nodes after the watch delivered again, want none", got)
	}
}

// nodeLists counts the lists of the nodes that client gets from now on,
// and answers them with answer when it is set.
type nodeLists struct {
	mu     sync.Mutex
	count  int
	answer func() (*corev1.NodeList, error)
}

func countNodeLists(client *fake.Clientset) *nodeLists {
	l := &nodeLists{}
	client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.count++
		if l.answer == nil {
			return false, nil, nil
		}
		list, err := l.answer()
		if err != nil {
			return true, nil, err
		}
		return true, list, nil
	})
	return l
}

func (l *nodeLists) taken() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := l.count
	l.count = 0
	return n
}

func (l *nodeLists) answerWith(answer func() (*corev1.NodeList, error)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.answer = answer
}

// deliveries returns a channel that gets a value after the node watch of
// obs heard an event.
func deliveries(obs *Observer) <-chan struct{} {
	delivered := make(chan struct{}, 1)
	obs.inf.nodesWatch.mu.Lock()
	obs.inf.nodesWatch.delivery = delivered
	obs.inf.nodesWatch.mu.Unlock()
	return delivered
}

// A watch that delivers nothing looks the same on a quiet nodegroup and on
// a dead connection: a reflector retries on a silent network and reports
// no error (test/kwok has the real case). So after watchProofLimit with
// no event, a snapshot lists the nodes, and a list that fails is its
// error.
func TestObserver_ProvesAQuietWatch(t *testing.T) {
	clock := newClock()
	client := fake.NewClientset(mkNode("ip-1", oldAMI, true, false), mkNode("ip-2", oldAMI, true, false))
	obs := watching(t, client, Identity{}, clock)
	lists := countNodeLists(client)
	ctx := testContext(t)

	if s := snapshot(t, obs); s.Total != 2 {
		t.Fatalf("the first snapshot = %+v, want the two nodes", s)
	}
	clock.advance(watchProofLimit - time.Second)
	snapshot(t, obs)
	if got := lists.taken(); got != 0 {
		t.Fatalf("%d lists of the nodes before the limit, want none: the cache serves them", got)
	}

	// The limit passes with no event. The API answers: one list, and the
	// cache counts as current for another limit.
	clock.advance(time.Second)
	snapshot(t, obs)
	snapshot(t, obs)
	if got := lists.taken(); got != 1 {
		t.Fatalf("%d lists of the nodes at the limit, want 1", got)
	}

	// The limit passes again, and the API does not answer. Every snapshot
	// fails until it does.
	clock.advance(watchProofLimit)
	lists.answerWith(func() (*corev1.NodeList, error) { return nil, fmt.Errorf("dial tcp: %w", syscall.ETIMEDOUT) })
	for range 2 {
		if _, err := obs.Snapshot(ctx); err == nil {
			t.Fatal("a snapshot of a quiet watch whose list fails has no error")
		}
	}
	lists.answerWith(nil)
	if s := snapshot(t, obs); s.Total != 2 {
		t.Fatalf("the snapshot after the API answers again = %+v, want the two nodes", s)
	}
	if got := lists.taken(); got != 3 {
		t.Errorf("%d lists of the nodes, want 3: two that failed and one that proved the cache", got)
	}
}

// An event of the watch is proof too: while events arrive, no snapshot
// lists.
func TestObserver_AnEventProvesTheWatch(t *testing.T) {
	clock := newClock()
	client := fake.NewClientset(mkNode("ip-1", oldAMI, true, false))
	obs := watching(t, client, Identity{}, clock)
	lists := countNodeLists(client)
	snapshot(t, obs)

	clock.advance(watchProofLimit)
	delivered := deliveries(obs)
	createNode(t, client, mkNode("ip-2", newAMI, false, false))
	select {
	case <-delivered:
	case <-testContext(t).Done():
		t.Fatal("the watch delivered no event")
	}
	if s := snapshot(t, obs); s.Total != 2 {
		t.Fatalf("the snapshot = %+v, want the two nodes", s)
	}
	if got := lists.taken(); got != 0 {
		t.Errorf("%d lists of the nodes after an event of the watch, want none", got)
	}
}

// A list that the cache does not match shows a watch that stopped with no
// error. The snapshots then come from lists, until the watch delivers
// again.
func TestObserver_ListsWhileTheCacheLags(t *testing.T) {
	clock := newClock()
	client := fake.NewClientset(mkNode("ip-1", oldAMI, true, false))
	obs := watching(t, client, Identity{}, clock)
	lists := countNodeLists(client)
	snapshot(t, obs)

	// The API holds a node that the watch never delivered.
	missed := mkNode("ip-missed", newAMI, true, false)
	lists.answerWith(func() (*corev1.NodeList, error) {
		return &corev1.NodeList{Items: []corev1.Node{*mkNode("ip-1", oldAMI, true, false), *missed}}, nil
	})
	clock.advance(watchProofLimit)
	for range 3 {
		if s := snapshot(t, obs); s.Total != 2 {
			t.Fatalf("the snapshot = %+v, want the two nodes of the list", s)
		}
	}
	if got := lists.taken(); got != 3 {
		t.Fatalf("%d lists of the nodes while the cache lags, want 3: one for each snapshot", got)
	}
	// The watch of the Warning events shares the connection: its cache
	// does not count as current either.
	if obs.inf.eventsWatch.ok() {
		t.Error("the watch of the Warning events still counts as current while the node cache lags")
	}

	// The watch delivers again: the cache serves the snapshots.
	lists.answerWith(nil)
	delivered := deliveries(obs)
	createNode(t, client, mkNode("ip-2", newAMI, false, false))
	select {
	case <-delivered:
	case <-testContext(t).Done():
		t.Fatal("the watch delivered no event")
	}
	if s := snapshot(t, obs); s.Total != 2 {
		t.Fatalf("the snapshot from the cache = %+v, want ip-1 and ip-2", s)
	}
	if got := lists.taken(); got != 0 {
		t.Errorf("%d lists of the nodes after the watch delivered again, want none", got)
	}
}

// The pods of a draining node are listed, with no watch. A list that gets
// no answer is a sign of a dead connection, so the nodes from the cache
// are proved at once: the snapshot fails when the node list fails too. A
// list that the API refuses is an answer, and proves nothing wrong.
func TestObserver_ProvesTheCacheWhenAPodListGetsNoAnswer(t *testing.T) {
	refused := apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("no permission"))
	silent := fmt.Errorf("read tcp: %w", syscall.ETIMEDOUT)
	tests := []struct {
		name string
		// pods and nodes are the errors of the lists.
		pods, nodes error
		wantErr     bool
		wantLists   int
	}{
		{name: "the pod list is refused", pods: refused},
		{name: "the pod list gets no answer, and the node list does", pods: silent, wantLists: 1},
		{name: "neither list gets an answer", pods: silent, nodes: silent, wantErr: true, wantLists: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewClientset(mkNode("ip-1", oldAMI, true, true)) // cordoned: draining
			obs := watching(t, client, Identity{}, newClock())
			lists := countNodeLists(client)
			if tt.nodes != nil {
				lists.answerWith(func() (*corev1.NodeList, error) { return nil, tt.nodes })
			}
			client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, tt.pods })
			s, err := obs.Snapshot(testContext(t))
			if (err != nil) != tt.wantErr {
				t.Fatalf("snapshot error = %v, want an error: %t", err, tt.wantErr)
			}
			if err == nil && s.Draining != 1 {
				t.Errorf("the snapshot = %+v, want the draining node", s)
			}
			if got := lists.taken(); got != tt.wantLists {
				t.Errorf("%d lists of the nodes, want %d", got, tt.wantLists)
			}
		})
	}
}

// A proof that finds the cache behind shows the live list in the same
// snapshot: a snapshot does not show what the cache held when a pod list
// got no answer.
func TestObserver_AProofThatFindsTheCacheBehindShowsTheLiveList(t *testing.T) {
	client := fake.NewClientset(mkNode("ip-1", oldAMI, true, true)) // cordoned: draining
	obs := watching(t, client, Identity{}, newClock())
	lists := countNodeLists(client)
	missed := mkNode("ip-missed", newAMI, true, false)
	lists.answerWith(func() (*corev1.NodeList, error) {
		return &corev1.NodeList{Items: []corev1.Node{*mkNode("ip-1", oldAMI, true, true), *missed}}, nil
	})
	silent := fmt.Errorf("read tcp: %w", syscall.ETIMEDOUT)
	client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, silent })
	s, err := obs.Snapshot(testContext(t))
	if err != nil {
		t.Fatal(err)
	}
	if got := lists.taken(); got != 1 {
		t.Fatalf("%d lists of the nodes, want the one of the proof", got)
	}
	var names []string
	for _, n := range s.Nodes {
		names = append(names, n.Name)
	}
	if s.Total != 2 || !slices.Equal(names, []string{"ip-1", "ip-missed"}) {
		t.Errorf("the snapshot has %d nodes %v, want the live list: ip-1 and ip-missed", s.Total, names)
	}
}
