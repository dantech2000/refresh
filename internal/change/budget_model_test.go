package change

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// TestBudgetClockModel enumerates all well-nested hold/release histories
// through six inputs. The reference clock counts only unheld ticks. A
// runner may own both clocks at once, with different deadlines. Timer
// expiry on reads and explicit deadline checks during wait grace must
// agree with the same reference clock.
func TestBudgetClockModel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		traces := 0
		var visit func(string, int)
		visit = func(trace string, depth int) {
			traces += 2
			replayBudget(t, trace+"c")
			replayBudget(t, trace+"s")
			if len(trace) == 5 {
				return
			}
			visit(trace+"t", depth)
			visit(trace+"h", depth+1)
			if depth > 0 {
				visit(trace+"r", depth-1)
			}
		}
		visit("", 0)
		t.Logf("checked %d clock sequences", traces)
	})
}

func replayBudget(t *testing.T, trace string) {
	t.Helper()
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	readCtx, read := newBudget(parent, time.Now, 2*time.Second, ErrReadTimeout)
	waitCtx, wait := newBudget(parent, time.Now, 3*time.Second, ErrWaitTimeout)
	wait.grace = finalPollGrace
	r := runner{read: read, runWait: wait}
	read.start()
	wait.start()
	defer read.stop()
	defer wait.stop()
	var release []func()
	var elapsed time.Duration
	for i, op := range trace {
		switch op {
		case 'h':
			release = append(release, r.holdBudgets())
		case 'r':
			n := len(release) - 1
			release[n]()
			release = release[:n]
		case 't':
			<-time.After(time.Second) // advance the synctest clock
			if len(release) == 0 {
				elapsed += time.Second
			}
		case 's':
			read.stop()
			wait.stop()
		case 'c':
			cancel()
		}
		synctest.Wait()
		if op == 't' && len(release) == 0 && elapsed == 2*time.Second && !errors.Is(context.Cause(readCtx), ErrReadTimeout) {
			t.Fatalf("%s: read timer did not expire", trace[:i+1])
		}
		// The wait has grace for an in-flight request at the deadline.
		if op == 't' && len(release) == 0 && elapsed == 3*time.Second && waitCtx.Err() != nil {
			t.Fatalf("%s: wait timer cut off final poll", trace[:i+1])
		}
		read.check()
		wait.check()
		for _, clock := range []struct {
			ctx     context.Context
			limit   time.Duration
			timeout error
		}{{readCtx, 2 * time.Second, ErrReadTimeout}, {waitCtx, 3 * time.Second, ErrWaitTimeout}} {
			var want error
			switch {
			case elapsed >= clock.limit:
				want = clock.timeout
			case op == 'c' || op == 's':
				want = context.Canceled
			}
			if got := context.Cause(clock.ctx); !errors.Is(got, want) {
				t.Fatalf("%s: %v clock after %v active time: cause %v, want %v", trace[:i+1], clock.limit, elapsed, got, want)
			}
		}
	}
}
