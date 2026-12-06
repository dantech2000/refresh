//go:build kwokcheck

package kwok_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/retry"
)

const (
	// envKubeconfig names the kubeconfig of the KWOK cluster. The task sets it.
	envKubeconfig = "REFRESH_KWOK_KUBECONFIG"

	// The labels that EKS sets on a node and refresh reads.
	labelNodegroup = "eks.amazonaws.com/nodegroup"
	labelImage     = "eks.amazonaws.com/nodegroup-image"

	// labelOwned marks what a test made, so that the next test deletes
	// that and nothing else.
	labelOwned = "refresh.drod.dev/kwokcheck"

	// annotationFake is the annotation of a node that KWOK plays the
	// kubelet of.
	annotationFake = "kwok.x-k8s.io/node"

	// settleLimit bounds the wait for the cluster to reach a state: a
	// controller of the real control plane has to act first.
	settleLimit = time.Minute
)

// cluster is the KWOK cluster of the run, with a namespace of the test.
type cluster struct {
	t      *testing.T
	client kubernetes.Interface
	// kubeconfig is the file of the cluster, and server its API server.
	kubeconfig, server string
	// namespace is the namespace of the test. Its name differs from test
	// to test.
	namespace string
}

// connect returns the cluster of the run, empty of what an earlier test
// made, with a new namespace. It fails the test when the task did not
// start a cluster, and when the kubeconfig does not name a KWOK cluster:
// a test deletes nodes and namespaces.
func connect(t *testing.T) *cluster {
	t.Helper()
	path := os.Getenv(envKubeconfig)
	if path == "" {
		t.Fatalf("%s is not set. Run these checks with `task test:kwok`, which starts a KWOK cluster for them.", envKubeconfig)
	}
	raw, err := clientcmd.LoadFromFile(path)
	if err != nil {
		t.Fatalf("loading %s: %v", path, err)
	}
	if !strings.HasPrefix(raw.CurrentContext, "kwok-") {
		t.Fatalf("the current context of %s is %q, which kwokctl did not make. These checks delete nodes and namespaces.", path, raw.CurrentContext)
	}
	cfg, err := clientcmd.NewNonInteractiveClientConfig(*raw, raw.CurrentContext, &clientcmd.ConfigOverrides{}, nil).ClientConfig()
	if err != nil {
		t.Fatalf("the config of %s: %v", path, err)
	}
	// A test makes its objects in a burst and then waits on the real
	// clock anyway.
	cfg.QPS, cfg.Burst = 100, 200
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatalf("the client of %s: %v", path, err)
	}
	c := &cluster{t: t, client: client, kubeconfig: path, server: cfg.Host}
	c.reset()
	ns, err := client.CoreV1().Namespaces().Create(t.Context(), &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "kwokcheck-", Labels: owned(nil)},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating the namespace: %v", err)
	}
	c.namespace = ns.Name
	return c
}

// owned returns labels with the mark of these checks.
func owned(more map[string]string) map[string]string {
	out := map[string]string{labelOwned: "true"}
	for k, v := range more {
		out[k] = v
	}
	return out
}

// ownedSelector selects what these checks made.
var ownedSelector = metav1.ListOptions{LabelSelector: labelOwned + "=true"}

// now deletes at once, and what the object owns after it: a pod on a node
// with no kubelet would wait for one.
var now = metav1.DeleteOptions{GracePeriodSeconds: new(int64), PropagationPolicy: new(metav1.DeletePropagationBackground)}

// eventually polls cond until it holds. It fails the test at settleLimit.
func (c *cluster) eventually(what string, cond func(ctx context.Context) (bool, error)) {
	c.t.Helper()
	if err := wait.PollUntilContextTimeout(c.t.Context(), 50*time.Millisecond, settleLimit, true, cond); err != nil {
		c.t.Fatalf("waiting for %s: %v", what, err)
	}
}

// reset deletes what an earlier test made: the budgets, deployments, and
// pods of its namespaces, its pods in kube-system, its events, and its
// nodes. It
// returns when they are gone, because the checks of refresh read the whole
// cluster. It does not wait for the namespaces themselves, which the
// namespace controller takes seconds to end: a namespace that ends admits
// no new object, and no test uses the name again.
func (c *cluster) reset() {
	c.t.Helper()
	ctx := c.t.Context()
	core := c.client.CoreV1()
	namespaces, err := core.Namespaces().List(ctx, ownedSelector)
	if err != nil {
		c.t.Fatalf("listing the namespaces: %v", err)
	}
	for _, ns := range namespaces.Items {
		if err := core.Namespaces().Delete(ctx, ns.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			c.t.Fatalf("deleting the namespace %s: %v", ns.Name, err)
		}
	}
	all := metav1.ListOptions{}
	c.eventually("the objects of the test before to go", func(ctx context.Context) (bool, error) {
		left := 0
		for _, ns := range namespaces.Items {
			// A replica set would make its pods again, so it goes first.
			// A pod goes at once: one on a node that KWOK does not play
			// has no kubelet to confirm a graceful end.
			apps, policy := c.client.AppsV1(), c.client.PolicyV1()
			held, err := core.Pods(ns.Name).List(ctx, all)
			if err != nil {
				return false, err
			}
			for _, pod := range held.Items {
				if len(pod.Finalizers) == 0 {
					continue
				}
				// A test holds a pod in its end with a finalizer.
				if _, err := core.Pods(ns.Name).Patch(ctx, pod.Name, types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`), metav1.PatchOptions{}); err != nil && !apierrors.IsNotFound(err) {
					return false, err
				}
			}
			if err := errors.Join(
				apps.Deployments(ns.Name).DeleteCollection(ctx, now, all),
				apps.StatefulSets(ns.Name).DeleteCollection(ctx, now, all),
				apps.DaemonSets(ns.Name).DeleteCollection(ctx, now, all),
				c.client.BatchV1().Jobs(ns.Name).DeleteCollection(ctx, now, all),
				apps.ReplicaSets(ns.Name).DeleteCollection(ctx, now, all),
				policy.PodDisruptionBudgets(ns.Name).DeleteCollection(ctx, now, all),
				core.Pods(ns.Name).DeleteCollection(ctx, now, all),
			); err != nil {
				return false, err
			}
			deployments, err := apps.Deployments(ns.Name).List(ctx, all)
			if err != nil {
				return false, err
			}
			budgets, err := policy.PodDisruptionBudgets(ns.Name).List(ctx, all)
			if err != nil {
				return false, err
			}
			pods, err := core.Pods(ns.Name).List(ctx, all)
			if err != nil {
				return false, err
			}
			left += len(deployments.Items) + len(budgets.Items) + len(pods.Items)
		}
		return left == 0, nil
	})
	if err := core.Pods(metav1.NamespaceSystem).DeleteCollection(ctx, now, ownedSelector); err != nil {
		c.t.Fatalf("deleting the system pods: %v", err)
	}
	if err := core.Events(metav1.NamespaceDefault).DeleteCollection(ctx, now, ownedSelector); err != nil {
		c.t.Fatalf("deleting the events: %v", err)
	}
	if err := core.Nodes().DeleteCollection(ctx, now, ownedSelector); err != nil {
		c.t.Fatalf("deleting the nodes: %v", err)
	}
	c.eventually("the nodes and the system pods of the test before to go", func(ctx context.Context) (bool, error) {
		nodes, err := core.Nodes().List(ctx, ownedSelector)
		if err != nil || len(nodes.Items) > 0 {
			return false, err
		}
		pods, err := core.Pods(metav1.NamespaceSystem).List(ctx, ownedSelector)
		return err == nil && len(pods.Items) == 0, err
	})
	c.freeLeases()
}

// freeLeases deletes the node leases that the nodes of the test before
// left, and returns when they are gone.
//
// KWOK plays the pods of a node only while it holds the lease of the node.
// The lease of a deleted node stays until the garbage collector deletes
// it, which takes longer after a test with many pods. A node of the next
// test with the same name then starts under the old lease, KWOK loses it
// when the garbage collector gets to it, and the pods of the node stay
// Pending for about 50 seconds, until KWOK takes a new lease.
func (c *cluster) freeLeases() {
	c.t.Helper()
	leases := c.client.CoordinationV1().Leases(corev1.NamespaceNodeLease)
	c.eventually("the node leases of the test before to go", func(ctx context.Context) (bool, error) {
		list, err := leases.List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, err
		}
		for _, lease := range list.Items {
			if err := leases.Delete(ctx, lease.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
				return false, err
			}
		}
		return len(list.Items) == 0, nil
	})
}

// nodeCapacity is the size of every node: 2 CPUs and 8 GiB, as an m5.large.
func nodeCapacity() corev1.ResourceList {
	return corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("2"),
		corev1.ResourceMemory: resource.MustParse("8Gi"),
		corev1.ResourcePods:   resource.MustParse("110"),
	}
}

// node returns a node of nodegroup with the labels of an EKS node.
func node(nodegroup, name string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: owned(map[string]string{labelNodegroup: nodegroup, labelImage: "ami-" + nodegroup, corev1.LabelHostname: name}),
		},
		Spec:   corev1.NodeSpec{ProviderID: "aws:///us-east-1a/" + name},
		Status: corev1.NodeStatus{Capacity: nodeCapacity(), Allocatable: nodeCapacity()},
	}
}

// addNodes adds the named nodes to nodegroup. KWOK plays their kubelets: it
// reports them Ready and runs the pods that the scheduler gives them. It
// returns when they are Ready.
func (c *cluster) addNodes(nodegroup string, names ...string) {
	c.t.Helper()
	for _, name := range names {
		n := node(nodegroup, name)
		n.Annotations = map[string]string{annotationFake: "fake"}
		if _, err := c.client.CoreV1().Nodes().Create(c.t.Context(), n, metav1.CreateOptions{}); err != nil {
			c.t.Fatalf("creating the node %s: %v", name, err)
		}
	}
	c.eventually(fmt.Sprintf("the nodes %q to be Ready", names), func(ctx context.Context) (bool, error) {
		for _, name := range names {
			n, err := c.client.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
			if err != nil || !nodeReady(n) {
				return false, err
			}
		}
		return true, nil
	})
}

// addLostNode adds a node to nodegroup whose kubelet stopped: KWOK does not
// play it, and its Ready condition is Unknown, as the node lifecycle
// controller writes it for a node that no longer reports.
func (c *cluster) addLostNode(nodegroup, name string) {
	c.t.Helper()
	nodes := c.client.CoreV1().Nodes()
	if _, err := nodes.Create(c.t.Context(), node(nodegroup, name), metav1.CreateOptions{}); err != nil {
		c.t.Fatalf("creating the node %s: %v", name, err)
	}
	// The node lifecycle controller writes to the node too.
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		n, err := nodes.Get(c.t.Context(), name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		n.Status.Conditions = []corev1.NodeCondition{{
			Type: corev1.NodeReady, Status: corev1.ConditionUnknown, Reason: "NodeStatusUnknown",
			Message: "Kubelet stopped posting node status.", LastTransitionTime: metav1.Now(),
		}}
		_, err = nodes.UpdateStatus(c.t.Context(), n, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		c.t.Fatalf("setting the status of the node %s: %v", name, err)
	}
}

// nodeReady reports whether the Ready condition of the node is True.
func nodeReady(n *corev1.Node) bool {
	return slices.ContainsFunc(n.Status.Conditions, func(c corev1.NodeCondition) bool {
		return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
	})
}

// podReady reports whether the Ready condition of the pod is True.
func podReady(p *corev1.Pod) bool {
	return slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

// podSpec is the spec of a pod that the scheduler places on nodegroup.
func podSpec(nodegroup string) corev1.PodSpec {
	return corev1.PodSpec{
		NodeSelector: map[string]string{labelNodegroup: nodegroup},
		Containers:   []corev1.Container{{Name: "main", Image: "fake"}},
	}
}

// deploy creates a deployment in the namespace of the test whose pods run
// on nodegroup, with the label app=name and the labels of more. It returns
// when the pods are Running and Ready.
func (c *cluster) deploy(name, nodegroup string, replicas int32, more map[string]string) {
	c.t.Helper()
	app := map[string]string{"app": name}
	podLabels := map[string]string{"app": name}
	for k, v := range more {
		podLabels[k] = v
	}
	_, err := c.client.AppsV1().Deployments(c.namespace).Create(c.t.Context(), &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: app},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: app},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: podLabels}, Spec: podSpec(nodegroup)},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		c.t.Fatalf("creating the deployment %s: %v", name, err)
	}
	c.waitRunning(c.namespace, app, int(replicas))
}

// addSystemPods creates count pods in kube-system for nodegroup, and
// returns when they are Running and Ready. A nodegroup with no nodes
// leaves them Pending, and the call does not wait.
func (c *cluster) addSystemPods(prefix, nodegroup string, count int, schedulable bool) {
	c.t.Helper()
	group := map[string]string{"group": prefix}
	for i := range count {
		_, err := c.client.CoreV1().Pods(metav1.NamespaceSystem).Create(c.t.Context(), &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", prefix, i+1), Labels: owned(group)},
			Spec:       podSpec(nodegroup),
		}, metav1.CreateOptions{})
		if err != nil {
			c.t.Fatalf("creating the system pod %s-%d: %v", prefix, i+1, err)
		}
	}
	if schedulable {
		c.waitRunning(metav1.NamespaceSystem, group, count)
		return
	}
	c.eventually("the scheduler to refuse the pods of "+prefix, func(ctx context.Context) (bool, error) {
		pods, err := c.pods(ctx, metav1.NamespaceSystem, group)
		if err != nil {
			return false, err
		}
		for i := range pods {
			if !slices.ContainsFunc(pods[i].Status.Conditions, func(cond corev1.PodCondition) bool {
				return cond.Type == corev1.PodScheduled && cond.Reason == corev1.PodReasonUnschedulable
			}) {
				return false, nil
			}
		}
		return len(pods) == count, nil
	})
}

// pods lists the pods of namespace with the labels of selector.
func (c *cluster) pods(ctx context.Context, namespace string, selector map[string]string) ([]corev1.Pod, error) {
	list, err := c.client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: labels.SelectorFromSet(selector).String()})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

// waitRunning returns when count pods with the labels are Running and
// Ready, and no other pod has them.
func (c *cluster) waitRunning(namespace string, selector map[string]string, count int) {
	c.t.Helper()
	c.eventually(fmt.Sprintf("%d running pods with %v", count, selector), func(ctx context.Context) (bool, error) {
		pods, err := c.pods(ctx, namespace, selector)
		if err != nil || len(pods) != count {
			return false, err
		}
		for i := range pods {
			if pods[i].Status.Phase != corev1.PodRunning || !podReady(&pods[i]) {
				return false, nil
			}
		}
		return true, nil
	})
}

// budget creates a PodDisruptionBudget over the pods with the labels of
// selector. It returns when the disruption controller has written a status
// for it that counts expected pods.
func (c *cluster) budget(name string, selector map[string]string, spec policyv1.PodDisruptionBudgetSpec, expected int32) {
	c.t.Helper()
	spec.Selector = &metav1.LabelSelector{MatchLabels: selector}
	c.createBudget(name, spec)
	c.waitBudget(name, func(s policyv1.PodDisruptionBudgetStatus) bool { return s.ExpectedPods == expected })
}

// createBudget creates a PodDisruptionBudget and does not wait for its
// status.
func (c *cluster) createBudget(name string, spec policyv1.PodDisruptionBudgetSpec) {
	c.t.Helper()
	_, err := c.client.PolicyV1().PodDisruptionBudgets(c.namespace).Create(c.t.Context(), &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec,
	}, metav1.CreateOptions{})
	if err != nil {
		c.t.Fatalf("creating the budget %s: %v", name, err)
	}
}

// waitBudget returns when the status of the budget is of its current
// generation and done holds for it.
func (c *cluster) waitBudget(name string, done func(policyv1.PodDisruptionBudgetStatus) bool) {
	c.t.Helper()
	var last policyv1.PodDisruptionBudgetStatus
	c.t.Cleanup(func() {
		if c.t.Failed() {
			c.t.Logf("the last status of the budget %s: %+v", name, last)
		}
	})
	c.eventually("the status of the budget "+name, func(ctx context.Context) (bool, error) {
		b, err := c.client.PolicyV1().PodDisruptionBudgets(c.namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		last = b.Status
		return b.Status.ObservedGeneration == b.Generation && done(b.Status), nil
	})
}

// makeUnready makes the pods of the deployment name report that their
// containers are not ready, as a failing readiness probe does. The pods
// stay Running.
func (c *cluster) makeUnready(name string) {
	c.t.Helper()
	pods, err := c.pods(c.t.Context(), c.namespace, map[string]string{"app": name})
	if err != nil {
		c.t.Fatalf("listing the pods of %s: %v", name, err)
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
		if _, err := c.client.CoreV1().Pods(c.namespace).UpdateStatus(c.t.Context(), pod, metav1.UpdateOptions{}); err != nil {
			c.t.Fatalf("setting the status of the pod %s: %v", pod.Name, err)
		}
	}
}

// refusedEvictions asks the eviction API, with a dry run, to evict each
// pod on the nodes of nodegroup, or on every node when nodegroup is "". It
// returns the pods that the API refuses, as namespace/name. The dry run
// makes every check of a real eviction and changes nothing.
func (c *cluster) refusedEvictions(nodegroup string) []string {
	c.t.Helper()
	ctx := c.t.Context()
	selector := ownedSelector
	if nodegroup != "" {
		selector = metav1.ListOptions{LabelSelector: labelNodegroup + "=" + nodegroup}
	}
	nodes, err := c.client.CoreV1().Nodes().List(ctx, selector)
	if err != nil {
		c.t.Fatalf("listing the nodes of %q: %v", nodegroup, err)
	}
	var refused []string
	for _, n := range nodes.Items {
		pods, err := c.client.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + n.Name})
		if err != nil {
			c.t.Fatalf("listing the pods of %s: %v", n.Name, err)
		}
		for _, pod := range pods.Items {
			// No retry: the API server answers some refusals with "try
			// again in 10 seconds", and the client would, ten times.
			err := c.client.CoreV1().RESTClient().Post().Namespace(pod.Namespace).Resource("pods").Name(pod.Name).SubResource("eviction").
				Body(&policyv1.Eviction{
					TypeMeta:      metav1.TypeMeta{APIVersion: "policy/v1", Kind: "Eviction"},
					ObjectMeta:    metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name},
					DeleteOptions: &metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}},
				}).MaxRetries(0).Do(ctx).Error()
			switch {
			case err == nil:
			// In a namespace that is ending, the API creates nothing, an
			// eviction included. A pod that is ending there is going
			// already: kubectl drain takes this answer so, and waits.
			case pod.DeletionTimestamp != nil && apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause):
			// 429 is a budget that allows no disruption, and 500 a pod that
			// more than one budget selects.
			case apierrors.IsTooManyRequests(err), apierrors.IsInternalError(err), apierrors.IsForbidden(err):
				refused = append(refused, pod.Namespace+"/"+pod.Name)
			default:
				c.t.Fatalf("evicting %s/%s: %v", pod.Namespace, pod.Name, err)
			}
		}
	}
	slices.Sort(refused)
	return refused
}

// cordon marks the named nodes unschedulable, as the first step of a drain.
func (c *cluster) cordon(names ...string) {
	c.t.Helper()
	for _, name := range names {
		patch := []byte(`{"spec":{"unschedulable":true}}`)
		if _, err := c.client.CoreV1().Nodes().Patch(c.t.Context(), name, types.StrategicMergePatchType, patch, metav1.PatchOptions{}); err != nil {
			c.t.Fatalf("cordoning the node %s: %v", name, err)
		}
	}
}

// drain evicts every pod of the named nodes through the eviction API, as
// EKS drains a node, and returns when the nodes hold no pod. An eviction
// that a budget refuses is tried again, after the controller of the pod
// has made its replacement. It returns how many evictions the API refused.
func (c *cluster) drain(names ...string) (refused int) {
	c.t.Helper()
	c.eventually(fmt.Sprintf("the pods of %q to go", names), func(ctx context.Context) (bool, error) {
		left := 0
		for _, name := range names {
			pods, err := c.client.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + name})
			if err != nil {
				return false, err
			}
			for _, pod := range pods.Items {
				left++
				err := c.client.PolicyV1().Evictions(pod.Namespace).Evict(ctx, &policyv1.Eviction{
					ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name},
				})
				switch {
				case err == nil, apierrors.IsNotFound(err):
				case apierrors.IsTooManyRequests(err):
					refused++
				default:
					return false, err
				}
			}
		}
		return left == 0, nil
	})
	return refused
}

// workload is the pod template of a controller: pods with the label
// app=name that the scheduler places on nodegroup.
func workload(name, nodegroup string) (selector *metav1.LabelSelector, template corev1.PodTemplateSpec) {
	app := map[string]string{"app": name}
	return &metav1.LabelSelector{MatchLabels: app}, corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: app}, Spec: podSpec(nodegroup)}
}

// statefulSet creates a stateful set whose pods run on nodegroup, with the
// label app=name. It returns when the pods are Running and Ready.
func (c *cluster) statefulSet(name, nodegroup string, replicas int32) {
	c.t.Helper()
	selector, template := workload(name, nodegroup)
	_, err := c.client.AppsV1().StatefulSets(c.namespace).Create(c.t.Context(), &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas, ServiceName: name, Selector: selector, Template: template,
			PodManagementPolicy: appsv1.ParallelPodManagement,
		},
	}, metav1.CreateOptions{})
	if err != nil {
		c.t.Fatalf("creating the stateful set %s: %v", name, err)
	}
	c.waitRunning(c.namespace, selector.MatchLabels, int(replicas))
}

// daemonSet creates a daemon set with one pod on each of the nodes of
// nodegroup, with the label app=name. It returns when pods of them are
// Running and Ready.
func (c *cluster) daemonSet(name, nodegroup string, pods int) {
	c.t.Helper()
	selector, template := workload(name, nodegroup)
	_, err := c.client.AppsV1().DaemonSets(c.namespace).Create(c.t.Context(), &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       appsv1.DaemonSetSpec{Selector: selector, Template: template},
	}, metav1.CreateOptions{})
	if err != nil {
		c.t.Fatalf("creating the daemon set %s: %v", name, err)
	}
	c.waitRunning(c.namespace, selector.MatchLabels, pods)
}

// barePods creates count pods that no controller owns, on nodegroup, with
// the label app=name. finalizers hold a pod in its end after a delete. It
// returns when the pods are Running and Ready.
func (c *cluster) barePods(name, nodegroup string, count int, finalizers ...string) {
	c.t.Helper()
	app := map[string]string{"app": name}
	for i := range count {
		_, err := c.client.CoreV1().Pods(c.namespace).Create(c.t.Context(), &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", name, i+1), Labels: app, Finalizers: finalizers},
			Spec:       podSpec(nodegroup),
		}, metav1.CreateOptions{})
		if err != nil {
			c.t.Fatalf("creating the pod %s-%d: %v", name, i+1, err)
		}
	}
	c.waitRunning(c.namespace, app, count)
}

// job creates a job with one pod on nodegroup, with the label app=name. It
// returns when the pod has succeeded: KWOK ends the pod of a job at once.
func (c *cluster) job(name, nodegroup string) {
	c.t.Helper()
	_, template := workload(name, nodegroup)
	template.Spec.RestartPolicy = corev1.RestartPolicyNever
	_, err := c.client.BatchV1().Jobs(c.namespace).Create(c.t.Context(), &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       batchv1.JobSpec{Template: template},
	}, metav1.CreateOptions{})
	if err != nil {
		c.t.Fatalf("creating the job %s: %v", name, err)
	}
	c.eventually("the pod of the job "+name+" to succeed", func(ctx context.Context) (bool, error) {
		pods, err := c.pods(ctx, c.namespace, map[string]string{"app": name})
		return err == nil && len(pods) == 1 && pods[0].Status.Phase == corev1.PodSucceeded, err
	})
}

// deletePods deletes the pods with the label app=name, with their grace
// period. A pod with a finalizer stays, with a deletion timestamp.
func (c *cluster) deletePods(name string) {
	c.t.Helper()
	selector := metav1.ListOptions{LabelSelector: "app=" + name}
	if err := c.client.CoreV1().Pods(c.namespace).DeleteCollection(c.t.Context(), metav1.DeleteOptions{}, selector); err != nil {
		c.t.Fatalf("deleting the pods of %s: %v", name, err)
	}
	c.eventually("the pods of "+name+" to have a deletion timestamp", func(ctx context.Context) (bool, error) {
		pods, err := c.pods(ctx, c.namespace, map[string]string{"app": name})
		if err != nil {
			return false, err
		}
		return !slices.ContainsFunc(pods, func(p corev1.Pod) bool { return p.DeletionTimestamp == nil }), nil
	})
}

// evict evicts one Running pod with the label app=name, for real.
func (c *cluster) evict(name string) {
	c.t.Helper()
	pods, err := c.pods(c.t.Context(), c.namespace, map[string]string{"app": name})
	if err != nil || len(pods) == 0 {
		c.t.Fatalf("no pod of %s to evict: %v", name, err)
	}
	if err := c.client.PolicyV1().Evictions(c.namespace).Evict(c.t.Context(), &policyv1.Eviction{
		ObjectMeta: metav1.ObjectMeta{Namespace: c.namespace, Name: pods[0].Name},
	}); err != nil {
		c.t.Fatalf("evicting %s: %v", pods[0].Name, err)
	}
}

// envClusterDir names the directory of the KWOK cluster, which holds the
// process IDs of the control plane of the binary runtime.
const envClusterDir = "REFRESH_KWOK_CLUSTER_DIR"

// pauseControllers stops the kube-controller-manager until the test ends:
// no controller writes a budget status, makes a pod, or ends a namespace.
// The API server, the scheduler, and KWOK go on. The pause must stay well
// under 10 seconds, the time after which the controller manager gives up
// its leader lease and exits.
//
// It skips the test when the cluster does not run as processes.
func (c *cluster) pauseControllers() {
	c.t.Helper()
	file := filepath.Join(os.Getenv(envClusterDir), "pids", "kube-controller-manager.pid")
	raw, err := os.ReadFile(file)
	if err != nil {
		c.t.Skipf("the controller manager cannot be paused: %v (only the binary runtime of KWOK keeps a process ID)", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		c.t.Fatalf("%s: %v", file, err)
	}
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		c.t.Fatalf("pausing the controller manager (%d): %v", pid, err)
	}
	c.t.Cleanup(func() {
		if err := syscall.Kill(pid, syscall.SIGCONT); err != nil {
			c.t.Errorf("resuming the controller manager (%d): %v", pid, err)
		}
	})
}
