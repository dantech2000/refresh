package tui

import (
	"slices"
	"testing"

	"github.com/dantech2000/refresh/internal/view"
)

func TestFrozenHistorySurvivesRetention(t *testing.T) {
	h := newHarness(t, 120, 40, colorTheme)
	c := rollChange(1, false)
	h.state(withChanges(fleetState(3), c))
	h.keys("3", "space")
	before := slices.Collect(h.m.newestLines(c))
	c.Log = nil
	c.Nodes = nil
	if after := slices.Collect(h.m.newestLines(c)); len(before) == 0 || !slices.Equal(after, before) {
		t.Fatal("retention rewrote frozen lines")
	}
	h.state(withChanges(fleetState(3), finishedChange(2)))
	if h.m.frozen != nil {
		t.Fatal("another change inherited the freeze")
	}
}
func TestWithdrawPendingPause(t *testing.T) {
	h := newHarness(t, 120, 40, colorTheme)
	c := upgradeChange(1, false)
	c.PauseRequested = true
	h.state(withChanges(fleetState(3), c))
	h.keys("3", "P")
	if !slices.Equal(h.b.calls, []string{"resume 1"}) {
		t.Fatalf("calls %v", h.b.calls)
	}
}
func TestStaleStartReply(t *testing.T) {
	h := newHarness(t, 120, 40, colorTheme)
	p := proposalOf(2, nil, rollPlan())
	h.m.confirm = &p
	h.m.starting = true
	h.m.applyStarted(startedMsg{proposal: 1, id: 3})
	if h.m.inputMode() != startingChange || h.m.focusAfter != 0 {
		t.Fatal("stale start changed focus")
	}
	h.m.applyStarted(startedMsg{proposal: 2, id: 4})
	if h.m.quit() != nil || !h.m.quitArmed() {
		t.Fatal("quit skipped warning before first publication")
	}
	h.m.say(view.Warn, "another notice")
	if h.m.quitArmed() {
		t.Fatal("replacement notice left quit armed")
	}
}
