// Package backend reads the fleet for the TUI and publishes it as versioned
// states. It sweeps the regions on an interval, runs readiness checks on
// demand, and never writes to a terminal. The model waits for the next
// version in Next; nothing polls, and nothing runs when nothing changed.
package backend

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/dantech2000/refresh/internal/awsx"
	"github.com/dantech2000/refresh/internal/change"
	"github.com/dantech2000/refresh/internal/fleet"
	"github.com/dantech2000/refresh/internal/tui/state"
	"github.com/dantech2000/refresh/internal/view"
)

// The errors that a call of the backend returns.
var (
	ErrReadOnly         = errors.New("the UI is read-only; start it with --allow-changes")
	ErrReadinessRunning = errors.New("the readiness checks of this cluster are running")
	ErrUnknownCluster   = errors.New("the cluster is not in the fleet")
	ErrClosing          = errors.New("the UI is closing; nothing starts")
)

// Options say what the backend reads and how.
type Options struct {
	Regions fleet.Regions
	// Interval is the time between two sweeps.
	Interval time.Duration
	// AllowChanges is --allow-changes. It is read once, here, and enforced
	// in Start.
	AllowChanges bool
	// ReadTimeout bounds a sweep, a readiness run, and the reads of a
	// change: --timeout. Zero means no limit.
	ReadTimeout time.Duration
	// WaitTimeout bounds a change the UI starts or watches. With
	// WaitTimeoutSet false each kind of change gets the default of its
	// command; 0 with it set means no limit.
	WaitTimeout    time.Duration
	WaitTimeoutSet bool
	// Deps are what a change needs: the clients, the Kubernetes access,
	// and the clock.
	Deps change.Deps
	// Profile and Context are shown in the top bar. Profile, Kubeconfig,
	// and KubeContext go into the command a dry run names.
	Profile, Context string
	// ProfileInEffect is the profile that the run uses, from --profile,
	// the context, or AWS_PROFILE. The top bar shows it when it is set.
	// It does not go into a command: a profile from the environment is
	// the environment's to set.
	ProfileInEffect         string
	Kubeconfig, KubeContext string
	// SweepError, when set, explains a sweep in which no region answered,
	// as the read commands do. Nil uses the first failure.
	SweepError func(ctx context.Context, res *fleet.SweepResult) error
	// Now and After are the clock. Nil means time.Now and time.After.
	Now   func() time.Time
	After func(time.Duration) <-chan time.Time
}

// Live is the backend over a real fleet.
type Live struct {
	ctx      context.Context //nolint:containedctx // the context of the session, which every goroutine derives from
	provider *awsx.Provider
	deps     change.Deps
	opts     Options
	refresh  chan struct{}
	// refetch carries the cluster of a change that ended, for one read of
	// it between sweeps.
	refetch chan state.Key
	wg      sync.WaitGroup

	mu sync.Mutex
	// closed is set when Run stops: from then on no goroutine starts, so
	// that wg.Go never races with the wg.Wait of Run.
	closed        bool
	version       uint64
	changed       chan struct{} // closed and replaced by bump
	sweep         state.Sweep
	rowsByRegion  map[string][]state.Cluster
	clusters      []state.Cluster
	publishedRows []state.Cluster       // invalidate on row, readiness or running-change changes
	previous      map[state.Key]summary // the rows of the sweep before, for the feed
	readiness     map[state.Key]*state.Readiness
	feed          []state.Line
	// skippedBefore are the skipped regions of the sweep before: a feed
	// line names them when the list changes.
	skippedBefore []string

	// entries are the changes the UI started or watches, oldest first.
	// byCluster has the running ones of each cluster: the claim. ended is
	// when the last own change of a cluster ended, for adoption.
	entries   []*entry
	byCluster map[state.Key][]state.ChangeID
	ended     map[state.Key]time.Time
	// idle has the resources whose watch found no change of refresh,
	// with when it ended: adoption leaves them alone while the sweeps
	// show them UPDATING, for at most idleRetry.
	idle map[change.Resource]time.Time
	// proposal is the newest dry run, which Start consumes.
	reviewTarget state.Key // also covers a dry run that is still being computed
	proposal     *proposal
	nextProposal state.ProposalID
	nextChange   state.ChangeID
}

// feedLines is how many lines the feed keeps.
const feedLines = 500

// New returns a backend over provider. ctx is the context of the session:
// every goroutine of the backend ends when it does.
func New(ctx context.Context, provider *awsx.Provider, o Options) *Live {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.After == nil {
		o.After = time.After
	}
	deps := o.Deps
	if deps.AWS == nil {
		deps.AWS = provider
	}
	if deps.Fetch == nil {
		deps.Fetch = &fleet.Fetcher{Now: o.Now}
	}
	if deps.Now == nil {
		deps.Now = o.Now
	}
	if deps.After == nil {
		deps.After = o.After
	}
	return &Live{
		ctx:          ctx,
		provider:     provider,
		deps:         deps,
		opts:         o,
		refresh:      make(chan struct{}, 1),
		refetch:      make(chan state.Key, 16),
		changed:      make(chan struct{}),
		rowsByRegion: map[string][]state.Cluster{},
		readiness:    map[state.Key]*state.Readiness{},
		byCluster:    map[state.Key][]state.ChangeID{},
		ended:        map[state.Key]time.Time{},
		idle:         map[change.Resource]time.Time{},
	}
}

// Run sweeps the fleet until the context of the session ends, and then
// waits for every goroutine of the backend. A sweep runs at once, then
// every Interval, and when Refresh asks for one; between sweeps, a
// cluster whose change ended is read again on its own.
func (b *Live) Run() {
	defer func() {
		b.mu.Lock()
		b.closed = true
		b.mu.Unlock()
		b.wg.Wait()
	}()
	var discovery fleet.Discovery
	var due <-chan time.Time
	var key state.Key
	for work := freshSweep; b.ctx.Err() == nil; work, key = b.nextWork(due) {
		switch work {
		case endSession:
			return
		case refreshRow:
			discovery = fleet.Discovery{}
			b.refetchCluster(key)
		case freshSweep, periodicSweep:
			if work == freshSweep {
				discovery = fleet.Discovery{}
			}
			b.doSweep(discovery.Next(b.deps.Fetch))
			due = b.opts.After(b.opts.Interval)
		}
	}
}

type sweepWork uint8

const (
	endSession sweepWork = iota
	periodicSweep
	freshSweep
	refreshRow
)

// nextWork gives a due sweep priority over a backlog of individual reads.
// A full sweep covers completions queued before it starts. Any such
// completion also invalidates catalogue data, like a manual refresh.
func (b *Live) nextWork(due <-chan time.Time) (sweepWork, state.Key) {
	var key state.Key
	work := periodicSweep
	select {
	case <-due:
	default:
		select {
		case <-b.ctx.Done():
			return endSession, key
		case <-due:
		case <-b.refresh:
			work = freshSweep
		case key = <-b.refetch:
			work = refreshRow
		}
	}
	if b.ctx.Err() != nil {
		return endSession, state.Key{}
	}
	select {
	case <-b.refresh:
		work = freshSweep
	default:
	}
	if work == refreshRow {
		return work, key
	}
	for range len(b.refetch) {
		<-b.refetch
		work = freshSweep
	}
	return work, state.Key{}
}

func (b *Live) queueRefetch(key state.Key) {
	select {
	case b.refetch <- key:
	default:
		// A full queue must not silently drop a completed cluster.
		b.Refresh()
	}
}

// Refresh asks for a sweep now. It never blocks: a sweep that is already
// asked for is one sweep.
func (b *Live) Refresh() {
	select {
	case b.refresh <- struct{}{}:
	default:
	}
}

// Next returns the first state whose version is above after. It blocks
// until there is one, or ctx ends.
func (b *Live) Next(ctx context.Context, after uint64) (state.State, error) {
	for {
		b.mu.Lock()
		if b.version > after {
			st := b.build()
			b.mu.Unlock()
			return st, nil
		}
		ch := b.changed
		b.mu.Unlock()
		select {
		case <-ch:
		case <-b.ctx.Done():
			return state.State{}, ErrClosing
		case <-ctx.Done():
			return state.State{}, ctx.Err()
		}
	}
}

// build returns the state at the current version. The caller holds b.mu.
// The rows are copied so that a readiness run can be attached to its
// cluster without a write to a published slice; the snapshots behind them
// are shared, and never written to.
func (b *Live) build() state.State {
	if b.publishedRows == nil {
		clusters := slices.Clone(b.clusters)
		for i := range clusters {
			c := &clusters[i]
			c.Readiness = b.readiness[c.Key]
			if c.Readiness != nil && c.Readiness.Report != nil {
				c.Rollback = c.Readiness.Report.Rollback
			}
			c.Change = b.running(c.Key)
		}
		b.publishedRows = clusters
	}
	return state.State{
		Version:  b.version,
		Now:      b.opts.Now(),
		ReadOnly: !b.opts.AllowChanges,
		Profile:  cmp.Or(b.opts.ProfileInEffect, b.opts.Profile),
		Context:  b.opts.Context,
		Sweep:    b.sweep,
		Clusters: b.publishedRows,
		Changes:  b.changes(),
		Feed:     b.feed,
	}
}

// say appends a line to the feed. The caller holds b.mu. A published
// state keeps the slice it got: an append never writes inside its length,
// and a cut copies.
func (b *Live) say(cluster state.Key, status view.Status, text string) {
	b.feed = append(b.feed, state.Line{At: b.opts.Now(), Cluster: cluster, Status: status, Text: text})
	if len(b.feed) > feedLines {
		b.feed = slices.Clone(b.feed[len(b.feed)-feedLines:])
	}
}

// withTimeout bounds a read of the backend by ReadTimeout.
func (b *Live) withTimeout() (context.Context, context.CancelFunc) {
	return b.withTimeoutOf(b.ctx)
}

// withTimeoutOf bounds a read under ctx by ReadTimeout. Zero is no limit.
func (b *Live) withTimeoutOf(ctx context.Context) (context.Context, context.CancelFunc) {
	if b.opts.ReadTimeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, b.opts.ReadTimeout)
}

// bumpLocked is bump for a caller that holds b.mu.
func (b *Live) bumpLocked() {
	b.version++
	close(b.changed)
	b.changed = make(chan struct{})
}
