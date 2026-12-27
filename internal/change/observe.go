package change

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	asgtypes "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	"k8s.io/client-go/kubernetes"

	"github.com/dantech2000/refresh/internal/awsx"
	"github.com/dantech2000/refresh/internal/noderoll"
)

const (
	// scalingActivitiesPage is how many of the newest activities of a
	// group one read covers. A roll that waits for capacity tries the
	// launch again every few minutes, so the newest ones hold the failure.
	scalingActivitiesPage = 20
	// watchedSnapshotInterval is the pause between two snapshots of an
	// observer that reads from a watch, and listedSnapshotInterval the
	// longest pause of one that lists the nodes for each snapshot.
	watchedSnapshotInterval = time.Second
	listedSnapshotInterval  = 3 * time.Second
	// maxSnapshotErrors is how many snapshots in a row may fail before
	// the observer of a roll says that the node view is lost.
	maxSnapshotErrors = 5
	// lostSnapshotInterval is the pause between two snapshots while the
	// view is lost. A snapshot against a silent network takes its whole
	// timeout, so the pause keeps the tries apart.
	lostSnapshotInterval = 15 * time.Second
)

// observers returns the function that runs beside the wait of a batch,
// for fanout.RunAlongside: the Auto Scaling watch of the rolls that were
// started, and with Common.Nodes the node observer of a batch that has
// exactly one of them. Both
// report through the event hook and read only. Neither returns anything
// to the wait, so neither can change a result. RunAlongside ends their
// context when the wait returns, and joins them.
func (r *runner) observers(cp *ClusterPlan, ph Phase, started []int, results []StepResult, kube kubernetes.Interface, noKube string, ticks <-chan struct{}) func(context.Context) {
	type roll struct {
		step      Step
		startedAt time.Time
		groups    []string
	}
	rolls := make([]roll, 0, len(started))
	var since time.Time
	for _, i := range started {
		ro := roll{step: ph.Steps[i], startedAt: results[i].StartedAt}
		for _, n := range cp.snapshot.Nodegroups {
			if n.Name == ro.step.Ref.Name {
				ro.groups = n.AutoScalingGroups
			}
		}
		if since.IsZero() || ro.startedAt.Before(since) {
			since = ro.startedAt
		}
		rolls = append(rolls, ro)
	}
	// The watch reads once for each tick of the wait, so it uses the poll
	// clients: one attempt, and the next tick is the retry.
	poll := r.d.AWS.PollClients(cp.Region)
	// The node view is for one roll. Several rolls at once are followed
	// by the lines of their updates.
	nodes := r.common.Nodes && len(rolls) == 1
	if nodes && kube == nil {
		r.notice("no Kubernetes access to " + cp.Cluster + " (" + noKube + "); the nodes of the roll are not shown")
	}
	return func(ctx context.Context) {
		var wg sync.WaitGroup
		wg.Go(func() {
			var groups []string
			for _, ro := range rolls {
				groups = append(groups, ro.groups...)
			}
			r.watchScaling(ctx, poll, groups, since, ticks)
		})
		if nodes && kube != nil {
			for _, ro := range rolls {
				wg.Go(func() { observeNodes(ctx, r.d, r.emit, kube, ro.step, ro.startedAt, r.common.Limits.Poll) })
			}
		}
		wg.Wait()
	}
}

// watchScaling reports each failed Auto Scaling activity of groups since
// a time, once, as a notice. A launch that the EC2 vCPU quota refuses is
// one: EKS shows a roll that waits on it only as an update in progress.
//
// It reads once for each tick of the wait, so it has the pace of
// --poll-interval and no clock of its own. It is best effort: a read that
// fails is tried again on the next tick, and an error that another read
// will not fix, such as a missing permission or credentials that could
// not be resolved, ends the watch with no word.
func (r *runner) watchScaling(ctx context.Context, c awsx.PollClients, groups []string, since time.Time, ticks <-chan struct{}) {
	if len(groups) == 0 {
		return
	}
	seen := map[scalingFailure]bool{}
	for {
		select {
		case <-ctx.Done():
			return
		case _, open := <-ticks:
			if !open || ctx.Err() != nil {
				return
			}
		}
		failures, err := scalingFailures(ctx, c, groups, since)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil && pollStops(err):
			return
		case err != nil:
			continue
		}
		for _, f := range failures {
			// Without an activity ID the group, time and message together
			// identify a failure. An ID takes precedence over changing text.
			key := f
			if f.id != "" {
				key = scalingFailure{id: f.id, group: f.group}
			}
			if !seen[key] {
				seen[key] = true
				r.notice("Auto Scaling group " + f.group + ": " + f.message)
			}
		}
	}
}

// scalingFailure is an activity of an Auto Scaling group that failed or
// was cancelled.
type scalingFailure struct {
	// id is the activity ID: the same failure is reported once.
	id, group, message string
	at                 time.Time
}

// scalingFailures returns the failed and the cancelled activities of
// groups that started at or after since, oldest first. It reads the
// newest scalingActivitiesPage activities of each group, with one attempt
// for each read: the caller polls.
func scalingFailures(ctx context.Context, c awsx.PollClients, groups []string, since time.Time) ([]scalingFailure, error) {
	var out []scalingFailure
	for _, group := range groups {
		resp, err := c.AutoScaling.DescribeScalingActivities(ctx, &autoscaling.DescribeScalingActivitiesInput{
			AutoScalingGroupName: aws.String(group),
			MaxRecords:           aws.Int32(scalingActivitiesPage),
		})
		if err != nil {
			return nil, err
		}
		for _, a := range resp.Activities {
			if a.StatusCode != asgtypes.ScalingActivityStatusCodeFailed && a.StatusCode != asgtypes.ScalingActivityStatusCodeCancelled {
				continue
			}
			at := aws.ToTime(a.StartTime)
			if at.Before(since) {
				continue
			}
			msg := strings.Join(strings.Fields(aws.ToString(a.StatusMessage)), " ")
			if msg == "" {
				msg = strings.Join(strings.Fields(aws.ToString(a.Description)), " ")
			}
			out = append(out, scalingFailure{id: aws.ToString(a.ActivityId), group: group, message: msg, at: at})
		}
	}
	slices.SortStableFunc(out, func(a, b scalingFailure) int { return a.at.Compare(b.at) })
	return out, nil
}

// rollIdentity says how the observer of a roll tells the new nodes from
// the old ones. A roll that moves the nodegroup to another Kubernetes
// version, as an upgrade and a rollback do, tells them by that version. A
// roll onto a new AMI keeps the version, and tells them by their age.
func rollIdentity(s Step, startedAt time.Time) noderoll.Identity {
	id := noderoll.Identity{StartedAt: startedAt}
	if s.From != s.To {
		id.TargetVersion = s.To
	}
	return id
}

// observeNodes follows the nodes of one roll and reports each snapshot as
// a NodeProgress event, until ctx ends. A failed attach ends it with one
// notice: the roll goes on without the view. maxSnapshotErrors failed
// snapshots in a row give the same notice, and the observer then tries
// again every lostSnapshotInterval: a network that comes back brings the
// view back.
//
// The pause between two snapshots is one second when the observer reads
// from a watch, which costs no request, and the poll interval, at most
// three seconds, when it lists. The clock of the pause is Deps.Tick, and
// the time of an event is Deps.Now.
//
// It reports through emit and belongs to no run, so a front end that
// watches a roll started elsewhere can call it too. A NodeProgress event
// carries every event that the tracker keeps.
func observeNodes(ctx context.Context, d Deps, emit func(Event), kube kubernetes.Interface, s Step, startedAt time.Time, poll time.Duration) {
	notice := func(text string) { emit(Event{Kind: Notice, Text: text}) }
	name := s.Ref.Name
	obs, err := noderoll.Attach(ctx, kube, name, rollIdentity(s, startedAt), noderoll.AttachOptions{AfterFunc: d.AfterFunc})
	if err != nil {
		if ctx.Err() == nil {
			notice("could not read the nodes of nodegroup " + name + " (" + err.Error() + "); the roll goes on without the node view")
		}
		return
	}
	defer obs.Close()
	tick := d.Tick
	if tick == nil {
		tick = time.After
	}
	listedPause := min(max(poll, time.Second), listedSnapshotInterval)
	tracker := noderoll.NewTracker()
	failed := 0
	for {
		snap, err := obs.Snapshot(ctx)
		wait := listedPause
		if obs.Watching() {
			wait = watchedSnapshotInterval
		}
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			if failed++; failed == maxSnapshotErrors {
				notice("could not read the nodes of nodegroup " + name + " any more; the roll goes on without the node view")
			}
			if failed >= maxSnapshotErrors {
				wait = lostSnapshotInterval
			}
		default:
			if failed >= maxSnapshotErrors {
				notice("node view restored for nodegroup " + name)
			}
			failed = 0
			tracker.Observe(snap, d.now())
			view := NodeView{Nodegroup: name, Snapshot: snap, Recent: tracker.Recent(0), Watching: obs.Watching(), StartedAt: startedAt}
			emit(Event{Kind: NodeProgress, Phase: s.Ref.Phase, Step: s.Ref, Nodes: &view})
		}
		select {
		case <-ctx.Done():
			return
		case _, open := <-tick(wait):
			if !open {
				return
			}
		}
	}
}
