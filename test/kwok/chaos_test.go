//go:build kwokcheck

package kwok_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/cmd/cmdtest"
	"github.com/dantech2000/refresh/internal/cmdutil"
	"github.com/dantech2000/refresh/internal/cmdutil/cmdutiltest"
	"github.com/dantech2000/refresh/internal/exitcode"
	"github.com/dantech2000/refresh/internal/fleet/fleettest"
	"github.com/dantech2000/refresh/internal/noderoll"
)

// onKwokVia is onKwok with the proxy between the command and the API
// server: the endpoint of prod and the server of the kubeconfig are the
// proxy.
func (c *cluster) onKwokVia(t *testing.T, p *proxy) *cmdtest.Fake {
	t.Helper()
	e := cmdtest.NewFake(t, newWorld(p.url()), region)
	t.Setenv("KUBECONFIG", c.kubeconfigVia(t, p))
	e.Factory.Now = time.Now
	return e
}

// outcome is how a run under a fault ended.
type outcome struct {
	exit    int
	took    time.Duration
	kind    apidoc.Kind
	gate    *apidoc.Gate
	rolls   int
	stderr  string
	decoded bool
}

func (o outcome) String() string {
	gate := "no gate"
	if o.gate != nil {
		gate = fmt.Sprintf("gate %s %q", o.gate.Decision, o.gate.Reasons)
	}
	return fmt.Sprintf("exit %d in %s, %s, %d roll requests", o.exit, o.took.Round(10*time.Millisecond), gate, o.rolls)
}

// runUnder runs args under the fault that the proxy has, with a limit of
// its own. A run that prints something must print one document that its
// schema accepts.
func runUnder(t *testing.T, e *cmdtest.Fake, limit time.Duration, args ...string) outcome {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	start := time.Now()
	err := e.Run(ctx, args...)
	out := outcome{exit: cmdutil.ExitCode(err), took: time.Since(start), rolls: e.Count(fleettest.EKSUpdateNodegroupVersion), stderr: e.Err.String()}
	if ctx.Err() != nil {
		t.Errorf("%v did not end within %s", args, limit)
	}
	if e.Out.Len() == 0 {
		return out
	}
	var doc struct {
		Kind     apidoc.Kind `json:"kind"`
		Clusters []struct {
			Gate *apidoc.Gate `json:"gate"`
		} `json:"clusters"`
	}
	if jsonErr := json.Unmarshal(e.Out.Bytes(), &doc); jsonErr != nil {
		t.Errorf("%v printed something that is not one JSON document: %v\n%s", args, jsonErr, e.Out)
		return out
	}
	cmdutiltest.ValidateJSON(t, doc.Kind, e.Out.Bytes())
	out.kind, out.decoded = doc.Kind, true
	if len(doc.Clusters) == 1 {
		out.gate = doc.Clusters[0].Gate
	}
	return out
}

// TestKwokChaosGate breaks the connection to the Kubernetes API while a
// budget blocks the roll of web, and checks the one thing that must hold
// whatever the network does: the roll does not start.
//
// With no fault, the gate blocks and the run exits 3. Under a fault, the
// gate may block, or it may not be able to read. It must never say Go, the
// run must never exit 0, and a real run with --require-healthy must send
// no UpdateNodegroupVersion. One case is a Go by design: --yes on an API
// that refuses the connection. Every run must end within its limit, and what
// it prints must be one document that its schema accepts.
func TestKwokChaosGate(t *testing.T) {
	c := connect(t)
	base(c)
	c.deploy("shop", web, 4, nil)
	c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(0)), 4)

	type scenario struct {
		name  string
		fault fault
		// closed stops the proxy from listening: the port refuses.
		closed bool
		// exact is set when the fault must not change the result: exit 3.
		exact bool
	}
	tests := []scenario{
		{name: "no fault", exact: true},
		{name: "every answer is slow", fault: fault{delay: 150 * time.Millisecond}, exact: true},
		{name: "the port refuses", closed: true},
		{name: "nothing answers", fault: fault{stall: true}},
	}
	// A cut at each stage of a connection: before the TLS handshake ends,
	// just after it, and inside the answers. On the first connection only,
	// the client can connect again. On every connection, it cannot.
	for _, bytes := range []int64{1, 2500, 4000, 9000, 30000} {
		tests = append(tests,
			scenario{name: fmt.Sprintf("the first connection is cut after %d bytes", bytes), fault: fault{cutAfter: bytes, first: 1}},
			scenario{name: fmt.Sprintf("every connection is cut after %d bytes", bytes), fault: fault{cutAfter: bytes}},
		)
	}
	commands := map[string][]string{
		"dry run":  {"nodegroup", "update", web, "-c", clusterName, "--dry-run", "-o", "json", "--timeout", "20s"},
		"real run": {"nodegroup", "update", web, "-c", clusterName, "--yes", "--require-healthy", "-o", "json", "--timeout", "20s"},
		// --yes answers a question, and an API that cannot be reached at
		// all is one question by design: EKS rolls a nodegroup of a
		// private cluster that refresh cannot reach. It must not answer
		// for a read that broke in any other way.
		"dry run with --yes": {"nodegroup", "update", web, "-c", clusterName, "--dry-run", "--yes", "-o", "json", "--timeout", "20s"},
	}
	for _, tt := range tests {
		for _, command := range []string{"dry run", "real run", "dry run with --yes"} {
			t.Run(tt.name+"/"+command, func(t *testing.T) {
				p := c.newProxy(t)
				e := c.onKwokVia(t, p)
				p.set(tt.fault)
				if tt.closed {
					p.stopListening()
				}
				got := runUnder(t, e, 90*time.Second, commands[command]...)
				t.Logf("%s", got)
				if got.rolls != 0 {
					t.Errorf("the roll started: %d UpdateNodegroupVersion requests while a budget blocks the drain\nstderr:\n%s", got.rolls, got.stderr)
				}
				if got.exit == exitcode.OK {
					t.Errorf("exit code 0 while a budget blocks the drain\nstderr:\n%s", got.stderr)
				}
				accepted := tt.closed && command == "dry run with --yes"
				switch {
				case accepted && (got.gate == nil || got.gate.Decision != apidoc.GateGo):
					t.Errorf("--yes did not accept an API that cannot be reached: %s", got)
				case !accepted && got.gate != nil && got.gate.Decision == apidoc.GateGo:
					t.Errorf("the gate says Go while a budget blocks the drain: %+v", got.gate.Checks)
				}
				if tt.exact && got.exit != exitcode.Blocked {
					t.Errorf("exit code = %d, want %d: the fault loses no answer\nstderr:\n%s", got.exit, exitcode.Blocked, got.stderr)
				}
			})
		}
	}
}

// TestKwokChaosChurn runs the gate again and again while pods are evicted
// and made again under a budget that lets one go. Each run sees another
// moment of the cluster. Each must end with one valid document, a gate
// that read everything, and an exit code that follows from its decision:
// 0 when the budget has room at that moment, 3 when it has none.
func TestKwokChaosChurn(t *testing.T) {
	c := connect(t)
	base(c)
	c.deploy("shop", web, 6, nil)
	c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(1)), 6)

	ctx, stop := context.WithCancel(t.Context())
	var churn sync.WaitGroup
	evicted := 0
	churn.Go(func() {
		for ctx.Err() == nil {
			pods, err := c.pods(ctx, c.namespace, map[string]string{"app": "shop"})
			if err != nil || len(pods) == 0 {
				continue
			}
			pod := pods[rand.IntN(len(pods))]
			if err := c.client.CoreV1().RESTClient().Post().Namespace(pod.Namespace).Resource("pods").Name(pod.Name).SubResource("eviction").
				Body(&policyv1.Eviction{
					TypeMeta:   metav1.TypeMeta{APIVersion: "policy/v1", Kind: "Eviction"},
					ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name},
				}).MaxRetries(0).Do(ctx).Error(); err == nil {
				evicted++
			}
		}
	})
	defer func() {
		stop()
		churn.Wait()
		t.Logf("%d pods were evicted during the runs", evicted)
	}()

	exits := map[int]int{}
	for range 30 {
		exit, got := plan(t, c.onKwok(t), "nodegroup", "update", web, "-c", clusterName, "--dry-run", "-o", "json")
		exits[exit]++
		drain := result(t, got.Gate, "DrainBlockers")
		for _, r := range got.Gate.Checks {
			if r.Outcome == apidoc.HealthUnreadable {
				t.Errorf("%s could not read: %s", r.Name, r.Message)
			}
		}
		switch {
		case drain.Outcome == apidoc.HealthPass && exit == exitcode.OK:
		case drain.Outcome == apidoc.HealthFail && exit == exitcode.Blocked:
		default:
			t.Errorf("exit code %d with the gate %s %q and DrainBlockers %s %q", exit, got.Gate.Decision, got.Gate.Reasons, drain.Outcome, drain.Message)
		}
	}
	t.Logf("exit codes of the 30 runs: %v", exits)
}

// TestKwokChaosObserver breaks the connection under the node observer of a
// roll while nodes join. After each break the observer must come to show
// the nodes as they are: a cache of a dead watch must not stay its answer.
// While the network is silent, a snapshot must fail.
func TestKwokChaosObserver(t *testing.T) {
	c := connect(t)
	c.addNodes(web, "web-1", "web-2")
	p := c.newProxy(t)

	obs, err := noderoll.Attach(t.Context(), c.clientVia(t, p), web, noderoll.Identity{}, noderoll.AttachOptions{})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer obs.Close()
	if !obs.Watching() {
		t.Fatalf("the caches of the watches did not fill within %s", noderoll.SyncLimit)
	}
	total := func(want int) {
		t.Helper()
		c.eventually(fmt.Sprintf("a snapshot with %d nodes", want), func(ctx context.Context) (bool, error) {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			// An error is the honest answer while the connection is
			// broken. The test waits for the answer after it.
			snap, err := obs.Snapshot(ctx)
			return err == nil && snap.Total == want, nil
		})
	}
	total(2)

	t.Run("every connection drops", func(*testing.T) {
		p.drop()
		c.addNodes(web, "web-3")
		total(3)
	})
	t.Run("the connections drop five times in a row", func(*testing.T) {
		for i := range 5 {
			p.drop()
			c.addNodes(web, fmt.Sprintf("web-flap-%d", i))
		}
		total(8)
	})
	t.Run("every new connection is cut in its answers, then heals", func(t *testing.T) {
		p.set(fault{cutAfter: 6000})
		p.drop()
		c.addNodes(web, "web-cut")
		// The watches cannot hold a connection now. A snapshot may fail.
		// It must not hang.
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		start := time.Now()
		_, err := obs.Snapshot(ctx)
		cancel()
		t.Logf("a snapshot while every connection is cut: %v, in %s", err, time.Since(start).Round(time.Millisecond))
		p.set(fault{})
		p.drop()
		total(9)
	})
	t.Run("the network goes silent, then comes back", func(t *testing.T) {
		// A silent network closes no connection, so the watch reports
		// nothing, and its cache keeps the nodes of before. The observer
		// may serve them for as long as it takes to notice: the time
		// after which it proves the cache with a list, and the limit of
		// that list. After that, every snapshot must fail.
		const (
			notice  = 30 * time.Second
			silence = notice + 10*time.Second
		)
		p.freeze()
		c.addNodes(web, "web-silent")
		start := time.Now()
		var firstError time.Duration
		for time.Since(start) < silence {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			snap, err := obs.Snapshot(ctx)
			cancel()
			after := time.Since(start).Round(time.Second)
			switch {
			case err != nil && firstError == 0:
				firstError = after
				t.Logf("the first error came after %s of silence: %v", after, err)
			case err == nil && firstError != 0:
				t.Errorf("after %s of silence, a snapshot gave %d nodes with no error, after one that failed", after, snap.Total)
			case err == nil && after > notice:
				t.Fatalf("after %s of silence, the snapshots still give the %d nodes of before with no error", after, snap.Total)
			}
			time.Sleep(time.Second)
		}
		if firstError == 0 {
			t.Errorf("no snapshot failed in %s of silence", silence)
		}
		p.thaw()
		total(10)
	})
}
