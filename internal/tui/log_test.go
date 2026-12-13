package tui

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dantech2000/refresh/internal/change"
	"github.com/dantech2000/refresh/internal/tui/state"
)

func notices(n int) state.Change {
	c := state.Change{ID: 1, Log: make([]change.LogEntry, n)}
	for i := range c.Log {
		c.Log[i] = change.LogEntry{Seq: uint64(i + 1), Event: change.Event{Kind: change.Notice, Text: fmt.Sprintf("notice %d", i+1), At: now.Add(time.Duration(i) * time.Second)}}
	}
	return c
}

func TestHistoryUsesWholePaneAndSurvivesTrim(t *testing.T) {
	m := Model{history: &logHistory{}}
	c := notices(40)
	rows := m.changeLog(c, 50, 30)
	if !strings.Contains(rows[29].Plain(), "notice 13") {
		t.Fatalf("last row: %q", rows[29].Plain())
	}
	c.Log = append(c.Log[:1:1], c.Log[20:]...)
	lines := slices.Collect(m.newestLines(c))
	if len(lines) != 21 || lines[20].seq != 1 || lines[19].seq != 21 {
		t.Fatalf("wrong trimmed history: %v", lines)
	}
	c.Log = append(c.Log, change.LogEntry{Seq: 41, Event: change.Event{At: now.Add(2 * time.Second), Kind: change.Notice, Text: "late"}})
	lines = slices.Collect(m.newestLines(c))
	if lines[20].text != "late" || lines[0].seq != 40 {
		t.Fatal("late event out of order")
	}
}

func BenchmarkChangeLog(b *testing.B) {
	for _, n := range []int{64, 4096} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			m := Model{history: &logHistory{}, th: colorTheme}
			c := notices(n)
			m.changeLog(c, 64, 30)
			b.ReportAllocs()
			for b.Loop() {
				_ = m.changeLog(c, 64, 30)
			}
		})
	}
}
