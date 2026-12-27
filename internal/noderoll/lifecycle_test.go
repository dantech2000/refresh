package noderoll

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestReusedNodeNameStartsFreshDrain(t *testing.T) {
	client := fake.NewClientset(pod("first", "node", corev1.PodRunning, false, false))
	o := listing(t, client, Identity{}, newClock())
	o.drains.refresh = watchPodRefresh
	snap := Snapshot{Draining: 1, Nodes: []NodeView{{Name: "node", Phase: PhaseDraining, key: "uid:old"}}}
	o.fillPodEviction(t.Context(), &snap)
	if snap.Nodes[0].PodsTotal != 1 {
		t.Fatal("missing first baseline")
	}
	if err := client.CoreV1().Pods("default").Delete(t.Context(), "first", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	snap.Nodes[0].key = "uid:new"
	o.fillPodEviction(t.Context(), &snap)
	if n := snap.Nodes[0]; n.PodsTotal != 0 || n.Pods != 0 {
		t.Fatalf("inherited previous drain: %+v", n)
	}
}
func TestWatchTransitions(t *testing.T) {
	var w watchHealth
	w.delivered()
	w.lags()
	if first, second := w.consume(), w.consume(); first != brokenWatch || second != brokenWatch {
		t.Fatal("old event masked lag")
	}
	w.delivered()
	if w.consume() != activeWatch || w.consume() != quietWatch {
		t.Fatal("delivery not consumed once")
	}
}
func TestWarningLifetimes(t *testing.T) {
	now := time.Now()
	old := &corev1.Event{Source: corev1.EventSource{Host: "node"}, LastTimestamp: metav1.NewTime(now.Add(-time.Minute))}
	names := map[string]time.Time{"node": now}
	if len(scopeWarnings([]*corev1.Event{old}, names, now)) != 0 {
		t.Fatal("inherited old warning")
	}
	old.Series = &corev1.EventSeries{LastObservedTime: metav1.NewMicroTime(now)}
	if len(scopeWarnings([]*corev1.Event{old}, names, now)) != 1 {
		t.Fatal("missing repeated warning")
	}
}
