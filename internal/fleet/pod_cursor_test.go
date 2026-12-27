package fleet

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPodCursorRejectsCycles(t *testing.T) {
	tokens := []string{"a", "b", "a"}
	calls := 0
	got, err := countPods(t.Context(), map[string]bool{"node": true}, func(context.Context, metav1.ListOptions) (*corev1.PodList, error) {
		if calls == len(tokens) {
			t.Fatal("read past repeated token")
		}
		page := &corev1.PodList{ListMeta: metav1.ListMeta{Continue: tokens[calls]}, Items: []corev1.Pod{{Spec: corev1.PodSpec{NodeName: "node"}}}}
		calls++
		return page, nil
	})
	if err == nil || got != (Workloads{}) || calls != 3 {
		t.Fatalf("counts %v, err %v, calls %d", got, err, calls)
	}
}
