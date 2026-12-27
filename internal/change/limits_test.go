package change

import (
	"context"
	"errors"
	"testing"
	"time"
)

// clock is a time that a test moves by hand.
type clock struct{ now time.Time }

func (c *clock) Now() time.Time          { return c.now }
func (c *clock) advance(d time.Duration) { c.now = c.now.Add(d) }

// testBudget returns a budget on the clock of the test, with a timer that
// never fires.
func testBudget(parent context.Context, t *testing.T, c *clock, limit time.Duration, cause error) (context.Context, *budget) {
	t.Helper()
	ctx, b := newBudget(parent, c.Now, limit, cause)
	b.afterFunc = heldTimer
	return ctx, b
}

func newClock() *clock {
	return &clock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

// A budget runs out on the clock of the run, and its context then has the
// cause of the budget.
func TestBudget_RunsOut(t *testing.T) {
	c := newClock()
	ctx, b := testBudget(t.Context(), t, c, time.Hour, ErrWaitTimeout)
	defer b.stop()
	b.start()
	c.advance(59 * time.Minute)
	if b.check() || ctx.Err() != nil {
		t.Fatal("the budget ran out a minute early")
	}
	c.advance(time.Minute)
	if !b.check() {
		t.Fatal("the budget did not run out at its deadline")
	}
	if !errors.Is(context.Cause(ctx), ErrWaitTimeout) || !timedOut(ctx) {
		t.Errorf("cause = %v, want the wait timeout", context.Cause(ctx))
	}
}

// The clock of a budget stops while it is paused: the time of a question
// does not count.
func TestBudget_Pause(t *testing.T) {
	c := newClock()
	ctx, b := testBudget(t.Context(), t, c, time.Hour, ErrReadTimeout)
	defer b.stop()
	b.start()
	c.advance(40 * time.Minute)
	b.pause()
	c.advance(10 * time.Hour)
	if b.check() {
		t.Fatal("a paused budget ran out")
	}
	b.start()
	c.advance(19 * time.Minute)
	if b.check() || ctx.Err() != nil {
		t.Fatal("the budget ran out with a minute left")
	}
	c.advance(time.Minute)
	if !b.check() || !errors.Is(context.Cause(ctx), ErrReadTimeout) {
		t.Fatalf("the budget did not run out; cause = %v", context.Cause(ctx))
	}
	// A budget that has run out ends its context when it is started again.
	ctx2, b2 := testBudget(t.Context(), t, c, time.Second, ErrReadTimeout)
	defer b2.stop()
	b2.start()
	c.advance(time.Minute)
	b2.pause()
	b2.start()
	if !errors.Is(context.Cause(ctx2), ErrReadTimeout) {
		t.Errorf("cause = %v, want the read timeout", context.Cause(ctx2))
	}
}

// A limit of zero never runs out, and an interrupt is not a timeout.
func TestBudget_NoLimitAndInterrupt(t *testing.T) {
	c := newClock()
	parent, cancel := context.WithCancel(t.Context())
	ctx, b := testBudget(parent, t, c, 0, ErrWaitTimeout)
	defer b.stop()
	b.start()
	c.advance(1000 * time.Hour)
	if b.check() || ctx.Err() != nil {
		t.Fatal("a budget with no limit ran out")
	}
	cancel()
	if ctx.Err() == nil || timedOut(ctx) {
		t.Errorf("after an interrupt: err = %v, timedOut = %v; want cancelled and not timed out", ctx.Err(), timedOut(ctx))
	}
}

// A deadline of the caller counts as a timeout.
func TestTimedOut_CallerDeadline(t *testing.T) {
	ctx, cancel := context.WithDeadline(t.Context(), time.Unix(0, 0))
	defer cancel()
	if !timedOut(ctx) {
		t.Error("a context past its deadline is not timed out")
	}
}

// A budget that ran out is a deadline: a read that its context ended is
// classified as a timeout, and not as an interrupt.
func TestBudgetCauses_AreDeadlines(t *testing.T) {
	for _, cause := range []error{ErrReadTimeout, ErrWaitTimeout} {
		if !errors.Is(cause, context.DeadlineExceeded) {
			t.Errorf("%q is not a deadline", cause)
		}
		if errors.Is(cause, context.Canceled) {
			t.Errorf("%q is an interrupt", cause)
		}
	}
	if errors.Is(ErrReadTimeout, ErrWaitTimeout) {
		t.Error("the read limit and the wait limit are the same cause")
	}
}

func TestBudgetTerminalAndNestedHolds(t *testing.T) {
	c := newClock()
	_, b := testBudget(t.Context(), t, c, time.Minute, ErrReadTimeout)
	r := runner{read: b}
	b.start()
	outer := r.holdBudgets()
	inner := r.holdBudgets()
	inner()
	if _, running := b.left(); running {
		t.Fatal("inner hold restarted the outer clock")
	}
	outer()
	if _, running := b.left(); !running {
		t.Fatal("outer release did not restore clock")
	}
	b.stop()
	b.start()
	if _, running := b.left(); running {
		t.Fatal("stopped clock restarted")
	}
}

func TestBudgetGraceCannotOverflow(t *testing.T) {
	_, b := newBudget(t.Context(), time.Now, time.Duration(1<<63-1), ErrWaitTimeout)
	defer b.stop()
	b.grace = finalPollGrace
	b.afterFunc = func(d time.Duration, _ func()) func() bool {
		if d <= 0 {
			t.Errorf("timer delay %s", d)
		}
		return func() bool { return true }
	}
	b.start()
}
