package tui

import (
	"strconv"
	"strings"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/fleet"
	"github.com/dantech2000/refresh/internal/health"
	"github.com/dantech2000/refresh/internal/view"
)

// clusterScreen: the nodegroups and the add-ons of the selected cluster
// on the left, its readiness on the right.
func (m Model) clusterScreen(w, h int) Block {
	c := m.cluster()
	if c.Name == "" {
		return Block{{}, {sp(1), m.heading("Cluster")}, {}, {sp(1), dim("No cluster selected. The fleet screen lists them.")}}
	}
	head := Line{sp(1), m.heading(string(c.Name)), sp(2), sub(string(c.Region)), sp(2), tx(c.Version.String()), sp(2)}
	head = append(head, m.supportSeg(c)...)
	right := Line{m.tok(c.Status, statusText(c)), sp(1)}
	top := Block{{}, joinRight(head, right, w), append(Line{sp(1)}, hrule(w-2, m.bd)...)}
	bodyH := h - len(top)
	// Give full release identifiers room while keeping the readiness
	// pane at least 54 cells wide on larger terminals.
	lw := max(w*48/100, min(98, w-55))
	rw := w - lw - 1
	return append(top, hjoin(bodyH, col{m.resources(c.Snapshot, lw, bodyH), lw}, vrule(bodyH, m.bd), col{m.readinessPane(rw, bodyH), rw})...)
}

// resources lists the nodegroups and the add-ons of the snapshot.
func (m Model) resources(snap *fleet.Snapshot, w, h int) Block {
	if snap == nil {
		return Block{{sp(1), dim("Cluster data unavailable")}}.fit(w, h)
	}
	tables := m.tables(snap, w, h)
	out := append(Block{{}}, tables.nodegroups(m)...)
	out = append(out, Line{})
	if len(out) < h {
		out = append(out, tables.addons(m)...)
	}
	return out.fit(w, h)
}

// checks are the results of the last readiness run of the selected
// cluster, for the cursor of the cluster screen.
func (m Model) checks() []health.Result {
	r := m.cluster().Readiness
	if r == nil || r.Report == nil {
		return nil
	}
	return r.Report.Checks
}

// readinessPane shows the last readiness run of the selected cluster: the
// verdict, the checks with the selected one in full, and the insights
// that are not passing.
func (m Model) readinessPane(w, h int) Block {
	c := m.cluster()
	r := c.Readiness
	head := Line{sp(1), m.heading("Readiness"), sp(2)}
	switch {
	case r == nil:
		return Block{{}, head, {}, {sp(1), dim("No readiness run yet. Press r to run the checks.")}}.fit(w, h)
	case r.Running():
		head = append(head, m.tok(view.Progress, "checking "+dur(m.now.Sub(r.StartedAt))))
		return Block{{}, head, {}, {sp(1), dim("Reading the cluster, its insights, and its control-plane metrics.")}}.fit(w, h)
	case r.Err != "":
		head = append(head, m.tok(view.Fail, "could not read the cluster"))
		out := Block{{}, head, {}}
		for _, l := range wrap(r.Err, w-2) {
			out = append(out, Line{sp(1), role(view.RoleFail, l)})
		}
		return out.fit(w, h)
	}
	rep := r.Report
	head = append(head, m.readinessVerdict(r)...)
	head = append(head, sp(2), dim("checked "+clock(r.EndedAt)))
	out := Block{{}, head.Fit(w)}
	for _, reason := range rep.Reasons {
		for i, l := range wrap(reason.String(), w-4) {
			prefix := sp(3)
			if i == 0 {
				prefix = Seg{Text: " - ", Role: view.RoleSubtext}
			}
			out = append(out, Line{prefix, sub(l)})
		}
	}
	out = append(out, Line{})
	out = append(out, m.checkRows(rep.Checks, w)...)
	if m.checkSel < len(rep.Checks) {
		out = append(out, checkDetail(rep.Checks[m.checkSel], w)...)
	}
	// The insights that are not passing fill the rest.
	if room := h - len(out); room > 2 {
		out = append(out, m.insightRows(rep, w, room)...)
	}
	return out.fit(w, h)
}

// checkRows is one row for each check of a readiness run, with the marker
// on the selected one.
func (m Model) checkRows(checks []health.Result, w int) Block {
	nameW, markW := len("CHECK"), 0
	for _, ch := range checks {
		nameW = max(nameW, width(ch.Name))
		markW = max(markW, width(m.th.Mark(view.HealthStatus(ch.Outcome))))
	}
	nameW += 2
	out := make(Block, 0, len(checks))
	for i, ch := range checks {
		marker := sp(2)
		if i == m.checkSel {
			marker = role(view.RoleAccent, m.bd.Marker+" ")
		}
		status := view.HealthStatus(ch.Outcome)
		mark := m.mark(status)
		l := Line{sp(1), marker, mark, sp(markW - width(mark.Text) + 1)}
		name, message := tx(ch.Name), sub(ch.Message)
		if ch.Outcome == health.Skipped {
			name, message = dim(ch.Name), dim(ch.Message)
		}
		l = append(l, Line{name}.Fit(nameW)...)
		l = append(l, message).Fit(w)
		if i == m.checkSel {
			l = l.WithBG(view.RoleSurface)
		}
		out = append(out, l)
	}
	return out
}

// checkDetail is a check in full, after a blank line: its message, its
// details, and its findings.
func checkDetail(ch health.Result, w int) Block {
	out := Block{{}}
	for _, l := range wrap(ch.Message, w-4) {
		out = append(out, Line{sp(3), tx(l)})
	}
	for _, d := range ch.Details {
		for _, l := range wrap(d, w-4) {
			out = append(out, Line{sp(3), sub(l)})
		}
	}
	if n := len(ch.Findings); n > 0 {
		out = append(out, Line{sp(3), dim(plural(n, "finding") + ": " + strings.Join(ch.Findings, ", "))}.Fit(w))
	}
	return out
}

// insightRows is the insights section of a readiness run, after a blank
// line: the heading with the counts, and the insights that are not
// passing, as many as fit in room lines.
func (m Model) insightRows(rep *health.ReadinessReport, w, room int) Block {
	out := Block{{}, {sp(1), m.heading("Insights"), sp(2), dim(insightCounts(rep))}}
	notPassing := 0
	for _, in := range rep.Insights {
		if in.Status == apidoc.InsightStatusPassing {
			continue
		}
		notPassing++
		if len(out) >= room {
			continue
		}
		l := Line{sp(1), m.mark(view.InsightStatus(in.Status)), sp(1)}
		l = append(l, Line{tx(in.Name)}.Fit(min(40, w/2))...)
		out = append(out, append(l, sp(1), sub(in.StatusReason)).Fit(w))
	}
	if notPassing == 0 && rep.InsightsEvaluated && len(rep.Insights) > 0 {
		out = append(out, Line{sp(1), m.tok(view.Healthy, "every insight is passing")})
	}
	return out
}

// insightCounts is the summary of the insights of a report.
func insightCounts(rep *health.ReadinessReport) string {
	if !rep.InsightsEvaluated {
		return "could not be read"
	}
	c := apidoc.CountInsights(rep.Insights)
	var parts []string
	for _, count := range []struct {
		n    int
		word string
	}{{c.Error, "error"}, {c.Warning, "warning"}, {c.Passing, "passing"}, {c.Unknown, "unknown"}} {
		if count.n > 0 {
			parts = append(parts, strconv.Itoa(count.n)+" "+count.word)
		}
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ", ")
}

// outcomeStatus maps the outcome of a check to the status that paints it.
func outcomeStatus(o health.Outcome) view.Status {
	if o == health.Skipped {
		return view.Neutral
	}
	if status := view.HealthStatus(o); status != view.NoStatus {
		return status
	}
	return view.Unknown
}
