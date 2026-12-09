package apidoc

import (
	"slices"
	"testing"

	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
)

// Each status type has every value of its EKS enum, spelled as EKS spells
// it. A value that the SDK adds fails here, so the constants stay whole.
func TestStatuses_MatchEKS(t *testing.T) {
	check := func(name string, got, want []string) {
		t.Helper()
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s = %v, EKS has %v", name, got, want)
		}
	}
	check("ClusterStatus", strs(ClusterStatusCreating, ClusterStatusActive, ClusterStatusDeleting, ClusterStatusFailed, ClusterStatusUpdating, ClusterStatusPending),
		strs(ekstypes.ClusterStatus("").Values()...))
	check("NodegroupStatus", strs(NodegroupStatusCreating, NodegroupStatusActive, NodegroupStatusUpdating, NodegroupStatusDeleting, NodegroupStatusCreateFailed, NodegroupStatusDeleteFailed, NodegroupStatusDegraded),
		strs(ekstypes.NodegroupStatus("").Values()...))
	check("AddonStatus", strs(AddonStatusCreating, AddonStatusActive, AddonStatusCreateFailed, AddonStatusUpdating, AddonStatusDeleting, AddonStatusDeleteFailed, AddonStatusDegraded, AddonStatusUpdateFailed),
		strs(ekstypes.AddonStatus("").Values()...))
	check("InsightStatus", strs(InsightStatusPassing, InsightStatusWarning, InsightStatusError, InsightStatusUnknown),
		strs(ekstypes.InsightStatusValue("").Values()...))
	check("UpdateStatus", strs(UpdateStatusInProgress, UpdateStatusFailed, UpdateStatusCancelled, UpdateStatusSuccessful),
		strs(ekstypes.UpdateStatus("").Values()...))
	if AMITypeCustom != string(ekstypes.AMITypesCustom) {
		t.Errorf("AMITypeCustom = %q, EKS has %q", AMITypeCustom, ekstypes.AMITypesCustom)
	}
}

func strs[S ~string](values ...S) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = string(v)
	}
	return out
}
