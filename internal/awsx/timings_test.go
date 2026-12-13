package awsx

import (
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTimingDistribution(t *testing.T) {
	var d distribution
	for i := 1; i <= 100; i++ {
		d.observe(time.Duration(i)*time.Millisecond, 0, false)
	}
	for _, p := range []int64{50, 95} {
		want := time.Duration(p) * time.Millisecond
		if got := d.percentile(p); got < want || got > want+want/20 {
			t.Fatalf("p%d = %v", p, got)
		}
	}
}

func TestTimingsConcurrent(t *testing.T) {
	collector := NewTimings()
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			collector.record("EKS", time.Second, 2, true)
			collector.RegionDone(3)
			collector.MemoHit()
			_ = collector.String()
		})
	}
	wg.Wait()
	got := collector.String()
	for _, want := range []string{"Region batches: 32  Cluster rows: 96", "AWS calls: 32  Retries: 64  Failed calls: 32  Memo hits: 32"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %s", want, got)
		}
	}
}
