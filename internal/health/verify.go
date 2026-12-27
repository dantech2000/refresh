package health

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/exitcode"
	"github.com/dantech2000/refresh/internal/fleet"
)

// Baseline is what verification compares against, taken before a roll.
type Baseline struct {
	// Nodes is the set of the nodes in the cluster, by identity (see
	// nodeKey), not by name: EC2 can give the private IP of a terminated
	// node to a new one, and the new node then has the old name.
	Nodes map[string]struct{}
	// Pending is the set of "namespace/name" of the Pending pods, less the
	// pods pinned to a node that is not in the cluster: a DaemonSet pod
	// made for a node that a roll just removed, which the garbage
	// collector deletes. When the nodes could not be listed, it holds
	// every Pending pod.
	Pending map[string]struct{}
	// NodesFailure and PendingFailure are the failures of the two lists,
	// or nil. The check that needs a list that failed is Unreadable: the
	// client was there and did not answer. The other check still runs.
	NodesFailure, PendingFailure *apidoc.Failure
	// Taken is false when there was no Kubernetes client.
	Taken bool
}

// TakeBaseline lists the nodes, with no selector, and the Pending pods, in
// one wave. With a nil client it returns a baseline that is not taken.
func TakeBaseline(ctx context.Context, kube kubernetes.Interface, cluster string) Baseline {
	if kube == nil {
		return Baseline{}
	}
	b := Baseline{Taken: true, Nodes: map[string]struct{}{}, Pending: map[string]struct{}{}}
	var (
		nodes    *corev1.NodeList
		pods     *corev1.PodList
		nodesErr error
		podsErr  error
	)
	together(
		func() { nodes, nodesErr = kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{}) },
		func() {
			pods, podsErr = kube.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "status.phase=Pending"})
		},
	)
	nodesErr, podsErr = withCause(ctx, nodesErr), withCause(ctx, podsErr)
	var names map[string]struct{}
	if nodesErr != nil {
		f := kubeFailure(cluster, "listing nodes before the roll", nodesErr)
		b.NodesFailure = &f
	} else {
		names = make(map[string]struct{}, len(nodes.Items))
		for i := range nodes.Items {
			b.Nodes[fleet.NodeKey(&nodes.Items[i])] = struct{}{}
			names[nodes.Items[i].Name] = struct{}{}
		}
	}
	if podsErr != nil {
		f := kubeFailure(cluster, "listing Pending pods before the roll", podsErr)
		b.PendingFailure = &f
		return b
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if names == nil {
			// Without the nodes, the pinned rule cannot apply: every
			// Pending pod counts as Pending before the roll.
			b.Pending[pod.Namespace+"/"+pod.Name] = struct{}{}
			continue
		}
		if key, ok := pendingKey(pod, names); ok {
			b.Pending[key] = struct{}{}
		}
	}
	return b
}

// pendingKey returns the key of a Pending pod, or false for a pod pinned
// to a node that is not in nodes, a set of node names, which is not stuck.
func pendingKey(pod *corev1.Pod, nodes map[string]struct{}) (string, bool) {
	if name := pinnedNode(pod); name != "" {
		if _, ok := nodes[name]; !ok {
			return "", false
		}
	}
	return pod.Namespace + "/" + pod.Name, true
}

// pinnedNode is the node a pod is bound to, or, for a DaemonSet pod not
// yet bound, the node that its affinity requires by name.
func pinnedNode(pod *corev1.Pod) string {
	if pod.Spec.NodeName != "" {
		return pod.Spec.NodeName
	}
	a := pod.Spec.Affinity
	if a == nil || a.NodeAffinity == nil || a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return ""
	}
	// Selector terms are alternatives. Every alternative must pin the same node.
	var pinned string
	for _, term := range a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
		var name string
		for _, f := range term.MatchFields {
			if f.Key == "metadata.name" && f.Operator == corev1.NodeSelectorOpIn && len(f.Values) == 1 {
				name = f.Values[0]
				break
			}
		}
		if name == "" || (pinned != "" && pinned != name) {
			return ""
		}
		pinned = name
	}
	return pinned
}

// WaitOptions bound the wait of the NodesReady check.
type WaitOptions struct {
	// AlreadyRunning names rolls whose baseline may already include replacements.
	AlreadyRunning []string
	// Interval is how often to list the nodes again: --poll-interval.
	Interval time.Duration
	// Deadline is the remaining --wait-timeout. Zero means none.
	Deadline time.Time
	// After and Now come from the factory, so a test drives the wait with
	// a handshake. Nil means the real clock.
	After func(time.Duration) <-chan time.Time
	Now   func() time.Time
}

// nodesReadyBound is the most time NodesReady waits for a new node to be
// Ready after the update ended. EKS marks an update successful only after
// the new nodes joined and were Ready, so a NotReady new node after it is
// one that lost readiness; the bound absorbs a kubelet that is late by
// seconds and no more.
const nodesReadyBound = 2 * time.Minute

// Verify returns the checks that run after a roll of nodegroups:
// NodegroupActive, NodesReady, and NewPendingPods. The input's snapshot
// must be read after the wait, with the rolled nodegroups.
func Verify(nodegroups []string, base Baseline, wait WaitOptions) []Check {
	return []Check{
		{Name: "NodegroupActive", Blocking: true, FailClosed: true, Run: func(_ context.Context, in *Input) Result {
			return runNodegroupActive(in, nodegroups)
		}},
		{Name: "NodesReady", Blocking: true, FailClosed: true, Needs: Needs{Kube: true}, Run: func(ctx context.Context, in *Input) Result {
			return runNodesReady(ctx, in, nodegroups, base, wait)
		}},
		{Name: "NewPendingPods", Blocking: true, FailClosed: true, Needs: Needs{Kube: true}, Run: func(ctx context.Context, in *Input) Result {
			return runNewPendingPods(ctx, in, base)
		}},
	}
}

// VerifyExit maps the results of Verify to the exit code of the
// verification: 5 when a check failed, else 4 when one could not read,
// else 0.
func VerifyExit(results []Result) int {
	code := exitcode.OK
	for _, r := range results {
		switch r.Outcome {
		case Fail:
			return exitcode.VerifyFailed
		case Unreadable:
			code = exitcode.Incomplete
		}
	}
	return code
}

func runNodegroupActive(in *Input, nodegroups []string) Result {
	var (
		issues         []finding
		unread, active []string
	)
	for _, name := range nodegroups {
		n, ok := collectedNodegroup(in.Snapshot, name)
		switch {
		case !ok:
			unread = append(unread, name)
		case n.Status != apidoc.NodegroupStatusActive:
			issues = append(issues, finding{name: name, text: fmt.Sprintf("%s is %s", name, n.Status)})
		default:
			active = append(active, name)
		}
	}
	r := Result{Findings: sorted(unread, findingNames(issues))}
	switch {
	case len(issues) > 0:
		r.Outcome, r.Message = Fail, strings.Join(findingTexts(issues), ", ")+" (expected ACTIVE)"
		if len(unread) > 0 {
			r.Message += "; not read: " + strings.Join(unread, ", ")
		}
	case len(unread) > 0:
		r.Outcome, r.Message = Unreadable, "not read after the roll: "+strings.Join(unread, ", ")
	default:
		r.Outcome, r.Message = Pass, strings.Join(active, ", ")+" ACTIVE"
	}
	return r
}

// runNodesReady lists the nodes and keeps the new ones of the rolled
// nodegroups: those that carry a nodegroup's label and whose identity is
// not in the baseline. A new node that is not Ready is listed again every
// interval until it is, or until the bound passes.
func runNodesReady(ctx context.Context, in *Input, nodegroups []string, base Baseline, wait WaitOptions) Result {
	if !base.Taken {
		return Result{Outcome: Skipped, Message: "no baseline of the nodes before the roll"}
	}
	if base.NodesFailure != nil {
		return Result{Outcome: Unreadable, Message: "the nodes could not be listed before the roll", Failures: []apidoc.Failure{*base.NodesFailure}}
	}
	now, after := wait.Now, wait.After
	if now == nil {
		now = time.Now
	}
	if after == nil {
		after = time.After
	}
	bound := now().Add(nodesReadyBound)
	if !wait.Deadline.IsZero() && wait.Deadline.Before(bound) {
		bound = wait.Deadline
	}
	cluster := in.Snapshot.Cluster.Name
	list, err := in.reads.Nodes()
	if err != nil {
		return nodesUnreadAfterRoll(cluster, err)
	}
	for {
		newNodes, notReady := newNodeState(list, nodegroups, base)
		last := wait.Interval <= 0 || !now().Add(wait.Interval).Before(bound)
		if len(notReady) == 0 {
			capacity := rollCapacity(ctx, in, list, nodegroups, base, wait.AlreadyRunning, last)
			if capacity.Outcome != Pass {
				if last || capacity.Outcome == Unreadable {
					return capacity
				}
			} else {
				return Result{Outcome: Pass, Message: fmt.Sprintf("%s ready", plural(newNodes, "new node"))}
			}
		} else if last {
			return Result{
				Outcome: Fail, Findings: notReady,
				Message: fmt.Sprintf("%d of %s not ready after the roll: %s", len(notReady), plural(newNodes, "new node"), strings.Join(notReady, ", ")),
			}
		}
		select {
		case <-after(wait.Interval):
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			f := fleet.FailureFromError(apidoc.FailureCluster, cluster, withCause(ctx, ctx.Err()))
			return Result{Outcome: Unreadable, Message: "the wait for the new nodes ended: " + f.Error, Failures: []apidoc.Failure{f}}
		}
		list, err = in.Kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		if err != nil {
			return nodesUnreadAfterRoll(cluster, withCause(ctx, err))
		}
	}
}

// rollCapacity checks each group separately. A replacement that vanished
// before listing cannot count toward the desired capacity.
func rollCapacity(ctx context.Context, in *Input, list *corev1.NodeList, names []string, base Baseline, alreadyRunning []string, last bool) Result {
	ready := map[string]int32{}
	for i := range list.Items {
		node := &list.Items[i]
		group := node.Labels[labelNodegroup]
		if _, old := base.Nodes[fleet.NodeKey(node)]; old && !slices.Contains(alreadyRunning, group) {
			continue
		}
		if node.DeletionTimestamp == nil && fleet.NodeReady(node) {
			ready[group]++
		}
	}
	for _, name := range names {
		n, ok := collectedNodegroup(in.Snapshot, name)
		if last && ok && n.SizesKnown && ready[name] < n.Desired && in.Clients != nil {
			// An autoscaler may have lowered the target while we waited.
			var fetch fleet.Fetcher
			snap, err := fetch.Fetch(ctx, in.Clients, in.Snapshot.Cluster.Name, fleet.Need{OnlyNodegroups: []string{name}})
			if err != nil {
				return Result{Outcome: Unreadable, Message: "could not refresh desired capacity of " + name, Findings: []string{name}, Failures: []apidoc.Failure{fleet.FailureFromError(apidoc.FailureNodegroup, name, err)}}
			}
			current, found := collectedNodegroup(snap, name)
			ok = found && current.CreatedAt.Equal(n.CreatedAt)
			n = current
		}
		if !ok || !n.SizesKnown {
			msg := "could not confirm desired capacity of " + name + " after the roll"
			return Result{Outcome: Unreadable, Message: msg, Findings: []string{name}, Failures: []apidoc.Failure{apidoc.NewFailure(apidoc.FailureNodegroup, name, apidoc.ReasonUnknown, msg)}}
		}
		if ready[name] < n.Desired {
			return Result{Outcome: Fail, Message: fmt.Sprintf("%s has %d ready nodes after the roll, expected %d", name, ready[name], n.Desired), Findings: []string{name}}
		}
	}
	return Result{Outcome: Pass}
}

// nodesUnreadAfterRoll is the Unreadable result of a list of the nodes
// that failed after the roll.
func nodesUnreadAfterRoll(cluster string, err error) Result {
	f := kubeFailure(cluster, "listing nodes after the roll through Kubernetes", err)
	return Result{Outcome: Unreadable, Message: "could not list the nodes after the roll: " + f.Error, Failures: []apidoc.Failure{f}}
}

// newNodeState counts the new nodes of the nodegroups in list, and names
// the ones that are not Ready.
func newNodeState(list *corev1.NodeList, nodegroups []string, base Baseline) (newNodes int, notReady []string) {
	for i := range list.Items {
		node := &list.Items[i]
		if _, old := base.Nodes[fleet.NodeKey(node)]; old || node.DeletionTimestamp != nil || !slices.Contains(nodegroups, node.Labels[labelNodegroup]) {
			continue
		}
		newNodes++
		if !fleet.NodeReady(node) {
			notReady = append(notReady, node.Name)
		}
	}
	slices.Sort(notReady)
	return newNodes, notReady
}

// runNewPendingPods lists the Pending pods and keeps the stuck ones that
// the baseline lacks. Phase Pending also covers a pod that is bound to a
// node and pulls its images, which every pod moved by a roll goes through.
// Such a pod is progressing, not stuck: see stuckReason.
func runNewPendingPods(_ context.Context, in *Input, base Baseline) Result {
	if !base.Taken {
		return Result{Outcome: Skipped, Message: "no baseline of the Pending pods before the roll"}
	}
	if base.PendingFailure != nil {
		return Result{Outcome: Unreadable, Message: "the Pending pods could not be listed before the roll", Failures: []apidoc.Failure{*base.PendingFailure}}
	}
	cluster := in.Snapshot.Cluster.Name
	// Both lists in one round trip.
	var (
		pods    *corev1.PodList
		podsErr error
	)
	together(
		func() { _, _ = in.reads.Nodes() },
		func() {
			pods, podsErr = in.reads.pending()
		},
	)
	nodes, err := in.reads.Nodes()
	if err != nil {
		return nodesUnreadAfterRoll(cluster, err)
	}
	if err := podsErr; err != nil {
		f := kubeFailure(cluster, "listing Pending pods after the roll", err)
		return Result{Outcome: Unreadable, Message: "could not list the Pending pods after the roll: " + f.Error, Failures: []apidoc.Failure{f}}
	}
	stuck := newStuckPods(nodes, pods, base)
	if len(stuck) == 0 {
		return Result{Outcome: Pass, Message: "no new Pending pods"}
	}
	r := Result{Outcome: Fail}
	var shown []string
	for i, p := range stuck {
		r.Findings = append(r.Findings, p.key)
		if i < 5 {
			shown = append(shown, p.key+" ("+p.reason+")")
		}
	}
	r.Message = fmt.Sprintf("%s newly Pending after the roll and stuck: %s", plural(len(stuck), "pod"), strings.Join(shown, ", "))
	return r
}

// stuckPod is a Pending pod that does not progress: its key and the
// reason, as the pod status gives it.
type stuckPod struct{ key, reason string }

// newStuckPods returns the stuck pods in pods that the baseline lacks,
// sorted by key. nodes are the nodes of the cluster now, for the
// pinned-node rule of pendingKey.
func newStuckPods(nodes *corev1.NodeList, pods *corev1.PodList, base Baseline) []stuckPod {
	live := make(map[string]struct{}, len(nodes.Items))
	for i := range nodes.Items {
		live[nodes.Items[i].Name] = struct{}{}
	}
	var stuck []stuckPod
	for i := range pods.Items {
		pod := &pods.Items[i]
		reason := stuckReason(pod)
		if reason == "" {
			continue
		}
		key, ok := pendingKey(pod, live)
		if _, before := base.Pending[key]; ok && !before {
			stuck = append(stuck, stuckPod{key: key, reason: reason})
		}
	}
	slices.SortFunc(stuck, func(a, b stuckPod) int { return strings.Compare(a.key, b.key) })
	return stuck
}

// stuckWaiting are the reasons of a waiting container that usually need a
// change before it starts: its image cannot be pulled, or its configuration
// (a Secret or a ConfigMap) cannot be read. A bad AMI can cause each of them,
// for example through the image credentials of the node.
var stuckWaiting = []string{"ImagePullBackOff", "ErrImagePull", "CreateContainerConfigError"}

// stuckReason returns why a Pending pod is stuck, or "" for a pod that
// progresses. Kubernetes defines phase Pending as "accepted by the
// Kubernetes cluster, but one or more of the containers has not been set up
// and made ready to run. This includes time a Pod spends waiting to be
// scheduled as well as the time spent downloading container images over
// the network"
// (https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/#pod-phase).
// A pod is stuck in two cases:
//
//   - The scheduler could not place it. The condition PodScheduled says
//     whether "the Pod has been scheduled to a node" (#pod-conditions on
//     the same page), and the scheduler sets it False with the reason
//     Unschedulable when it "can't schedule the pod right now, for example
//     due to insufficient resources in the cluster"
//     (corev1.PodReasonUnschedulable): the roll took away capacity that the
//     pods need.
//   - A container, or an init container, is Waiting with a reason of
//     stuckWaiting. A Waiting container "is still running the operations it
//     requires in order to complete start up", and its Reason field
//     summarizes "why the container is in that state" (#container-state-waiting
//     on the same page; for the back-off of an image pull, see
//     https://kubernetes.io/docs/concepts/containers/images/#imagepullbackoff).
//
// A bound pod whose containers are being created, or a pod that the
// scheduler has not tried yet, is progressing; NodesReady covers the nodes
// they run on.
func stuckReason(pod *corev1.Pod) string {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonUnschedulable {
			return corev1.PodReasonUnschedulable
		}
	}
	for _, c := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
		if w := c.State.Waiting; w != nil && slices.Contains(stuckWaiting, w.Reason) {
			return w.Reason
		}
	}
	return ""
}
