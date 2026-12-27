package change

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/dantech2000/refresh/internal/fleet"
	"github.com/dantech2000/refresh/internal/fleet/fleettest"
)

// Each roll gets its own terminal outcome. A sibling finishing early
// cannot suppress the other's final poll or enable early verification.
func TestConcurrentRollModel(t *testing.T) {
	const poll = 15 * time.Second
	cases := []struct {
		script fleettest.UpdateScript
		status StepStatus
		polls  int
	}{
		{fleettest.UpdateScript{After: poll}, StepSucceeded, 1},
		{fleettest.UpdateScript{After: 2 * poll}, StepSucceeded, 2},
		{fleettest.UpdateScript{After: poll, Result: fleettest.UpdateFailed}, StepFailed, 1},
		{fleettest.UpdateScript{After: 2 * poll, Result: fleettest.UpdateCancelled}, StepCancelled, 2},
		{fleettest.UpdateScript{Never: true}, StepInProgress, 2},
	}
	for _, a := range cases {
		for _, b := range cases {
			e := newEnv(t, rollWorld(func(_ *fleettest.State, c *fleettest.Cluster) {
				c.Nodegroup("ng-a").UpdateScripts = []fleettest.UpdateScript{a.script}
				c.Nodegroup("ng-b").UpdateScripts = []fleettest.UpdateScript{b.script}
			}))
			req := rollOf("ng-a", "ng-b")
			req.Policy.Skip = true
			req.Limits.Wait = 2 * poll
			res, err := Run(testContext(t), e.deps, req, Hooks{})
			if err != nil {
				t.Fatal(err)
			}
			cr := res.Clusters[0]
			verify := a.status == StepSucceeded && b.status == StepSucceeded
			if len(cr.Steps) != 2 || cr.Steps[0].Status != a.status || cr.Steps[1].Status != b.status || (len(cr.Verification) > 0) != verify || e.count(fleettest.EKSDescribeUpdate) != a.polls+b.polls {
				t.Fatalf("wanted %s %s verify=%v: got %+v", a.status, b.status, verify, cr)
			}
		}
	}
}

// All subsets of two responding regions, with and without a duplicate
// selector. A (region, cluster) pair can have only one turn.
func TestDiscoveryModel(t *testing.T) {
	const west = "us-west-2"
	for mask := range 8 {
		e := newEnv(t, fleetWorld(nil))
		req := fleetRoll()
		req.Fleet.Regions.Names = []string{east, west}
		var answered []string
		for i, region := range req.Fleet.Regions.Names {
			if mask&(1<<i) != 0 {
				e.world.SetScopedFault(fleettest.Scope{Operation: fleettest.EKSListClusters, Region: region}, fleettest.Fault{Deny: true})
			} else {
				answered = append(answered, region)
			}
		}
		if mask&4 != 0 {
			req.Fleet.Regions.Names = append(req.Fleet.Regions.Names, east)
		}
		sweep, targets := discover(testContext(t), e.deps, req)
		var want []Target
		if mask&1 == 0 {
			want = []Target{{Region: east, Cluster: "prod"}, {Region: east, Cluster: "staging"}}
		}
		if !slices.Equal(sweep.Answered, answered) || !slices.Equal(targets, want) || len(sweep.Failures) != 2-len(answered) {
			t.Errorf("mask %d answered=%v targets=%v failures=%v", mask, sweep.Answered, targets, sweep.Failures)
		}
	}
}

func TestFleetReplanCancellationModel(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		for _, duringRead := range []bool{true, false} {
			e := newEnv(t, fleetWorld(nil))
			req := fleetRoll()
			ctx, cancel := context.WithCancelCause(testContext(t))
			hooks := Hooks{Checkpoint: func(_ context.Context, next StepRef) (Checkpoint, error) {
				if next.Phase.Target.Cluster == "staging" {
					if !duringRead {
						cancel(cause)
						return Checkpoint{}, ctx.Err()
					}
					e.world.Edit(func(s *fleettest.State) {
						s.Cluster(east, "staging").Nodegroup("ng-a").Status = fleettest.StatusDegraded
					})
					req.Select.Match = func(n fleet.Nodegroup) bool { cancel(cause); return n.Name == "ng-a" }
				}
				return Checkpoint{}, nil
			}}
			res, err := Run(ctx, e.deps, req, hooks)
			cancel(nil)
			if err != nil || res.ExitCode() == 0 || (res.Status == Interrupted) != errors.Is(cause, context.Canceled) || len(e.rolls()) != 1 || res.Clusters[1].Steps[0].Status != StepNotAttempted {
				t.Errorf("cause %v duringRead=%v got %s %v %v", cause, duringRead, res.Status, clusterStatuses(res), err)
			}
		}
	}
}

func TestWatchVerificationCancellationModel(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		e := newEnv(t, newWorld(nil))
		id := startRollElsewhere(t, e.world, fleettest.UpdateScript{After: time.Minute})
		ctx, cancel := context.WithCancelCause(testContext(t))
		atVerification(e, id, func() { cancel(cause) })
		h := Watch(ctx, e.deps, Resource{Target: handleTarget, Kind: StepNodegroup, Name: "web"}, WatchOptions{})
		res := waitFinished(t, h).Result
		cancel(nil)
		if res.ExitCode() == 0 || res.Clusters[0].Steps[0].Status != StepSucceeded || (res.Status == Interrupted) != errors.Is(cause, context.Canceled) {
			t.Errorf("cause %v: got %s %v", cause, res.Status, res.Err)
		}
	}
}

func TestFleetReplanQuestionEndModel(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		e := newEnv(t, fleetWorld(nil))
		req := fleetRoll()
		req.Policy.Yes = false
		ctx, cancel := context.WithCancelCause(testContext(t))
		asked := 0
		hooks := Hooks{
			Event: func(ev Event) {
				if ev.Kind == PhaseEnded && ev.Phase.Target.Cluster == "prod" {
					newRelease(e)
				}
			},
			Ask: func(context.Context, Question) (bool, error) {
				asked++
				if asked == 2 {
					cancel(cause)
				}
				return true, nil
			},
		}
		res, err := Run(ctx, e.deps, req, hooks)
		cancel(nil)
		if err != nil || asked != 2 || res.ExitCode() == 0 || (res.Status == Interrupted) != errors.Is(cause, context.Canceled) || len(e.rolls()) != 1 || res.Clusters[1].Steps[0].Status != StepNotAttempted {
			t.Errorf("cause %v asked %d: %s %v %v", cause, asked, res.Status, clusterStatuses(res), err)
		}
	}
}

func TestWatchBeforeAttachmentModel(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		e := newEnv(t, newWorld(nil))
		ctx, cancel := context.WithCancelCause(testContext(t))
		cancel(cause)
		h := Watch(ctx, e.deps, Resource{Target: handleTarget, Kind: StepControlPlane}, WatchOptions{})
		res := waitFinished(t, h).Result
		if res.ExitCode() == 0 || (res.Status == Interrupted) != errors.Is(cause, context.Canceled) || !errors.Is(res.Err, cause) || len(e.srv.Requests()) > 0 {
			t.Errorf("cause %v got %s %v", cause, res.Status, res.Err)
		}
	}
}

// Every subset of three historical updates may still be live. Any
// live ID is a valid witness, regardless of describe completion order.
func TestRemoteUpdateDiscoveryModel(t *testing.T) {
	ids := []string{"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000003"}
	for mask := range 8 {
		world := engineWorld(func(_ *fleettest.State, c *fleettest.Cluster) {
			for i, id := range ids {
				u := &fleettest.Update{ID: id, Type: fleettest.TypeVersionUpdate}
				if mask&(1<<i) != 0 {
					u.Status = fleettest.UpdateInProgress
				}
				c.Updates = append(c.Updates, u)
			}
		})
		e := newEnv(t, world)
		got, err := inFlightUpdate(testContext(t), e.deps.AWS.Clients(east), Resource{Target: handleTarget, Kind: StepControlPlane})
		i := slices.Index(ids, got.ID)
		if err != nil || mask == 0 && got.ID != "" || mask != 0 && (i < 0 || mask&(1<<i) == 0) {
			t.Fatalf("live set %03b returned %q, %v", mask, got.ID, err)
		}
	}
}
