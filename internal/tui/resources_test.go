package tui

import (
	"strings"
	"testing"

	"github.com/dantech2000/refresh/internal/fleet"
	"github.com/dantech2000/refresh/internal/view"
)

func TestResourceTables(t *testing.T) {
	snap := stale(cluster("prod", "us-east-1", "1.33")).Snapshot
	snap.Nodegroups[1].Status = "UPDATE_FAILED"
	snap.Addons[1].Status = "DEGRADED"
	for _, th := range []view.Theme{{}, {Unicode: true}} {
		m := Model{th: th}
		for _, tc := range []struct {
			w    int
			want []string
		}{
			{110, []string{"STATUS", "VERSION", "AMI", "NODES", "MIN-MAX", "1-5", "Outdated", "Latest", "HEALTH", "Failed", "LATEST", "v1.11.3-eksbuild.2"}},
			{36, []string{"api", "web", "coredns", "vpc-cni"}},
		} {
			lines := m.resources(snap, tc.w, 12)
			var b strings.Builder
			for _, l := range lines {
				if l.Width() > tc.w {
					t.Errorf("line wider than %d", tc.w)
				}
				for _, s := range l {
					b.WriteString(s.Text)
				}
				b.WriteByte('\n')
			}
			for _, want := range append(tc.want, th.Mark(view.Fail)+" UPDATE_FAILED", th.Mark(view.Fail)+" DEGRADED") {
				if !strings.Contains(b.String(), want) {
					t.Errorf("missing %q in\n%s", want, b.String())
				}
			}
		}
	}
}

func TestResourceEmptyAndIncomplete(t *testing.T) {
	m := Model{}
	for _, rows := range []Block{m.nodegroupRows(&fleet.Snapshot{}, 60, 10), m.addonRows(nil, 60, 10)} {
		if len(rows) != 2 {
			t.Errorf("empty section has a table header: %v", rows)
		}
	}
	rows := m.addonRows([]fleet.Addon{{Name: "unread"}}, 90, 10)
	var b strings.Builder
	for _, s := range rows[2] {
		b.WriteString(s.Text)
	}
	if !strings.Contains(b.String(), "[?] unknown") || strings.Contains(b.String(), "current") {
		t.Error(b.String())
	}
}

func TestFleetSpareRowsFollowSelection(t *testing.T) {
	h := newHarness(t, 146, 40, colorTheme)
	st := fleetState(2)
	st.Clusters[1].Snapshot.Nodegroups[0].Name = "other-api"
	h.state(st)
	h.contains("MIN-MAX", "coredns")
	h.lacks("other-api")
	h.keys("down")
	h.contains("other-api")
	h.keys("enter")
	h.contains("v1.11.1-eksbuild.1", "v1.11.3-eksbuild.2")
}

func TestFleetKeepsClusterRowsBeforePreview(t *testing.T) {
	h := newHarness(t, 146, 30, colorTheme)
	h.state(fleetState(30))
	h.contains("below")
	h.lacks("MIN-MAX", "LATEST")
}
