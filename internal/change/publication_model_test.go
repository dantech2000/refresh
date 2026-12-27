package change

import (
	"slices"
	"sync"
	"testing"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/fleet"
	"github.com/dantech2000/refresh/internal/fleet/fleettest"
)

// The second cluster can gain or lose its only target before its turn.
// The published plan must stay immutable while the final view matches
// the actual roll, including a stop before that cluster is replanned.
func TestFleetPublicationModel(t *testing.T) {
	for mask := range 8 {
		before, after, stop := mask&1 != 0, mask&2 != 0, mask&4 != 0
		setTarget := func(c *fleettest.Cluster, included bool) {
			v := "1.31"
			if included {
				v = "1.32"
			}
			c.Nodegroup("ng-a").Version = v
		}
		e := newEnv(t, fleetWorld(func(_ *fleettest.State, _, staging *fleettest.Cluster) { setTarget(staging, before) }))
		req := fleetRoll()
		req.Select = &Selector{Text: "ng-a at 1.32", Match: func(n fleet.Nodegroup) bool { return n.Name == "ng-a" && n.Version.Minor == 32 }}
		ctx := testContext(t)
		entered, release := make(chan struct{}), make(chan struct{})
		e.onRequest(fleettest.EKSDescribeUpdate, func(n int) {
			if n == 1 {
				close(entered)
				select {
				case <-ctx.Done():
				case <-release:
				}
			}
		})
		h := Start(ctx, e.deps, req)
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		first := h.View()
		e.world.Edit(func(s *fleettest.State) { setTarget(s.Cluster(east, "staging"), after) })
		if stop {
			if err := h.Stop(); err != nil {
				t.Errorf("mask %d: stop before staging: %v", mask, err)
			}
		}
		close(release)
		v := waitFinished(t, h)
		if !first.Controls.Stop || (len(first.Plan.Clusters[1].Steps()) != 0) != before {
			t.Errorf("mask %d: invalid initial view", mask)
		}
		if stop {
			if v.Result.Status != Stopped || len(e.rolls()) != 1 {
				t.Errorf("mask %d: got %s and %v", mask, v.Result.Status, e.rolls())
			}
			continue
		}
		if v.Result.Status != Succeeded || (len(v.Plan.Clusters[1].Steps()) != 0) != after || !slices.Equal(v.Steps, allSteps(v.Result.Clusters)) || v.Phases[1].Status != PhaseDone {
			t.Errorf("mask %d: stale projection %v %v, result %v", mask, v.Steps, v.Phases, v.Result.Status)
		}
	}
}

func TestPhasePublicationModel(t *testing.T) {
	rows := []struct {
		step StepResult
		want PhaseStatus
	}{
		{StepResult{Status: StepSucceeded}, PhaseDone},
		{StepResult{Status: StepSkipped}, PhaseDone},
		{StepResult{Status: StepStarted}, PhaseDone},
		{StepResult{Status: StepInProgress, Attached: true}, PhaseDone},
		{StepResult{Status: StepNotAttempted}, PhaseStopped},
		{StepResult{Status: StepInProgress, Failure: &apidoc.Failure{}}, PhaseFailed},
		{StepResult{Status: StepSucceeded, VerifyIssue: "failed"}, PhaseFailed},
		{StepResult{Status: StepFailed}, PhaseFailed},
	}
	for _, a := range rows {
		for _, b := range rows {
			plan := twoPhasePlan()
			ph := plan.Clusters[0].Phases[1]
			h := newHandle(ClusterUpgrade, handleTarget, false, handleClock)
			h.event(Event{Kind: PlanReady, Plan: plan})
			h.event(Event{Kind: PhaseStarted, Phase: ph.Ref})
			for i, s := range []StepResult{a.step, b.step} {
				s.Ref = ph.Steps[i].Ref
				h.event(Event{Kind: StepChanged, Step: s.Ref, Result: &s})
			}
			h.event(Event{Kind: PhaseEnded, Phase: ph.Ref})
			want := PhaseDone
			if a.want == PhaseStopped || b.want == PhaseStopped {
				want = PhaseStopped
			}
			if a.want == PhaseFailed || b.want == PhaseFailed {
				want = PhaseFailed
			}
			if got := h.View().Phases[1].Status; got != want {
				t.Fatalf("rows %v %v: got %s want %s", a, b, got, want)
			}
		}
	}
}

// Concurrent step and progress publishers share a reader. A snapshot
// may observe any prefix, but every row must match that prefix exactly.
func TestConcurrentSnapshotModel(t *testing.T) {
	plan := twoPhasePlan()
	h := newHandle(ClusterUpgrade, handleTarget, false, handleClock)
	h.event(Event{Kind: PlanReady, Plan: plan})
	steps := plan.Clusters[0].Phases[1].Steps
	var wg sync.WaitGroup
	for _, s := range steps {
		wg.Go(func() {
			for _, status := range []StepStatus{StepStarted, StepSucceeded} {
				h.event(Event{Kind: StepChanged, Step: s.Ref, Result: &StepResult{Ref: s.Ref, Status: status}})
				h.event(Event{Kind: UpdatePolled, Step: s.Ref, Update: &UpdateProgress{Status: string(status)}})
			}
		})
	}
	go func() { wg.Wait(); h.finish(Result{}) }()
	ctx := testContext(t)
	var cursor uint64
	model := map[StepRef]StepStatus{}
	for {
		ch := h.Changed()
		view, log := h.Snapshot(cursor)
		for _, e := range log {
			cursor++
			if cursor != e.Seq {
				t.Fatalf("sequence %d after %d", e.Seq, cursor-1)
			}
			if e.Kind == StepChanged {
				model[e.Step] = e.Result.Status
			}
		}
		if cursor != view.LastSeq {
			t.Fatalf("cursor %d view %d", cursor, view.LastSeq)
		}
		for _, s := range view.Steps {
			if want := model[s.Ref]; want != "" && want != s.Status {
				t.Fatalf("step %v: view %s log %s", s.Ref, s.Status, want)
			}
		}
		if view.State == Finished {
			break
		}
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

// All six legal orders of two two-event streams. Reading at every
// boundary checks each earlier cursor against each possible later one.
func TestSnapshotPrefixModel(t *testing.T) {
	for _, order := range []string{"aabb", "abab", "abba", "baab", "baba", "bbaa"} {
		h := newHandle(ClusterUpgrade, handleTarget, false, handleClock)
		plan := twoPhasePlan()
		h.event(Event{Kind: PlanReady, Plan: plan})
		rows := plan.Clusters[0].Phases[1].Steps
		model := [2]StepStatus{StepNotAttempted, StepNotAttempted}
		previous := []View{h.View()}
		for i, publisher := range order {
			j := publisher - 'a'
			if model[j] == StepNotAttempted {
				model[j] = StepStarted
			} else {
				model[j] = StepSucceeded
			}
			ref := rows[j].Ref
			h.event(Event{Kind: StepChanged, Step: ref, Result: &StepResult{Ref: ref, Status: model[j]}})
			view := h.View()
			for _, before := range previous {
				now, events := h.Snapshot(before.LastSeq)
				if now.LastSeq != view.LastSeq || uint64(len(events)) != now.LastSeq-before.LastSeq {
					t.Fatalf("%s at %d: missing delta", order, i)
				}
				projected := [2]StepStatus{before.Steps[1].Status, before.Steps[2].Status}
				for _, e := range events {
					if e.Step == rows[0].Ref {
						projected[0] = e.Result.Status
					} else {
						projected[1] = e.Result.Status
					}
				}
				if projected != model || projected != [2]StepStatus{now.Steps[1].Status, now.Steps[2].Status} {
					t.Fatalf("%s at %d from %d: got %v want %v", order, i, before.LastSeq, projected, model)
				}
			}
			previous = append(previous, view)
		}
	}
}
