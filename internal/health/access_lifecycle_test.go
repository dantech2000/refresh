package health

import (
	"net"
	"syscall"
	"testing"

	"github.com/dantech2000/refresh/internal/fleet"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestPodAnswerPreventsUnreachableFallback(t *testing.T) {
	client := fake.NewClientset()
	client.PrependReactor("list", "nodes", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}
	})
	results := Run(t.Context(), Verify(nil, Baseline{Taken: true}, WaitOptions{}), &Input{Snapshot: &fleet.Snapshot{}, Kube: client})
	if results[1].Outcome != Unreadable || results[2].Outcome != Unreadable || results[3].Outcome != Pass {
		t.Fatalf("mixed reads: %+v", results)
	}
}
