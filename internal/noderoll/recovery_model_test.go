package noderoll

import (
	"context"
	"errors"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"
)

// Exhaust six actions. Only a delivery after the most recent failure
// can restore trust, and each delivery can prove activity only once.
func TestWatchRecoveryModel(t *testing.T) {
	for sequence := range 729 {
		var w watchHealth
		lastFailure, lastDelivery, lastRead := -1, -1, -1
		trace := sequence
		for step := range 6 {
			switch trace % 3 {
			case 0:
				w.lags()
				lastFailure = step
			case 1:
				w.delivered()
				lastDelivery = step
			case 2:
				want := quietWatch
				if lastFailure > lastDelivery {
					want = brokenWatch
				} else if lastDelivery > lastRead {
					want = activeWatch
				}
				if got := w.consume(); got != want {
					t.Fatalf("trace %d step %d: got %d want %d", sequence, step, got, want)
				}
				lastRead = step
			}
			if w.ok() != (lastDelivery >= lastFailure) {
				t.Fatalf("trace %d step %d: incorrect trust", sequence, step)
			}
			trace /= 3
		}
	}
}
func TestObserverClockCorrectionAndCancellation(t *testing.T) {
	clock := newClock()
	client := fake.NewClientset(mkNode("ip-1", oldAMI, true, false))
	obs := watching(t, client, Identity{}, clock)
	snapshot(t, obs)
	lists := countNodeLists(client)
	clock.advance(-time.Minute)
	snapshot(t, obs)
	if lists.taken() != 1 {
		t.Fatal("future proof reused")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := obs.Snapshot(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled snapshot: %v", err)
	}
}
