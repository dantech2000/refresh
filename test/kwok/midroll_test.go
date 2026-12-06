//go:build kwokcheck

package kwok_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/cmd/cmdtest"
	"github.com/dantech2000/refresh/internal/cmdutil"
	"github.com/dantech2000/refresh/internal/cmdutil/cmdutiltest"
	"github.com/dantech2000/refresh/internal/fleet/fleettest"
)

// The tests of this file run a whole roll: "refresh nodegroup update web"
// with no --dry-run. AWS is the fake world, and Kubernetes is the KWOK
// cluster. The two do not know each other: the world moves its own nodes
// when it plays a roll, and nothing moves the nodes of KWOK. The bridge
// (midroll.play) does what EKS does to the Kubernetes side of a roll, and
// moves the clock of the world so that the AWS side keeps step.

const (
	// midrollStage is a quarter of the update of the world. The world
	// moves its roll one stage at each quarter, and only the bridge moves
	// the clock of the world.
	midrollStage = 5 * time.Minute
	// midrollFrameInterval is the least time between two frames of the
	// node panel that refresh appends to a stderr that is no terminal
	// (frameInterval of changecmd), on the clock of the command.
	midrollFrameInterval = 15 * time.Second
	// midrollReadyBound is more than the time that the NodesReady check
	// waits for a new node, on the clock of the command (nodesReadyBound
	// of health).
	midrollReadyBound = 3 * time.Minute
	// midrollKnown runs the subtests that reproduce a known problem of
	// refresh, when it is set. Without it they are skipped.
	midrollKnown = "REFRESH_KWOK_KNOWN"
	// labelZone is the zone label of a node.
	labelZone = "topology.kubernetes.io/zone"
	// midrollViewLost is in each notice that says that the node view of a
	// roll stopped.
	midrollViewLost = "the roll goes on without the node view"
)

// midrollClock is the clock of the command: the real clock, plus what the
// test moved it forward by. The timestamps of the API server are real, so
// the clock never runs behind them. A test moves it forward where refresh
// waits for its own clock and nothing else: the pause between two frames
// of the node panel, and the bound of the NodesReady check.
type midrollClock struct {
	mu   sync.Mutex
	skew time.Duration
	// leap is added to the clock at each pause of the command.
	leap time.Duration
}

func (c *midrollClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.skew)
}

// forward moves the clock forward by d.
func (c *midrollClock) forward(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.skew += d
}

// leapEachPause makes each pause of the command from now on move the clock
// forward by d.
func (c *midrollClock) leapEachPause(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.leap = d
}

// after is the pause of the command. It takes its real time, so the poll
// interval of the run is real.
func (c *midrollClock) after(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	c.skew += c.leap
	c.mu.Unlock()
	return time.After(d)
}

// midrollOutput is the stderr of the command. The test reads it while the
// command writes.
type midrollOutput struct {
	mu  sync.Mutex
	buf bytes.Buffer
	// writes has where each write starts, and when it came.
	writes []midrollWrite
}

type midrollWrite struct {
	at   int
	when time.Time
}

func (o *midrollOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.writes = append(o.writes, midrollWrite{at: o.buf.Len(), when: time.Now()})
	return o.buf.Write(p)
}

// written returns when the byte at offset at was written.
func (o *midrollOutput) written(at int) time.Time {
	o.mu.Lock()
	defer o.mu.Unlock()
	var when time.Time
	for _, w := range o.writes {
		if w.at > at {
			break
		}
		when = w.when
	}
	return when
}

func (o *midrollOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}

// midrollFrame is one frame of the node panel, as stderr holds it.
type midrollFrame struct {
	replaced, desired, newReady int
	// nodes are the rows of the node table, by node name.
	nodes map[string]midrollNode
	// events are the lines under "events", oldest first.
	events []string
	// at is where the frame starts in stderr.
	at int
}

// midrollNode is one row of the node table of a frame.
type midrollNode struct {
	// fresh is the OLD/NEW cell: true for new.
	fresh bool
	state string
}

func (f midrollFrame) String() string {
	names := make([]string, 0, len(f.nodes))
	for name, n := range f.nodes {
		age := "old"
		if n.fresh {
			age = "new"
		}
		names = append(names, fmt.Sprintf("%s %s %s", name, age, n.state))
	}
	slices.Sort(names)
	return fmt.Sprintf("%d/%d replaced, %d new ready; nodes %q; events %q", f.replaced, f.desired, f.newReady, names, f.events)
}

var midrollProgressLine = regexp.MustCompile(`(\d+)/(\d+) replaced, (\d+) new ready`)

// midrollFrames returns the frames of the node panel of web in stderr, in
// order. A frame is a header line, a progress line, the node table, and
// the events, up to the blank line after them.
func midrollFrames(stderr string) []midrollFrame {
	var frames []midrollFrame
	lines := strings.Split(stderr, "\n")
	offset := 0
	for i := range lines {
		start := offset
		offset += len(lines[i]) + 1
		if !strings.Contains(lines[i], "rolling "+web) || i+1 >= len(lines) {
			continue
		}
		m := midrollProgressLine.FindStringSubmatch(lines[i+1])
		if m == nil {
			continue
		}
		f := midrollFrame{nodes: map[string]midrollNode{}, at: start}
		f.replaced, _ = strconv.Atoi(m[1])
		f.desired, _ = strconv.Atoi(m[2])
		f.newReady, _ = strconv.Atoi(m[3])
		section, complete := "", false
		j := i + 2
		for ; j < len(lines) && !complete; j++ {
			line := strings.TrimSpace(lines[j])
			fields := strings.Fields(line)
			switch {
			case line == "":
				complete = section == "events"
			case line == "events":
				section = "events"
			case section == "events":
				f.events = append(f.events, line)
			case slices.Contains(fields, "NODE"):
				section = "nodes"
			case section == "nodes":
				// The row is a mark, the name, old or new, and the state.
				k := slices.IndexFunc(fields, func(s string) bool { return s == "old" || s == "new" })
				if k >= 1 {
					f.nodes[fields[k-1]] = midrollNode{fresh: fields[k] == "new", state: strings.Join(fields[k+1:], " ")}
				}
			}
		}
		if complete {
			frames = append(frames, f)
		}
	}
	return frames
}

// midrollHooks are what a test does between the steps of the bridge. Each
// runs on the goroutine of the test, and the bridge waits for it. A nil
// hook does nothing.
type midrollHooks struct {
	// started: EKS accepted the update. Nothing has moved yet.
	started func()
	// joined: the new nodes are in the cluster.
	joined func()
	// cordoned: the old nodes are cordoned. No pod was evicted yet.
	cordoned func()
	// draining: the eviction API took the first pod. The drain goes on
	// after the hook.
	draining func()
	// removed: the old nodes hold no pod and are deleted.
	removed func()
	// ending: everything moved. The update of the world ends after the
	// hook.
	ending func()
}

// midroll is one roll of web: the command, the fake AWS, and the bridge
// that plays the Kubernetes side of the roll in KWOK.
type midroll struct {
	t      *testing.T
	c      *cluster
	fake   *cmdtest.Fake
	clock  *midrollClock
	stderr *midrollOutput
	// old are the nodes of web before the roll. fresh are the nodes that
	// join. lost are the ones of fresh whose kubelet never reports: KWOK
	// does not play them. prepare, when set, changes a new node before it
	// is created.
	old, fresh, lost []string
	prepare          func(n *corev1.Node)
	on               midrollHooks

	// What the bridge did. evicted and refused count the answers of the
	// eviction API. stalled says that the drain could not end, and that
	// the bridge failed the update of the world for it.
	evicted, refused int
	stalled          bool
	updateID         string
}

// midroll returns a roll of web on the cluster as it is now. With a proxy,
// the command reaches the API server through it, and the bridge does not.
//
// The world gets the nodes of web by name, with no pod and no budget: the
// roll of the world then knows which nodes it drains, and the bridge can
// tell it what blocks them (see stall).
func (c *cluster) midroll(t *testing.T, p *proxy) *midroll {
	t.Helper()
	endpoint, kubeconfig := c.server, c.kubeconfig
	if p != nil {
		endpoint, kubeconfig = p.url(), c.kubeconfigVia(t, p)
	}
	m := &midroll{t: t, c: c, clock: &midrollClock{}, stderr: &midrollOutput{}, fresh: []string{"web-3", "web-4"}}
	nodes, err := c.client.CoreV1().Nodes().List(t.Context(), metav1.ListOptions{LabelSelector: labelNodegroup + "=" + web})
	if err != nil {
		t.Fatalf("listing the nodes of %s: %v", web, err)
	}
	world := newWorld(endpoint)
	world.Edit(func(s *fleettest.State) {
		s.DefaultUpdate = fleettest.UpdateScript{After: 4 * midrollStage}
		prod := s.Cluster(region, clusterName)
		for _, n := range nodes.Items {
			m.old = append(m.old, n.Name)
			prod.Nodes = append(prod.Nodes, &fleettest.Node{Name: n.Name, Nodegroup: web, ImageID: n.Labels[labelImage]})
		}
	})
	m.fake = cmdtest.NewFake(t, world, region)
	t.Setenv("KUBECONFIG", kubeconfig)
	m.fake.Factory.Now = m.clock.now
	m.fake.Factory.After = m.clock.after
	m.fake.Factory.IOStreams.ErrOut = m.stderr
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("stderr of the run:\n%s", m.stderr)
		}
	})
	return m
}

// midrollResult is how a run ended.
type midrollResult struct {
	exit   int
	err    error
	stdout []byte
	stderr string
	// rolls counts the UpdateNodegroupVersion requests.
	rolls int
	took  time.Duration
}

// roll runs args, a real roll of web, and plays the Kubernetes side of the
// roll while the command waits. limit bounds the run. A run that does not
// end by itself fails the test.
func (m *midroll) roll(limit time.Duration, args ...string) midrollResult {
	m.t.Helper()
	ctx, cancel := context.WithTimeout(m.t.Context(), limit)
	defer cancel()
	var (
		runErr error
		ended  = make(chan struct{})
	)
	start := time.Now()
	go func() {
		defer close(ended)
		runErr = m.fake.Run(ctx, args...)
	}()
	// A bridge that fails the test leaves the run behind. It ends here.
	m.t.Cleanup(func() {
		cancel()
		<-ended
	})
	m.play(ctx, ended)
	<-ended
	res := midrollResult{
		exit: cmdutil.ExitCode(runErr), err: runErr, stdout: m.fake.Out.Bytes(), stderr: m.stderr.String(),
		rolls: m.fake.Count(fleettest.EKSUpdateNodegroupVersion), took: time.Since(start),
	}
	if ctx.Err() != nil {
		m.t.Errorf("%v did not end within %s", args, limit)
	}
	return res
}

// call runs a hook.
func (m *midroll) call(hook func()) {
	m.t.Helper()
	if hook != nil {
		hook()
	}
}

// play is the bridge. It waits for the update of web in the world, and
// then does to KWOK what EKS does to the nodes of a managed nodegroup,
// in the four stages of the roll of the world (fleettest.RollScript):
//
//  1. New nodes join, one for each old node.
//  2. The old nodes are cordoned.
//  3. Their pods are evicted through the eviction API, so the budgets pace
//     the drain. A drain that no retry can end fails the update: see stall.
//  4. The old nodes are deleted.
//
// After each stage it moves the clock of the world by a quarter of the
// update, so the instances and the status of the update keep step with
// the nodes. Nothing else moves that clock: the update ends when the
// bridge is done, and the command waits for it at its poll interval.
func (m *midroll) play(ctx context.Context, ended <-chan struct{}) {
	m.t.Helper()
	c, world := m.c, m.fake.World
	m.awaitUpdate(ctx, ended)
	m.call(m.on.started)

	m.join()
	m.call(m.on.joined)
	world.Advance(midrollStage)

	c.cordon(m.old...)
	m.call(m.on.cordoned)
	// The first eviction that the API takes, and then the rest.
	stalled := m.drainUntil("the eviction API to take a pod of "+web, func(left int) bool { return left == 0 || m.evicted > 0 })
	if !stalled {
		m.call(m.on.draining)
		stalled = m.drainUntil(fmt.Sprintf("the pods of %q to go", m.old), func(left int) bool { return left == 0 })
	}
	if stalled {
		m.stall()
		return
	}
	world.Advance(midrollStage)

	for _, name := range m.old {
		if err := c.client.CoreV1().Nodes().Delete(m.t.Context(), name, now); err != nil {
			m.t.Fatalf("deleting the node %s: %v", name, err)
		}
	}
	c.eventually(fmt.Sprintf("the nodes %q to go", m.old), func(ctx context.Context) (bool, error) {
		left, err := c.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: labelNodegroup + "=" + web})
		if err != nil {
			return false, err
		}
		return !slices.ContainsFunc(left.Items, func(n corev1.Node) bool { return slices.Contains(m.old, n.Name) }), nil
	})
	m.call(m.on.removed)
	world.Advance(midrollStage)

	m.call(m.on.ending)
	world.Advance(midrollStage)
	if status := m.updateStatus(); status != fleettest.UpdateSuccessful {
		m.t.Errorf("the update of the world is %s after the roll, want Successful", status)
	}
}

// awaitUpdate returns when the world has an update of web in progress: the
// command sent UpdateNodegroupVersion. It fails the test when the run ends
// first.
func (m *midroll) awaitUpdate(ctx context.Context, ended <-chan struct{}) {
	m.t.Helper()
	world := m.fake.World
	for {
		changed := world.Changes()
		world.View(func(s *fleettest.State) {
			for _, u := range s.Cluster(region, clusterName).Updates {
				if u.Nodegroup == web && u.Status == fleettest.UpdateInProgress {
					m.updateID = u.ID
				}
			}
		})
		if m.updateID != "" {
			return
		}
		select {
		case <-changed:
		case <-ended:
			m.t.Fatalf("the run ended and started no update of %s\nstdout:\n%s", web, m.fake.Out)
		case <-ctx.Done():
			m.t.Fatalf("no update of %s started: %v", web, ctx.Err())
		}
	}
}

// updateStatus returns the status of the update of the roll in the world.
func (m *midroll) updateStatus() fleettest.UpdateStatus {
	var status fleettest.UpdateStatus
	m.fake.World.View(func(s *fleettest.State) {
		for _, u := range s.Cluster(region, clusterName).Updates {
			if u.ID == m.updateID {
				status = u.Status
			}
		}
	})
	return status
}

// join adds the new nodes, with the image of the roll. KWOK plays their
// kubelets, and join returns when they are Ready. A lost node has no
// kubelet. It is created with a Ready condition that is False and with the
// taint that goes with it, so the scheduler never gives it a pod: a pod
// there would never run, and its budget would never have room again.
func (m *midroll) join() {
	m.t.Helper()
	nodes := m.c.client.CoreV1().Nodes()
	var played []string
	for _, name := range m.fresh {
		n := node(web, name)
		n.Labels[labelImage] = fleettest.LatestImage("1.32")
		if slices.Contains(m.lost, name) {
			n.Spec.Taints = []corev1.Taint{{Key: corev1.TaintNodeNotReady, Effect: corev1.TaintEffectNoSchedule}}
			n.Status.Conditions = []corev1.NodeCondition{{
				Type: corev1.NodeReady, Status: corev1.ConditionFalse, Reason: "KubeletNotReady",
				Message: "container runtime network not ready", LastTransitionTime: metav1.Now(),
			}}
		} else {
			n.Annotations = map[string]string{annotationFake: "fake"}
			played = append(played, name)
		}
		if m.prepare != nil {
			m.prepare(n)
		}
		if _, err := nodes.Create(m.t.Context(), n, metav1.CreateOptions{}); err != nil {
			m.t.Fatalf("creating the node %s: %v", name, err)
		}
	}
	m.c.eventually(fmt.Sprintf("the nodes %q to be Ready", played), func(ctx context.Context) (bool, error) {
		for _, name := range played {
			n, err := nodes.Get(ctx, name, metav1.GetOptions{})
			if err != nil || !nodeReady(n) {
				return false, err
			}
		}
		return true, nil
	})
	for _, name := range m.lost {
		n, err := nodes.Get(m.t.Context(), name, metav1.GetOptions{})
		if err != nil || nodeReady(n) || len(n.Spec.Taints) == 0 {
			m.t.Fatalf("the node %s is not a tainted node that is not Ready: %v, %+v", name, err, n)
		}
	}
}

// drainUntil asks the eviction API to evict the pods of the old nodes,
// again and again, until enough holds for the pods that are left. It
// reports true when the drain stalled instead: see shut.
func (m *midroll) drainUntil(what string, enough func(left int) bool) (stalled bool) {
	m.t.Helper()
	m.c.eventually(what, func(ctx context.Context) (bool, error) {
		left, accepted, refused, err := m.evictRound(ctx)
		if err != nil {
			return false, err
		}
		m.evicted += accepted
		m.refused += len(refused)
		if enough(left) {
			return true, nil
		}
		if accepted > 0 || len(refused) == 0 {
			return false, nil
		}
		shut, err := m.shut(ctx, refused)
		stalled = shut
		return shut, err
	})
	return stalled
}

// evictRound asks the eviction API once for each pod of the old nodes. It
// returns how many pods the nodes held, how many of them the API took, and
// the ones that it refused.
//
// The request has no retry of the client: the API server answers a refusal
// with "try again in 10 seconds", and the client would.
func (m *midroll) evictRound(ctx context.Context) (left, accepted int, refused []corev1.Pod, err error) {
	client := m.c.client
	for _, name := range m.old {
		pods, err := client.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + name})
		if err != nil {
			return 0, 0, nil, err
		}
		for _, pod := range pods.Items {
			left++
			if pod.DeletionTimestamp != nil {
				continue
			}
			err := client.CoreV1().RESTClient().Post().Namespace(pod.Namespace).Resource("pods").Name(pod.Name).SubResource("eviction").
				Body(&policyv1.Eviction{
					TypeMeta:   metav1.TypeMeta{APIVersion: "policy/v1", Kind: "Eviction"},
					ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name},
				}).MaxRetries(0).Do(ctx).Error()
			switch {
			case err == nil:
				accepted++
			case apierrors.IsNotFound(err):
			// 429 is a budget that allows no disruption, and 500 a pod that
			// more than one budget selects.
			case apierrors.IsTooManyRequests(err), apierrors.IsInternalError(err):
				refused = append(refused, pod)
			default:
				return 0, 0, nil, fmt.Errorf("evicting %s/%s: %w", pod.Namespace, pod.Name, err)
			}
		}
	}
	return left, accepted, refused, nil
}

// shut reports whether no retry can evict the refused pods: the budget of
// each one is settled and has no room. EKS finds that out with 15 minutes
// of retries. The bridge reads it from the status of the budget:
//
//   - its controller has seen its last change,
//   - it allows no disruption,
//   - no eviction waits for its controller, and
//   - every pod that it expects is healthy, so no replacement is on its
//     way that would give it room.
//
// A pod that more than one budget selects cannot be evicted at all.
func (m *midroll) shut(ctx context.Context, refused []corev1.Pod) (bool, error) {
	budgets, err := m.c.client.PolicyV1().PodDisruptionBudgets("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, err
	}
	for _, pod := range refused {
		var over []policyv1.PodDisruptionBudget
		for _, b := range budgets.Items {
			selector, err := metav1.LabelSelectorAsSelector(b.Spec.Selector)
			if err != nil {
				return false, err
			}
			if b.Namespace == pod.Namespace && b.Spec.Selector != nil && selector.Matches(labels.Set(pod.Labels)) {
				over = append(over, b)
			}
		}
		switch len(over) {
		case 0:
			// The budget went between the eviction and the list.
			return false, nil
		case 1:
			s := over[0].Status
			if s.ObservedGeneration != over[0].Generation || s.DisruptionsAllowed > 0 || len(s.DisruptedPods) > 0 || s.CurrentHealthy < s.ExpectedPods {
				return false, nil
			}
		}
	}
	return true, nil
}

// stall ends a roll whose drain cannot end, as EKS does when its retries
// run out. The world decides that itself, from its own pods and budgets
// (fleettest.RollScript). So the bridge gives the world the pods that the
// old nodes still hold, and every budget with its status, and then moves
// the clock to the end of the update. The world finds the budget that
// blocks the drain, and fails the update with PodEvictionFailure.
func (m *midroll) stall() {
	m.t.Helper()
	ctx, client := m.t.Context(), m.c.client
	var pods []*fleettest.Pod
	for _, name := range m.old {
		list, err := client.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + name})
		if err != nil {
			m.t.Fatalf("listing the pods of %s: %v", name, err)
		}
		for _, p := range list.Items {
			pods = append(pods, &fleettest.Pod{
				Namespace: p.Namespace, Name: p.Name, Node: p.Spec.NodeName, Labels: p.Labels,
				Phase: string(p.Status.Phase), NotReady: p.Status.Phase == corev1.PodRunning && !podReady(&p), Deleting: p.DeletionTimestamp != nil,
			})
		}
	}
	budgets, err := client.PolicyV1().PodDisruptionBudgets("").List(ctx, metav1.ListOptions{})
	if err != nil {
		m.t.Fatalf("listing the budgets: %v", err)
	}
	m.fake.World.Edit(func(s *fleettest.State) {
		prod := s.Cluster(region, clusterName)
		prod.Pods = pods
		for _, b := range budgets.Items {
			prod.PDBs = append(prod.PDBs, copyBudget(b))
		}
	})
	m.stalled = true
	m.fake.World.Advance(4 * midrollStage)
	if status := m.updateStatus(); status != fleettest.UpdateFailed {
		m.t.Errorf("the update of the world is %s after a drain that stalled, want Failed", status)
	}
}

// frame returns when the last frame of the node panel in stderr shows the
// step, and returns that frame. refresh appends a frame only when the
// panel changed and midrollFrameInterval passed on its clock, so the wait
// moves that clock. The bridge holds the cluster still meanwhile.
func (m *midroll) frame(step string, shows func(midrollFrame) bool) midrollFrame {
	m.t.Helper()
	var got midrollFrame
	m.c.eventually("a frame of the node panel in which "+step, func(context.Context) (bool, error) {
		frames := midrollFrames(m.stderr.String())
		if n := len(frames); n > 0 && shows(frames[n-1]) {
			got = frames[n-1]
			return true, nil
		}
		m.clock.forward(midrollFrameInterval)
		return false, nil
	})
	return got
}

// await returns when stderr holds text. It fails the test at limit.
func (m *midroll) await(text string, limit time.Duration) {
	m.t.Helper()
	err := wait.PollUntilContextTimeout(m.t.Context(), 50*time.Millisecond, limit, true, func(context.Context) (bool, error) {
		return strings.Contains(m.stderr.String(), text), nil
	})
	if err != nil {
		m.t.Fatalf("stderr did not come to hold %q within %s: %v", text, limit, err)
	}
}

// webNodes returns the names of the nodes of web in KWOK, sorted.
func (m *midroll) webNodes() []string {
	m.t.Helper()
	list, err := m.c.client.CoreV1().Nodes().List(m.t.Context(), metav1.ListOptions{LabelSelector: labelNodegroup + "=" + web})
	if err != nil {
		m.t.Fatalf("listing the nodes of %s: %v", web, err)
	}
	var names []string
	for _, n := range list.Items {
		names = append(names, n.Name)
	}
	slices.Sort(names)
	return names
}

// midrollBase gives the cluster what every roll starts from: two Ready
// nodes in each nodegroup, two system pods on api, which no roll of web
// drains, and the deployment shop with four pods on web.
func midrollBase(c *cluster) {
	c.addNodes(web, "web-1", "web-2")
	c.addNodes(api, "api-1", "api-2")
	c.addSystemPods("dns", api, 2, true)
	c.deploy("shop", web, 4, nil)
}

// midrollArgs is the roll of web with a poll every 200 milliseconds and no
// limit on the wait: the test bounds the run.
func midrollArgs(more ...string) []string {
	return append([]string{"nodegroup", "update", web, "-c", clusterName, "--yes", "--poll-interval", "200ms", "--wait-timeout", "0"}, more...)
}

// midrollDoc returns the document of a run with -o json. The schema of a
// run must accept it.
func midrollDoc(t *testing.T, res midrollResult) apidoc.Run {
	t.Helper()
	var doc apidoc.Run
	if err := json.Unmarshal(res.stdout, &doc); err != nil {
		t.Fatalf("stdout is not one run document: %v (the run: %v)\n%s", err, res.err, res.stdout)
	}
	cmdutiltest.ValidateJSON(t, apidoc.KindRun, res.stdout)
	if len(doc.Clusters) != 1 || len(doc.Clusters[0].Results) != 1 {
		t.Fatalf("the document has not one cluster with one step:\n%s", res.stdout)
	}
	return doc
}

// midrollCheck returns the check name of the verification of a run.
func midrollCheck(t *testing.T, doc apidoc.Run, name string) apidoc.HealthResult {
	t.Helper()
	checks := doc.Clusters[0].Verification
	i := slices.IndexFunc(checks, func(r apidoc.HealthResult) bool { return r.Name == name })
	if i < 0 {
		t.Fatalf("the verification has no check %s: %+v", name, checks)
	}
	return checks[i]
}

// midrollSee logs what the user of the run sees.
func midrollSee(t *testing.T, res midrollResult) {
	t.Helper()
	t.Logf("exit code %d in %s; the error of the run: %v\nstderr:\n%s", res.exit, res.took.Round(100*time.Millisecond), res.err, res.stderr)
}

// midrollLastFrame checks the last frame of the node panel of a roll that
// ended: its nodes are the nodes of web in KWOK, and its events tell the
// roll of each old node, in its order.
func midrollLastFrame(t *testing.T, m *midroll, res midrollResult) {
	t.Helper()
	frames := midrollFrames(res.stderr)
	if len(frames) == 0 {
		t.Fatalf("stderr has no frame of the node panel")
	}
	last := frames[len(frames)-1]
	var shown []string
	for name := range last.nodes {
		shown = append(shown, name)
	}
	slices.Sort(shown)
	if diff := cmp.Diff(m.webNodes(), shown); diff != "" {
		t.Errorf("the nodes of the last frame are not the nodes of %s in KWOK (-KWOK +frame):\n%s", web, diff)
	}
	for _, name := range m.old {
		drained := slices.IndexFunc(last.events, func(e string) bool { return strings.Contains(e, name) && strings.Contains(e, "cordoned, draining") })
		gone := slices.IndexFunc(last.events, func(e string) bool { return strings.Contains(e, name) && strings.Contains(e, "drained and terminated") })
		if drained < 0 || gone < drained {
			t.Errorf("the events of the last frame do not say that %s drained and then went: %q", name, last.events)
		}
	}
}

// TestKwokMidRollPanel runs a whole roll of web with nothing in its way,
// with the node panel. A budget lets one pod of four go at a time, so the
// eviction API paces the drain. At each step of the bridge, the last frame
// of the panel must come to show the nodes as KWOK has them.
func TestKwokMidRollPanel(t *testing.T) {
	c := connect(t)
	midrollBase(c)
	c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(1)), 4)
	m := c.midroll(t, nil)
	state := func(f midrollFrame, prefix string, names ...string) bool {
		return !slices.ContainsFunc(names, func(name string) bool { return !strings.HasPrefix(f.nodes[name].state, prefix) })
	}
	m.on = midrollHooks{
		started: func() {
			f := m.frame("the two old nodes are Ready", func(f midrollFrame) bool { return len(f.nodes) == 2 && state(f, "Ready", m.old...) })
			if f.replaced != 0 || f.desired != 2 || f.newReady != 0 || f.nodes["web-1"].fresh || f.nodes["web-2"].fresh {
				t.Errorf("the first frame: %s, want 0/2 replaced and two old nodes", f)
			}
		},
		joined: func() {
			f := m.frame("the two new nodes are Ready", func(f midrollFrame) bool { return f.newReady == 2 })
			if len(f.nodes) != 4 || !f.nodes["web-3"].fresh || !f.nodes["web-4"].fresh || f.nodes["web-1"].fresh || !state(f, "Ready", "web-1", "web-2", "web-3", "web-4") {
				t.Errorf("the frame after the new nodes joined: %s, want four Ready nodes, two of them new", f)
			}
		},
		cordoned: func() {
			f := m.frame("the old nodes drain", func(f midrollFrame) bool { return state(f, "draining", m.old...) })
			if f.replaced != 0 || !state(f, "Ready", m.fresh...) {
				t.Errorf("the frame after the cordon: %s, want 0/2 replaced and the new nodes Ready", f)
			}
		},
		removed: func() {
			f := m.frame("the old nodes are gone", func(f midrollFrame) bool { return len(f.nodes) == 2 && f.replaced == 2 })
			if f.newReady != 2 || !state(f, "Ready", m.fresh...) {
				t.Errorf("the frame after the old nodes went: %s, want 2/2 replaced and two new Ready nodes", f)
			}
		},
	}
	res := m.roll(3*time.Minute, midrollArgs("--live")...)
	midrollSee(t, res)
	t.Logf("stdout:\n%s", res.stdout)
	t.Logf("the eviction API took %d pods and refused %d requests on the way", m.evicted, m.refused)
	if res.exit != cmdutil.ExitOK || res.rolls != 1 {
		t.Errorf("exit code %d and %d UpdateNodegroupVersion requests, want 0 and 1", res.exit, res.rolls)
	}
	if m.evicted != 4 {
		t.Errorf("the eviction API took %d pods, want the 4 of the deployment", m.evicted)
	}
	midrollLastFrame(t, m, res)
	if strings.Contains(res.stderr, midrollViewLost) {
		t.Errorf("the node view stopped during a roll with no fault")
	}
	m.c.waitRunning(c.namespace, map[string]string{"app": "shop"}, 4)
}

// TestKwokMidRollDocument runs the same clean roll with -o json, and reads
// the document of the run.
func TestKwokMidRollDocument(t *testing.T) {
	c := connect(t)
	midrollBase(c)
	c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(1)), 4)
	m := c.midroll(t, nil)
	res := m.roll(3*time.Minute, midrollArgs("-o", "json")...)
	midrollSee(t, res)
	if res.exit != cmdutil.ExitOK || res.rolls != 1 {
		t.Errorf("exit code %d and %d UpdateNodegroupVersion requests, want 0 and 1", res.exit, res.rolls)
	}
	doc := midrollDoc(t, res)
	step := doc.Clusters[0].Results[0]
	if doc.Status != apidoc.RunSucceeded || step.Status != apidoc.StepSucceeded || step.UpdateID != m.updateID {
		t.Errorf("the run is %s and the step %s of the update %q, want Succeeded, Succeeded, and %q", doc.Status, step.Status, step.UpdateID, m.updateID)
	}
	want := map[string]string{"NodegroupActive": "web ACTIVE", "NodesReady": "2 new nodes ready", "NewPendingPods": "no new Pending pods"}
	for name, message := range want {
		if got := midrollCheck(t, doc, name); got.Outcome != apidoc.HealthPass || got.Message != message {
			t.Errorf("%s = %s %q, want Pass %q", name, got.Outcome, got.Message, message)
		}
	}
	if len(doc.Failures) != 0 {
		t.Errorf("the run has failures: %+v", doc.Failures)
	}
	if frames := midrollFrames(res.stderr); len(frames) != 0 {
		t.Errorf("a run with -o json drew %d frames of the node panel", len(frames))
	}
	// The AWS side kept step: the nodegroup runs the new release.
	m.fake.World.View(func(s *fleettest.State) {
		if ng := s.Cluster(region, clusterName).Nodegroup(web); ng.ReleaseVersion != fleettest.LatestRelease("1.32") || ng.Status != fleettest.StatusActive {
			t.Errorf("the nodegroup of the world is %s on the release %s after the roll", ng.Status, ng.ReleaseVersion)
		}
	})
}

// TestKwokMidRollLateBudget is the gap between the gate and the drain. The
// gate reads the budgets once, before the roll. Here a budget that lets no
// pod go appears after EKS accepted the update. The eviction API then
// refuses every pod, the drain stalls, and the update ends Failed with
// PodEvictionFailure. refresh must report the roll as failed and name the
// cause. It must not verify, and it must send one request.
func TestKwokMidRollLateBudget(t *testing.T) {
	c := connect(t)
	midrollBase(c)
	m := c.midroll(t, nil)
	m.on.started = func() {
		c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(0)), 4)
	}
	res := m.roll(3*time.Minute, midrollArgs("-o", "json")...)
	midrollSee(t, res)
	t.Logf("the eviction API took %d pods and refused %d requests", m.evicted, m.refused)
	if !m.stalled || m.evicted != 0 || m.refused == 0 {
		t.Fatalf("the drain did not stall on the budget: stalled %v, %d evicted, %d refused", m.stalled, m.evicted, m.refused)
	}
	if res.exit != cmdutil.ExitFailure || res.rolls != 1 {
		t.Errorf("exit code %d and %d UpdateNodegroupVersion requests, want 1 and 1", res.exit, res.rolls)
	}
	doc := midrollDoc(t, res)
	step := doc.Clusters[0].Results[0]
	if doc.Status != apidoc.RunFailed || step.Status != apidoc.StepFailed {
		t.Errorf("the run is %s and the step %s, want Failed and Failed", doc.Status, step.Status)
	}
	const cause = "PodEvictionFailure: Reached max retries while trying to evict pods from nodes in node group web (web-1, web-2)"
	if step.Failure == nil || !strings.Contains(step.Failure.Error, cause) || step.Failure.UpdateID != m.updateID {
		t.Errorf("the failure of the step does not name the cause and the update %s: %+v", m.updateID, step.Failure)
	}
	if res.err == nil || !strings.Contains(res.err.Error(), cause) {
		t.Errorf("the error of the run does not name the cause: %v", res.err)
	}
	if !strings.Contains(res.stderr, "PodEvictionFailure") {
		t.Errorf("stderr does not name PodEvictionFailure")
	}
	if got := doc.Clusters[0].Verification; len(got) != 0 {
		t.Errorf("a roll that failed was verified: %+v", got)
	}
	// The cluster is as EKS leaves it: the old nodes are cordoned and
	// still hold the pods.
	if got := m.webNodes(); !slices.Equal(got, []string{"web-1", "web-2", "web-3", "web-4"}) {
		t.Errorf("the nodes of %s after the roll failed: %q", web, got)
	}
	m.c.waitRunning(c.namespace, map[string]string{"app": "shop"}, 4)
}

// midrollDeploy creates a deployment in the namespace of the test whose
// pods need a node with the labels of selector. It does not wait for the
// pods.
func midrollDeploy(c *cluster, name string, replicas int32, selector map[string]string) {
	c.t.Helper()
	labelSelector, template := workload(name, web)
	template.Spec.NodeSelector = selector
	_, err := c.client.AppsV1().Deployments(c.namespace).Create(c.t.Context(), &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labelSelector.MatchLabels},
		Spec:       appsv1.DeploymentSpec{Replicas: &replicas, Selector: labelSelector, Template: template},
	}, metav1.CreateOptions{})
	if err != nil {
		c.t.Fatalf("creating the deployment %s: %v", name, err)
	}
}

// midrollUnschedulable returns when the scheduler has refused count pods
// with the label app=name, and no other pod has it. It returns their keys,
// as namespace/name, sorted.
func midrollUnschedulable(c *cluster, name string, count int) []string {
	c.t.Helper()
	var keys []string
	c.eventually(fmt.Sprintf("the scheduler to refuse the %d pods of %s", count, name), func(ctx context.Context) (bool, error) {
		pods, err := c.pods(ctx, c.namespace, map[string]string{"app": name})
		if err != nil || len(pods) != count {
			return false, err
		}
		keys = nil
		for i := range pods {
			if pods[i].Status.Phase != corev1.PodPending || !slices.ContainsFunc(pods[i].Status.Conditions, func(cond corev1.PodCondition) bool {
				return cond.Type == corev1.PodScheduled && cond.Reason == corev1.PodReasonUnschedulable
			}) {
				return false, nil
			}
			keys = append(keys, pods[i].Namespace+"/"+pods[i].Name)
		}
		slices.Sort(keys)
		return true, nil
	})
	return keys
}

// midrollWant is what a check of the verification must say.
type midrollWant struct {
	outcome  apidoc.HealthOutcome
	message  string
	findings []string
}

// midrollVerified compares the verification of a run with wants. A check
// that wants does not name must pass. The user must read each finding on
// stderr and in the error of the run.
func midrollVerified(t *testing.T, res midrollResult, doc apidoc.Run, wants map[string]midrollWant) {
	t.Helper()
	for _, got := range doc.Clusters[0].Verification {
		w, named := wants[got.Name]
		if !named {
			if got.Outcome != apidoc.HealthPass {
				t.Errorf("%s = %s %q, want Pass", got.Name, got.Outcome, got.Message)
			}
			continue
		}
		if got.Outcome != w.outcome || got.Message != w.message || !slices.Equal(got.Findings, w.findings) {
			t.Errorf("%s = %s %q %q, want %s %q %q", got.Name, got.Outcome, got.Message, got.Findings, w.outcome, w.message, w.findings)
		}
		if !strings.Contains(res.stderr, w.message) || res.err == nil || !strings.Contains(res.err.Error(), w.message) {
			t.Errorf("stderr or the error of the run does not say %q", w.message)
		}
	}
}

// TestKwokMidRollVerify runs whole rolls that end Successful in EKS and
// leave the cluster in a state that the verification after the roll must
// name, or must not name. The checks read the real API server.
func TestKwokMidRollVerify(t *testing.T) {
	tests := []struct {
		name string
		// known names a problem of refresh that the scenario reproduces.
		// The subtest is skipped unless midrollKnown is set.
		known string
		// build adds to the base before the roll, and sets the hooks. It
		// returns what the checks must say, for a call after the run: a
		// hook may fill it. A check that it does not name must pass.
		build func(c *cluster, m *midroll) func() map[string]midrollWant
		exit  int
		run   apidoc.RunStatus
	}{
		{
			// The pods of pinned need a node in the zone of the old nodes,
			// as a pod with a volume of that zone does. The new nodes are
			// in another zone, so the scheduler cannot place the pods that
			// the drain evicted.
			name: "pods that ran before the roll are Pending after it",
			build: func(c *cluster, m *midroll) func() map[string]midrollWant {
				for _, name := range []string{"web-1", "web-2"} {
					patch := []byte(`{"metadata":{"labels":{"` + labelZone + `":"us-east-1a"}}}`)
					if _, err := c.client.CoreV1().Nodes().Patch(c.t.Context(), name, types.StrategicMergePatchType, patch, metav1.PatchOptions{}); err != nil {
						c.t.Fatalf("labelling the node %s: %v", name, err)
					}
				}
				midrollDeploy(c, "pinned", 2, map[string]string{labelNodegroup: web, labelZone: "us-east-1a"})
				c.waitRunning(c.namespace, map[string]string{"app": "pinned"}, 2)
				m.prepare = func(n *corev1.Node) { n.Labels[labelZone] = "us-east-1b" }
				w := midrollWant{outcome: apidoc.HealthFail}
				m.on.ending = func() {
					w.findings = midrollUnschedulable(c, "pinned", 2)
					w.message = fmt.Sprintf("2 pods newly Pending after the roll and stuck: %s (Unschedulable), %s (Unschedulable)", w.findings[0], w.findings[1])
				}
				return func() map[string]midrollWant { return map[string]midrollWant{"NewPendingPods": w} }
			},
			exit: cmdutil.ExitVerifyFailed,
			run:  apidoc.RunVerifyFailed,
		},
		{
			// The kubelet of one new node never reports. The check waits
			// for it on the clock of the command, which the test moves.
			name: "a new node is not Ready",
			build: func(_ *cluster, m *midroll) func() map[string]midrollWant {
				m.lost = []string{"web-4"}
				m.on.ending = func() { m.clock.leapEachPause(midrollReadyBound) }
				return func() map[string]midrollWant {
					return map[string]midrollWant{"NodesReady": {apidoc.HealthFail, "1 of 2 new nodes not ready after the roll: web-4", []string{"web-4"}}}
				}
			},
			exit: cmdutil.ExitVerifyFailed,
			run:  apidoc.RunVerifyFailed,
		},
		{
			// These pods were Pending before the roll, and no node of the
			// roll could ever take them.
			name: "pods that were Pending before the roll",
			build: func(c *cluster, _ *midroll) func() map[string]midrollWant {
				midrollDeploy(c, "orphan", 2, map[string]string{labelNodegroup: "no-such-nodegroup"})
				midrollUnschedulable(c, "orphan", 2)
				return nil
			},
			exit: cmdutil.ExitOK,
			run:  apidoc.RunSucceeded,
		},
		{
			// A system pod on a new node runs and is not ready, as the pod
			// of a daemon set that cannot start on the new AMI. The gate
			// before a roll counts such a pod (the Workloads check).
			name:  "a system pod on a new node is not ready",
			known: "the verification after a roll has no check of the system pods: a system pod that is not ready on a new node ends the run with exit code 0",
			build: func(c *cluster, m *midroll) func() map[string]midrollWant {
				m.on.ending = func() {
					c.addSystemPods("agent", web, 1, true)
					midrollUnready(c, metav1.NamespaceSystem, map[string]string{"group": "agent"})
				}
				return nil
			},
			exit: cmdutil.ExitVerifyFailed,
			run:  apidoc.RunVerifyFailed,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.known != "" && os.Getenv(midrollKnown) == "" {
				t.Skip("known: " + tt.known)
			}
			c := connect(t)
			midrollBase(c)
			c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(1)), 4)
			m := c.midroll(t, nil)
			wanted := tt.build(c, m)
			res := m.roll(3*time.Minute, midrollArgs("-o", "json")...)
			midrollSee(t, res)
			if res.exit != tt.exit || res.rolls != 1 {
				t.Errorf("exit code %d and %d UpdateNodegroupVersion requests, want %d and 1", res.exit, res.rolls, tt.exit)
			}
			doc := midrollDoc(t, res)
			if step := doc.Clusters[0].Results[0]; doc.Status != tt.run || step.Status != apidoc.StepSucceeded {
				t.Errorf("the run is %s and the step %s, want %s and Succeeded", doc.Status, step.Status, tt.run)
			}
			var wants map[string]midrollWant
			if wanted != nil {
				wants = wanted()
			}
			midrollVerified(t, res, doc, wants)
			if tt.exit != cmdutil.ExitVerifyFailed || t.Failed() {
				return
			}
			// After the report of the verification, stderr has one more
			// line about the step.
			midrollMust(t, "no line calls the step a success after the verification failed", func() string {
				_, after, found := strings.Cut(res.stderr, "[X]")
				if !found || strings.Contains(after, "[OK] "+web+": Succeeded") {
					return "stderr marks the step as a success after the verification failed:\n" + res.stderr
				}
				return ""
			})
		})
	}
}

// midrollMust runs a subtest that fails with what reproduce returns.
func midrollMust(t *testing.T, name string, reproduce func() string) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		if problem := reproduce(); problem != "" {
			t.Error(problem)
		}
	})
}

// midrollKnownIssue runs a subtest that reproduces a known problem of
// refresh. reproduce returns what is wrong, or "". The subtest is skipped
// unless midrollKnown is set.
func midrollKnownIssue(t *testing.T, name, known string, reproduce func() string) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		if os.Getenv(midrollKnown) == "" {
			t.Skip("known: " + known)
		}
		if problem := reproduce(); problem != "" {
			t.Error(problem)
		}
	})
}

// midrollUnready makes the pods of namespace with the labels of selector
// report that their containers are not ready. The pods stay Running.
func midrollUnready(c *cluster, namespace string, selector map[string]string) {
	c.t.Helper()
	pods, err := c.pods(c.t.Context(), namespace, selector)
	if err != nil || len(pods) == 0 {
		c.t.Fatalf("no pod with %v in %s: %v", selector, namespace, err)
	}
	for i := range pods {
		pod := &pods[i]
		for j := range pod.Status.Conditions {
			if t := pod.Status.Conditions[j].Type; t == corev1.PodReady || t == corev1.ContainersReady {
				pod.Status.Conditions[j].Status = corev1.ConditionFalse
			}
		}
		for j := range pod.Status.ContainerStatuses {
			pod.Status.ContainerStatuses[j].Ready = false
		}
		if _, err := c.client.CoreV1().Pods(namespace).UpdateStatus(c.t.Context(), pod, metav1.UpdateOptions{}); err != nil {
			c.t.Fatalf("setting the status of the pod %s: %v", pod.Name, err)
		}
	}
}

// The TestKwokMidRollChaos tests break the connection between refresh and
// the API server in the middle of a real roll. Only refresh goes through
// the proxy: the roll itself goes on, as a roll of EKS does when the
// laptop of the operator loses the cluster.
//
// refresh only watches Kubernetes during a roll. So in every case the run
// must follow the update to its end in EKS, send one request, and end by
// itself. The node panel must not stay on nodes that are gone with no
// word: it shows the nodes as they are again, or stderr says that the
// view stopped. The exit code says whether the verification could read.

// midrollChaos returns the base cluster with a budget over shop, a proxy,
// and a roll whose command reaches the API server through the proxy.
func midrollChaos(t *testing.T) (*proxy, *midroll) {
	t.Helper()
	c := connect(t)
	midrollBase(c)
	c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(1)), 4)
	p := c.newProxy(t)
	return p, c.midroll(t, p)
}

// oldNodesShown returns when the node panel shows the two old nodes: the
// observer of the roll has its watches. It is the started hook of a roll
// with the panel.
func (m *midroll) oldNodesShown() {
	m.t.Helper()
	m.frame("the two old nodes are Ready", func(f midrollFrame) bool { return len(f.nodes) == 2 && f.replaced == 0 })
}

// midrollFramesAfter counts the frames of the node panel that stderr holds
// after text.
func midrollFramesAfter(stderr, text string) int {
	at := strings.Index(stderr, text)
	n := 0
	for _, f := range midrollFrames(stderr) {
		if at >= 0 && f.at > at {
			n++
		}
	}
	return n
}

// TestKwokMidRollChaosDrop closes every connection once in the drain, as
// when a load balancer restarts. The watches of the panel connect again:
// the panel must come to show the end of the roll, and the verification
// reads as ever.
func TestKwokMidRollChaosDrop(t *testing.T) {
	p, m := midrollChaos(t)
	m.on = midrollHooks{
		started: m.oldNodesShown,
		// The watches delivered before the drop: the panel shows the
		// drain.
		cordoned: func() {
			m.frame("the old nodes drain", func(f midrollFrame) bool {
				return f.newReady == 2 && strings.HasPrefix(f.nodes["web-1"].state, "draining") && strings.HasPrefix(f.nodes["web-2"].state, "draining")
			})
		},
		draining: p.drop,
		removed: func() {
			m.frame("the old nodes are gone", func(f midrollFrame) bool { return len(f.nodes) == 2 && f.replaced == 2 && f.newReady == 2 })
		},
	}
	res := m.roll(3*time.Minute, midrollArgs("--live")...)
	midrollSee(t, res)
	if res.exit != cmdutil.ExitOK || res.rolls != 1 {
		t.Errorf("exit code %d and %d UpdateNodegroupVersion requests, want 0 and 1", res.exit, res.rolls)
	}
	if strings.Contains(res.stderr, midrollViewLost) {
		t.Errorf("the node view stopped for connections that dropped once")
	}
}

// TestKwokMidRollChaosSilence makes the network silent for more than a
// minute: no connection closes, and no byte arrives. The roll ends in KWOK
// meanwhile. The panel has no way to know the nodes, and must say so. Then
// the network comes back, before the update ends, and the verification
// reads.
func TestKwokMidRollChaosSilence(t *testing.T) {
	p, m := midrollChaos(t)
	var (
		frozen time.Time
		silent time.Duration
		// back says that the panel drew a frame after the network came
		// back. Only the reproduction of the known problem looks.
		back bool
	)
	m.on = midrollHooks{
		started: m.oldNodesShown,
		draining: func() {
			p.freeze()
			frozen = time.Now()
		},
		ending: func() {
			m.await(midrollViewLost, 3*time.Minute)
			silent = time.Since(frozen)
			t.Logf("stderr said that the node view stopped %s after the network went silent", silent.Round(time.Second))
			// The silence lasts a minute at least.
			if rest := time.Minute - time.Since(frozen); rest > 0 {
				select {
				case <-time.After(rest):
				case <-t.Context().Done():
				}
			}
			p.thaw()
			if os.Getenv(midrollKnown) == "" {
				return
			}
			// The network is back, and the roll is not over: one more
			// node joins. A panel that came back would draw it.
			m.c.addNodes(web, "web-5")
			back = wait.PollUntilContextTimeout(t.Context(), 100*time.Millisecond, 30*time.Second, true, func(context.Context) (bool, error) {
				m.clock.forward(midrollFrameInterval)
				return midrollFramesAfter(m.stderr.String(), midrollViewLost) > 0, nil
			}) == nil
		},
	}
	res := m.roll(5*time.Minute, midrollArgs("--live")...)
	midrollSee(t, res)
	if res.exit != cmdutil.ExitOK || res.rolls != 1 {
		t.Errorf("exit code %d and %d UpdateNodegroupVersion requests, want 0 and 1", res.exit, res.rolls)
	}
	// The observer notices a silent network by its own limits: a read
	// of the pods that hangs, the proof of the cache, and five lists
	// that time out. That is about 90 seconds.
	if silent > 150*time.Second {
		t.Errorf("stderr said that the node view stopped %s after the network went silent, want within 150s", silent.Round(time.Second))
	}
	frames := midrollFrames(res.stderr)
	if len(frames) == 0 {
		t.Fatalf("stderr has no frame of the node panel")
	}
	// The last frame before the notice is from before the silence, or
	// from its first seconds. It must not claim the end of a roll that
	// the panel did not see.
	notice := strings.Index(res.stderr, midrollViewLost)
	last := frames[0]
	for _, f := range frames {
		if f.at < notice {
			last = f
		}
	}
	stale := m.stderr.written(last.at).Sub(frozen)
	t.Logf("the last frame before the notice came %s after the network went silent, and the notice %s after that frame: %s",
		stale.Round(time.Second), m.stderr.written(notice).Sub(m.stderr.written(last.at)).Round(time.Second), last)
	// The observer takes the cache of a watch as current for 15 seconds
	// with no sign of the API (watchProofLimit of noderoll).
	midrollMust(t, "no frame comes from the cache of a watch that has been silent for long", func() string {
		if stale > 20*time.Second {
			return fmt.Sprintf("a frame was drawn %s after the network went silent, with nodes that were deleted in the first second: %s", stale.Round(time.Second), last)
		}
		return ""
	})
	if last.replaced == last.desired {
		t.Errorf("the last frame before the notice says that the roll ended, and the panel could not see it: %s", last)
	}
	midrollKnownIssue(t, "the node view comes back with the network",
		"the observer of a roll stops for good after five failed snapshots: the panel stays down when the network is back", func() string {
			if !back {
				return "a node joined after the network came back, and stderr has no frame after the notice:\n" + res.stderr
			}
			return ""
		})
}

// TestKwokMidRollChaosSilentVerification makes the network silent when the
// roll is over in KWOK, just before the update ends in EKS. The
// verification asks an API that says nothing. The run must still end by
// itself, as incomplete, with a document that says which checks could not
// read.
func TestKwokMidRollChaosSilentVerification(t *testing.T) {
	p, m := midrollChaos(t)
	var ended time.Time
	m.on.ending = func() {
		p.freeze()
		ended = time.Now()
	}
	res := m.roll(4*time.Minute, midrollArgs("-o", "json")...)
	midrollSee(t, res)
	t.Logf("the run ended %s after the update ended in EKS", time.Since(ended).Round(time.Second))
	if res.exit != cmdutil.ExitIncomplete || res.rolls != 1 {
		t.Errorf("exit code %d and %d UpdateNodegroupVersion requests, want 4 and 1", res.exit, res.rolls)
	}
	doc := midrollDoc(t, res)
	if step := doc.Clusters[0].Results[0]; doc.Status != apidoc.RunIncomplete || step.Status != apidoc.StepSucceeded {
		t.Errorf("the run is %s and the step %s, want Incomplete and Succeeded", doc.Status, step.Status)
	}
	if got := midrollCheck(t, doc, "NodegroupActive"); got.Outcome != apidoc.HealthPass {
		t.Errorf("NodegroupActive = %s %q, want Pass: EKS answers", got.Outcome, got.Message)
	}
	for _, name := range []string{"NodesReady", "NewPendingPods"} {
		if got := midrollCheck(t, doc, name); got.Outcome != apidoc.HealthUnreadable && got.Outcome != apidoc.HealthSkipped {
			t.Errorf("%s = %s %q, and the API server said nothing", name, got.Outcome, got.Message)
		}
	}
	if len(doc.Failures) == 0 {
		t.Errorf("the run has no failure, and its verification could not read")
	}
}

// TestKwokMidRollChaosUnreachable closes the port of the API server from
// the drain to the end of the run. The roll ends Successful in EKS, and
// nothing could verify it: the run is incomplete.
func TestKwokMidRollChaosUnreachable(t *testing.T) {
	p, m := midrollChaos(t)
	m.on = midrollHooks{
		started: m.oldNodesShown,
		draining: func() {
			p.stopListening()
			p.drop()
		},
		ending: func() { m.await(midrollViewLost, 2*time.Minute) },
	}
	res := m.roll(4*time.Minute, midrollArgs("--live")...)
	midrollSee(t, res)
	t.Logf("stdout:\n%s", res.stdout)
	if res.exit != cmdutil.ExitIncomplete || res.rolls != 1 {
		t.Errorf("exit code %d and %d UpdateNodegroupVersion requests, want 4 and 1", res.exit, res.rolls)
	}
	const unverified = "the Kubernetes API could not be reached, so the nodes and the pods were not verified"
	if res.err == nil || !strings.Contains(res.err.Error(), unverified) {
		t.Errorf("the error of the run does not say %q: %v", unverified, res.err)
	}
	if n := midrollFramesAfter(res.stderr, midrollViewLost); n != 0 {
		t.Errorf("%d frames of the node panel came after the view stopped", n)
	}
	if !strings.Contains(string(res.stdout), "Succeeded") {
		t.Errorf("stdout does not say that the roll itself succeeded:\n%s", res.stdout)
	}
}
