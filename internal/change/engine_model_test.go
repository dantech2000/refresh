package change

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/fleet"
	"github.com/dantech2000/refresh/internal/fleet/fleettest"
	"github.com/dantech2000/refresh/internal/health"
)

// A missing target can discharge work only when the list proved absence.
// Otherwise the phase must reach the busy rule, which must refuse it.
func TestMissingTargetModel(t *testing.T) {
	for _, kind := range []Kind{ClusterUpgrade, ClusterRollback} {
		for _, target := range []StepKind{StepAddon, StepNodegroup} {
			for _, action := range []Action{Submit, Attach, Verify, Skip, Manual} {
				for _, state := range []fleet.State{fleet.NotRequested, fleet.NotAttempted, fleet.Failed, fleet.Partial, fleet.Collected} {
					snap := &fleet.Snapshot{Cluster: fleet.Cluster{Status: apidoc.ClusterStatusActive}, Have: fleet.Have{Cluster: fleet.Collected, Addons: fleet.Collected, Nodegroups: fleet.Collected}}
					if target == StepAddon {
						snap.Have.Addons = state
					} else {
						snap.Have.Nodegroups = state
					}
					s := Step{Ref: StepRef{Kind: target, Name: "target"}, Action: action}
					steps := rederive(kind, Phase{Steps: []Step{s}}, snap)
					want := action
					if action != Manual && (state == fleet.Collected || state == fleet.Partial) {
						want = Skip
					}
					refuse, _ := busyRefusals(snap, kind, steps)
					if steps[0].Action != want || (len(refuse) > 0) != (state != fleet.Collected) {
						t.Fatalf("%s %s %s list=%s: got %s, blockers %v", kind, target, action, state, steps[0].Action, refuse)
					}
				}
			}
		}
	}
}

func TestDeletingAddonModel(t *testing.T) {
	for _, kind := range []Kind{ClusterUpgrade, ClusterRollback} {
		for _, version := range []string{dnsOld, dnsNew} {
			snap := &fleet.Snapshot{Cluster: fleet.Cluster{Status: apidoc.ClusterStatusActive}, Have: fleet.Have{Cluster: fleet.Collected, Addons: fleet.Collected, Nodegroups: fleet.Collected}, Addons: []fleet.Addon{{Name: "coredns", State: fleet.Collected, Version: version, Status: apidoc.AddonStatusDeleting}}}
			step := Step{Ref: StepRef{Kind: StepAddon, Name: "coredns"}, Action: Submit, To: dnsNew}
			steps := rederive(kind, Phase{Steps: []Step{step}}, snap)
			refuse, _ := busyRefusals(snap, kind, steps)
			if !steps[0].work() || len(refuse) != 1 || refuse[0].Kind != BlockerBusy {
				t.Fatalf("%s deleting %s: steps %+v blockers %v", kind, version, steps, refuse)
			}
		}
	}
}

// After consent any subset of targets can need work again. The phase
// may run only the intersection of that subset and the question.
func TestPhaseConsentModel(t *testing.T) {
	cp := &ClusterPlan{Target: handleTarget}
	for shown := range 4 {
		env := newEnv(t, newWorld(func(c *fleettest.Cluster) {
			if shown&1 == 0 {
				c.Addon("coredns").Version = dnsNew
			}
			if shown&2 == 0 {
				c.Addon("vpc-cni").Version = cniNew
			}
		}))
		ph := Phase{Steps: []Step{
			{Ref: StepRef{Kind: StepAddon, Name: "coredns"}, Action: Submit, To: dnsNew},
			{Ref: StepRef{Kind: StepAddon, Name: "vpc-cni"}, Action: Submit, To: cniNew},
		}}
		original := ph
		r := runner{ctx: testContext(t), req: UpgradeRequest{ConfirmPhases: true}, d: env.deps}
		asked := 0
		r.hooks.Ask = func(_ context.Context, q Question) (bool, error) {
			for i, s := range ph.Steps {
				if strings.Contains(q.Text, s.Ref.Name) {
					asked |= 1 << i
				}
			}
			return true, nil
		}
		ok := r.confirmPhase(cp, &ph)
		r.read.stop()
		if !ok || asked != shown {
			t.Fatalf("wanted %02b got %02b, ok=%v", shown, asked, ok)
		}
		for fresh := range 4 {
			snap := &fleet.Snapshot{Have: fleet.Have{Addons: fleet.Collected}}
			for i, v := range []string{dnsOld, cniOld} {
				if fresh&(1<<i) != 0 {
					snap.Addons = append(snap.Addons, fleet.Addon{Name: ph.Steps[i].Ref.Name, Version: v, State: fleet.Collected, Status: apidoc.AddonStatusActive})
				}
			}
			for i, s := range rederive(ClusterUpgrade, ph, snap) {
				if original.Steps[i].Action != Submit || s.work() != (asked&fresh&(1<<i) != 0) {
					t.Fatalf("asked %02b fresh %02b: %+v", asked, fresh, s)
				}
			}
		}
	}
}

func TestFleetEndModel(t *testing.T) {
	req := RollRequest{Fleet: &FleetScope{}}
	cp := ClusterPlan{Target: handleTarget, Phases: []Phase{{Steps: []Step{{Ref: StepRef{Kind: StepNodegroup, Name: "web"}, Action: Submit}}}}}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded, ErrReadTimeout, ErrWaitTimeout} {
		ctx, cancel := context.WithCancelCause(t.Context())
		cancel(cause)
		r := runner{ctx: ctx, req: req}
		res := r.execute(&Plan{Request: req, Kind: NodegroupUpdate, Clusters: []ClusterPlan{cp, cp}})
		if res.ExitCode() == 0 || res.Err == nil || (res.Status == Interrupted) != errors.Is(cause, context.Canceled) {
			t.Fatalf("cause %v got %+v", cause, res)
		}
		for _, c := range res.Clusters {
			if c.Steps[0].Status != StepNotAttempted {
				t.Fatalf("cause %v got %+v", cause, c)
			}
		}
	}
}

func TestWatchReadFailureModel(t *testing.T) {
	for _, op := range []fleettest.Operation{fleettest.EKSListUpdates, fleettest.EKSDescribeCluster} {
		env := newEnv(t, newWorld(nil))
		env.world.SetFault(op, fleettest.Fault{Deny: true})
		h := Watch(testContext(t), env.deps, Resource{Target: handleTarget, Kind: StepControlPlane}, WatchOptions{Limits: Limits{Read: time.Minute}})
		res := waitFinished(t, h).Result
		if res.Status != Failed || res.Err == nil || errors.Is(res.Err, context.Canceled) || len(res.Failures) != 1 || res.Failures[0].Name != handleTarget.Cluster {
			t.Fatalf("%s: %+v", op, res)
		}
	}
}

func TestRollVerificationModel(t *testing.T) {
	outcomes := []health.Outcome{health.Pass, health.Skipped, health.Fail, health.Unreadable}
	for _, a := range outcomes {
		for _, b := range outcomes {
			checks := []health.Result{{Name: "a", Outcome: a}, {Name: "b", Outcome: b}}
			fs := verifyFailures(handleTarget, checks, &fleet.Snapshot{})
			if (len(fs) > 0) != (a == health.Unreadable || b == health.Unreadable) {
				t.Fatalf("%s %s: failures %+v", a, b, fs)
			}
		}
	}
}

func TestInsightsReuseModel(t *testing.T) {
	now := time.Unix(100000, 0)
	ir := insightsRefresher{d: Deps{Now: func() time.Time { return now }}, done: map[string]time.Time{refreshKey(handleTarget, "1.33"): now}}
	for _, age := range []time.Duration{-1, 0, insightsRefreshReuse - 1, insightsRefreshReuse, insightsRefreshReuse + 1} {
		now = time.Unix(100000, 0).Add(age)
		for _, target := range []Target{handleTarget, {Region: east, Cluster: "other"}, {Region: "other", Cluster: "prod"}} {
			for _, version := range []string{"1.33", "1.34"} {
				want := target == handleTarget && version == "1.33" && (age == 0 || age == insightsRefreshReuse-1)
				if ir.current(target, version) != want {
					t.Fatalf("%+v %s age %s: want current=%v", target, version, age, want)
				}
			}
		}
	}
}
