package change

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"k8s.io/client-go/kubernetes"
	metricsv1beta1 "k8s.io/metrics/pkg/client/clientset/versioned/typed/metrics/v1beta1"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/awsx"
	"github.com/dantech2000/refresh/internal/exitcode"
	"github.com/dantech2000/refresh/internal/fanout"
	"github.com/dantech2000/refresh/internal/fleet"
	"github.com/dantech2000/refresh/internal/health"
)

// WatchOptions say how a watch follows a change.
type WatchOptions struct {
	// Nodes starts the node observer of a nodegroup roll.
	Nodes bool
	// Limits: Read bounds the first reads, Wait bounds the watch, and
	// Poll is its interval.
	Limits Limits
}

// Watch follows a change that something else started: the CLI, the
// console, an automation. It waits for the update in flight on a
// nodegroup or on the control plane, shows the nodes of a nodegroup roll,
// and verifies a nodegroup after it. The handle has no controls. The
// result has one step, with Attached set, or none when the first read
// finds nothing in flight, or an update that is not a change of refresh
// (a configuration update of the control plane). The kind of the handle
// and its start time are those of the update, once it is read. A step
// whose update names a version moves to that version, and an update that
// reports Successful with the resource at another version fails.
func Watch(ctx context.Context, d Deps, r Resource, o WatchOptions) *Handle {
	h := newHandle(NodegroupUpdate, r.Target, true, d.now)
	go func() { h.finish(watch(ctx, d, r, o, h.event, h.describe)) }()
	return h
}

// watch is the run of a Watch. It reports through emit with the events
// of a run, so a front end draws it as one, and names the change through
// describe once the update is read.
func watch(ctx context.Context, d Deps, r Resource, o WatchOptions, emit func(Event), describeAs func(Kind, time.Time)) Result {
	clients := d.AWS.Clients(r.Region)
	// The first reads have the read budget: a read that hangs ends the
	// watch, not the claim of its cluster.
	rctx, read := d.budget(ctx, o.Limits.Read, ErrReadTimeout)
	read.start()
	in, err := inFlightUpdate(rctx, clients, r)
	if err == nil {
		var settled settledResource
		settled, err = describe(rctx, clients, r)
		if err == nil && in.ID == "" && !changing(r, settled) {
			read.stop()
			return Result{Status: NothingToDo, Err: errors.New(r.String() + " is not changing")}
		}
		if err == nil {
			return watchUpdate(ctx, rctx, read, d, r, o, in, settled, emit, describeAs)
		}
	}
	if rctx.Err() != nil {
		// The budget names why the read ended; the read itself only says
		// that its context did.
		err = context.Cause(rctx)
		if !timedOut(rctx) {
			read.stop()
			return Result{Status: Interrupted, Err: interruptError("interrupted before the watch attached"), ended: ending{interrupted: true}}
		}
	}
	read.stop()
	return watchFailed(r, err)
}

// watchUpdate follows the update in flight. rctx and read are the read
// budget of the first reads, which ends with them.
func watchUpdate(ctx, rctx context.Context, read *budget, d Deps, r Resource, o WatchOptions, in inFlight, settled settledResource, emit func(Event), describeAs func(Kind, time.Time)) Result {
	clients := d.AWS.Clients(r.Region)
	kind, phase, ok := watchKind(r, in)
	if !ok {
		read.stop()
		return Result{Status: NothingToDo, Err: errors.New(r.String() + ": the update in flight (" + in.Type + ") is not a change that refresh makes")}
	}
	startedAt := in.CreatedAt
	if startedAt.IsZero() {
		startedAt = d.now()
	}
	describeAs(kind, startedAt)
	step := watchStep(r, kind, phase, in, settled)
	plan := &Plan{Kind: kind, Clusters: []ClusterPlan{{Target: r.Target, Phases: []Phase{{Ref: step.Ref.Phase, Steps: []Step{step}}}}}, At: d.now()}
	emit(Event{At: d.now(), Kind: PlanReady, Plan: plan})
	emit(Event{At: d.now(), Kind: PhaseStarted, Phase: step.Ref.Phase})
	res := StepResult{Ref: step.Ref, Status: StepStarted, Attached: true, UpdateID: in.ID, StartedAt: startedAt}
	report := func() {
		emit(Event{At: d.now(), Kind: StepChanged, Phase: step.Ref.Phase, Step: step.Ref, Result: &res})
	}
	report()
	// end reports the step as it is now, ends the phase, and gives the
	// result of the watch.
	end := func(verification []health.Result, failures []apidoc.Failure) Result {
		report()
		emit(Event{At: d.now(), Kind: PhaseEnded, Phase: step.Ref.Phase})
		return watchResult(plan, r, res, verification, failures)
	}

	wctx, wait := d.budget(ctx, o.Limits.Wait, ErrWaitTimeout)
	wait.grace = finalPollGrace
	wait.start()
	defer wait.stop()
	opts := waitOptions{Interval: o.Limits.Poll, After: d.After, budget: wait, Progress: func(p UpdateProgress) {
		emit(Event{At: d.now(), Kind: UpdatePolled, Phase: step.Ref.Phase, Step: step.Ref, Update: &p})
	}}
	poll := d.AWS.PollClients(r.Region)

	// The snapshot gives the endpoint that the kubeconfig is matched to,
	// and the nodegroup that the verification judges. It is the last of
	// the first reads.
	fetcher := d.fetcher()
	var kube kubeClients
	if r.Kind == StepNodegroup {
		snap, _ := fetcher.Fetch(rctx, clients, r.Cluster, fleet.Need{})
		if rctx.Err() != nil {
			read.stop()
			res = waitOutcome(rctx, r.Target, res, rctx.Err(), d.now())
			return end(nil, nil)
		}
		kube.client, kube.metrics, kube.noKube = kubeAccess(d, snap)
	}
	read.stop()
	observe := func(ctx context.Context) {
		if kind == NodegroupUpdate && o.Nodes && kube.client != nil {
			observeNodes(ctx, d, emit, kube.client, step, startedAt, opts.interval())
		}
	}
	waitFn := func(ctx context.Context) error { return waitInFlight(ctx, poll, r, in, opts) }
	if err := fanout.RunAlongside(wctx, observe, waitFn); err != nil {
		res = waitOutcome(wctx, r.Target, res, err, d.now())
		return end(nil, nil)
	}
	res.Status, res.FinishedAt = StepSucceeded, d.now()
	if r.Kind != StepNodegroup {
		return end(nil, nil)
	}

	// The verification of a run, for the one nodegroup: a check that
	// fails is an issue, named by its check, and one that could not
	// read is a failure.
	after, _ := fetcher.Fresh().Fetch(wctx, clients, r.Cluster, fleet.Need{OnlyNodegroups: []string{r.Name}})
	checks := health.Verify([]string{r.Name}, health.Baseline{}, health.WaitOptions{Interval: opts.interval(), After: d.After, Now: d.Now})
	verification := health.Run(wctx, checks, &health.Input{Snapshot: after, Targets: []string{r.Name}, Clients: clients, Kube: kube.client, NoKube: kube.noKube, Metrics: kube.metrics, Now: d.now()})
	emit(Event{At: d.now(), Kind: VerifyReport, Phase: step.Ref.Phase, Step: step.Ref, Checks: verification})
	if i := slices.IndexFunc(verification, func(v health.Result) bool { return v.Outcome == health.Fail }); i >= 0 {
		res.VerifyIssue = verification[i].Name + ": " + verification[i].Message
	}
	// The remote roll succeeded. An interrupt while checking it
	// ends the watch but cannot change the settled step.
	if ctx.Err() != nil && !timedOut(ctx) {
		out := end(verification, nil)
		out.Status, out.Clusters[0].Status, out.ended.interrupted = Interrupted, Interrupted, true
		out.Err = interruptError("interrupted while verifying the completed roll")
		return out
	}
	failures := verifyFailures(r.Target, verification, after)
	if len(failures) == 0 && (timedOut(ctx) || timedOut(wctx)) {
		f := apidoc.NewFailure(apidoc.FailureNodegroup, r.Name, apidoc.ReasonTimeout, "the deadline passed while verifying the completed roll")
		f.Cluster, f.Region = r.Cluster, r.Region
		failures = append(failures, f)
	}
	return end(verification, failures)
}

// watchStep is the one step of a watch: the update in flight on r, as a
// step that attaches to it.
func watchStep(r Resource, kind Kind, phase PhaseKind, in inFlight, settled settledResource) Step {
	stepKind := r.Kind
	if kind == NodegroupScale {
		stepKind = StepScale
	}
	// The step moves to the version of the update when it names one: a
	// nodegroup or a control plane reports its old version until the
	// update ends.
	return Step{
		Ref:    StepRef{Phase: PhaseRef{Target: r.Target, Kind: phase}, Kind: stepKind, Name: r.Name},
		Action: Attach,
		Reason: InFlight,
		From:   settled.Version,
		To:     cmp.Or(in.Version, settled.Version),
	}
}

// waitInFlight waits for the update in flight on r to end. With no update
// to follow, it waits for the resource to settle. An update that names a
// version is done only when the resource reports that version.
func waitInFlight(ctx context.Context, poll awsx.PollClients, r Resource, in inFlight, o waitOptions) error {
	if in.ID == "" {
		_, err := waitSettled(ctx, poll, r, settledFn(r), o)
		return err
	}
	if err := waitUpdate(ctx, poll, r, in.ID, o); err != nil || in.Version == "" {
		return err
	}
	got, err := waitSettled(ctx, poll, r, settledFn(r), o)
	if err != nil {
		return err
	}
	v, g, ok := parseVersions(got.Version, in.Version)
	matches := ok && v.Compare(g) == 0
	if r.Kind == StepAddon {
		matches = fleet.ValidAddonVersion(got.Version) && fleet.ValidAddonVersion(in.Version) && fleet.CompareAddonVersions(got.Version, in.Version) == 0
	}
	if !matches {
		return fmt.Errorf("update %s reported Successful, but %s reports version %s, not %s", in.ID, r, orUnknown(got.Version), in.Version)
	}
	return nil
}

// kubeClients is the Kubernetes access of a watch.
type kubeClients struct {
	client  kubernetes.Interface
	metrics metricsv1beta1.NodeMetricsInterface
	noKube  string
}

// changing reports whether the resource is in the status that an update
// leaves it in while it runs. A resource that is being created or
// deleted is busy, but no change of refresh is behind it.
func changing(r Resource, s settledResource) bool {
	switch r.Kind {
	case StepControlPlane:
		return apidoc.ClusterStatus(s.Status) == apidoc.ClusterStatusUpdating
	case StepAddon:
		return apidoc.AddonStatus(s.Status) == apidoc.AddonStatusUpdating
	}
	return apidoc.NodegroupStatus(s.Status) == apidoc.NodegroupStatusUpdating
}

// watchKind names the change behind an update in flight on r, and the
// phase of its one step. It reports false for an update that is not a
// change refresh makes: a configuration update of the control plane, or
// a control plane that is UPDATING with no update listed, which cannot
// be told apart from one.
func watchKind(r Resource, in inFlight) (Kind, PhaseKind, bool) {
	switch r.Kind {
	case StepControlPlane:
		switch in.Type {
		case string(ekstypes.UpdateTypeVersionUpdate):
			return ClusterUpgrade, PhaseControlPlane, true
		case string(ekstypes.UpdateTypeVersionRollback):
			return ClusterRollback, PhaseControlPlane, true
		}
		return "", "", false
	case StepAddon:
		return AddonUpdate, PhaseAddons, true
	}
	if in.Type == string(ekstypes.UpdateTypeVersionUpdate) || in.Type == "" {
		return NodegroupUpdate, PhaseRoll, true
	}
	return NodegroupScale, PhaseScale, true
}

// settledFn is the done function of a wait for r when it has no update
// to follow: the one the engines use for the resource.
func settledFn(r Resource) func(settledResource) (bool, error) {
	switch r.Kind {
	case StepControlPlane:
		return clusterSettled
	case StepAddon:
		return addonSettled
	}
	return nodegroupSettled
}

// watchFailed is the result of a watch whose first read failed.
func watchFailed(r Resource, err error) Result {
	name := r.Name
	if r.Kind == StepControlPlane {
		name = r.Cluster
	}
	f := fleet.FailureFromError(resourceKind(StepRef{Kind: r.Kind}), name, err)
	f.Cluster, f.Region = r.Cluster, r.Region
	return Result{Status: Failed, Failures: []apidoc.Failure{f}, Err: err, ended: ending{code: exitcode.Failure}}
}

// watchResult is the result of a watch with its one step, with the
// status by the rule of a run (statusOf).
func watchResult(plan *Plan, r Resource, res StepResult, verification []health.Result, failures []apidoc.Failure) Result {
	steps := []StepResult{res}
	status := statusOf(plan.Kind, steps, failures)
	out := Result{Status: status, Plan: plan, Failures: failures,
		Clusters: []ClusterResult{{Target: r.Target, Status: status, Steps: steps, Verification: verification}}}
	switch {
	case res.Failure != nil:
		out.Err = errors.New(res.Failure.Error)
	case res.VerifyIssue != "":
		out.Err = errors.New(res.VerifyIssue)
	case len(failures) > 0:
		out.Err = errors.New(failures[0].Error)
	}
	if status == Interrupted {
		out.ended = ending{interrupted: true}
	}
	return out
}
