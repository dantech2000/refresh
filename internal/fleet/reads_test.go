package fleet_test

import (
	"testing"

	"github.com/dantech2000/refresh/internal/fleet"
)

func TestReadScopes(t *testing.T) {
	background, status := fleet.BackgroundRead(), fleet.StatusRead()
	if background.Updates || background.Compute || background.AMIAge || !background.AMI || !background.LatestAddons || !background.Support {
		t.Fatalf("background = %+v", background)
	}
	if !status.Compute || !status.AMIAge || status.Updates {
		t.Fatalf("status = %+v", status)
	}
	first := fleet.NodegroupDetailRead("web", true)
	second := fleet.NodegroupDetailRead("db", false)
	if len(first.OnlyNodegroups) != 1 || first.OnlyNodegroups[0] != "web" || !first.Instances || len(second.OnlyNodegroups) != 1 || second.OnlyNodegroups[0] != "db" || second.Instances {
		t.Fatalf("detail requests = %+v and %+v", first, second)
	}
}
