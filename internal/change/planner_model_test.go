package change

import (
	"testing"
	"time"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/fleet"
)

// Compare the pre-submit decision with the permitted cases: either
// attach to the intended rollback or start inside the supported window.
func TestRollbackEligibilityModel(t *testing.T) {
	live, target := fleet.Version{Major: 1, Minor: 33}, fleet.Version{Major: 1, Minor: 32}
	now := time.Unix(1000000, 0)
	reads := rollbackReads{Now: now, Version: func(fleet.Version) versionOffered { return versionOffered{Offered: true} }, Insights: func() insightsRead { return insightsRead{} }}
	flights := []fleet.Update{{}, {Type: updateVersion, Version: live}, {Type: updateRollback, Version: live}, {Type: updateRollback, Version: target}}
	window := fleet.RollbackWindow + rollbackWindowSlack
	for mask := range 4 {
		for _, flight := range flights {
			for _, age := range []time.Duration{-1, 0, fleet.RollbackWindow - 1, fleet.RollbackWindow, window - 1, window} {
				snap := &fleet.Snapshot{Have: fleet.Have{Cluster: fleet.Collected, Updates: fleet.Collected}, Cluster: fleet.Cluster{Version: live, Status: apidoc.ClusterStatusActive}}
				if mask&1 != 0 {
					snap.Have.Updates = fleet.Failed
				}
				if mask&2 != 0 {
					snap.Cluster.Status = apidoc.ClusterStatusUpdating
				}
				flight.Status = apidoc.UpdateStatusInProgress
				snap.Updates = []fleet.Update{flight}
				if age >= 0 {
					snap.Updates = append(snap.Updates, fleet.Update{Version: live, Status: apidoc.UpdateStatusSuccessful, Type: updateVersion, CreatedAt: now.Add(-age)})
				}
				blockers, _, err := rollbackStillEligible(snap, RollbackRequest{}, reads, target)
				attach := flight.Type == updateRollback && flight.Version == target
				start := mask == 0 && flight.Type == "" && age >= 0 && age < window
				if err != nil || (len(blockers) == 0) != (mask&1 == 0 && (attach || start)) {
					t.Fatalf("mask %d flight %+v age %s: %v %v", mask, flight, age, blockers, err)
				}
			}
		}
	}
}

// Every subset of --only across zero, one and two hops. The group at
// the skew boundary must catch up before the first move, or block it.
func TestUpgradeScopeModel(t *testing.T) {
	for mask := range 8 {
		var only []Part
		for i, part := range []Part{PartControlPlane, PartAddons, PartNodegroups} {
			if mask&(1<<i) != 0 {
				only = append(only, part)
			}
		}
		for hops := range 3 {
			for _, skip := range []bool{false, true} {
				checkUpgradeScope(t, mask, hops, only, skip)
			}
		}
	}
}

func checkUpgradeScope(t *testing.T, mask, hops int, only []Part, skip bool) {
	t.Helper()
	live := fleet.Version{Major: 1, Minor: 33}
	old := live
	old.Minor -= fleet.KubeletSkew
	snap := &fleet.Snapshot{Have: fleet.Have{Cluster: fleet.Collected, Addons: fleet.Collected, Nodegroups: fleet.Collected}, Cluster: fleet.Cluster{Version: live, Status: apidoc.ClusterStatusActive},
		Nodegroups: []fleet.Nodegroup{{Name: "web", State: fleet.Collected, Version: old, Status: apidoc.NodegroupStatusActive}}}
	req := UpgradeRequest{Only: only, To: live, SkipInsights: true}
	req.To.Minor += hops
	if skip {
		req.SkipNodegroups = []string{"web"}
	}
	p, err := newUpgradePlanner(snap, req, upgradeReads{Version: func(fleet.Version) versionOffered { return versionOffered{Offered: true} }})
	refused := mask != 0 && ((hops > 0 && mask&1 == 0) || (hops > 1 && mask&2 == 0))
	if (err != nil) != refused {
		t.Fatalf("mask=%d hops=%d: %v", mask, hops, err)
	}
	if refused {
		return
	}
	cp := p.finish().Clusters[0]
	selected := !skip && (mask == 0 || mask&4 != 0)
	targets := rollTargetsOf(cp.Steps())
	if (len(cp.Blockers) > 0) != (hops > 0 && !selected) || len(targets) > 1 || (len(targets) == 1) != selected {
		t.Fatalf("mask=%d hops=%d skip=%v: blockers %v targets %v", mask, hops, skip, cp.Blockers, targets)
	}
	if selected && hops > 0 && cp.Phases[0].Ref.Hop != live {
		t.Fatalf("missing catch-up hop: %+v", cp.Phases)
	}
}
