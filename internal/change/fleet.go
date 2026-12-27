package change

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/awsx"
	"github.com/dantech2000/refresh/internal/fanout"
	"github.com/dantech2000/refresh/internal/fleet"
)

// DiscoveryError is the error of a fleet roll in which no region returned
// its cluster list. Sweep has what each region answered, so a front end
// can tell bad credentials from closed regions.
type DiscoveryError struct {
	Sweep *fleet.SweepResult
}

func (e *DiscoveryError) Error() string {
	return fmt.Sprintf("could not list clusters in any of %d region(s)", len(e.Sweep.Regions.Names))
}

// fleet reports whether the plan is the plan of a fleet roll: every
// cluster of a region sweep.
func (p *Plan) fleet() bool {
	r, ok := p.Request.(RollRequest)
	return ok && r.Fleet != nil
}

// planFleet builds the plan of a fleet roll.
//
//  1. Discover: one cluster list per region, all at once, under the read
//     budget. A region of a default sweep that is closed to the
//     credentials is skipped. A region that fails is a failure of the
//     plan. No region that answers is an error.
//  2. Plan: one plan per cluster, as planRollCluster builds it, with
//     bounded fan-out, in the order of the regions and then by name. Each
//     cluster has its own read budget. A cluster that cannot be planned
//     is in the plan with a blocker and a failure, and does not stop the
//     others.
//
// A run confirms the whole plan once, and then plans each cluster again
// at its turn: see runner.turn.
func planFleet(ctx context.Context, d Deps, req RollRequest) (*Plan, error) {
	sweep, targets := discover(ctx, d, req)
	if len(sweep.Answered) == 0 {
		return nil, &DiscoveryError{Sweep: sweep}
	}
	limit := d.AWS.MaxInFlight() / 2
	plans := fanout.ForEach(ctx, targets, limit, func(ctx context.Context, t Target) *ClusterPlan {
		cctx, read := d.budget(ctx, req.Limits.Read, ErrReadTimeout)
		read.start()
		defer read.stop()
		cp, err := planRollCluster(cctx, d, req, t)
		if err != nil {
			return unplannedCluster(t, err)
		}
		return cp
	})
	p := &Plan{Kind: NodegroupUpdate, Request: req, SkippedRegions: sweep.Skipped, Failures: sweep.Failures, At: d.now()}
	for i, cp := range plans {
		if cp == nil {
			// The run ended before this cluster started.
			cp = unplannedCluster(targets[i], context.Cause(ctx))
		}
		p.Clusters = append(p.Clusters, *cp)
	}
	return p, nil
}

// discover lists the clusters of every region of the request, under the
// read budget, and returns what each region answered and the clusters in
// the order of the regions and then by name.
func discover(ctx context.Context, d Deps, req RollRequest) (*fleet.SweepResult, []Target) {
	ctx, read := d.budget(ctx, req.Limits.Read, ErrReadTimeout)
	read.start()
	defer read.stop()
	// Keep each region in first-seen order. A repeated region or
	// overlapping list pages must never schedule a cluster twice.
	regions := fleet.Regions{Default: req.Fleet.Regions.Default}
	for _, region := range req.Fleet.Regions.Names {
		if region == "" {
			region = d.AWS.Clients(region).Region
		}
		if !slices.Contains(regions.Names, region) {
			regions.Names = append(regions.Names, region)
		}
	}
	type outcome struct {
		names []string
		err   error
	}
	outcomes, started := fanout.ForEachIn(ctx, nil, regions.Names, func(ctx context.Context, region string) outcome {
		// Only a default sweep gives up on a region after one failed
		// dial. A region that the user named gets the full retries.
		clients := d.AWS.Clients(region)
		if regions.Default {
			clients = d.AWS.SweepClients(region).Clients
		}
		names, err := d.Fetch.Clusters(ctx, clients)
		slices.Sort(names)
		return outcome{names: slices.Compact(names), err: err}
	})
	sweep := &fleet.SweepResult{Regions: regions}
	var targets []Target
	for i, region := range regions.Names {
		o, ran := outcomes[i], i < started
		if !ran {
			o.err = context.Cause(ctx)
		}
		switch {
		case o.err == nil:
			sweep.Answered = append(sweep.Answered, region)
			for _, name := range o.names {
				targets = append(targets, Target{Region: region, Cluster: name})
			}
		case ran && regions.Default && awsx.IsRegionInaccessible(o.err):
			sweep.Skipped = append(sweep.Skipped, region)
		default:
			sweep.Failures = append(sweep.Failures, fleet.FailureFromError(apidoc.FailureRegion, region, o.err))
			sweep.Errs = append(sweep.Errs, o.err)
		}
	}
	slices.Sort(sweep.Skipped)
	return sweep, targets
}

// unplannedCluster returns the plan of a cluster of a fleet that could
// not be planned: no step, a blocker, and the failure of the read.
func unplannedCluster(t Target, err error) *ClusterPlan {
	var read *ClusterReadError
	if errors.As(err, &read) {
		err = read.Err
	}
	f := fleet.FailureFromError(apidoc.FailureCluster, t.Cluster, err)
	f.Region = t.Region
	return &ClusterPlan{
		Target:   t,
		Failures: []apidoc.Failure{f},
		Blockers: []Blocker{{Kind: BlockerUnread, Message: "could not plan cluster " + t.Cluster + ": " + f.Error}},
	}
}

// single returns a plan with the one cluster, for the comparison of a
// cluster of a fleet with itself at another time.
func single(p *Plan, cp *ClusterPlan) *Plan {
	return &Plan{Kind: p.Kind, Request: p.Request, Clusters: []ClusterPlan{*cp}, At: p.At}
}

// turnOutcome is how the turn of a cluster of a fleet begins.
type turnOutcome int

const (
	// turnRun: the cluster runs its plan.
	turnRun turnOutcome = iota
	// turnBlocked: the cluster is not changed, and the next one goes on.
	// Its steps with work are Blocked.
	turnBlocked
	// turnUnread: the cluster could not be read at its turn. Its steps
	// are NotAttempted, with a failure, and the next one goes on.
	turnUnread
	// turnHalt: the run ends here. The steps of this cluster and of every
	// later one are NotAttempted.
	turnHalt
)

// turn begins the turn of cluster i of a fleet, and returns how. why is
// the message of a cluster that is blocked.
//
// The clusters run one after another, and a cluster that is refused,
// fails, times out, or fails its verification does not stop the next one.
// Three things end the run: an interrupt, a stop from the checkpoint
// hook, and a question during the run that was answered no or could not
// be asked.
//
// Each cluster has its own read budget, which starts here. The clusters
// before this one took time, so every cluster after the first, and the first with a checkpoint hook, is planned
// again, and the new plan is compared with the one that was confirmed, by
// the table of diffPlans:
//
//   - a difference that only says that less is to do: a notice.
//   - a difference that needs an answer, such as another reason for a
//     roll: --yes accepts it with a notice. Without it a person is asked,
//     and after a yes the cluster is planned once more. With nobody to
//     ask, the cluster is blocked.
//   - another AMI release of a nodegroup that is to be rolled, which no
//     person accepted: the roll keeps the release that was confirmed
//     (pinConfirmedReleases), so submitRoll skips it with a notice, as it
//     does in one cluster. Someone else rolled the nodegroup since the
//     confirmation. That holds with --reroll too.
//   - a difference that refuses, such as another Kubernetes version or a
//     new blocker: the cluster is blocked.
//
// The plan of the turn replaces the confirmed one in p.
func (r *runner) turn(p *Plan, i int) (outcome turnOutcome, why string) {
	cp := &p.Clusters[i]
	switch {
	case r.stop != nil || r.interrupted:
		return turnHalt, ""
	case r.recordInterrupt():
		return turnHalt, ""
	case r.ctx.Err() != nil:
		// A parent deadline halted the fleet before this turn. The
		// NotAttempted rows carry no failure of their own.
		r.addFailures(unplannedCluster(cp.Target, context.Cause(r.ctx)).Failures)
		return turnHalt, ""
	}
	// The hook runs before every cluster, the first included: a stop
	// there ends the run before its first submit.
	if !r.checkpoint(StepRef{Phase: PhaseRef{Target: cp.Target, Kind: PhaseRoll}}, "cluster "+cp.Cluster) {
		return turnHalt, ""
	}
	r.newRead(r.common.Limits.Read)
	if cp.Decision() == DecisionBlocked {
		return turnBlocked, ""
	}
	if i == 0 && r.hooks.Checkpoint == nil {
		return turnRun, ""
	}
	req, _ := r.req.(RollRequest)
	prev := *cp
	for asked := 0; ; asked++ {
		d := r.d
		d.Fetch = d.fetcher().Fresh()
		cur, err := planRollCluster(r.readCtx, d, req, prev.Target)
		// A partial snapshot can produce a blocked plan even when
		// cancellation ended its reads. Don't replace the confirmed
		// plan or present a question based on such a snapshot.
		if r.recordInterrupt() {
			return turnHalt, ""
		}
		r.read.check()
		if r.readCtx.Err() != nil {
			err = context.Cause(r.readCtx)
		}
		if err != nil {
			r.addFailures(unplannedCluster(prev.Target, err).Failures)
			if r.ctx.Err() != nil {
				return turnHalt, ""
			}
			return turnUnread, ""
		}
		diff := diffPlans(single(p, &prev), single(p, cur))
		p.Clusters[i] = *cur
		yes := r.common.Policy.Yes
		for _, c := range diff {
			if c.Effect() == Continue || (yes && c.Effect() == AskAgain) {
				r.notice(cp.Cluster + ": " + c.Message)
			}
		}
		switch {
		case cur.Decision() == DecisionBlocked:
			return turnBlocked, ""
		case worstEffect(diff) == Refuse:
			return turnBlocked, "the plan of " + cp.Cluster + " changed since it was confirmed (" + messages(diff, Refuse) + "); nothing was started there"
		}
		q := r.question(single(p, cur), diff, true)
		switch {
		case q == nil:
			pinConfirmedReleases(&prev, &p.Clusters[i])
			acceptCluster(&p.Clusters[i])
			return turnRun, ""
		case r.hooks.Ask == nil:
			return turnBlocked, unanswered(q.Kind) + "; nothing was started in " + cp.Cluster
		case asked >= maxQuestions:
			return turnBlocked, cp.Cluster + " keeps changing (" + strings.Join(q.Reasons, "; ") + "); nothing was started there"
		}
		q.Text = cp.Cluster + ": " + q.Text
		switch a, _ := r.askDuringRun(*q); a {
		case askInterrupted:
			r.endAtHook("the question about " + cp.Cluster)
			return turnHalt, ""
		case askFailed, answeredNo:
			return turnHalt, ""
		case answeredYes:
		}
		prev = *cur
	}
}

// pinConfirmedReleases gives each roll of cur the AMI release version
// that the same roll has in confirmed, the plan of the cluster that was
// accepted last: by --yes at the start of the run, or by a person at this
// turn. The fresh read before the request compares the release of the
// nodegroup with the one of its step (redecideRoll). So a nodegroup whose
// release changed with nobody to accept it is skipped there, and is not
// rolled a second time.
func pinConfirmedReleases(confirmed, cur *ClusterPlan) {
	releases := map[StepRef]string{}
	for _, s := range confirmed.Steps() {
		if s.Ref.Kind == StepNodegroup && s.Action == Submit {
			releases[s.Ref] = s.FromRelease
		}
	}
	for i := range cur.Phases {
		for j := range cur.Phases[i].Steps {
			s := &cur.Phases[i].Steps[j]
			if release, ok := releases[s.Ref]; ok && s.Action == Submit {
				s.FromRelease = release
			}
		}
	}
}

// blockedResults returns the results of a cluster of a fleet that is not
// changed: a step with work is Blocked, and a target that is already
// changing keeps its Busy row. The failure of a Blocked row says why: why
// when the turn of the cluster gave a reason, and else what blocked the
// plan of the cluster, which is its blockers or the verdict of its gate.
// A row never says Blocked with no reason beside it.
func (r *runner) blockedResults(cp *ClusterPlan, why string) []StepResult {
	if why == "" {
		why = blockedSummary(&Plan{Clusters: []ClusterPlan{*cp}})
	}
	var out []StepResult
	for _, s := range cp.Steps() {
		res := StepResult{Ref: s.Ref, Status: StepSkipped}
		switch {
		case s.busy():
			res = cp.busyResult(s)
		case s.work() || s.Action == Blocked:
			res.Status = StepBlocked
			if why != "" {
				res.Failure = stepFailure(cp.Target, res, apidoc.ReasonUnknown, why)
			}
		}
		out = append(out, res)
	}
	return out
}
