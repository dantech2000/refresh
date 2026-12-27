package change

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

// TestHandleControlModel checks every legal trace of up to four inputs.
// Four suffice for Pause, last checkpoint, Resume, Stop and for asking
// twice with an old answer. Each input runs to quiescence. This checks
// the serial orders of controls, not arbitrary instruction interleavings.
func TestHandleControlModel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		traces := 0
		var visit func(controlSpec, string)
		visit = func(s controlSpec, trace string) {
			if len(trace) == 4 {
				traces++
				replayControls(t, trace)
				return
			}
			inputs := "prsynx" // pause, resume, stop, yes, no, stale answer
			if !s.finished {
				inputs += "c" // cancel
				if !s.waiting && !s.asking {
					inputs += "qf" // question, finish
					if !s.pastLast {
						inputs += "kl" // ordinary and last checkpoint
					}
				}
			}
			for _, op := range inputs {
				next, _, _ := s.step(op)
				visit(next, trace+string(op))
			}
		}
		visit(controlSpec{}, "")
		t.Logf("checked %d control sequences", traces)
	})
}

// The specification tracks only observable obligations. The executor
// cannot leave a question or checkpoint while its reply is outstanding.
type controlSpec struct {
	pause, stop, finished, pastLast bool
	asking, waiting, last           bool
	id                              QuestionID
}

type hookReply struct {
	yes, stop bool
	err       error
}

func (s controlSpec) step(op rune) (controlSpec, *hookReply, error) {
	if s.finished {
		return s, nil, ErrFinished
	}
	var reply *hookReply
	switch op {
	case 'p', 's':
		if s.stop || s.pastLast {
			return s, nil, ErrTooLate
		}
		s.pause, s.stop = op == 'p', op == 's'
		if s.stop && (s.waiting || s.asking) {
			reply = &hookReply{stop: s.waiting}
		}
	case 'r':
		if !s.pause {
			return s, nil, ErrNotPaused
		}
		s.pause = false
		if s.waiting {
			s.pastLast = s.last
			reply = &hookReply{}
		}
	case 'y', 'n', 'x':
		if !s.asking || op == 'x' {
			return s, nil, ErrStaleQuestion
		}
		reply = &hookReply{yes: op == 'y'}
	case 'q':
		if s.stop {
			reply = &hookReply{}
		} else {
			s.asking = true
			s.id++
		}
	case 'k', 'l':
		if s.pause {
			s.waiting, s.last = true, op == 'l'
		} else {
			s.pastLast = op == 'l' && !s.stop
			reply = &hookReply{stop: s.stop}
		}
	case 'c', 'f':
		if s.asking || s.waiting {
			reply = &hookReply{err: context.Canceled}
		}
		s.finished = true
	}
	if reply != nil {
		s.waiting, s.asking = false, false
	}
	return s, reply, nil
}

func replayControls(t *testing.T, trace string) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := newHandle(ClusterUpgrade, handleTarget, false, handleClock)
	h.checkpoints = true
	plan := twoPhasePlan()
	h.event(Event{Kind: PlanReady, Plan: plan})
	last := plan.Clusters[0].Phases[1].Steps[1].Ref
	replies := make(chan hookReply, 1)
	var s controlSpec
	for i, op := range trace {
		before := s
		next, want, expectedErr := s.step(op)
		var err error
		switch op {
		case 'p':
			err = h.Pause()
		case 's':
			err = h.Stop()
		case 'r':
			err = h.Resume()
		case 'y', 'n', 'x':
			id := s.id
			if op == 'x' && id > 0 {
				id--
			}
			err = h.Answer(id, op == 'y')
		case 'c':
			cancel()
		case 'q':
			go func() { yes, e := h.ask(ctx, Question{}); replies <- hookReply{yes: yes, err: e} }()
		case 'k', 'l':
			ref := StepRef{}
			if op == 'l' {
				ref = last
			}
			go func() { cp, e := h.checkpoint(ctx, ref); replies <- hookReply{stop: cp.Stop, err: e} }()
		}
		synctest.Wait()
		prefix := trace[:i+1]
		if !errors.Is(err, expectedErr) {
			t.Fatalf("%s: error %v, want %v", prefix, err, expectedErr)
		}
		select {
		case got := <-replies:
			if want == nil || got.yes != want.yes || got.stop != want.stop || !errors.Is(got.err, want.err) {
				t.Fatalf("%s: hook returned %+v, want %+v", prefix, got, want)
			}
		default:
			if want != nil {
				t.Fatalf("%s: hook blocked, want %+v", prefix, want)
			}
		}
		s = next
		if !before.finished && s.finished {
			h.finish(Result{})
		}
		s.check(t, prefix, h.View())
	}
}

func (s controlSpec) check(t *testing.T, trace string, v View) {
	t.Helper()
	state := Preparing
	switch {
	case s.finished:
		state = Finished
	case s.asking:
		state = Asking
	case s.waiting:
		state = Paused
	}
	steer := !s.finished && !s.stop && !s.pastLast
	controls := Controls{Pause: steer, Stop: steer, Answer: s.asking}
	if v.State != state || v.Controls != controls || v.PauseRequested != s.pause || v.StopRequested != s.stop ||
		(v.Question != nil) != s.asking || (s.asking && v.Question.ID != s.id) || (v.Result != nil) != s.finished {
		t.Fatalf("%s: view %+v violates %+v", trace, v, s)
	}
}

func TestPauseAcrossVerification(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newScripted()
		h := start(ClusterUpgrade, handleTarget, handleClock, true, s.run)
		phases := twoPhasePlan().Clusters[0].Phases
		s.do(func(hooks Hooks) {
			hooks.Event(Event{Kind: PlanReady, Plan: twoPhasePlan()})
			hooks.Event(Event{Kind: PhaseStarted, Phase: phases[0].Ref})
		})
		if err := h.Pause(); err != nil {
			t.Fatal(err)
		}
		s.do(func(hooks Hooks) {
			hooks.Event(Event{Kind: VerifyReport, Step: phases[0].Steps[0].Ref})
			hooks.Event(Event{Kind: PhaseEnded, Phase: phases[0].Ref})
		})
		next := checkpointAsync(s, StepRef{Phase: phases[1].Ref})
		wantState(t, h, Paused)
		if err := h.Resume(); err != nil || (<-next).Stop {
			t.Fatalf("resume after verification: %v", err)
		}
		s.end(Result{})
		wantState(t, h, Finished)
	})
}
