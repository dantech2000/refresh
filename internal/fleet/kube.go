package fleet

import (
	"context"
	"errors"
	"net"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/awsx"
)

// labelNodegroup is the label that EKS sets on the nodes of a managed
// nodegroup.
const labelNodegroup = "eks.amazonaws.com/nodegroup"

// KubeNeed says what FetchKube reads from the Kubernetes API.
type KubeNeed struct {
	// Ready counts the Ready nodes of each managed nodegroup: one node
	// list with the nodegroup label.
	Ready bool
	// WorkloadsOf names the nodegroup whose pods are counted, from one pod
	// list of the cluster. A list per node would be one call per node,
	// which the client paces. Empty counts none.
	WorkloadsOf string
}

// Workloads is what runs on the nodes of a nodegroup.
type Workloads struct {
	// Pods is the number of pods on the nodes, Succeeded pods left out.
	// SystemPods are the ones in kube-system.
	Pods, SystemPods int
}

// FetchKube fills the Kubernetes groups of snap: ReadyNodes with
// ReadyState on every nodegroup, and Workloads with WorkloadsState on the
// named one. A failed list sets the state Failed and adds a failure for
// each nodegroup that it covers. Nothing is read for a nodegroup that was
// not described.
func (f *Fetcher) FetchKube(ctx context.Context, kube kubernetes.Interface, snap *Snapshot, need KubeNeed) {
	var nodes *corev1.NodeList
	var nodesErr error
	if need.Ready || need.WorkloadsOf != "" {
		nodes, nodesErr = kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: labelNodegroup})
	}
	if need.Ready {
		f.fillReady(snap, nodes, nodesErr)
	}
	if need.WorkloadsOf != "" {
		f.fillWorkloads(ctx, kube, snap, need.WorkloadsOf, nodes, nodesErr)
	}
}

func (f *Fetcher) fillReady(snap *Snapshot, nodes *corev1.NodeList, err error) {
	ready := map[string]int{}
	if err == nil {
		for i := range nodes.Items {
			n := &nodes.Items[i]
			if NodeReady(n) {
				ready[n.Labels[labelNodegroup]]++
			}
		}
	}
	for i := range snap.Nodegroups {
		n := &snap.Nodegroups[i]
		if n.State != Collected {
			continue
		}
		if err != nil {
			n.ReadyState = Failed
			snap.Failures = append(snap.Failures, inRegionName(snap, KubeFailure(apidoc.FailureNodegroup, n.Name, "listing nodes", err)))
			continue
		}
		n.ReadyNodes, n.ReadyState = ready[n.Name], Collected
	}
}

func (f *Fetcher) fillWorkloads(ctx context.Context, kube kubernetes.Interface, snap *Snapshot, name string, nodes *corev1.NodeList, nodesErr error) {
	i := slices.IndexFunc(snap.Nodegroups, func(n Nodegroup) bool { return n.Name == name && n.State == Collected })
	if i < 0 {
		return
	}
	n := &snap.Nodegroups[i]
	if nodesErr != nil {
		n.WorkloadsState = Failed
		// The ready count may have reported the same failure.
		if failure := inRegionName(snap, KubeFailure(apidoc.FailureNodegroup, n.Name, "listing nodes", nodesErr)); !slices.Contains(snap.Failures, failure) {
			snap.Failures = append(snap.Failures, failure)
		}
		return
	}
	onNodegroup := map[string]bool{}
	for j := range nodes.Items {
		if nodes.Items[j].Labels[labelNodegroup] == name {
			onNodegroup[nodes.Items[j].Name] = true
		}
	}
	// Count one page at a time. Publish only after the entire consistent
	// list succeeds, including when the continuation token expires.
	counts, err := countPods(ctx, onNodegroup, kube.CoreV1().Pods("").List)
	if err != nil {
		n.WorkloadsState = Failed
		snap.Failures = append(snap.Failures, inRegionName(snap, KubeFailure(apidoc.FailureNodegroup, n.Name, "listing pods", err)))
		return
	}
	n.Workloads, n.WorkloadsState = counts, Collected
}

func countPods(ctx context.Context, nodes map[string]bool, list func(context.Context, metav1.ListOptions) (*corev1.PodList, error)) (Workloads, error) {
	var cursor awsx.PageCursor
	var counts Workloads
	opts := metav1.ListOptions{Limit: 500, FieldSelector: "status.phase!=Succeeded"}
	for {
		if err := ctx.Err(); err != nil {
			return Workloads{}, err
		}
		page, err := list(ctx, opts)
		if err != nil {
			return Workloads{}, err
		}
		for i := range page.Items {
			pod := &page.Items[i]
			if !nodes[pod.Spec.NodeName] || pod.Status.Phase == corev1.PodSucceeded {
				continue
			}
			counts.Pods++
			if pod.Namespace == "kube-system" {
				counts.SystemPods++
			}
		}
		switch cursor.Advance(page.Continue) {
		case awsx.PageRepeated:
			return Workloads{}, errors.New("pod list repeated a continuation token")
		case awsx.PageComplete:
			return counts, nil
		}
		opts.Continue = page.Continue
	}
}

// inRegionName sets the cluster and the region of a failure from the
// snapshot.
func inRegionName(snap *Snapshot, f apidoc.Failure) apidoc.Failure {
	f.Cluster, f.Region = snap.Cluster.Name, snap.Cluster.Region
	return f
}

// NodeReady reports whether the Ready condition of a node is True. False,
// Unknown, and no Ready condition all count as not ready.
func NodeReady(node *corev1.Node) bool {
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// NodeKey is the identity of a node: its UID, which the API server gives
// each node object once. EKS names a node after its private IP, and EC2
// can give the IP of a terminated node to a new one, so a name can come
// back. A node without a UID, as some fakes make it, is known by its name.
func NodeKey(n *corev1.Node) string {
	if n.UID != "" {
		return "uid:" + string(n.UID)
	}
	return "name:" + n.Name
}

// KubeFailure returns the failure of a Kubernetes read about the item that
// kind and name identify. what names the read, such as "listing nodes".
// The reason follows the type of the error: an API status, a context error, or a net error.
// The operation is empty: a Kubernetes read has no IAM action.
func KubeFailure(kind apidoc.FailureKind, name, what string, err error) apidoc.Failure {
	reason := apidoc.ReasonUnknown
	var status apierrors.APIStatus
	var netErr net.Error
	switch {
	case errors.Is(err, context.Canceled):
		reason = apidoc.ReasonInterrupted
	// A connection that could not be opened never reached the server, also
	// when the dial timed out: a network error. Go's connect timeout also
	// reports itself as context.DeadlineExceeded, so this comes first.
	case awsx.IsDialFailure(err):
		reason = apidoc.ReasonNetworkError
	case errors.Is(err, context.DeadlineExceeded):
		reason = apidoc.ReasonTimeout
	case errors.As(err, &status):
		switch {
		case apierrors.IsForbidden(err), apierrors.IsUnauthorized(err):
			reason = apidoc.ReasonAccessDenied
		case apierrors.IsNotFound(err):
			reason = apidoc.ReasonNotFound
		case apierrors.IsTooManyRequests(err):
			reason = apidoc.ReasonThrottled
		case apierrors.IsServerTimeout(err), apierrors.IsInternalError(err), apierrors.IsServiceUnavailable(err):
			reason = apidoc.ReasonServiceError
		case apierrors.IsTimeout(err):
			reason = apidoc.ReasonTimeout
		}
	case errors.As(err, &netErr) && netErr.Timeout():
		// The client's own timeout: the server was reached and did not
		// answer in time.
		reason = apidoc.ReasonTimeout
	case errors.As(err, &netErr):
		reason = apidoc.ReasonNetworkError
	}
	return apidoc.NewFailure(kind, name, reason, what+": "+err.Error())
}
