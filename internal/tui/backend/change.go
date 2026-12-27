package backend

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/change"
	"github.com/dantech2000/refresh/internal/fleet"
	"github.com/dantech2000/refresh/internal/health"
	"github.com/dantech2000/refresh/internal/noderoll"
	"github.com/dantech2000/refresh/internal/tui/state"
	"github.com/dantech2000/refresh/internal/view"
)

// The errors of a change from the UI.
var (
	ErrStaleProposal = errors.New("the dry run is no longer the newest; run it again")
	ErrClusterBusy   = errors.New("the UI already runs or watches a change on this cluster")
	ErrUnknownChange = errors.New("the change is not one of this UI")
)

// ClusterError associates a backend failure with its target.
type ClusterError struct {
	Key state.Key
	Err error
}

func (e *ClusterError) Error() string { return e.Err.Error() }
func (e *ClusterError) Unwrap() error { return e.Err }

// keptFinished is how many finished changes the backend keeps, own and
// watched apart. Older ones are dropped with their logs.
const keptFinished = 20

// keptLog is how many log entries the backend keeps of a change: the cap
// of the log of a change.Handle. The log is cut back to it once it is a
// quarter longer, so a cut, which copies the log, is not made on every
// event.
const keptLog = 4096

// idleRetry is how long adoption leaves alone a resource whose watch
// found no change of refresh while the sweeps still show it UPDATING. A
// change of refresh that starts on it later is watched after this time at
// the latest.
const idleRetry = 10 * time.Minute

// entry is one handle the backend holds, with what the notifier read of it
// last.
type entry struct {
	id        state.ChangeID
	key       state.Key
	handle    *change.Handle
	elsewhere bool
	// resource is the resource a watched change follows, and announced
	// says that the feed has named the watch, once its step attached.
	resource  change.Resource
	announced bool
	view      change.View
	log       []change.LogEntry
	nodes     map[change.StepRef][]noderoll.Event
	// command is the CLI command of the dry run of an own change.
	command string
}

// published is the entry as a state shows it. The caller holds b.mu.
func (e *entry) published() state.Change {
	return state.Change{ID: e.id, View: e.view, Log: e.log, Nodes: e.nodes, Command: e.command}
}

// proposal is the newest dry run, with the request it was computed for.
type proposal struct {
	state.Proposal
	request change.Request
}

// limits returns the budgets of one kind of change: --timeout for its
// reads, --wait-timeout or the default of the kind's command for its
// waits, and the default poll interval.
func (b *Live) limits(kind change.Kind) change.Limits {
	wait := change.DefaultWait(kind)
	if b.opts.WaitTimeoutSet {
		wait = b.opts.WaitTimeout
	}
	return change.Limits{Read: b.opts.ReadTimeout, Wait: wait, Poll: change.DefaultPollInterval}
}

// request builds the request of an action. The policy is the zero value:
// the UI has no --force, no --require-healthy, and no --skip-health-check,
// and it never sets --yes.
func (b *Live) request(a state.Action) (change.Request, error) {
	key := a.Target()
	target := change.Target{Region: string(key.Region), Cluster: string(key.Name)}
	common := func(kind change.Kind) change.Common {
		return change.Common{Policy: health.Policy{}, Nodes: true, Limits: b.limits(kind)}
	}
	switch a := a.(type) {
	case state.RollNodegroup:
		if a.Name == "" {
			return nil, errors.New("a roll names one nodegroup")
		}
		return change.RollRequest{Common: common(change.NodegroupUpdate), Target: target, Nodegroups: []string{string(a.Name)}}, nil
	case state.UpdateAddons:
		return change.AddonUpdateRequest{Common: common(change.AddonUpdate), Target: target, All: true}, nil
	case state.UpgradeCluster:
		req := change.UpgradeRequest{Common: common(change.ClusterUpgrade), Target: target, To: a.To, Only: slices.Clone(a.Only)}
		if a.Nodegroup != "" {
			if len(a.Only) != 1 || a.Only[0] != change.PartNodegroups {
				return nil, errors.New("a targeted upgrade must select only nodegroups")
			}
			req.Nodegroups = []string{string(a.Nodegroup)}
		}
		return req, nil
	case state.RollbackCluster:
		return change.RollbackRequest{Common: common(change.ClusterRollback), Target: target}, nil
	}
	return nil, fmt.Errorf("unknown action %T", a)
}

// command is the CLI command that makes the change of req, with the
// profile and the Kubernetes access of this UI, so it runs against the
// same account.
func (b *Live) command(region string, req change.Request) string {
	return change.Command(change.FollowUpFor(b.opts.Profile, region, b.opts.Kubeconfig, b.opts.KubeContext), req)
}

// depsFor returns the dependencies of a change in region. A command that a
// notice of the change names reaches that region: outside the home region
// it carries --region, which the follow-up words of the command line may
// not have, since the UI sweeps regions that no -r named.
func (b *Live) depsFor(region string) change.Deps {
	d := b.deps
	if b.provider == nil || region == b.provider.Region() {
		return d
	}
	fu := change.FollowUpFor(b.opts.Profile, region, b.opts.Kubeconfig, b.opts.KubeContext)
	fu.Resume, fu.Profile = d.FollowUp.Resume, d.FollowUp.Profile
	d.FollowUp = fu
	return d
}

// Plan is the dry run of an action: the plan, its gate, and the CLI
// command, under the read budget. It changes nothing. The proposal it
// returns is the one that Start accepts, until the next Plan.
func (b *Live) Plan(ctx context.Context, a state.Action) (state.Proposal, error) {
	// Keep a value snapshot for the lifetime of the proposal.
	switch v := a.(type) {
	case state.UpgradeCluster:
		v.Only = slices.Clone(v.Only)
		a = v
	case state.RollNodegroup, state.UpdateAddons, state.RollbackCluster:
	default:
		return state.Proposal{}, fmt.Errorf("invalid action %T", a)
	}
	key := a.Target()
	req, err := b.request(a)
	if err != nil {
		return state.Proposal{}, err
	}
	b.mu.Lock()
	if err := ctx.Err(); err != nil {
		b.mu.Unlock()
		return state.Proposal{}, err
	}
	if b.closed || b.ctx.Err() != nil {
		b.mu.Unlock()
		return state.Proposal{}, ErrClosing
	}
	if !slices.ContainsFunc(b.clusters, func(c state.Cluster) bool { return c.Key == key }) {
		b.mu.Unlock()
		return state.Proposal{}, &ClusterError{key, ErrUnknownCluster}
	}
	// Order proposals by request. Slow reads may finish out of order.
	b.nextProposal++
	id := b.nextProposal
	b.reviewTarget = key
	b.wg.Add(1)
	defer b.wg.Done()
	b.proposal = nil
	b.mu.Unlock()
	ctx, cancel := b.withTimeoutOf(ctx)
	defer cancel()
	stop := context.AfterFunc(b.ctx, cancel)
	defer stop()
	plan, err := change.NewPlan(ctx, b.depsFor(string(key.Region)), req)
	if err != nil {
		return state.Proposal{}, err
	}
	p := &proposal{Proposal: state.Proposal{
		ID: id, Action: a, Plan: plan, Doc: plan.Document(), Command: b.command(string(key.Region), req),
		Blocked: plan.Decision() == change.DecisionBlocked,
	}, request: req}
	if err := b.publishProposal(ctx, p); err != nil {
		return state.Proposal{}, err
	}
	// The proposal is not part of the state: the caller has it, and no
	// state changed.
	return p.Proposal, nil
}

func (b *Live) publishProposal(ctx context.Context, p *proposal) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.closed || b.ctx.Err() != nil:
		return ErrClosing
	case ctx.Err() != nil:
		return ctx.Err()
	case p.ID != b.nextProposal:
		return ErrStaleProposal
	}
	b.proposal = p
	return nil
}

// Start runs the newest proposal. Without --allow-changes it is refused
// here, and nowhere else: this is the one function that calls
// change.Start. The proposal is consumed under the lock, so one
// confirmation starts one run; the run gets the reviewed plan as its
// consent and the backend's context, not the caller's.
func (b *Live) Start(ctx context.Context, id state.ProposalID) (state.ChangeID, error) {
	if !b.opts.AllowChanges {
		return 0, ErrReadOnly
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.proposal
	switch {
	case ctx.Err() != nil:
		return 0, ctx.Err()
	case p == nil || p.ID != id:
		return 0, ErrStaleProposal
	case p.Blocked:
		return 0, errors.New("the dry run is blocked; nothing can start")
	case len(b.byCluster[p.Action.Target()]) > 0:
		return 0, &ClusterError{p.Action.Target(), ErrClusterBusy}
	case b.closed || b.ctx.Err() != nil:
		// Run waits, or will wait, for no goroutine any more.
		return 0, ErrClosing
	}
	b.proposal = nil
	b.reviewTarget = state.Key{}
	h := change.Start(b.ctx, b.depsFor(string(p.Action.Target().Region)), change.WithExpect(p.request, p.Plan))
	b.say(p.Action.Target(), view.Progress, "started "+p.Action.Describe(false))
	e := b.add(h, p.Action.Target(), false, change.Resource{})
	e.command = p.Command

	b.bumpLocked()
	return e.id, nil
}

// add records a handle and claims its cluster. The caller holds b.mu and
// has checked that the backend is not closed, so that the goroutine that
// follows the handle is one that Run waits for.
func (b *Live) add(h *change.Handle, key state.Key, elsewhere bool, r change.Resource) *entry {
	b.nextChange++
	e := &entry{id: b.nextChange, key: key, handle: h, elsewhere: elsewhere, resource: r}
	b.entries = append(b.entries, e)
	b.publishedRows = nil
	b.byCluster[key] = append(b.byCluster[key], e.id)
	// A fast handle may have finished before registration. Publish its
	// log and release its claim as part of this same transaction.
	v, entries := h.Snapshot(0)
	after, finished := b.storeLocked(e, 0, v, entries)
	if !finished {
		b.wg.Go(func() { b.follow(e, after) })
	}
	return e
}

// announceLocked names a watch in the feed, once, when the view of its
// entry shows that it attached to the update: then it is a change. The
// caller holds b.mu, and has set the view under the same lock.
func (b *Live) announceLocked(e *entry) {
	if !e.elsewhere || e.announced || len(e.view.Steps) == 0 {
		return
	}
	e.announced = true
	b.say(e.key, view.Progress, "watching a change started elsewhere: "+e.resource.String())
}

// follow reads the handle on every change and publishes it, and at the
// end releases the claim and asks for a read of the cluster. It takes the
// channel before the read, so no change is missed, and it ends with the
// read that sees the handle finished: that read releases the claim under
// the same lock, so no state shows the change finished with its claim
// held or its end unsaid.
func (b *Live) follow(e *entry, after uint64) {
	for {
		ch := e.handle.Changed()
		var finished bool
		after, finished = b.store(e, after)
		if finished {
			return
		}
		select {
		case <-ch:
		case <-e.handle.Done():
		}
	}
}

// store copies the view and the new log entries of the handle into the
// entry, and returns the sequence number of the last entry read and
// whether the handle has finished. A published state keeps what it got:
// the node feed is replaced, never written to, and the log is appended
// to, which never writes inside the length that a published state holds,
// or cut into a new slice.
func (b *Live) store(e *entry, after uint64) (uint64, bool) {
	v, entries := e.handle.Snapshot(after)
	b.mu.Lock()
	defer b.mu.Unlock()
	after, finished := b.storeLocked(e, after, v, entries)
	b.bumpLocked()
	return after, finished
}

func (b *Live) storeLocked(e *entry, after uint64, v change.View, entries []change.LogEntry) (uint64, bool) {
	e.view = v
	b.announceLocked(e)
	if len(entries) > 0 {
		e.log = appendLog(e.log, entries)
		after = entries[len(entries)-1].Seq
	}
	var nodes map[change.StepRef][]noderoll.Event
	for ref, p := range v.Progress {
		if p.Nodes == nil {
			continue
		}
		if nodes == nil {
			nodes = map[change.StepRef][]noderoll.Event{}
		}
		nodes[ref] = p.Nodes.Recent
	}
	e.nodes = nodes
	finished := v.State == change.Finished
	if finished {
		b.releaseLocked(e)
	}
	return after, finished
}

// appendLog adds entries to log and cuts it back to keptLog entries once
// it is a quarter longer, as the handle cuts its own: by count, and the
// newest plan entry stays in front when the cut would drop it. A cut
// returns a new slice.
func appendLog(log, entries []change.LogEntry) []change.LogEntry {
	log = append(log, entries...)
	if len(log) <= keptLog+keptLog/4 {
		return log
	}
	cut := len(log) - keptLog
	plan := -1
	for i := len(log) - 1; i >= 0; i-- {
		if log[i].Kind == change.PlanReady {
			plan = i
			break
		}
	}
	if plan >= 0 && plan < cut {
		return slices.Concat(log[plan:plan+1], log[cut:])
	}
	return slices.Clone(log[cut:])
}

// releaseLocked ends the claim of a finished change, says how it ended,
// and asks the sweep loop to read its cluster again. A watch that found
// nothing in flight, or an update that is not a change of refresh, is
// dropped without a word: the sweep that started it read a state that is
// gone, or a change that the UI does not show. The resource is idle until
// a sweep no longer shows it UPDATING. The caller holds b.mu.
func (b *Live) releaseLocked(e *entry) {
	b.publishedRows = nil
	b.byCluster[e.key] = slices.DeleteFunc(b.byCluster[e.key], func(id state.ChangeID) bool { return id == e.id })
	if !e.elsewhere {
		b.ended[e.key] = b.opts.Now()
	}
	res := e.view.Result
	if e.elsewhere && res != nil && res.Status == change.NothingToDo {
		b.entries = slices.DeleteFunc(b.entries, func(x *entry) bool { return x == e })
		b.idle[e.resource] = b.opts.Now()
		return
	}
	if res != nil {
		status := view.RunStatus(res.Status)
		text := "ended: " + strings.ToLower(string(res.Status))
		if res.Err != nil {
			text += ": " + res.Err.Error()
		}
		b.say(e.key, status, text)
	}
	b.trimLocked()
	b.queueRefetch(e.key)
}

// trimLocked drops the oldest finished changes past keptFinished, own and
// watched apart. The caller holds b.mu.
func (b *Live) trimLocked() {
	own, watched := 0, 0
	for i := len(b.entries) - 1; i >= 0; i-- {
		e := b.entries[i]
		if e.view.State != change.Finished {
			continue
		}
		n := &own
		if e.elsewhere {
			n = &watched
		}
		*n++
		if *n > keptFinished {
			b.entries = slices.Delete(b.entries, i, i+1)
		}
	}
}

// adopt starts a watch for each nodegroup and control plane that the
// sweep shows UPDATING and that this UI does not run. The caller holds
// b.mu. The feed names the watch once it has attached to the update: a
// watch that finds nothing, or an update that is not a change of
// refresh, ends without a word.
//
// A cluster with a change of ours is left alone: its handle reports what
// happens there. A snapshot read before our last change on the cluster
// ended is left alone too: what it shows may be that change. A watch
// of the same resource that still runs is not started twice. CREATING
// and DELETING are not adopted: nothing of refresh is behind them. A
// resource whose watch found no change of refresh is idle: it is not
// watched again while the sweeps show it UPDATING, for at most idleRetry.
func (b *Live) adopt() {
	if b.closed || b.ctx.Err() != nil {
		return
	}
	for _, c := range b.clusters {
		snap := c.Snapshot
		if snap == nil || snap.Have.Cluster != fleet.Collected {
			continue
		}
		target := change.Target{Region: string(c.Region), Cluster: string(c.Name)}
		var resources []change.Resource
		if snap.Cluster.Status == apidoc.ClusterStatusUpdating {
			resources = append(resources, change.Resource{Target: target, Kind: change.StepControlPlane})
		}
		rolling := 0
		for _, n := range snap.Nodegroups {
			if n.State == fleet.Collected && n.Status == apidoc.NodegroupStatusUpdating {
				resources = append(resources, change.Resource{Target: target, Kind: change.StepNodegroup, Name: n.Name})
				rolling++
			}
		}
		b.forgetIdle(target, snap, resources)
		if slices.ContainsFunc(b.entries, func(e *entry) bool { return !e.elsewhere && e.key == c.Key && e.view.State != change.Finished }) {
			continue
		}
		if ended, ok := b.ended[c.Key]; ok && snap.FetchedAt.Before(ended) {
			continue
		}
		for _, r := range resources {
			if slices.ContainsFunc(b.entries, func(e *entry) bool { return e.elsewhere && e.resource == r && e.view.State != change.Finished }) {
				continue
			}
			if _, idle := b.idle[r]; idle {
				continue
			}
			kind := change.NodegroupUpdate
			if r.Kind == change.StepControlPlane {
				kind = change.ClusterUpgrade
			}
			// The node view is for one roll, as the run has it.
			h := change.Watch(b.ctx, b.depsFor(string(c.Region)), r, change.WatchOptions{Nodes: rolling == 1, Limits: b.limits(kind)})
			b.add(h, c.Key, true, r)
		}
	}
}

// forgetIdle ends the idle mark of each resource of target that snap
// shows, and that is not in updating: the update that its watch found is
// over. It ends every mark that is older than idleRetry too. A nodegroup
// that snap could not read keeps its mark. The caller holds b.mu.
func (b *Live) forgetIdle(target change.Target, snap *fleet.Snapshot, updating []change.Resource) {
	now := b.opts.Now()
	for r, at := range b.idle {
		if now.Before(at) || now.Sub(at) >= idleRetry {
			delete(b.idle, r)
			continue
		}
		if r.Target != target {
			continue
		}
		shown := r.Kind == change.StepControlPlane
		if r.Kind == change.StepNodegroup && snap.Have.Nodegroups == fleet.Collected {
			i := slices.IndexFunc(snap.Nodegroups, func(n fleet.Nodegroup) bool { return n.Name == r.Name })
			shown = i < 0 || snap.Nodegroups[i].State == fleet.Collected
		}
		if shown && !slices.Contains(updating, r) {
			delete(b.idle, r)
		}
	}
}

// BeginShutdown closes admission and captures unfinished work in the same
// critical section. Cancel the session after capturing it.
func (b *Live) BeginShutdown() []state.Change {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	return b.unfinishedLocked()
}

// Unfinished returns the changes of this session that have not ended,
// for the words on the way out: they keep running in EKS.
func (b *Live) Unfinished() []state.Change {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.unfinishedLocked()
}

func (b *Live) unfinishedLocked() []state.Change {
	var out []state.Change
	for _, e := range b.entries {
		if e.view.State != change.Finished {
			// The follower may still be waiting for the backend lock.
			c := e.published()
			c.View = e.handle.View()
			if c.State != change.Finished {
				out = append(out, c)
			}
		}
	}
	return out
}

// changes returns the changes for a state: running first, then finished,
// newest last within each. The caller holds b.mu.
func (b *Live) changes() []state.Change {
	out := make([]state.Change, 0, len(b.entries))
	for _, e := range b.entries {
		if e.view.State != change.Finished {
			out = append(out, e.published())
		}
	}
	for _, e := range b.entries {
		if e.view.State == change.Finished {
			out = append(out, e.published())
		}
	}
	return out
}

// running returns the running change of a cluster, or 0. The caller holds
// b.mu.
func (b *Live) running(key state.Key) state.ChangeID {
	if ids := b.byCluster[key]; len(ids) > 0 {
		return ids[0]
	}
	return 0
}

// control serializes the last user action with shutdown. Handle methods
// take only their own lock and never wait for a backend callback.
func (b *Live) control(ctx context.Context, id state.ChangeID, apply func(*change.Handle) error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || b.ctx.Err() != nil {
		return ErrClosing
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, e := range b.entries {
		if e.id == id {
			return apply(e.handle)
		}
	}
	return ErrUnknownChange
}

// Answer answers the open question of a change. The handle refuses the
// answer for a change started elsewhere, a stale question, and a change
// that has finished.
func (b *Live) Answer(ctx context.Context, id state.ChangeID, q change.QuestionID, yes bool) error {
	return b.control(ctx, id, func(h *change.Handle) error { return h.Answer(q, yes) })
}

// Pause holds a change at its next checkpoint.
func (b *Live) Pause(ctx context.Context, id state.ChangeID) error {
	return b.control(ctx, id, (*change.Handle).Pause)
}

// Resume lets a paused change go on.
func (b *Live) Resume(ctx context.Context, id state.ChangeID) error {
	return b.control(ctx, id, (*change.Handle).Resume)
}

// Stop ends a change at its next checkpoint.
func (b *Live) Stop(ctx context.Context, id state.ChangeID) error {
	return b.control(ctx, id, (*change.Handle).Stop)
}
