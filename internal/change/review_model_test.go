package change

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/smithy-go"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/fleet"
	"github.com/dantech2000/refresh/internal/fleet/fleettest"
)

// Only ACTIVE provides evidence of completion, in either direction.
func TestControlPlaneCompletionModel(t *testing.T) {
	for _, kind := range []Kind{ClusterUpgrade, ClusterRollback} {
		for _, status := range []apidoc.ClusterStatus{"", "ACTIVE", "UPDATING", "DELETING", "FAILED", "CREATING", "PENDING"} {
			for _, version := range []string{"1.32", "1.33", "1.34"} {
				snap := &fleet.Snapshot{Have: fleet.Have{Cluster: fleet.Collected, Nodegroups: fleet.Collected, Addons: fleet.Collected}, Cluster: fleet.Cluster{Version: ver(version), Status: status}}
				s := Step{Ref: StepRef{Kind: StepControlPlane}, Action: Submit, To: "1.33"}
				rederiveControlPlane(kind, &s, snap)
				blockers, _ := busyRefusals(snap, kind, []Step{s})
				done := status == "ACTIVE" && (kind == ClusterUpgrade && version >= "1.33" || kind == ClusterRollback && version <= "1.33")
				if (s.Action == Skip) != done || (s.Action == Attach) != (status == "UPDATING") || (len(blockers) > 0) != (status != "ACTIVE" && status != "UPDATING") {
					t.Fatalf("%s %s %s got %s %v", kind, status, version, s.Action, blockers)
				}
			}
		}
	}
}

func TestControlPlaneAttachmentConsentModel(t *testing.T) {
	for _, outcome := range []fleettest.UpdateStatus{fleettest.UpdateCancelled, fleettest.UpdateFailed, ""} {
		w := engineWorld(nil)
		startControlPlaneElsewhere(t, w, "1.33", fleettest.UpdateScript{After: time.Minute, Result: outcome})
		if outcome == "" {
			// An unrelated update leaves the original version in place.
			w.Edit(func(s *fleettest.State) { s.Cluster(east, "prod").Updates[0].Type = "ConfigUpdate" })
		}
		e := newEnv(t, w)
		req := upgradeTo("1.33")
		req.Policy.Yes = false
		req.ConfirmPhases = true
		req.SkipInsights = true
		asked := false
		hooks := Hooks{Ask: func(_ context.Context, q Question) (bool, error) {
			if q.Kind == PlanChanged {
				asked = true
				return false, nil
			}
			return true, nil
		}}
		if outcome == "" {
			hooks.Event = func(ev Event) {
				if ev.Kind == UpdatePolled && ev.Update.Final {
					w.Edit(func(s *fleettest.State) { s.Cluster(east, "prod").Version = "1.32" })
				}
			}
		}
		res := mustRun(t, e, req, hooks)
		if !asked || res.Status != Declined || len(e.sent()) != 0 {
			t.Fatalf("outcome %s: asked %v got %s %v requests %v", outcome, asked, res.Status, res.Err, e.sent())
		}
	}
}

func TestReplacedGroupModel(t *testing.T) {
	for _, skip := range []bool{false, true} {
		for _, ami := range []string{"CUSTOM", "AL2_x86_64", ""} {
			w := engineWorld(nil)
			e := newEnv(t, w)
			req := upgradeTo("1.33")
			req.Policy.Skip = skip
			hooks := Hooks{Checkpoint: atCheckpoint(PhaseNodegroups, func() {
				w.Edit(func(s *fleettest.State) {
					n := s.Cluster(east, "prod").Nodegroup("ng-a")
					if ami != "" {
						n.AMIType = ami
					} else {
						n.CreatedAt = n.CreatedAt.Add(time.Second)
					}
				})
			})}
			res := mustRun(t, e, req, hooks)
			wantBlocked(t, stepResultOf(t, res, StepNodegroup, "ng-a"))
			if slices.Contains(e.sent(), sentA33) {
				t.Fatalf("skip=%v ami=%s sent %v", skip, ami, e.sent())
			}
		}
	}
}

func TestFleetCheckpointBusyModel(t *testing.T) {
	for _, name := range []string{"prod", "staging"} {
		e := newEnv(t, fleetWorld(nil))
		res := mustRun(t, e, fleetRoll(), Hooks{Checkpoint: func(_ context.Context, ref StepRef) (Checkpoint, error) {
			if ref.Phase.Target.Cluster == name {
				e.world.Edit(func(s *fleettest.State) { s.Cluster(east, name).Nodegroup("ng-b").Status = fleettest.StatusUpdating })
			}
			return Checkpoint{}, nil
		}})
		if len(e.rolls()) != 1 || clusterStatuses(res)[name+"/ng-a"] != StepBlocked {
			t.Fatalf("%s: %v %v", name, e.rolls(), clusterStatuses(res))
		}
	}
}

func TestUnlistedBuildModel(t *testing.T) {
	for _, drift := range []bool{false, true} {
		for _, rollback := range []bool{false, true} {
			// Planned downgrades are explicit on rollback.
			if rollback && !drift {
				continue
			}
			w := engineWorld(nil)
			var req Request = upgradeTo("1.33")
			if rollback {
				w = upgradedWorld(nil)
				req = rollbackOf()
			}
			change := func() {
				w.Edit(func(s *fleettest.State) { s.Cluster(east, "prod").Addon("kube-proxy").Version = proxy34 })
			}
			hooks := Hooks{}
			if drift {
				hooks.Checkpoint = atCheckpoint(PhaseControlPlane, change)
			} else {
				change()
			}
			e := newEnv(t, w)
			res := mustRun(t, e, req, hooks)
			if res.ExitCode() == 0 || slices.Contains(e.sent(), sentCP33) || slices.Contains(e.sent(), sentCP32) || slices.Contains(e.sent(), sentProxy33) {
				t.Fatalf("drift=%v rollback=%v: %s %v", drift, rollback, res.Status, e.sent())
			}
		}
	}
}

func TestHopEvidenceModel(t *testing.T) {
	for _, state := range []fleet.State{fleet.NotRequested, fleet.NotAttempted, fleet.Failed, fleet.Partial, fleet.Collected} {
		for _, v := range []fleet.Version{{}, ver("1.32"), ver("2.0")} {
			snap := &fleet.Snapshot{Have: fleet.Have{Nodegroups: state}, Cluster: fleet.Cluster{Version: ver("1.32")}, Nodegroups: []fleet.Nodegroup{{Name: "x", State: fleet.Collected, Version: v}}}
			ready := readinessForHop(snap, ver("1.33"), true, nil)
			if (ready.Blocker == nil) != (state == fleet.Collected && v == ver("1.32")) {
				t.Fatalf("%s %v: %+v", state, v, ready)
			}
		}
	}
}

func TestReplanDocumentModel(t *testing.T) {
	for _, cause := range []error{nil, context.Canceled, context.DeadlineExceeded} {
		ctx, cancel := context.WithCancelCause(t.Context())
		if cause != nil {
			cancel(cause)
		}
		r := runner{ctx: ctx, readCtx: ctx, req: fleetRoll()}
		cp := ClusterPlan{Target: handleTarget, Phases: []Phase{{Steps: []Step{{Action: Submit}}}}}
		res, _ := r.unplanned(&Plan{Kind: NodegroupUpdate, Clusters: []ClusterPlan{cp}}, errors.New("read failed"))
		cancel(nil)
		doc, ok := res.Document().(apidoc.Run)
		if !ok || len(doc.Clusters) != 1 || len(doc.Clusters[0].Results) != 1 || doc.Clusters[0].Status == "" || doc.Clusters[0].Status != doc.Status || doc.Clusters[0].Results[0].Status != StepNotAttempted {
			t.Fatalf("%v: %+v", cause, doc)
		}
	}
}

func TestAddonConfirmationCancellationModel(t *testing.T) {
	e := newEnv(t, newWorld(nil))
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	hooks := Hooks{Event: func(ev Event) {
		if ev.Kind == UpdatePolled && ev.Update.Final {
			cancel()
		}
	}}
	res, err := Run(ctx, e.deps, yes(request("coredns")), hooks)
	doc, ok := res.Document().(apidoc.Run)
	if err != nil || !ok || len(doc.Clusters) != 1 || len(doc.Clusters[0].Results) != 1 || doc.Status != Interrupted || doc.Clusters[0].Status != Interrupted || doc.Clusters[0].Results[0].Status != StepSucceeded || !strings.Contains(res.Err.Error(), "interrupted") {
		t.Fatalf("%v: %+v", err, doc)
	}
}

// A cancellation during an attempt cannot prove the request stayed local.
func TestInterruptedDeliveryDocumentModel(t *testing.T) {
	for _, stage := range []deliveryEvidence{beforeSubmit, submitAttempted} {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		r := runner{ctx: ctx, readCtx: ctx}
		cp := ClusterPlan{Target: handleTarget}
		s := r.deliveryFailure(&cp, StepResult{Ref: StepRef{Kind: StepAddon, Name: "coredns"}}, errors.New("connection closed"), stage)
		res := Result{Status: Interrupted, Plan: &Plan{Kind: AddonUpdate, Clusters: []ClusterPlan{cp}}, Clusters: []ClusterResult{{Target: handleTarget, Steps: []StepResult{s}, Status: Interrupted}}}
		doc, ok := res.Document().(apidoc.Run)
		want := StepNotAttempted
		if stage == submitAttempted {
			want = StepInProgress
		}
		if !ok || !r.interrupted || doc.Clusters[0].Results[0].Status != want || (stage == submitAttempted && (s.Failure == nil || s.Failure.Reason != apidoc.ReasonInterrupted)) {
			t.Fatalf("stage %v: %+v", stage, doc)
		}
	}
}

func TestWatchAddonBuildModel(t *testing.T) {
	e := newEnv(t, newWorld(nil))
	startElsewhere(t, e.world, "coredns", dnsNew, fleettest.UpdateScript{After: time.Minute})
	h := Watch(testContext(t), e.deps, Resource{Target: handleTarget, Kind: StepAddon, Name: "coredns"}, WatchOptions{})
	res := waitFinished(t, h).Result
	if res.Status != Succeeded || res.Plan.Clusters[0].Steps()[0].To != dnsNew {
		t.Fatalf("watch %s %v", res.Status, res.Err)
	}
}

func TestBoundsOnlyTerminalFailureModel(t *testing.T) {
	for _, status := range []string{"DEGRADED", "DELETING", "CREATE_FAILED", "DELETE_FAILED"} {
		maxSize := int32(4)
		done, err := scaleSettled("web", "id", ScaleRequest{Max: &maxSize})(settledResource{Status: status, Sizes: Sizes{Max: maxSize}})
		if done || err == nil {
			t.Fatalf("accepted %s", status)
		}
	}
}

func TestIndependentReplacementModel(t *testing.T) {
	for _, kind := range []StepKind{StepNodegroup, StepScale} {
		w := rollWorld(nil)
		e := newEnv(t, w)
		req := rollOf("ng-a")
		req.Region = east
		p, err := planRoll(t.Context(), e.deps, req)
		if err != nil {
			t.Fatal(err)
		}
		w.Edit(func(s *fleettest.State) {
			n := s.Cluster(east, "prod").Nodegroup("ng-a")
			n.CreatedAt = n.CreatedAt.Add(time.Minute)
		})
		next, err := planRoll(t.Context(), e.deps, req)
		if err != nil {
			t.Fatal(err)
		}
		cp := &p.Clusters[0]
		s := &cp.Phases[0].Steps[0]
		s.Ref.Kind = kind
		next.Clusters[0].Phases[0].Steps[0].Ref.Kind = kind
		if changes := diffPlans(p, next); !slices.ContainsFunc(changes, func(c Change) bool { return c.Effect() == Refuse && strings.Contains(c.Message, "replaced") }) {
			t.Fatalf("%s: %+v", kind, changes)
		}
		r := runner{ctx: t.Context(), readCtx: t.Context(), d: e.deps, req: req}
		var res StepResult
		if kind == StepScale {
			res = r.runScaleStep(cp, *s)
		} else {
			res = r.submitRoll(cp, *s)
		}
		wantBlocked(t, res)
	}
}

func TestAddonCompletionModel(t *testing.T) {
	for _, status := range []apidoc.AddonStatus{"ACTIVE", "DEGRADED", "UPDATE_FAILED", "CREATE_FAILED", ""} {
		s := Step{Ref: StepRef{Kind: StepAddon, Name: "coredns"}, To: dnsNew, Action: Submit}
		rederiveAddon(ClusterUpgrade, &s, &fleet.Snapshot{Addons: []fleet.Addon{{State: fleet.Collected, Name: "coredns", Status: status, Version: dnsNew}}})
		if (s.Action == Skip) != (status == "ACTIVE") {
			t.Fatalf("%s: %s", status, s.Action)
		}
	}
}

func TestDeliveryEvidenceModel(t *testing.T) {
	for _, tc := range []struct {
		code     string
		fault    smithy.ErrorFault
		rejected bool
	}{
		{"AccessDeniedException", smithy.FaultClient, true},
		{"ServiceException", smithy.FaultServer, false},
		{"UnknownError", smithy.FaultUnknown, false},
		{"ExpiredTokenException", smithy.FaultUnknown, true},
		{"ThrottlingException", smithy.FaultClient, false},
	} {
		r := runner{ctx: t.Context(), readCtx: t.Context()}
		cp := ClusterPlan{Target: handleTarget}
		for _, kind := range []StepKind{StepNodegroup, StepScale, StepControlPlane, StepAddon} {
			res := r.unanswered(&cp, StepResult{Ref: StepRef{Kind: kind, Name: "target"}}, &smithy.GenericAPIError{Code: tc.code, Fault: tc.fault})
			want := StepInProgress
			if tc.rejected {
				want = StepFailed
			}
			if res.Status != want || res.FinishedAt.IsZero() == tc.rejected || res.Failure == nil {
				t.Errorf("%s %s: %+v", tc.code, kind, res)
			}
		}
	}
}
