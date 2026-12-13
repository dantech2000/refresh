package tui

import (
	"context"
	"fmt"
	"testing"

	"github.com/dantech2000/refresh/internal/change"
	"github.com/dantech2000/refresh/internal/noderoll"
	"github.com/dantech2000/refresh/internal/tui/state"
)

// maxFrameAllocs is the allocation gate of one frame of the Fleet screen
// at 200 clusters. The first measurement was 2,551 on a 231 by 64
// terminal (0.57 ms), and 945 for the Cluster screen; the gate leaves
// room for a column, not for a copy of the fleet.
const maxFrameAllocs = 4000

// maxChangeFrameAllocs is the gate of one frame of the Change screen with
// a 60-node roll and a full history after the first render.
const maxChangeFrameAllocs = 3500

func fleetModel(w, h int) Model {
	m := New(context.Background(), &scripted{}, colorTheme)
	m.w, m.h = w, h
	m.st, m.loaded, m.now = fleetState(200), true, now
	m.metrics = measureFleet(m.st.Clusters)
	m.sel = 100
	return m
}

func BenchmarkFleetFrame(b *testing.B) {
	m := fleetModel(231, 64)
	b.ReportAllocs()
	for b.Loop() {
		_ = m.render()
	}
}

func BenchmarkClusterFrame(b *testing.B) {
	m := fleetModel(231, 64)
	m.screen, m.sel = screenCluster, 5
	b.ReportAllocs()
	for b.Loop() {
		_ = m.render()
	}
}

// changeModel is fleetModel with a roll of 60 nodes on the Change screen
// and a log at the cap.
func changeModel(w, h int) Model {
	m := fleetModel(w, h)
	c := rollChange(1, true)
	step := c.Steps[0].Ref
	nodes := c.Progress[step].Nodes
	for i := range 60 {
		nodes.Snapshot.Nodes = append(nodes.Snapshot.Nodes, noderoll.NodeView{Name: fmt.Sprintf("ip-10-0-%d-%d.ec2.internal", i/10, i), Phase: noderoll.PhaseDraining, Pods: 3, PodsTotal: 9})
	}
	for i := range 4096 {
		c.Log = append(c.Log, change.LogEntry{Seq: uint64(i + 10), Event: change.Event{At: now, Kind: change.Notice, Text: fmt.Sprintf("Auto Scaling group eks-web: launched i-%06d", i)}})
	}
	m.st.Changes = []state.Change{c}
	m.screen = screenChange
	return m
}

func BenchmarkChangeFrame(b *testing.B) {
	m := changeModel(231, 64)
	b.ReportAllocs()
	for b.Loop() {
		_ = m.render()
	}
}

// A frame of the Fleet screen at 200 clusters renders the rows that fit,
// never the fleet, so its allocations do not grow with the fleet. A
// Change frame renders the log lines that fit, never the log.
func TestFrameAllocations(t *testing.T) {
	m := fleetModel(231, 64)
	if got := testing.AllocsPerRun(20, func() { _ = m.render() }); got > maxFrameAllocs {
		t.Fatalf("a Fleet frame at 200 clusters makes %.0f allocations, want at most %d", got, maxFrameAllocs)
	}
	m.screen, m.sel = screenCluster, 5
	if got := testing.AllocsPerRun(20, func() { _ = m.render() }); got > maxFrameAllocs {
		t.Fatalf("a Cluster frame makes %.0f allocations, want at most %d", got, maxFrameAllocs)
	}
	m = changeModel(231, 64)
	if got := testing.AllocsPerRun(20, func() { _ = m.render() }); got > maxChangeFrameAllocs {
		t.Fatalf("a Change frame with a log at the cap makes %.0f allocations, want at most %d", got, maxChangeFrameAllocs)
	}
}

func BenchmarkFleetThousand(b *testing.B) {
	m := fleetModel(146, 37)
	m.st = fleetState(1000)
	m.metrics = measureFleet(m.st.Clusters)
	b.ReportAllocs()
	for b.Loop() {
		_ = m.render()
	}
}

func BenchmarkNarrowResources(b *testing.B) {
	m := fleetModel(120, 37)
	snap := m.st.Clusters[0].Snapshot
	base := snap.Nodegroups[0]
	for i := len(snap.Nodegroups); i < 100; i++ {
		n := base
		n.Name = fmt.Sprintf("nodegroup-%03d", i)
		snap.Nodegroups = append(snap.Nodegroups, n)
	}
	b.ReportAllocs()
	for b.Loop() {
		_ = m.resources(snap, 54, 27)
	}
}

func TestChangeLogAllocationBudget(t *testing.T) {
	m := Model{history: &logHistory{}, th: colorTheme}
	small, large := notices(64), notices(4096)
	cost := func(c state.Change) float64 { return testing.AllocsPerRun(10, func() { _ = m.changeLog(c, 64, 30) }) }
	if a, b := cost(small), cost(large); b > a+5 {
		t.Errorf("allocations grew with history: %.0f to %.0f", a, b)
	}
}
