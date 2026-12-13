package tui

import (
	"iter"
	"slices"
	"time"

	"github.com/dantech2000/refresh/internal/tui/state"
	"github.com/dantech2000/refresh/internal/view"
)

// logLine is one line of the merged log of a change.
type logLine struct {
	seq    uint64
	at     time.Time
	status view.Status
	text   string
}

// changeLog shows the log of the change, newest first: the lifecycle
// events and the node events of its rolls, merged by time. A frozen pane
// shows the entries up to the freeze.
func (m Model) changeLog(c state.Change, w, h int) Block {
	follow := Line{m.tok(view.Healthy, "following")}
	if m.frozen != nil {
		follow = Line{statusSeg(view.Warn, m.th.Mark(view.Warn)+" frozen")}
	}
	if m.warnOnly {
		follow = append(follow, sp(2), m.tok(view.Warn, "warnings only"))
	}
	out := Block{{}, joinRight(Line{sp(1), m.heading("Log")}, append(follow, sp(1)), w)}
	for l := range m.newestLines(c) {
		if len(out) >= h {
			break
		}
		if m.warnOnly && l.status != view.Warn && l.status != view.Fail {
			continue
		}

		out = append(out, Line{sp(1), dim(clock(l.at)), sp(1), m.mark(l.status), sp(1), sub(l.text)}.Fit(w))
	}
	if len(out) == 2 {
		out = append(out, Line{sp(1), dim("nothing yet")})
	}
	return out.fit(w, h)
}

// freeze is where space held the log: the lifecycle entries up to seq,
// and the node events up to at.
type freeze struct {
	seq uint64
	at  time.Time
}

// freezeLog holds the log of c as it is on screen now. The sequence
// number is the one of the last entry the state has, which can be above
// LastSeq of the view; the time is the clock of the screen, or the
// newest line when that is later.
func (m Model) freezeLog(c state.Change) freeze {
	f := freeze{at: m.now}
	if n := len(c.Log); n > 0 {
		f.seq = c.Log[n-1].Seq
	}
	for l := range m.newestLines(c) {
		if l.at.After(f.at) {
			f.at = l.at
		}
		break
	}
	return f
}

// logHistory is local to the renderer and holds one change. The backend
// publishes an immutable prefix until truncation. A cut may keep the
// original plan at the front, so compare the sequence at the old tail.
type logHistory struct {
	id       state.ChangeID
	consumed int
	last     uint64
	lines    []logLine
}

func compareLogTime(a, b logLine) int { return a.at.Compare(b.at) }

func (h *logHistory) update(c state.Change) []logLine {
	if h == nil {
		h = &logHistory{}
	}
	if h.id != c.ID || h.consumed > len(c.Log) || (h.consumed > 0 && c.Log[h.consumed-1].Seq != h.last) {
		*h = logHistory{id: c.ID}
	}
	if h.consumed == len(c.Log) {
		return h.lines
	}
	if h.consumed == 0 {
		h.lines = make([]logLine, 0, len(c.Log))
	}
	ordered := true
	for i := h.consumed; i < len(c.Log); i++ {
		e := &c.Log[i]
		status, text := eventText(e.Event)
		if text == "" {
			continue
		}
		if n := len(h.lines); n > 0 && e.At.Before(h.lines[n-1].at) {
			ordered = false
		}
		h.lines = append(h.lines, logLine{seq: e.Seq, at: e.At, status: status, text: text})
	}
	if !ordered {
		slices.SortStableFunc(h.lines, compareLogTime)
	}
	h.consumed = len(c.Log)
	h.last = c.Log[h.consumed-1].Seq
	return h.lines
}

// newestLines merges the two histories backwards. The caller can stop
// as soon as the pane fills, even when showing only warnings.
func (m Model) newestLines(c state.Change) iter.Seq[logLine] {
	return func(yield func(logLine) bool) {
		history := m.history.update(c)
		var nodes []logLine
		for _, events := range c.Nodes {
			for _, e := range events {
				if m.frozen != nil && e.At.After(m.frozen.at) {
					continue
				}
				s, text := nodeEventText(e.Kind)
				nodes = append(nodes, logLine{at: e.At, status: s, text: e.Node + " " + text})
			}
		}
		slices.SortStableFunc(nodes, compareLogTime)
		for len(nodes)+len(history) > 0 {
			i, j := len(history)-1, len(nodes)-1
			if i >= 0 && m.frozen != nil && history[i].seq > m.frozen.seq {
				history = history[:i]
				continue
			}
			if j >= 0 && (i < 0 || !nodes[j].at.Before(history[i].at)) {
				if !yield(nodes[j]) {
					return
				}
				nodes = nodes[:j]
			} else {
				if !yield(history[i]) {
					return
				}
				history = history[:i]
			}
		}
	}
}
