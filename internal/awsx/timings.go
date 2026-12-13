package awsx

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/smithy-go/middleware"
)

// Timings aggregates one command's SDK calls without retaining requests,
// resource names or per-call samples. A nil collector disables measurement.
type Timings struct {
	mu                       sync.Mutex
	start                    time.Time
	firstRegion              time.Duration
	regions, snapshots, hits int64
	services                 map[string]*distribution
}

type distribution struct {
	calls, retries, failed int64
	// Upper bounds grow by 5% from one microsecond. Clamp the final bin.
	bins [512]int64
}

func (d *distribution) observe(elapsed time.Duration, retries int, failed bool) {
	i := int(math.Ceil(math.Log(max(1, float64(elapsed)/float64(time.Microsecond))) / math.Log(1.05)))
	d.bins[min(i, len(d.bins)-1)]++
	d.calls++
	d.retries += int64(retries)
	if failed {
		d.failed++
	}
}

func (d *distribution) percentile(p int64) time.Duration {
	rank := (p*d.calls + 99) / 100
	for i, n := range d.bins {
		rank -= n
		if rank <= 0 {
			return time.Duration(math.Ceil(math.Pow(1.05, float64(i)) * float64(time.Microsecond)))
		}
	}
	return 0
}

// NewTimings starts a session clock.
func NewTimings() *Timings {
	return &Timings{start: time.Now(), services: make(map[string]*distribution)}
}

func (t *Timings) add(stack *middleware.Stack) error {
	return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("refresh:Timings",
		func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
			start := time.Now()
			out, md, err := next.HandleInitialize(ctx, in)
			elapsed := time.Since(start)
			attempts, _ := retry.GetAttemptResults(md)
			t.record(awsmiddleware.GetServiceID(ctx), elapsed, max(0, len(attempts.Results)-1), err != nil)
			return out, md, err
		}), middleware.After)
}

func (t *Timings) record(service string, elapsed time.Duration, retries int, failed bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	d := t.services[service]
	if d == nil {
		d = &distribution{}
		t.services[service] = d
	}
	d.observe(elapsed, retries, failed)
}

// MemoHit counts a successful cached or coalesced lookup.
func (t *Timings) MemoHit() { t.mu.Lock(); t.hits++; t.mu.Unlock() }

// RegionDone counts completed regional batches, including empty ones.
func (t *Timings) RegionDone(rows int) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.regions == 0 {
		t.firstRegion = time.Since(t.start)
	}
	t.regions++
	t.snapshots += int64(rows)
}

func timingText(d time.Duration) string {
	if d < time.Millisecond {
		return d.Round(time.Microsecond).String()
	}
	return d.Round(time.Millisecond).String()
}

// String returns an aggregate diagnostic suitable for standard error.
func (t *Timings) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "Performance\n  Elapsed: %s\n", timingText(time.Since(t.start)))
	if t.regions > 0 {
		fmt.Fprintf(&b, "  First region ready: %s\n  Region batches: %d  Cluster rows: %d\n", timingText(t.firstRegion), t.regions, t.snapshots)
	}
	var calls, retries, failed int64
	names := make([]string, 0, len(t.services))
	for name, d := range t.services {
		names = append(names, name)
		calls += d.calls
		retries += d.retries
		failed += d.failed
	}
	slices.Sort(names)
	fmt.Fprintf(&b, "  AWS calls: %d  Retries: %d  Failed calls: %d  Memo hits: %d\n", calls, retries, failed, t.hits)
	if calls > 0 {
		fmt.Fprintf(&b, "  %-18s %8s %8s %8s %10s %10s\n", "Service", "Calls", "Retries", "Failed", "~p50", "~p95")
		for _, name := range names {
			d := t.services[name]
			fmt.Fprintf(&b, "  %-18s %8d %8d %8d %10s %10s\n", name, d.calls, d.retries, d.failed, timingText(d.percentile(50)), timingText(d.percentile(95)))
		}
	}
	return b.String()
}
