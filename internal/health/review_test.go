package health

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	cw "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/dantech2000/refresh/internal/fleet"
	core "k8s.io/api/core/v1"
)

func TestMissingEvidence(t *testing.T) {
	snap := &fleet.Snapshot{Have: fleet.Have{Cluster: fleet.Collected, Nodegroups: fleet.Failed, Addons: fleet.Failed}, Cluster: fleet.Cluster{Version: fleet.Version{Major: 1, Minor: 33}}}
	in := &Input{Snapshot: snap}
	if r := runVersionSkew(t.Context(), in); r.Outcome != Unreadable {
		t.Fatal(r)
	}
	snap.Nodegroups = []fleet.Nodegroup{{Name: "ng", State: fleet.Collected}}
	if _, ok := targetsDesired(snap, []string{"ng"}); ok {
		t.Fatal("unknown size treated as zero")
	}
	for _, phase := range []core.PodPhase{"", core.PodRunning} {
		if podProblem(&core.Pod{Status: core.PodStatus{Phase: phase}}) == "" {
			t.Fatal("missing status passed")
		}
	}
	for _, status := range []cw.StatusCode{cw.StatusCodeForbidden, cw.StatusCodeInternalError, cw.StatusCodePartialData} {
		if _, err := checkedMetrics([]cw.MetricDataResult{{Id: aws.String("cpu"), StatusCode: status}}); err == nil {
			t.Fatal(status)
		}
	}
}
