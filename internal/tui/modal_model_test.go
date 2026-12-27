package tui

import (
	"testing"

	"github.com/dantech2000/refresh/internal/tui/state"
)

// TestGateVisibilityModel checks all orders of the start reply, the first
// state carrying its question, and one tick. A repeated confirmation key
// must not answer a gate that has spent the delay behind the start dialog.
func TestGateVisibilityModel(t *testing.T) {
	for _, order := range []string{"spt", "stp", "pst", "pts", "tsp", "tps"} {
		h := newHarness(t, 120, 40, colorTheme)
		st := writable(fleetState(1))
		st.Clusters[0].Snapshot.Nodegroups[1].AMI.Current = "ami-0"
		h.state(st)
		h.b.proposal = proposalOf(5, state.RollNodegroup{Cluster: h.m.cluster().Key, Name: "web"}, rollPlan())
		h.b.started = 9
		h.keys("p")
		pending, cmd := h.m.key("y")
		h.m = pending
		enabled := false
		for i, op := range order {
			switch op {
			case 's':
				h.update(cmd())
			case 'p':
				h.state(withChanges(writable(fleetState(1)), rollChange(9, true)))
			case 't':
				h.tick(now.Add(answerDelay))
				enabled = i == 2
			}
			_, answer := h.m.key("y")
			if (answer != nil) != enabled {
				t.Errorf("%s: answer enabled = %t, want %t", order[:i+1], answer != nil, enabled)
			}
		}
		h.tick(now.Add(2 * answerDelay))
		h.keys("y")
		if len(h.b.starts) != 1 || len(h.b.calls) != 1 || h.b.calls[0] != "answer 9 3 true" {
			t.Errorf("%s: starts %v, calls %v", order, h.b.starts, h.b.calls)
		}
	}
}
