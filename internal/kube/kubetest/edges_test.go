package kubetest_test

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dantech2000/refresh/internal/fleet/fleettest"
)

// A node of no managed nodegroup (self-managed, Karpenter, Fargate,
// hybrid) has no eks.amazonaws.com/nodegroup label, and a selector on
// that label leaves it out. Its own labels are served.
func TestNodeOfNoNodegroup(t *testing.T) {
	w, _, client := newServer(t)
	w.Edit(func(s *fleettest.State) {
		c := s.Clusters[0]
		c.Nodes = append(c.Nodes,
			&fleettest.Node{Name: "self-1"},
			&fleettest.Node{Name: "fargate-1", Labels: map[string]string{"eks.amazonaws.com/compute-type": "fargate"}},
		)
	})
	ctx := testContext(t)
	all, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range all.Items {
		_, has := n.Labels["eks.amazonaws.com/nodegroup"]
		switch n.Name {
		case "self-1", "fargate-1":
			if has {
				t.Errorf("%s has the nodegroup label %v", n.Name, n.Labels)
			}
		default:
			if !has {
				t.Errorf("%s has no nodegroup label", n.Name)
			}
		}
		if n.Name == "fargate-1" && n.Labels["eks.amazonaws.com/compute-type"] != "fargate" {
			t.Errorf("fargate-1 lost its own label: %v", n.Labels)
		}
	}
	managed, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: "eks.amazonaws.com/nodegroup"})
	if err != nil {
		t.Fatal(err)
	}
	if len(managed.Items) != 4 {
		t.Errorf("%d nodes carry the nodegroup label, want the 4 managed ones", len(managed.Items))
	}
}

// A budget with maxUnavailable has no minAvailable in its spec.
func TestPDBMaxUnavailable(t *testing.T) {
	w, _, client := newServer(t)
	zero := int32(0)
	w.Edit(func(s *fleettest.State) {
		s.Clusters[0].PDBs[0].MaxUnavailable = &zero
	})
	list, err := client.PolicyV1().PodDisruptionBudgets("default").List(testContext(t), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	spec := list.Items[0].Spec
	if spec.MinAvailable != nil || spec.MaxUnavailable == nil || spec.MaxUnavailable.IntValue() != 0 {
		t.Errorf("spec = minAvailable %v, maxUnavailable %v; want maxUnavailable 0 alone", spec.MinAvailable, spec.MaxUnavailable)
	}
}

// The set-based part of the selector of a budget is served as
// matchExpressions, beside the labels.
func TestPDBSetBasedSelector(t *testing.T) {
	w, _, client := newServer(t)
	w.Edit(func(s *fleettest.State) {
		s.Clusters[0].PDBs[0].Expressions = []fleettest.SelectorRequirement{
			{Key: "tier", Operator: fleettest.SelectorIn, Values: []string{"front", "edge"}},
			{Key: "canary", Operator: fleettest.SelectorDoesNotExist},
		}
	})
	list, err := client.PolicyV1().PodDisruptionBudgets("default").List(testContext(t), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := &metav1.LabelSelector{
		MatchLabels: map[string]string{"app": "web"},
		MatchExpressions: []metav1.LabelSelectorRequirement{
			{Key: "tier", Operator: metav1.LabelSelectorOpIn, Values: []string{"front", "edge"}},
			{Key: "canary", Operator: metav1.LabelSelectorOpDoesNotExist},
		},
	}
	if diff := cmp.Diff(want, list.Items[0].Spec.Selector); diff != "" {
		t.Errorf("the selector (-want +got):\n%s", diff)
	}
}

// An event about a node is in the namespace default, whatever namespace
// the world gives it: a node has none, and the API server accepts such an
// event there only.
func TestNodeEventNamespace(t *testing.T) {
	w, _, client := newServer(t)
	w.Edit(func(s *fleettest.State) {
		c := s.Clusters[0]
		c.Events = append(c.Events, fleettest.Event{Namespace: "kube-system", Name: "n-1", Type: "Warning", Reason: "NodeNotReady", Kind: "Node", Object: "a-1"})
	})
	ctx := testContext(t)
	elsewhere, err := client.CoreV1().Events("kube-system").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(elsewhere.Items) != 0 {
		t.Errorf("kube-system has %d events, want none", len(elsewhere.Items))
	}
	inDefault, err := client.CoreV1().Events(metav1.NamespaceDefault).List(ctx, metav1.ListOptions{FieldSelector: "involvedObject.kind=Node"})
	if err != nil {
		t.Fatal(err)
	}
	if len(inDefault.Items) != 1 {
		t.Fatalf("default has %d events about a node, want 1", len(inDefault.Items))
	}
	if about := inDefault.Items[0].InvolvedObject; about.Namespace != "" || about.Name != "a-1" {
		t.Errorf("the event is about %+v, want the node a-1 with no namespace", about)
	}
}
