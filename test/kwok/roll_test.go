//go:build kwokcheck

package kwok_test

import (
	"context"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/dantech2000/refresh/internal/noderoll"
)

// TestKwokRollObserver runs the node observer of a roll against the real
// API, through the steps that EKS takes when it rolls a nodegroup: new
// nodes join, the old nodes are cordoned, their pods are evicted under a
// budget, and the old nodes go.
//
// The observer reads the nodes and the Warning events from the caches of
// two real watches, one with a label selector and one with a field
// selector, and the pods of a draining node with a field selector on the
// node name. The test fails when the caches do not fill, and when a
// snapshot does not come to show a step.
func TestKwokRollObserver(t *testing.T) {
	c := connect(t)
	c.addNodes(web, "web-1", "web-2")
	c.addNodes(api, "api-1")
	c.deploy("shop", web, 4, nil)
	c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(1)), 4)

	obs, err := noderoll.Attach(t.Context(), c.client, web, noderoll.Identity{}, noderoll.AttachOptions{})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer obs.Close()
	if !obs.Watching() {
		t.Fatalf("the caches of the watches did not fill within %s: the observer lists", noderoll.SyncLimit)
	}

	// until takes snapshots until one shows the step, and returns it.
	until := func(step string, shows func(noderoll.Snapshot) bool) noderoll.Snapshot {
		t.Helper()
		var snap noderoll.Snapshot
		c.eventually("a snapshot in which "+step, func(ctx context.Context) (bool, error) {
			var err error
			snap, err = obs.Snapshot(ctx)
			return err == nil && shows(snap), err
		})
		return snap
	}
	phases := func(s noderoll.Snapshot) map[string]noderoll.Phase {
		out := map[string]noderoll.Phase{}
		for _, n := range s.Nodes {
			out[n.Name] = n.Phase
		}
		return out
	}

	snap := until("the two old nodes are Ready", func(s noderoll.Snapshot) bool { return s.Total == 2 })
	if snap.ReadyTarget != 0 || snap.Draining != 0 || snap.Joining != 0 {
		t.Errorf("before the roll: %+v, want two old nodes that are Ready", snap)
	}

	c.addNodes(web, "web-3", "web-4")
	snap = until("the two new nodes are Ready", func(s noderoll.Snapshot) bool { return s.ReadyTarget == 2 })
	if snap.Total != 4 {
		t.Errorf("after the new nodes joined: %d nodes, want 4", snap.Total)
	}

	// A Warning event about an old node, and a Normal one that the field
	// selector of the watch leaves out. The API server accepts an event
	// about a node in the namespace default only.
	for _, e := range []corev1.Event{
		{ObjectMeta: metav1.ObjectMeta{Name: "drain-failed"}, Type: corev1.EventTypeWarning, Reason: "FailedDraining", Message: "cannot evict a pod"},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-ready"}, Type: corev1.EventTypeNormal, Reason: "NodeReady", Message: "the node is ready"},
	} {
		e.Labels = owned(nil)
		e.InvolvedObject = corev1.ObjectReference{Kind: "Node", Name: "web-1"}
		e.LastTimestamp = metav1.Now()
		if _, err := c.client.CoreV1().Events(metav1.NamespaceDefault).Create(t.Context(), &e, metav1.CreateOptions{}); err != nil {
			t.Fatalf("creating the event %s: %v", e.Name, err)
		}
	}

	c.cordon("web-1", "web-2")
	snap = until("the old nodes drain and the warning shows", func(s noderoll.Snapshot) bool {
		return s.Draining == 2 && len(s.Warnings) > 0
	})
	want := map[string]noderoll.Phase{"web-1": noderoll.PhaseDraining, "web-2": noderoll.PhaseDraining, "web-3": noderoll.PhaseReady, "web-4": noderoll.PhaseReady}
	if diff := cmp.Diff(want, phases(snap)); diff != "" {
		t.Errorf("the phases after the cordon (-want +got):\n%s", diff)
	}
	pods := 0
	atStart := map[string]int{}
	for _, n := range snap.Nodes {
		pods += n.Pods
		atStart[n.Name] = n.Pods
		if n.Phase == noderoll.PhaseDraining && len(n.PodList) != n.Pods {
			t.Errorf("%s: %d pods and %d names", n.Name, n.Pods, len(n.PodList))
		}
	}
	if pods != 4 {
		t.Errorf("the draining nodes hold %d pods, want the 4 of the deployment", pods)
	}
	wantWarnings := []noderoll.WarnEvent{{Node: "web-1", Object: "Node/web-1", Reason: "FailedDraining", Message: "cannot evict a pod"}}
	if diff := cmp.Diff(wantWarnings, snap.Warnings); diff != "" {
		t.Errorf("the warnings (-want +got):\n%s", diff)
	}

	refused := c.drain("web-1", "web-2")
	t.Logf("the drain ended; the budget refused %d evictions on the way", refused)
	c.waitRunning(c.namespace, map[string]string{"app": "shop"}, 4)
	snap = until("the old nodes hold no pod", func(s noderoll.Snapshot) bool {
		return !slices.ContainsFunc(s.Nodes, func(n noderoll.NodeView) bool { return n.Pods > 0 })
	})
	for _, n := range snap.Nodes {
		if n.PodsTotal != atStart[n.Name] {
			t.Errorf("%s: the snapshot says the node had %d pods when its drain began, want %d", n.Name, n.PodsTotal, atStart[n.Name])
		}
	}

	if err := c.client.CoreV1().Nodes().DeleteCollection(t.Context(), now, metav1.ListOptions{FieldSelector: "spec.unschedulable=true"}); err != nil {
		t.Fatalf("deleting the old nodes: %v", err)
	}
	snap = until("the old nodes are gone", func(s noderoll.Snapshot) bool { return s.Total == 2 })
	if diff := cmp.Diff(map[string]noderoll.Phase{"web-3": noderoll.PhaseReady, "web-4": noderoll.PhaseReady}, phases(snap)); diff != "" {
		t.Errorf("the phases after the roll (-want +got):\n%s", diff)
	}
	if snap.ReadyTarget != 2 || snap.Draining != 0 {
		t.Errorf("after the roll: %+v, want two new nodes that are Ready", snap)
	}
}
