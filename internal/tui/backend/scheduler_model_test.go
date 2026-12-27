package backend

import (
	"context"
	"testing"
	"time"

	"github.com/dantech2000/refresh/internal/tui/state"
)

// All orders of simultaneous work, including queue saturation and shutdown.
func TestSchedulerModel(t *testing.T) {
	var visit func(string, string)
	visit = func(trace, left string) {
		if trace != "" {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			b := New(ctx, nil, Options{})
			due := make(chan time.Time, 1)
			var timed, manual, ended bool
			queued := 0
			for _, event := range trace {
				switch event {
				case 'd':
					due <- time.Time{}
					timed = true
				case 'm':
					b.Refresh()
					b.Refresh()
					manual = true
				case 'c':
					cancel()
					ended = true
				case 'r', 'b':
					n := 1
					if event == 'b' {
						n = cap(b.refetch) + 1
					}
					for range n {
						b.queueRefetch(state.Key{Name: "prod"})
						queued++
					}
				}
			}
			want := refreshRow
			switch {
			case ended:
				want = endSession
			case manual || queued > cap(b.refetch) || timed && queued > 0:
				want = freshSweep
			case timed:
				want = periodicSweep
			}
			got, key := b.nextWork(due)
			if got != want || got == refreshRow && key.Name != "prod" {
				t.Fatalf("%s: got %v %v want %v", trace, got, key, want)
			}
			if (got == periodicSweep || got == freshSweep) && (len(b.refresh) != 0 || len(b.refetch) != 0) {
				t.Fatalf("%s: redundant queued work", trace)
			}
		}
		for i, event := range left {
			visit(trace+string(event), left[:i]+left[i+1:])
		}
	}
	visit("", "dmcrb")
}
