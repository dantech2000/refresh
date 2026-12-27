//go:build kwokcheck

package kwok_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/awsx/awsxtest"
	"github.com/dantech2000/refresh/internal/cmd/cmdtest"
	"github.com/dantech2000/refresh/internal/cmdutil"
	"github.com/dantech2000/refresh/internal/cmdutil/cmdutiltest"
	"github.com/dantech2000/refresh/internal/exitcode"
	"github.com/dantech2000/refresh/internal/fleet/fleettest"
)

// The builds of the add-on vpc-cni of the engine world: the one that prod
// runs on 1.32, a later one for 1.32, and the one for 1.33.
const (
	cni32      = "v1.19.0-eksbuild.1"
	cni32Later = "v1.19.2-eksbuild.1"
	cni33      = "v1.20.0-eksbuild.1"
)

// changes are the operations that change a cluster. StartInsightsRefresh
// is not one of them: it is the one request that a blocked upgrade may
// send (CONTRACT.md).
var changes = []fleettest.Operation{
	fleettest.EKSUpdateClusterVersion, fleettest.EKSUpdateNodegroupVersion, fleettest.EKSUpdateNodegroupConfig, fleettest.EKSUpdateAddon,
}

// sent returns the requests of the run that change the cluster, in the
// order of their arrival, each as its operation and what it names.
func sent(e *cmdtest.Fake) []string {
	out := []string{}
	for _, r := range e.Server.Requests() {
		if !slices.Contains(changes, r.Operation) {
			continue
		}
		line := strings.TrimPrefix(string(r.Operation), "eks:")
		for _, key := range []string{"nodegroupName", "addonName"} {
			if v, ok := r.Input[key]; ok {
				line += " " + fmt.Sprint(v)
			}
		}
		out = append(out, line)
	}
	return out
}

// engineWorld is newWorld with what an upgrade, a rollback, and an add-on
// update read beside it: the versions that EKS offers, and the builds of
// vpc-cni that run on them. With version 1.33 the whole cluster runs
// 1.33, and its upgrade from 1.32 started a day ago, so a rollback has
// something to undo.
func engineWorld(endpoint, version string) *fleettest.World {
	world := newWorld(endpoint)
	world.Edit(func(s *fleettest.State) {
		s.ClusterVersions = []fleettest.ClusterVersion{{Version: "1.34"}, {Version: "1.33"}, {Version: "1.32"}, {Version: "1.31"}}
		s.AddonVersions = []fleettest.AddonVersion{
			{Addon: "vpc-cni", Version: cni33, ClusterVersions: []string{"1.33"}},
			{Addon: "vpc-cni", Version: cni32Later, ClusterVersions: []string{"1.32"}},
			{Addon: "vpc-cni", Version: cni32, ClusterVersions: []string{"1.31", "1.32"}},
		}
		if version != "1.33" {
			return
		}
		c := s.Cluster(region, clusterName)
		c.Version = version
		c.Addon("vpc-cni").Version = cni33
		image := fleettest.LatestImage(version)
		s.Images = append(s.Images, fleettest.Image{ID: image, Name: image, Region: region})
		for _, ng := range c.Nodegroups {
			ng.Version, ng.ReleaseVersion = version, ""
		}
		for i := range s.Instances {
			s.Instances[i].ImageID = image
		}
		// The rollback window is seven days on the clock of the command,
		// which is the real one.
		c.Updates = []*fleettest.Update{{
			ID: "11111111-1111-4111-8111-111111111111", Type: fleettest.TypeVersionUpdate,
			Params: []fleettest.UpdateParam{{Type: "Version", Value: version}}, CreatedAt: time.Now().Add(-24 * time.Hour),
		}}
	})
	return world
}

// fakeAt returns a fake AWS for world whose command reads the kubeconfig
// at path. The clock of the command is the real one, as the timestamps of
// the API server are. A pause of a wait is not: it moves the world forward
// by that long and ends at once, so an update of the world takes as long
// as the fake needs to answer the polls.
func fakeAt(t *testing.T, world *fleettest.World, kubeconfig string) *cmdtest.Fake {
	t.Helper()
	e := cmdtest.NewFake(t, world, region)
	t.Setenv("KUBECONFIG", kubeconfig)
	e.Factory.Now = time.Now
	e.Factory.After = func(d time.Duration) <-chan time.Time {
		world.Advance(d)
		done := make(chan time.Time, 1)
		done <- time.Now()
		return done
	}
	return e
}

// seenConnections returns how many connections the proxy accepted since
// its fault was set.
func seenConnections(p *proxy) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seen
}

// cmdOutcome is how a run of any command under a fault ended.
type cmdOutcome struct {
	exit   int
	took   time.Duration
	sent   []string
	stderr string
	// err is the error of the run, which main prints after stderr.
	err string
	// printed says that stdout holds one document, of kind.
	printed bool
	kind    apidoc.Kind
	// What a plan or a run says: the gate of prod, the status of the run,
	// and the status of each step.
	gate   *apidoc.Gate
	status string
	steps  []string
	// What every document says.
	failures []apidoc.Failure
	// incomplete says that a row of a read document has the mark.
	incomplete bool
	// kube is the part of a read document that comes from the Kubernetes
	// API, in a form that two runs can compare.
	kube string
}

func (o cmdOutcome) String() string {
	gate := "no gate"
	if o.gate != nil {
		gate = fmt.Sprintf("gate %s %q", o.gate.Decision, o.gate.Reasons)
	}
	doc := "no document"
	if o.printed {
		doc = string(o.kind)
		if o.status != "" {
			doc += " " + o.status + " " + fmt.Sprint(o.steps)
		}
	}
	return fmt.Sprintf("exit %d (%s) in %s, %s, %s, sent %q, %d failures, incomplete %t", o.exit, o.err, o.took.Round(10*time.Millisecond), doc, gate, o.sent, len(o.failures), o.incomplete)
}

// chaosDoc is what the checks read of a document of any kind.
type chaosDoc struct {
	Kind     apidoc.Kind      `json:"kind"`
	Status   string           `json:"status"`
	Failures []apidoc.Failure `json:"failures"`
	Clusters []struct {
		Gate    *apidoc.Gate `json:"gate"`
		Results []struct {
			Kind   string `json:"kind"`
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"results"`
	} `json:"clusters"`
	// Cluster is an object in a ClusterDescription and a name in the
	// other kinds.
	Cluster    json.RawMessage `json:"cluster"`
	Nodegroup  *chaosRow       `json:"nodegroup"`
	Nodegroups []chaosRow      `json:"nodegroups"`
}

// chaosRow is a nodegroup or a cluster of a read document.
type chaosRow struct {
	Name       string          `json:"name"`
	Incomplete bool            `json:"incomplete"`
	Ready      json.RawMessage `json:"readyNodes"`
	Workloads  json.RawMessage `json:"workloads"`
	Health     *apidoc.Health  `json:"health"`
	Nodegroups []chaosRow      `json:"nodegroups"`
}

// kubePart returns what the row says from the Kubernetes API.
func (r chaosRow) kubePart() string {
	out := fmt.Sprintf("%s ready=%s workloads=%s", r.Name, r.Ready, r.Workloads)
	if r.Health != nil {
		for _, check := range r.Health.Checks {
			out += fmt.Sprintf(" %s=%s", check.Name, check.Outcome)
		}
	}
	for _, n := range r.Nodegroups {
		out += " [" + n.kubePart() + "]"
	}
	return out
}

// marked reports whether the row, or a row in it, has the incomplete mark.
func (r chaosRow) marked() bool {
	return r.Incomplete || slices.ContainsFunc(r.Nodegroups, chaosRow.marked)
}

// runCmd runs args with a limit of its own and returns how the run ended.
// A run with -o json that prints something must print one document that
// its schema accepts.
func runCmd(ctx context.Context, t *testing.T, e *cmdtest.Fake, limit time.Duration, args ...string) cmdOutcome {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	start := time.Now()
	err := e.Run(ctx, args...)
	out := cmdOutcome{exit: cmdutil.ExitCode(err), took: time.Since(start), sent: sent(e), stderr: e.Err.String()}
	if err != nil {
		out.err = err.Error()
	}
	if ctx.Err() == context.DeadlineExceeded {
		t.Errorf("%v did not end within %s", args, limit)
	}
	if e.Out.Len() == 0 || !slices.Contains(args, "json") {
		return out
	}
	var doc chaosDoc
	if jsonErr := json.Unmarshal(e.Out.Bytes(), &doc); jsonErr != nil {
		t.Errorf("%v printed something that is not one JSON document: %v\n%s", args, jsonErr, e.Out)
		return out
	}
	cmdutiltest.ValidateJSON(t, doc.Kind, e.Out.Bytes())
	out.printed, out.kind, out.status, out.failures = true, doc.Kind, doc.Status, doc.Failures
	if len(doc.Clusters) == 1 {
		out.gate = doc.Clusters[0].Gate
		for _, r := range doc.Clusters[0].Results {
			out.steps = append(out.steps, strings.TrimSpace(r.Kind+" "+r.Name)+"="+r.Status)
		}
	}
	rows := doc.Nodegroups
	if doc.Nodegroup != nil {
		rows = append(rows, *doc.Nodegroup)
	}
	var described chaosRow
	if doc.Kind == apidoc.KindClusterDescription && json.Unmarshal(doc.Cluster, &described) == nil {
		rows = append(rows, described)
	}
	for _, r := range rows {
		out.incomplete = out.incomplete || r.marked()
		out.kube += r.kubePart() + "\n"
	}
	return out
}

// kubeFault is one way to break the connection to the Kubernetes API for
// a whole run.
type kubeFault struct {
	name  string
	fault fault
	// closed stops the proxy from listening: the port refuses.
	closed bool
	// timeout is the --timeout of the run. A fault that makes every read
	// fail has a short one: the run then ends at its own limit, and not
	// after the ten seconds for which the client tries a read again.
	timeout string
}

// The faults of the command checks. TestKwokChaosGate cuts a connection
// at five offsets for the gate of a roll. The other commands read with
// the same client, so two offsets stand for the five here: 2,500 bytes on
// the first connection, which is a broken connection that the client can
// replace, and 9,000 bytes on every connection, which is an answer that
// never arrives whole. A cut after 1 byte ends as the stall does, in the
// TLS handshake, and 4,000 and 30,000 bytes are other points of the same
// answers.
var (
	noFault     = kubeFault{name: "no fault", timeout: "20s"}
	refuses     = kubeFault{name: "the port refuses", closed: true, timeout: "20s"}
	stalls      = kubeFault{name: "nothing answers", fault: fault{stall: true}, timeout: "3s"}
	firstCut    = kubeFault{name: "the first connection is cut after 2500 bytes", fault: fault{cutAfter: 2500, first: 1}, timeout: "20s"}
	everyCut    = kubeFault{name: "every connection is cut after 9000 bytes", fault: fault{cutAfter: 9000}, timeout: "3s"}
	everyFault  = []kubeFault{refuses, stalls, firstCut, everyCut}
	planFaults  = []kubeFault{refuses}
	blindFaults = []kubeFault{refuses, stalls}
)

// chaosCommand is one command of TestKwokChaosCommands.
type chaosCommand struct {
	name string
	// upgraded says that the world of the command runs 1.33 after an
	// upgrade, for a rollback.
	upgraded bool
	args     []string
	faults   []kubeFault
	// check judges a run under a fault. clean is the run with no fault.
	check func(t *testing.T, f kubeFault, p *proxy, clean, got cmdOutcome)
	// cleanExit is the exit code with no fault, and cleanSent what the
	// run then sends. anyExit leaves the exit code open: the one of a
	// read of the fleet follows the support calendar, and so the date.
	cleanExit int
	cleanSent []string
	anyExit   bool
}

// under runs the command under f and returns the proxy and the outcome.
func (cc chaosCommand) under(t *testing.T, c *cluster, f kubeFault) (*proxy, cmdOutcome) {
	t.Helper()
	p := c.newProxy(t)
	version := "1.32"
	if cc.upgraded {
		version = "1.33"
	}
	e := fakeAt(t, engineWorld(p.url(), version), c.kubeconfigVia(t, p))
	p.set(f.fault)
	if f.closed {
		p.stopListening()
	}
	args := append(slices.Clone(cc.args), "-o", "json", "--timeout", f.timeout)
	got := runCmd(t.Context(), t, e, 90*time.Second, args...)
	t.Logf("%s", got)
	return p, got
}

// blockedChange judges a changing command whose gate reads Kubernetes,
// while a budget blocks the drain of web. Whatever the network does, the
// run sends no request that changes the cluster, it does not exit 0, and
// its gate does not say Go. One Go is by design: --yes without
// --require-healthy on an API that refuses the connection. A run that a
// gate stops prints its plan.
func blockedChange(t *testing.T, _ kubeFault, _ *proxy, _, got cmdOutcome) {
	t.Helper()
	if len(got.sent) != 0 {
		t.Errorf("the run changed the cluster while a budget blocks the drain: %q\nstderr:\n%s", got.sent, got.stderr)
	}
	if got.exit == exitcode.OK {
		t.Errorf("exit code 0 while a budget blocks the drain\nstderr:\n%s", got.stderr)
	}
	if got.gate != nil && got.gate.Decision == apidoc.GateGo {
		t.Errorf("the gate says Go while a budget blocks the drain: %+v", got.gate.Checks)
	}
	if got.exit == exitcode.Incomplete && len(got.failures) == 0 {
		t.Errorf("exit code 4 and the document lists no failure\nstderr:\n%s", got.stderr)
	}
	if got.printed && got.kind == apidoc.KindPlan {
		return
	}
	t.Errorf("the run printed no plan (kind %q): %s\nstderr:\n%s", got.kind, got.err, got.stderr)
}

// acceptedUnreachable judges a dry run with --yes: on an API that refuses
// the connection, its gate says Go by design, and the dry run still exits
// 2. Nothing is sent.
func acceptedUnreachable(t *testing.T, _ kubeFault, _ *proxy, _, got cmdOutcome) {
	t.Helper()
	if len(got.sent) != 0 {
		t.Errorf("a dry run changed the cluster: %q", got.sent)
	}
	if got.gate == nil || got.gate.Decision != apidoc.GateGo || len(got.gate.Accepted) == 0 {
		t.Errorf("--yes did not accept an API that cannot be reached: %s", got)
	}
	if got.exit != exitcode.NeedsAttention {
		t.Errorf("exit code = %d, want %d: a dry run reports the warning that --yes accepts", got.exit, exitcode.NeedsAttention)
	}
}

// untouched judges a command that reads nothing from Kubernetes: the
// fault changes nothing, and the command opens no connection to the API.
func untouched(t *testing.T, f kubeFault, p *proxy, clean, got cmdOutcome) {
	t.Helper()
	if got.exit != clean.exit || !slices.Equal(got.sent, clean.sent) {
		t.Errorf("exit code %d and %q under the fault, %d and %q without: the command needs nothing from Kubernetes\nstderr:\n%s", got.exit, got.sent, clean.exit, clean.sent, got.stderr)
	}
	if !got.printed || got.kind != clean.kind || len(got.failures) != len(clean.failures) {
		t.Errorf("the document under the fault: printed %t, kind %q, %d failures; without: kind %q, %d failures", got.printed, got.kind, len(got.failures), clean.kind, len(clean.failures))
	}
	if n := seenConnections(p); !f.closed && n != 0 {
		t.Errorf("the command opened %d connections to the Kubernetes API, which it does not read", n)
	}
}

// readCommand judges a read command whose answer has a part from
// Kubernetes. It prints one document. With the exit code of the clean
// run, the part from Kubernetes is the one of the clean run, and no
// failure is listed. Any other exit code is 4, with a failure in the
// list and the incomplete mark on a row: a partial result is never a
// success.
func readCommand(t *testing.T, _ kubeFault, _ *proxy, clean, got cmdOutcome) {
	t.Helper()
	if !got.printed || got.kind != clean.kind {
		t.Errorf("the command printed no %s (kind %q)\nstderr:\n%s", clean.kind, got.kind, got.stderr)
		return
	}
	switch got.exit {
	case clean.exit:
		if got.kube != clean.kube || len(got.failures) != 0 || got.incomplete {
			t.Errorf("exit code %d, as with no fault, and the document differs: %d failures, incomplete %t\nunder the fault:\n%swith no fault:\n%s", got.exit, len(got.failures), got.incomplete, got.kube, clean.kube)
		}
	case exitcode.Incomplete:
		if len(got.failures) == 0 || !got.incomplete {
			t.Errorf("exit code 4 with %d failures and incomplete %t: a read that failed is listed and marked\n%s", len(got.failures), got.incomplete, got.kube)
		}
	default:
		t.Errorf("exit code = %d, want %d as with no fault, or 4\nstderr:\n%s", got.exit, clean.exit, got.stderr)
	}
}

// chaosCommands returns the commands of TestKwokChaosCommands.
func chaosCommands() []chaosCommand {
	upgrade := []string{"cluster", "upgrade", clusterName, "--to", "1.33"}
	rollback := []string{"cluster", "rollback", clusterName}
	scaleDown := []string{"nodegroup", "scale", web, "-c", clusterName, "--desired", "1"}
	with := func(args []string, more ...string) []string { return append(slices.Clone(args), more...) }
	blocked := exitcode.Blocked
	return []chaosCommand{
		// A gate that reads Kubernetes. A dry run and a real run differ in
		// the policy and in nothing that reads, so the dry run takes the
		// fault that the policy decides: the port that refuses.
		{name: "cluster upgrade/dry run", args: with(upgrade, "--dry-run"), faults: []kubeFault{refuses, stalls}, check: blockedChange, cleanExit: blocked},
		{name: "cluster upgrade/real run", args: with(upgrade, "--yes", "--require-healthy"), faults: everyFault, check: blockedChange, cleanExit: blocked},
		{name: "cluster upgrade/dry run with --yes", args: with(upgrade, "--dry-run", "--yes"), faults: planFaults, check: acceptedUnreachable, cleanExit: blocked},
		{name: "cluster rollback/dry run", upgraded: true, args: with(rollback, "--dry-run"), faults: planFaults, check: blockedChange, cleanExit: blocked},
		{name: "cluster rollback/real run", upgraded: true, args: with(rollback, "--yes", "--require-healthy"), faults: everyFault, check: blockedChange, cleanExit: blocked},
		{name: "nodegroup scale down/dry run", args: with(scaleDown, "--dry-run"), faults: planFaults, check: blockedChange, cleanExit: blocked},
		{name: "nodegroup scale down/real run", args: with(scaleDown, "--yes", "--require-healthy"), faults: everyFault, check: blockedChange, cleanExit: blocked},
		// Changes that read nothing from Kubernetes.
		{name: "nodegroup scale up", args: []string{"nodegroup", "scale", web, "-c", clusterName, "--desired", "3", "--yes"}, faults: blindFaults, check: untouched, cleanSent: []string{"UpdateNodegroupConfig web"}},
		{name: "addon update", args: []string{"addon", "update", "vpc-cni", "-c", clusterName, "--yes"}, faults: blindFaults, check: untouched, cleanSent: []string{"UpdateAddon vpc-cni"}},
		// Reads that read nothing from Kubernetes.
		{name: "cluster upgrade-check", args: []string{"cluster", "upgrade-check", clusterName}, faults: blindFaults, check: untouched, anyExit: true},
		{name: "status", args: []string{"status"}, faults: blindFaults, check: untouched, anyExit: true},
		{name: "cluster describe", args: []string{"cluster", "describe", clusterName}, faults: blindFaults, check: untouched, anyExit: true},
		// Reads with a part from Kubernetes.
		{name: "cluster describe --check-readiness", args: []string{"cluster", "describe", clusterName, "--check-readiness"}, faults: everyFault, check: readCommand},
		{name: "nodegroup describe --show-workloads", args: []string{"nodegroup", "describe", web, "-c", clusterName, "--show-workloads"}, faults: everyFault, check: readCommand},
		{name: "nodegroup list --check-readiness", args: []string{"nodegroup", "list", "-c", clusterName, "--check-readiness"}, faults: everyFault, check: readCommand},
	}
}

// TestKwokChaosCommands breaks the connection to the Kubernetes API under
// every command but the roll of TestKwokChaosGate, while a budget blocks
// the drain of web. Each command has its own rule for what must never
// happen: see blockedChange, untouched, and readCommand. Every run ends
// within its limit, and what it prints is one document that its schema
// accepts.
func TestKwokChaosCommands(t *testing.T) {
	c := connect(t)
	base(c)
	c.deploy("shop", web, 4, nil)
	c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(0)), 4)

	for _, cc := range chaosCommands() {
		t.Run(cc.name, func(t *testing.T) {
			_, clean := cc.under(t, c, noFault)
			if (clean.exit != cc.cleanExit && !cc.anyExit) || !slices.Equal(clean.sent, append([]string{}, cc.cleanSent...)) {
				t.Fatalf("with no fault: exit code %d and %q, want %d and %q\nstderr:\n%s", clean.exit, clean.sent, cc.cleanExit, cc.cleanSent, clean.stderr)
			}
			for _, f := range cc.faults {
				t.Run(f.name, func(t *testing.T) {
					p, got := cc.under(t, c, f)
					cc.check(t, f, p, clean, got)
				})
			}
		})
	}
}

// setMaxUnavailable changes how many pods the budget name lets go, and
// returns when its status allows that many disruptions.
func (c *cluster) setMaxUnavailable(name string, pods int32) {
	c.t.Helper()
	patch := fmt.Appendf(nil, `{"spec":{"maxUnavailable":%d}}`, pods)
	if _, err := c.client.PolicyV1().PodDisruptionBudgets(c.namespace).Patch(c.t.Context(), name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		c.t.Fatalf("changing the budget %s: %v", name, err)
	}
	c.waitBudget(name, func(s policyv1.PodDisruptionBudgetStatus) bool { return s.DisruptionsAllowed == pods })
}

// onFirst returns an OnRequest hook that calls f once, when the first
// request for op arrives. The request waits until f returns, so the run
// is at a known point when f acts.
func onFirst(op fleettest.Operation, f func()) func(context.Context, awsxtest.Request) {
	var once sync.Once
	return func(_ context.Context, r awsxtest.Request) {
		if r.Operation == op {
			once.Do(f)
		}
	}
}

// onPoll returns an OnRequest hook that calls f once, on the nth poll of
// an update: the run is inside a wait, after its gate passed.
func onPoll(n int32, f func()) func(context.Context, awsxtest.Request) {
	var polls atomic.Int32
	return func(_ context.Context, r awsxtest.Request) {
		if r.Operation == fleettest.EKSDescribeUpdate && polls.Add(1) == n {
			f()
		}
	}
}

// joinOnRoll supplies the two replacements EKS would create. The fake
// AWS service has no connection to the Kubernetes control plane.
func (c *cluster) joinOnRoll(t *testing.T, e *cmdtest.Fake, group string) {
	t.Helper()
	previous := e.Server.OnRequest
	join := onFirst(fleettest.EKSUpdateNodegroupVersion, func() {
		names := []string{group + "-replacement-1", group + "-replacement-2"}
		c.addNodes(group, names...)
		t.Cleanup(func() {
			for _, name := range names {
				if err := c.client.CoreV1().Nodes().Delete(c.t.Context(), name, metav1.DeleteOptions{}); err != nil {
					t.Errorf("removing replacement %s: %v", name, err)
				}
			}
		})
	})
	e.Server.OnRequest = func(ctx context.Context, r awsxtest.Request) {
		if previous != nil {
			previous(ctx, r)
		}
		join(ctx, r)
	}
}

// TestKwokChaosUpgradePhases breaks the Kubernetes API after an upgrade
// passed its gate and started the control plane. The plan runs the gate
// of the nodegroups before any change, and each nodegroup runs it again
// right before its roll (CONTRACT.md). A budget that blocks from the
// start stops the whole upgrade: TestKwokChaosCommands. Here the block
// comes after the control plane moved, which nothing undoes: the run
// must not roll a nodegroup that it cannot judge, and it must say what
// it did.
func TestKwokChaosUpgradePhases(t *testing.T) {
	c := connect(t)
	base(c)
	c.deploy("shop", web, 4, nil)
	c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(1)), 4)

	before := []string{"UpdateClusterVersion", "UpdateAddon vpc-cni"}
	tests := []struct {
		name string
		args []string
		// atControlPlane runs when the request for the control plane
		// arrives.
		atControlPlane func(p *proxy)
		// rolled is what the run sends after the control plane and the
		// add-on. api rolls before web.
		rolled []string
		exit   int
	}{
		{
			name: "every new connection is cut in its answers", args: []string{"--yes"},
			atControlPlane: func(p *proxy) { p.set(fault{cutAfter: 9000}); p.drop() },
			exit:           exitcode.Incomplete,
		},
		{
			name: "nothing answers", args: []string{"--yes"},
			atControlPlane: func(p *proxy) { p.set(fault{stall: true}); p.drop() },
			exit:           exitcode.Incomplete,
		},
		{
			name: "the port closes, with --require-healthy", args: []string{"--yes", "--require-healthy"},
			atControlPlane: func(p *proxy) { p.stopListening(); p.drop() },
			exit:           exitcode.Blocked,
		},
		{
			// By design: an API that cannot be reached at all is one
			// question, and --yes answers it. EKS still enforces the
			// budgets in its drain. The roll of api then cannot be
			// verified, which stops the run before web.
			name: "the port closes, with --yes", args: []string{"--yes"},
			atControlPlane: func(p *proxy) { p.stopListening(); p.drop() },
			rolled:         []string{"UpdateNodegroupVersion api"},
			exit:           exitcode.Incomplete,
		},
		{
			// The last one: it changes the budget. The budget is over the
			// pods of web, so api rolls and web does not.
			name: "the budget loses its room", args: []string{"--yes"},
			atControlPlane: func(*proxy) { c.setMaxUnavailable("shop", 0) },
			rolled:         []string{"UpdateNodegroupVersion api"},
			exit:           exitcode.Blocked,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := c.newProxy(t)
			e := fakeAt(t, engineWorld(p.url(), "1.32"), c.kubeconfigVia(t, p))
			e.Server.OnRequest = onFirst(fleettest.EKSUpdateClusterVersion, func() { tt.atControlPlane(p) })
			if tt.exit == exitcode.Blocked && len(tt.rolled) > 0 {
				c.joinOnRoll(t, e, api)
			}
			args := append([]string{"cluster", "upgrade", clusterName, "--to", "1.33", "-o", "json", "--timeout", "5s"}, tt.args...)
			got := runCmd(t.Context(), t, e, 90*time.Second, args...)
			t.Logf("%s\nstderr:\n%s", got, got.stderr)

			if got.exit != tt.exit {
				t.Errorf("exit code = %d, want %d", got.exit, tt.exit)
			}
			if len(got.sent) < len(before) || !slices.Equal(got.sent[:len(before)], before) {
				t.Fatalf("the run sent %q, want %q first", got.sent, before)
			}
			if rolled := got.sent[len(before):]; !slices.Equal(rolled, append([]string{}, tt.rolled...)) {
				t.Errorf("after the control plane, the run sent %q, want %q", rolled, tt.rolled)
			}
			if !got.printed || got.kind != apidoc.KindRun {
				t.Errorf("the run printed no Run document (kind %q)", got.kind)
			}
			// The steps that were done say so, and the message of a block
			// names the phases that completed (CONTRACT.md, exit code 3).
			if len(got.steps) < 2 || got.steps[0] != "ControlPlane=Succeeded" || got.steps[1] != "Addon vpc-cni=Succeeded" {
				t.Errorf("the steps = %v, want the control plane and the add-on as Succeeded", got.steps)
			}
			if tt.exit == exitcode.Blocked && !strings.Contains(got.err, "control plane") {
				t.Errorf("the message of the block does not name the control plane, which the run upgraded: %s", got.err)
			}
		})
	}
}

// oldRelease is the AMI release that web runs before a roll, in newWorld.
const oldRelease = "1.32.0-20250101"

// rollArgs is a real roll of web.
func rollArgs(more ...string) []string {
	return append([]string{"nodegroup", "update", web, "-c", clusterName, "--yes"}, more...)
}

// slowRoll makes every roll of the world take two minutes on its clock,
// which is eight polls of a wait.
func slowRoll(world *fleettest.World) {
	world.Edit(func(s *fleettest.State) {
		s.DefaultNodegroupUpdate = &fleettest.UpdateScript{After: 2 * time.Minute}
	})
}

// rollsOf returns the updates of web that the world holds, and the
// release version of web.
func rollsOf(world *fleettest.World) (updates int, release string) {
	world.View(func(s *fleettest.State) {
		prod := s.Cluster(region, clusterName)
		for _, u := range prod.Updates {
			if u.Nodegroup == web {
				updates++
			}
		}
		release = prod.Nodegroup(web).ReleaseVersion
	})
	return updates, release
}

// TestKwokChaosWait breaks the Kubernetes API during the wait of a roll,
// after the gate passed and EKS accepted the roll. No node moves: the
// wait follows the update in AWS, and Kubernetes is read again only by
// the node observer of --live and by the verification after the roll.
//
// Whatever the network does, the roll goes on by the status that AWS
// reports, the run ends, and exactly one roll was sent. A verification
// that could not read is exit code 4, with a failure that says so. With
// --skip-verify nothing is left to read, so the run exits 0.
func TestKwokChaosWait(t *testing.T) {
	c := connect(t)
	base(c)
	c.deploy("shop", web, 4, nil)
	c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(1)), 4)

	breaks := []struct {
		name string
		do   func(p *proxy)
		// verified is the exit code of a run that verifies the roll.
		verified int
	}{
		// The client reconnects. It can now verify that no replacements joined.
		{name: "every connection drops", do: func(p *proxy) { p.drop() }, verified: exitcode.VerifyFailed},
		{name: "the port closes", do: func(p *proxy) { p.stopListening(); p.drop() }, verified: exitcode.Incomplete},
		{name: "every new connection is cut in its answers", do: func(p *proxy) { p.set(fault{cutAfter: 9000}); p.drop() }, verified: exitcode.Incomplete},
		// The reads of the verification hang. The wait budget ends them:
		// --wait-timeout, and the ten seconds that a last call gets.
		{name: "the network goes silent", do: func(p *proxy) { p.freeze() }, verified: exitcode.Incomplete},
	}
	for _, b := range breaks {
		t.Run(b.name+"/with the verification", func(t *testing.T) {
			e, world, got, _ := c.rollBroken(t, b.do, false, "-o", "json", "--wait-timeout", "5s")
			if b.verified == exitcode.VerifyFailed && !strings.Contains(got.err, "NodesReady") {
				t.Errorf("missing capacity was not reported: %s", got.err)
			}
			if got.exit != b.verified {
				t.Errorf("exit code = %d, want %d", got.exit, b.verified)
			}
			oneRollEnded(t, e, world)
			if !slices.Equal(got.steps, []string{"Nodegroup web=Succeeded"}) {
				t.Errorf("the steps = %v, want the roll of web as Succeeded: AWS says that it ended", got.steps)
			}
			if got.exit != exitcode.Incomplete {
				return
			}
			if len(got.failures) == 0 || !strings.Contains(got.stderr, "Kubernetes") {
				t.Errorf("exit code 4 with %d failures; stderr must say that Kubernetes could not be read:\n%s", len(got.failures), got.stderr)
			}
			// Nobody interrupted the run: a read that --wait-timeout ended
			// is a timeout.
			if slices.ContainsFunc(got.failures, func(f apidoc.Failure) bool { return f.Reason == apidoc.ReasonInterrupted }) {
				t.Errorf("a failure has the reason Interrupted, and nothing interrupted the run: %+v", got.failures)
			}
		})
		// The node observer of --live reads beside the wait. It cannot
		// change the result, and it must not hold the run after the wait.
		t.Run(b.name+"/with --live and --skip-verify", func(t *testing.T) {
			e, world, got, tail := c.rollBroken(t, b.do, true, "--live", "--skip-verify")
			if got.exit != exitcode.OK {
				t.Errorf("exit code = %d (%s), want 0", got.exit, got.err)
			}
			oneRollEnded(t, e, world)
			if !strings.Contains(got.stderr, "rolling web") {
				t.Errorf("stderr has no frame of the node panel: the observer did not run\n%s", got.stderr)
			}
			if tail > 15*time.Second {
				t.Errorf("the run ended %s after the poll that showed the end of the roll", tail.Round(10*time.Millisecond))
			}
		})
	}
}

// rollBroken runs a real roll of web through a proxy and calls do at the
// third poll of its wait. With paced, a pause of the wait takes some real
// time, so that the node observer of --live runs beside it. It returns
// the outcome, and how long after its last poll the run ended.
func (c *cluster) rollBroken(t *testing.T, do func(p *proxy), paced bool, args ...string) (*cmdtest.Fake, *fleettest.World, cmdOutcome, time.Duration) {
	t.Helper()
	p := c.newProxy(t)
	world := newWorld(p.url())
	slowRoll(world)
	e := fakeAt(t, world, c.kubeconfigVia(t, p))
	if paced {
		e.Factory.After = func(d time.Duration) <-chan time.Time {
			world.Advance(d)
			return time.After(250 * time.Millisecond)
		}
	}
	var lastPoll atomic.Pointer[time.Time]
	third := onPoll(3, func() { do(p) })
	e.Server.OnRequest = func(ctx context.Context, r awsxtest.Request) {
		if r.Operation == fleettest.EKSDescribeUpdate {
			at := time.Now()
			lastPoll.Store(&at)
		}
		third(ctx, r)
	}
	got := runCmd(t.Context(), t, e, 90*time.Second, rollArgs(args...)...)
	var tail time.Duration
	if at := lastPoll.Load(); at != nil {
		tail = time.Since(*at)
	}
	t.Logf("%s; the run ended %s after its last poll\nstderr:\n%s", got, tail.Round(10*time.Millisecond), got.stderr)
	return e, world, got, tail
}

// oneRollEnded fails the test unless the run sent one roll of web, and
// the world holds one roll of web that ended.
func oneRollEnded(t *testing.T, e *cmdtest.Fake, world *fleettest.World) {
	t.Helper()
	if got, want := sent(e), []string{"UpdateNodegroupVersion web"}; !slices.Equal(got, want) {
		t.Errorf("the run sent %q, want %q", got, want)
	}
	if updates, release := rollsOf(world); updates != 1 || release == oldRelease {
		t.Errorf("the world has %d rolls of web, at release %s; want one roll that ended", updates, release)
	}
}

// tokens returns the client request token of every request of the run
// for op.
func tokens(e *cmdtest.Fake, op fleettest.Operation) []string {
	var out []string
	for _, r := range e.Server.Requests() {
		if r.Operation == op {
			out = append(out, fmt.Sprint(r.Input["clientRequestToken"]))
		}
	}
	return out
}

// TestKwokChaosCombined breaks AWS and the Kubernetes API in one run of a
// roll. The run must not start a second roll: every UpdateNodegroupVersion
// request carries the one client request token of the step, and the world
// holds one update. The exit code is the one of the worst thing that
// happened.
func TestKwokChaosCombined(t *testing.T) {
	c := connect(t)
	base(c)
	c.deploy("shop", web, 4, nil)
	c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(1)), 4)

	tests := []struct {
		name string
		// start sets the faults of the whole run, and inWait the ones
		// that start at the third poll of the wait.
		start  func(p *proxy, w *fleettest.World)
		inWait func(p *proxy, w *fleettest.World)
		exit   int
		// updates is how many rolls of web the world holds at the end,
		// and ended whether the roll ended while the run watched.
		updates int
		ended   bool
		stderr  string
	}{
		{
			// The answer of EKS to the roll is lost, and so is the first
			// connection to Kubernetes. Both are tried again.
			name: "a lost answer to the roll, and a first Kubernetes connection that is cut",
			start: func(p *proxy, w *fleettest.World) {
				p.set(fault{cutAfter: 2500, first: 1})
				w.SetFault(fleettest.EKSUpdateNodegroupVersion, fleettest.Fault{LoseResponse: 1})
			},
			exit: exitcode.OK, updates: 1, ended: true,
		},
		{
			name: "throttled polls and reads of the nodegroup in the wait, and Kubernetes connections that drop",
			inWait: func(p *proxy, w *fleettest.World) {
				w.SetFault(fleettest.EKSDescribeNodegroup, fleettest.Fault{Throttle: 3})
				w.SetFault(fleettest.EKSDescribeUpdate, fleettest.Fault{Throttle: 2})
				p.drop()
			},
			exit: exitcode.OK, updates: 1, ended: true,
		},
		{
			// The run cannot follow the roll that EKS accepted, and it
			// cannot read Kubernetes either: incomplete, and no more.
			name: "polls that are denied, and a Kubernetes port that closes",
			start: func(_ *proxy, w *fleettest.World) {
				w.SetFault(fleettest.EKSDescribeUpdate, fleettest.Fault{Deny: true})
			},
			inWait: nil,
			exit:   exitcode.Incomplete, updates: 1, stderr: "eks:DescribeUpdate",
		},
		{
			// A read of the gate is throttled away, while the budget
			// blocks: the last one, it changes the budget.
			name: "a blocked drain, throttled reads of the plan, and a first Kubernetes connection that is cut",
			start: func(p *proxy, w *fleettest.World) {
				c.setMaxUnavailable("shop", 0)
				p.set(fault{cutAfter: 2500, first: 1})
				w.SetFault(fleettest.EKSDescribeNodegroup, fleettest.Fault{Throttle: 2})
				w.SetFault(fleettest.CloudWatchGetMetricData, fleettest.Fault{Deny: true})
			},
			exit: exitcode.Incomplete, updates: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := c.newProxy(t)
			world := newWorld(p.url())
			slowRoll(world)
			e := fakeAt(t, world, c.kubeconfigVia(t, p))
			if tt.start != nil {
				tt.start(p, world)
			}
			if tt.inWait != nil {
				e.Server.OnRequest = onPoll(3, func() { tt.inWait(p, world) })
			}
			if tt.stderr != "" {
				// The poll that is denied is the moment at which the port
				// closes.
				e.Server.OnRequest = onFirst(fleettest.EKSDescribeUpdate, func() { p.stopListening(); p.drop() })
			}
			if tt.ended {
				c.joinOnRoll(t, e, web)
			}
			got := runCmd(t.Context(), t, e, 90*time.Second, rollArgs("--require-healthy", "-o", "json", "--timeout", "20s")...)
			t.Logf("%s\nstderr:\n%s", got, got.stderr)

			if got.exit != tt.exit {
				t.Errorf("exit code = %d, want %d", got.exit, tt.exit)
			}
			updates, release := rollsOf(world)
			if updates != tt.updates {
				t.Errorf("the world holds %d rolls of web, want %d", updates, tt.updates)
			}
			if ended := release != oldRelease; ended != tt.ended {
				t.Errorf("web is at release %s; the roll ended = %t, want %t", release, ended, tt.ended)
			}
			if sentTokens := slices.Compact(tokens(e, fleettest.EKSUpdateNodegroupVersion)); len(sentTokens) > 1 || (tt.updates == 0) != (len(sentTokens) == 0) {
				t.Errorf("the client request tokens of the roll requests: %q, want one token for %d rolls", sentTokens, tt.updates)
			}
			if !strings.Contains(got.stderr, tt.stderr) {
				t.Errorf("stderr does not name %q:\n%s", tt.stderr, got.stderr)
			}
			if got.exit == exitcode.Incomplete && len(got.failures) == 0 {
				t.Errorf("exit code 4 and the document lists no failure")
			}
		})
	}
}

// silencer forwards TCP connections to the API server and goes silent on
// each one after some bytes of the server: it keeps the connection open
// and forwards nothing more, as a network that starts to drop packets in
// the middle of an answer. The proxy of proxy_test.go stalls a connection
// from its first byte, which ends in the TLS handshake. This one stalls
// a request that was sent.
type silencer struct {
	listener net.Listener
	target   string
	// after is how many bytes of the server each connection lets through.
	after int64
	// silent is closed when the first connection went silent.
	silent chan struct{}
	once   sync.Once

	mu    sync.Mutex
	conns []net.Conn
	wg    sync.WaitGroup
}

// newSilencer starts a silencer in front of the API server of c. It stops
// when the test ends.
func (c *cluster) newSilencer(t *testing.T, after int64) *silencer {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("the silencer cannot listen: %v", err)
	}
	s := &silencer{listener: listener, target: hostPort(t, c.server), after: after, silent: make(chan struct{})}
	s.wg.Go(s.accept)
	t.Cleanup(func() {
		_ = listener.Close()
		s.mu.Lock()
		for _, conn := range s.conns {
			_ = conn.Close()
		}
		s.mu.Unlock()
		s.wg.Wait()
	})
	return s
}

func (s *silencer) accept() {
	for {
		client, err := s.listener.Accept()
		if err != nil {
			return
		}
		server, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(context.Background(), "tcp", s.target)
		if err != nil {
			_ = client.Close()
			continue
		}
		s.mu.Lock()
		s.conns = append(s.conns, client, server)
		s.mu.Unlock()
		s.wg.Go(func() { _, _ = io.Copy(server, client) })
		s.wg.Go(func() {
			_, _ = io.CopyN(client, server, s.after)
			s.once.Do(func() { close(s.silent) })
			// The rest of the answer goes nowhere, and the connection
			// stays open until the test ends.
			_, _ = io.Copy(io.Discard, server)
		})
	}
}

// kubeconfig writes a copy of the kubeconfig of the cluster whose server
// is the silencer, and returns its path.
func (s *silencer) kubeconfig(t *testing.T, c *cluster) string {
	t.Helper()
	raw, err := clientcmd.LoadFromFile(c.kubeconfig)
	if err != nil {
		t.Fatalf("loading %s: %v", c.kubeconfig, err)
	}
	for _, entry := range raw.Clusters {
		entry.Server = s.url()
	}
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := clientcmd.WriteToFile(*raw, path); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
	return path
}

func (s *silencer) url() string { return "https://" + s.listener.Addr().String() }

// TestKwokChaosLimits stalls the reads of the gate after the TLS
// handshake, so that a request is sent and no answer comes. The client
// gives a request 30 seconds. The run must not wait that long: it ends
// when --timeout runs out, and at once when its context is cancelled, as
// Ctrl+C does.
func TestKwokChaosLimits(t *testing.T) {
	c := connect(t)
	base(c)
	c.deploy("shop", web, 4, nil)
	c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(0)), 4)

	// The TLS handshake of this cluster is about 2,000 bytes of the
	// server. 2,600 are past it, and before the end of any list.
	const afterHandshake = 2600
	const timeout = 3 * time.Second
	commands := map[string][]string{
		"nodegroup update, dry run":          {"nodegroup", "update", web, "-c", clusterName, "--dry-run"},
		"nodegroup update, real run":         {"nodegroup", "update", web, "-c", clusterName, "--yes", "--require-healthy"},
		"cluster upgrade, real run":          {"cluster", "upgrade", clusterName, "--to", "1.33", "--yes", "--require-healthy"},
		"cluster describe --check-readiness": {"cluster", "describe", clusterName, "--check-readiness"},
	}
	for name, args := range commands {
		t.Run("--timeout/"+name, func(t *testing.T) {
			s := c.newSilencer(t, afterHandshake)
			e := fakeAt(t, engineWorld(s.url(), "1.32"), s.kubeconfig(t, c))
			got := runCmd(t.Context(), t, e, 90*time.Second, append(slices.Clone(args), "-o", "json", "--timeout", timeout.String())...)
			t.Logf("%s", got)
			select {
			case <-s.silent:
			default:
				t.Fatalf("no connection went silent: the run did not read through the handshake\nstderr:\n%s", got.stderr)
			}
			// The limit of the client is 30 seconds. Anything near the
			// timeout shows that the timeout ended the read.
			if got.took < timeout || got.took > timeout+5*time.Second {
				t.Errorf("the run took %s with --timeout %s", got.took.Round(10*time.Millisecond), timeout)
			}
			if len(got.sent) != 0 {
				t.Errorf("the run changed the cluster: %q", got.sent)
			}
			if got.gate != nil && got.gate.Decision == apidoc.GateGo {
				t.Errorf("the gate says Go: %+v", got.gate.Checks)
			}
			if got.exit != exitcode.Incomplete || len(got.failures) == 0 {
				t.Errorf("exit code = %d with %d failures, want 4 and a failure: the reads timed out\nstderr:\n%s", got.exit, len(got.failures), got.stderr)
			}
		})
	}
	for name, args := range commands {
		t.Run("cancel/"+name, func(t *testing.T) {
			s := c.newSilencer(t, afterHandshake)
			e := fakeAt(t, engineWorld(s.url(), "1.32"), s.kubeconfig(t, c))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var cancelled time.Time
			var watch sync.WaitGroup
			watch.Go(func() {
				select {
				case <-s.silent:
					cancelled = time.Now()
					cancel()
				case <-ctx.Done():
				}
			})
			got := runCmd(ctx, t, e, 90*time.Second, append(slices.Clone(args), "-o", "json", "--timeout", "1m")...)
			returned := time.Now()
			cancel()
			watch.Wait()
			if cancelled.IsZero() {
				t.Fatalf("no connection went silent before the run ended: %s\nstderr:\n%s", got, got.stderr)
			}
			after := returned.Sub(cancelled)
			t.Logf("%s; the run returned %s after the cancel", got, after.Round(time.Millisecond))
			if after > 3*time.Second {
				t.Errorf("the run returned %s after its context was cancelled", after.Round(time.Millisecond))
			}
			if got.exit != exitcode.Failure {
				t.Errorf("exit code = %d, want 1: an interrupt is always 1\nstderr:\n%s", got.exit, got.stderr)
			}
			if len(got.sent) != 0 {
				t.Errorf("the run changed the cluster: %q", got.sent)
			}
		})
	}
}

// gateExit returns the exit code that follows from a gate alone: 4 when a
// check could not read, else 3 for a block, else 2 for any reason that is
// not a pass, else 0.
func gateExit(gate *apidoc.Gate) int {
	switch {
	case slices.ContainsFunc(gate.Checks, func(r apidoc.HealthResult) bool { return r.Outcome == apidoc.HealthUnreadable }):
		return exitcode.Incomplete
	case gate.Decision == apidoc.GateBlock:
		return exitcode.Blocked
	case len(gate.Reasons) > 0:
		return exitcode.NeedsAttention
	}
	return exitcode.OK
}

// setReady writes the Ready condition of a node that KWOK does not play.
func (c *cluster) setReady(ctx context.Context, name string, ready bool) error {
	n, err := c.client.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	cond := corev1.NodeCondition{Type: corev1.NodeReady, Status: corev1.ConditionFalse, Reason: "KubeletNotReady", LastTransitionTime: metav1.Now()}
	if ready {
		cond.Status, cond.Reason = corev1.ConditionTrue, "KubeletReady"
	}
	n.Status.Conditions = []corev1.NodeCondition{cond}
	_, err = c.client.CoreV1().Nodes().UpdateStatus(ctx, n, metav1.UpdateOptions{})
	return err
}

// TestKwokChaosNodeChurn runs the gate again and again while nodes of web
// join and leave, and while one of its nodes goes NotReady and Ready
// again. Each run sees another moment of the cluster. Each must end with
// one valid document, a gate that read everything, and the exit code that
// follows from its own gate.
func TestKwokChaosNodeChurn(t *testing.T) {
	c := connect(t)
	base(c)
	c.deploy("shop", web, 6, nil)
	c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(1)), 6)
	// A node with no kubelet: the test writes its Ready condition.
	nodes := c.client.CoreV1().Nodes()
	if _, err := nodes.Create(t.Context(), node(web, "web-flap"), metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the node web-flap: %v", err)
	}

	ctx, stop := context.WithCancel(t.Context())
	var churn sync.WaitGroup
	var joined, flapped int
	churn.Go(func() {
		for i := 0; ctx.Err() == nil; i++ {
			n := node(web, fmt.Sprintf("web-churn-%d", i))
			n.Annotations = map[string]string{annotationFake: "fake"}
			if _, err := nodes.Create(ctx, n, metav1.CreateOptions{}); err == nil {
				joined++
			}
			if i > 1 {
				// Two nodes of the churn are in the cluster at a time.
				_ = nodes.Delete(ctx, fmt.Sprintf("web-churn-%d", i-2), now)
			}
		}
	})
	churn.Go(func() {
		for ready := false; ctx.Err() == nil; ready = !ready {
			if err := c.setReady(ctx, "web-flap", ready); err == nil {
				flapped++
			}
		}
	})
	defer func() {
		stop()
		churn.Wait()
		t.Logf("%d nodes joined and web-flap changed %d times during the runs", joined, flapped)
	}()

	exits := map[int]int{}
	messages := map[string]int{}
	for range 25 {
		exit, got := plan(t, c.onKwok(t), "nodegroup", "update", web, "-c", clusterName, "--dry-run", "-o", "json")
		exits[exit]++
		for _, r := range got.Gate.Checks {
			if r.Outcome == apidoc.HealthUnreadable {
				t.Errorf("%s could not read: %s", r.Name, r.Message)
			}
		}
		messages[fmt.Sprintf("Nodes %s", result(t, got.Gate, "Nodes").Outcome)]++
		if want := gateExit(got.Gate); exit != want {
			t.Errorf("exit code %d, and the gate %s %q gives %d", exit, got.Gate.Decision, got.Gate.Reasons, want)
		}
	}
	t.Logf("exit codes of the 25 runs: %v; %v", exits, messages)
}
