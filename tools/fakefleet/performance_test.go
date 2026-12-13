package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/awsx/awsxtest"
	"github.com/dantech2000/refresh/internal/cmd/root"
	"github.com/dantech2000/refresh/internal/cmdutil"
	"github.com/dantech2000/refresh/internal/cmdutil/cmdutiltest"
	"github.com/dantech2000/refresh/internal/exitcode"
	"github.com/dantech2000/refresh/internal/fleet/fleettest"
)

// statusRun exercises flag parsing, the SDK, a regional sweep and JSON rendering.
// Keep fixture setup and decoding the output outside the timed section.
func statusRun(tb testing.TB, n int, scenario string, measure bool) (func() error, func(error) int) {
	tb.Helper()
	world, regions, _, err := newWorld(testOptions(n, 3))
	if err != nil {
		tb.Fatal(err)
	}
	server := awsxtest.NewServer(world)
	var throttled atomic.Bool
	switch scenario {
	case "slow":
		server.Latency = func(r awsxtest.Request) time.Duration {
			if r.Region == regions[0] {
				return 2 * time.Millisecond
			}
			return 0
		}
	case "retry":
		server.Throttle = func(r awsxtest.Request) bool {
			return r.Operation == fleettest.EKSListClusters && !throttled.Swap(true)
		}
	}
	f, _, out, stderr := cmdutiltest.NewFactory()
	f.Now = world.Now
	cmdutiltest.UseAWS(f, server.Config(regions[0]))
	args := []string{"status", "-r", strings.Join(regions, ","), "-o", "json", "--timeout", "1m", "--max-concurrency", "32", "--log-level", "warn"}
	if measure {
		args = append(args, "--timings")
	}
	run := func() error {
		cmd := root.NewCmdRoot(f)
		cmd.SetArgs(args)
		return cmd.ExecuteContext(tb.Context())
	}
	check := func(err error) int {
		tb.Helper()
		defer server.Close()
		code := cmdutil.ExitCode(err)
		if code != exitcode.NeedsAttention && code != exitcode.Blocked && code != exitcode.OK {
			tb.Fatalf("status exit %d: %v %s", code, err, stderr)
		}
		var doc apidoc.FleetStatus
		if err := json.Unmarshal(out.Bytes(), &doc); err != nil || len(doc.Clusters) != n || len(doc.Failures) > 0 {
			tb.Fatalf("invalid status: rows=%d failures=%v err=%v", len(doc.Clusters), doc.Failures, err)
		}
		requests := server.Requests()
		if measure {
			retries := 0
			if scenario == "retry" {
				if !throttled.Load() {
					tb.Fatal("missing throttle")
				}
				retries = 1
			}
			report := f.Timings.String()
			for _, want := range []string{fmt.Sprintf("AWS calls: %d  Retries: %d  Failed calls: 0", len(requests)-retries, retries), fmt.Sprintf("Region batches: 3  Cluster rows: %d", n), "First region ready:", "EKS"} {
				if !strings.Contains(report, want) {
					tb.Fatalf("missing %q in %s", want, report)
				}
			}
		}
		counts := map[fleettest.Operation]int{}
		for _, r := range requests {
			counts[r.Operation]++
		}
		if counts[fleettest.EKSDescribeCluster] != n || counts[fleettest.EKSDescribeClusterVersions] != len(regions) {
			tb.Fatalf("duplicate or missing reads: %v", counts)
		}
		return len(requests)
	}
	return run, check
}

func TestStatusRequestBudget(t *testing.T) {
	for _, scenario := range []string{"normal", "slow", "retry"} {
		t.Run(scenario, func(t *testing.T) {
			run, check := statusRun(t, 10, scenario, true)
			if calls := check(run()); calls > 173 {
				t.Fatalf("10-cluster status used %d requests", calls)
			}
		})
	}
}

func BenchmarkStatus(b *testing.B) {
	for _, s := range []struct {
		n        int
		scenario string
	}{{10, "normal"}, {100, "normal"}, {1000, "normal"}, {10, "slow"}, {10, "retry"}} {
		b.Run(fmt.Sprintf("%s/%d", s.scenario, s.n), func(b *testing.B) {
			b.ReportAllocs()
			var requests int
			for b.Loop() {
				b.StopTimer()
				run, check := statusRun(b, s.n, s.scenario, false)
				b.StartTimer()
				err := run()
				b.StopTimer()
				requests += check(err)
				b.StartTimer()
			}
			b.ReportMetric(float64(requests)/float64(b.N), "requests/op")
		})
	}
}
