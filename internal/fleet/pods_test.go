package fleet

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestCountPodsPages(t *testing.T) {
	expired := errors.New("expired cursor")
	for _, failure := range []error{nil, expired} {
		calls := 0
		got, err := countPods(t.Context(), map[string]bool{"ours": true}, func(_ context.Context, o metav1.ListOptions) (*corev1.PodList, error) {
			calls++
			if o.Limit == 0 || o.FieldSelector != "status.phase!=Succeeded" {
				t.Fatal(o)
			}
			p := &corev1.PodList{}
			switch calls {
			case 1:
				if o.Continue != "" {
					t.Fatal(o)
				}
				p.Continue = "next"
			case 2:
				if o.Continue != "next" {
					t.Fatal(o)
				}
				if failure != nil {
					return nil, failure
				}
			default:
				t.Fatal("unexpected request")
			}
			p.Items = []corev1.Pod{
				{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system"}, Spec: corev1.PodSpec{NodeName: "ours"}},
				{Spec: corev1.PodSpec{NodeName: "other"}},
				{Spec: corev1.PodSpec{NodeName: "ours"}, Status: corev1.PodStatus{Phase: corev1.PodSucceeded}},
			}
			return p, nil
		})
		want := Workloads{Pods: 2, SystemPods: 2}
		if failure != nil {
			want = Workloads{}
		}
		if calls != 2 || got != want || !errors.Is(err, failure) {
			t.Errorf("calls %d, got %v %v", calls, got, err)
		}
	}
}

func BenchmarkCountPods10000(b *testing.B) {
	nodes := map[string]bool{"ours": true}
	page := corev1.PodList{Items: make([]corev1.Pod, 500)}
	for i := range page.Items {
		page.Items[i].Spec.NodeName = "ours"
	}
	b.ReportAllocs()
	for b.Loop() {
		pages := 20
		got, err := countPods(b.Context(), nodes, func(context.Context, metav1.ListOptions) (*corev1.PodList, error) {
			pages--
			page.Continue = "more"
			if pages == 0 {
				page.Continue = ""
			}
			return &page, nil
		})
		if err != nil || got.Pods != 10000 {
			b.Fatal(got, err)
		}
	}
}
