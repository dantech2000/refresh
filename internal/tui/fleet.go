package tui

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/fleet"
	"github.com/dantech2000/refresh/internal/tui/state"
	"github.com/dantech2000/refresh/internal/view"
)

// fleetMetrics is shared by the table and feed. Recalculate it when
// the backend publishes different rows, never for a clock tick.
type fleetMetrics struct {
	nameWidth, regionWidth int
	attention, changing    int
}

func measureFleet(rows []state.Cluster) fleetMetrics {
	var f fleetMetrics
	for i := range rows {
		c := &rows[i]
		f.nameWidth = max(f.nameWidth, width(string(c.Name)))
		f.regionWidth = max(f.regionWidth, width(string(c.Region)))
		switch c.Status {
		case view.Warn, view.Fail:
			f.attention++
		case view.Progress:
			f.changing++
		}
	}
	return f
}

// fleetScreen: the cluster table and the selected cluster's card on the
// left, the fleet feed on the right.
func (m Model) fleetScreen(w, h int) Block {
	lw := w * 62 / 100
	rw := w - lw - 1
	return hjoin(h, col{m.fleetTable(lw, h), lw}, vrule(h, m.bd), col{m.fleetFeed(rw, h), rw})
}

type fleetCol struct {
	id    view.ColumnID
	title string
	w     int
}

// fleetCols sizes the fleet table's columns to the names in the fleet:
// the cluster and region columns fit their longest value (within limits),
// and STATUS takes the rest. Every cell but the last leaves one space
// before the next.
func (m Model) fleetCols(w int) []fleetCol {
	nameW, regionW := m.metrics.nameWidth, m.metrics.regionWidth
	nameW, regionW = max(min(nameW, 30), 12)+1, max(min(regionW, 15), 10)+1
	cols := []fleetCol{{view.ColumnMarker, "", 2}, {view.ColumnCluster, "CLUSTER", nameW}, {view.ColumnRegion, "REGION", regionW}, {view.ColumnVersion, "VERSION", 13}, {view.ColumnNodegroups, "NODEGROUPS", 14}, {view.ColumnAddons, "ADD-ONS", 11}, {view.ColumnStatus, "STATUS", 0}}
	const statusMin = 14
	used := func() int {
		n := 2 // the table's indent and right edge
		for _, c := range cols {
			n += c.w
		}
		return n
	}
	// A narrow pane keeps the names readable: REGION goes first, then
	// NODEGROUPS and ADD-ONS (the card below shows them for the selected
	// cluster), and only then does CLUSTER shrink.
	for _, drop := range []view.ColumnID{view.ColumnRegion, view.ColumnNodegroups, view.ColumnAddons} {
		if used()+statusMin <= w {
			break
		}
		cols = slices.DeleteFunc(cols, func(c fleetCol) bool { return c.id == drop })
	}
	if over := used() + statusMin - w; over > 0 {
		cols[1].w = max(12, cols[1].w-over)
	}
	cols[len(cols)-1].w = max(10, w-used())
	return cols
}

func (m Model) fleetTable(w, h int) Block {
	out := Block{
		{},
		{sp(1), m.heading("Fleet"), sp(2), dim(fmt.Sprintf("%s · %d need attention · %d changing", plural(len(m.st.Clusters), "cluster"), m.metrics.attention, m.metrics.changing))},
	}
	cols := m.fleetCols(w)
	head := Line{sp(1)}
	for _, c := range cols {
		head = append(head, Seg{Text: padRight(c.title, c.w), Role: view.RoleDim, Bold: true})
	}
	out = append(out, head, append(Line{sp(1)}, hrule(w-2, m.bd)...))
	if len(m.st.Clusters) == 0 {
		return append(out, m.fleetEmpty(w)...).fit(w, h)
	}
	// The rows that fit above the selected cluster's card; the window
	// keeps the selection in view. A pane too short for five rows and the
	// card drops the card.
	card := m.clusterCard(w - 2)
	rowsH := h - len(out) - 1 - len(card)
	if rowsH < 5 {
		card, rowsH = nil, h-len(out)
	}
	first, last := 0, len(m.st.Clusters)
	if last > rowsH {
		window := max(1, rowsH-1) // one line says what is above and below
		first = min(max(0, m.sel-window/2), last-window)
		last = first + window
	}
	for i := first; i < last; i++ {
		out = append(out, m.fleetRow(cols, m.st.Clusters[i], i == m.sel, w))
	}
	if first > 0 || last < len(m.st.Clusters) {
		var more []string
		if first > 0 {
			more = append(more, fmt.Sprintf("%d above", first))
		}
		if n := len(m.st.Clusters) - last; n > 0 {
			more = append(more, fmt.Sprintf("%d below", n))
		}
		out = append(out, Line{sp(3), dim(strings.Join(more, " · "))})
	}
	if card != nil {
		out = append(out, Line{})
		out = append(out, card.indent(1)...)
		// Use spare rows without displacing clusters or showing a partial
		// resource table. The cluster screen has the same tables in full.
		if snap := m.cluster().Snapshot; snap != nil {
			if n := len(snap.Nodegroups); n > 0 && h-len(out) >= n+3 {
				out = append(out, Line{})
				out = append(out, m.tables(snap, w-1, h).nodegroups(m)...)
			}
			if n := len(snap.Addons); n > 0 && h-len(out) >= n+3 {
				out = append(out, Line{})
				out = append(out, m.tables(snap, w-1, h).addons(m)...)
			}
		}
	}
	return out.fit(w, h)
}

// fleetEmpty is the body of the fleet table with no cluster to list: why
// the sweep failed, that it still runs, or that it found none.
func (m Model) fleetEmpty(w int) Block {
	out := Block{{}}
	switch {
	case m.st.Sweep.Error != "":
		// No region answered: say why, not "no clusters".
		for i, para := range strings.Split(m.st.Sweep.Error, "\n") {
			r := view.RoleDim
			if i == 0 {
				r = view.RoleFail
			}
			for _, l := range wrap(para, w-4) {
				out = append(out, Line{sp(2), role(r, l)})
			}
		}
	case m.st.Sweep.EndedAt.IsZero():
		// The first sweep has not ended: nothing is known yet.
		out = append(out, Line{sp(2), m.tok(view.Progress, "Sweeping the regions for EKS clusters")},
			Line{sp(2), dim("A large fleet, or many regions, takes a few seconds.")})
	default:
		out = append(out, Line{sp(2), tx("No EKS clusters in the regions swept.")},
			Line{sp(2), dim("The header counts the regions swept; pick others with -r, or all with -A.")})
	}
	return out
}

// fleetRow is the row of one cluster in the fleet table. The row of the
// selected cluster has the marker and fills the width of the pane.
func (m Model) fleetRow(cols []fleetCol, c state.Cluster, selected bool, w int) Line {
	// Most cells contain a value, padding and a separator.
	row := make(Line, 1, 1+3*len(cols))
	row[0] = sp(1)
	for j, fc := range cols {
		cell := m.fleetCell(fc.id, c)
		if j > 0 && j < len(cols)-1 {
			row = append(row, cell.Fit(fc.w-1)...)
			row = append(row, sp(1))
			continue
		}
		row = append(row, cell.Fit(fc.w)...)
	}
	if selected {
		row[1] = role(view.RoleAccent, m.bd.Marker+" ")
		row = row.Fit(w).WithBG(view.RoleSurface)
	}
	return row
}

// fleetCell is the cell of one cluster in the named column of the fleet
// table.
func (m Model) fleetCell(column view.ColumnID, c state.Cluster) Line {
	switch column {
	case view.ColumnMarker:
		return Line{sp(2)}
	case view.ColumnCluster:
		return Line{tx(string(c.Name))}
	case view.ColumnRegion:
		return Line{sub(string(c.Region))}
	case view.ColumnVersion:
		return m.versionCell(c)
	case view.ColumnNodegroups:
		return m.nodegroupsCell(c)
	case view.ColumnAddons:
		return m.addonsCell(c)
	case view.ColumnStatus:
		return Line{m.tok(c.Status, statusText(c))}
	}
	return nil
}

// versionCell is the VERSION cell: the version of the control plane, with
// its support tier when that is past standard, or the mark of an upgrade
// in flight.
func (m Model) versionCell(c state.Cluster) Line {
	if c.Snapshot == nil || c.Snapshot.Have.Cluster != fleet.Collected {
		return Line{dim("?")}
	}
	l := Line{tx(c.Version.String())}
	switch {
	case c.Support == apidoc.SupportExtended:
		return append(l, sp(1), statusSeg(view.Fail, "ext"))
	case c.Support == apidoc.SupportUnsupported:
		return append(l, sp(1), statusSeg(view.Fail, "eol"))
	case c.ChangingKind(apidoc.StepControlPlane):
		return append(l, sp(1), m.mark(view.Progress))
	}
	return l
}

// nodegroupsCell is the NODEGROUPS cell: how many there are, and whether
// one rolls, is stale, or could not be read.
func (m Model) nodegroupsCell(c state.Cluster) Line {
	if c.Snapshot == nil {
		return Line{dim("?")}
	}
	l := Line{tx(strconv.Itoa(len(c.Snapshot.Nodegroups))), sp(1)}
	if !c.Snapshot.Have.Nodegroups.Listed() {
		return Line{dim("?")}
	}
	stale := 0
	for _, n := range c.Snapshot.Nodegroups {
		if status, _ := n.AMIStatus(); status == apidoc.AMIOutdated || behindCP(c.Snapshot, n) {
			stale++
		}
	}
	unread := c.Findings.UnreadAMIs + c.Findings.UncomparedAMIs
	switch {
	case c.ChangingKind(apidoc.StepNodegroup):
		return append(l, m.mark(view.Progress))
	case stale > 0:
		return append(l, m.tok(view.Warn, fmt.Sprintf("%d stale", stale)))
	case unread > 0:
		// An AMI that could not be read is not current: say so.
		return append(l, dim(fmt.Sprintf("? %d unknown", unread)))
	}
	return append(l, m.mark(view.Healthy))
}

// addonsCell is the ADD-ONS cell: whether an add-on updates, how many are
// stale, or that all are current.
func (m Model) addonsCell(c state.Cluster) Line {
	switch {
	case c.Snapshot == nil:
		return Line{dim("?")}
	case !c.Snapshot.Have.Addons.Listed():
		return Line{dim("?")}
	case c.ChangingKind(apidoc.StepAddon):
		return Line{m.tok(view.Progress, "updating")}
	case len(c.Findings.BehindAddons) > 0:
		return Line{m.tok(view.Warn, fmt.Sprintf("%d stale", len(c.Findings.BehindAddons)))}
	}
	if !addonsKnown(c.Snapshot) {
		return Line{dim("unknown")}
	}
	return Line{m.tok(view.Healthy, "current")}
}

func addonsKnown(s *fleet.Snapshot) bool {
	if s == nil || s.Have.Addons != fleet.Collected {
		return false
	}
	for _, a := range s.Addons {
		if _, ok := a.Behind(); !ok {
			return false
		}
	}
	return true
}

// statusText is the one phrase of the STATUS column.
func statusText(c state.Cluster) string {
	switch c.Status {
	case view.Fail, view.Warn:
		switch {
		case c.Findings.Support == apidoc.SupportUnsupported:
			return "unsupported"
		case c.Findings.Support == apidoc.SupportExtended:
			return "extended support"
		case c.Findings.HealthIssues > 0:
			return "issues"
		}
		return "needs attention"
	case view.Progress:
		return c.InFlight[0].String()
	case view.Unknown:
		if c.Incomplete {
			return "incomplete"
		}
		return "unknown"
	}
	return "current"
}

// clusterCard summarizes the selected cluster: the version and support,
// the readiness, and what is stale.
func (m Model) clusterCard(w int) Block {
	c := m.cluster()
	if c.Name == "" {
		return nil
	}
	snap := c.Snapshot
	var body Block
	if snap != nil && snap.Cluster.ARN != "" {
		body = append(body, Line{dim(snap.Cluster.ARN)})
	} else {
		body = append(body, Line{dim(string(c.Region))})
	}
	if c.Incomplete {
		body = append(body, Line{m.tok(view.Warn, "part of this cluster could not be read · counts may be low")})
	}
	line := Line{sub("version "), tx(c.Version.String())}
	if !c.Version.IsZero() {
		line = append(line, dim(" · next hop "+nextMinor(c.Version).String()))
	}
	line = append(line, sp(3), sub("readiness "))
	line = append(line, m.readinessVerdict(c.Readiness)...)
	support := append(Line{sub("support ")}, m.supportSeg(c)...)
	if line.Width()+3+support.Width() > w-4 {
		body = append(body, line, support)
	} else {
		body = append(body, append(append(line, sp(3)), support...))
	}
	stale := staleItems(snap)
	if len(stale) == 0 && !c.Incomplete && patchKnown(snap) && addonsKnown(snap) {
		body = append(body, Line{m.tok(view.Healthy, "every nodegroup and add-on is current")})
	}
	body = append(body, m.staleRows(stale, w-4)...)
	for _, f := range c.InFlight {
		body = append(body, Line{m.tok(view.Progress, f.String())})
	}
	body = append(body, Line{chip("r"), sp(1), sub("readiness"), sp(2), chip("enter"), sp(1), sub("open the cluster")})
	return box(Line{bold(view.RoleAccent, string(c.Name))}, body, w, m.bd)
}

// staleItem is one nodegroup or add-on that is out of date, and what is
// out of date about it.
type staleItem struct{ name, what string }

// staleItems lists what the snapshot shows out of date: the nodegroups
// behind the control plane or on an outdated AMI, then the add-ons that
// are behind. A nil snapshot has none.
func staleItems(snap *fleet.Snapshot) []staleItem {
	if snap == nil {
		return nil
	}
	var items []staleItem
	for _, n := range snap.Nodegroups {
		switch status, _ := n.AMIStatus(); {
		case n.State != fleet.Collected:
			continue
		case behindCP(snap, n):
			items = append(items, staleItem{n.Name, "on " + n.Version.String()})
		case status == apidoc.AMIOutdated:
			items = append(items, staleItem{n.Name, "AMI " + orDash(n.AMI.Latest)})
		}
	}
	for _, a := range snap.Addons {
		if behind, _ := a.Behind(); behind {
			items = append(items, staleItem{a.Name, a.Version + " → " + a.Latest})
		}
	}
	return items
}

// staleRows is the stale items of the cluster card, each w cells wide.
// One stale item per line, names aligned: wrapping them as one line
// split a name from its version. A long list ends in a count of the
// rest.
func (m Model) staleRows(items []staleItem, w int) Block {
	nameW := 0
	for _, it := range items {
		nameW = max(nameW, width(it.name))
	}
	const shown = 8
	var out Block
	for i, it := range items {
		if i == shown && len(items) > shown+1 {
			out = append(out, Line{dim(fmt.Sprintf("and %d more · enter for the cluster", len(items)-shown))})
			break
		}
		out = append(out, Line{sub(padRight(it.name, nameW) + "  "), m.tok(view.Warn, it.what)}.Fit(w))
	}
	return out
}

// nextMinor is the version one minor above v: the next hop of an upgrade.
func nextMinor(v fleet.Version) fleet.Version {
	v.Minor++
	return v
}

// behindCP reports whether a nodegroup runs an older minor than the
// control plane.
func behindCP(snap *fleet.Snapshot, n fleet.Nodegroup) bool {
	behind, known := snap.VersionBehind(n)
	return known && behind
}

// supportSeg says where the cluster stands in its support window.
func (m Model) supportSeg(c state.Cluster) Line {
	if c.Snapshot == nil || c.Snapshot.Have.Support != fleet.Collected {
		return Line{dim("unknown")}
	}
	s := c.Snapshot.Cluster.Support
	switch c.Support {
	case apidoc.SupportExtended:
		return Line{role(view.RoleFail, "extended, ends "+day(s.ExtendedEnd))}
	case apidoc.SupportUnsupported:
		return Line{role(view.RoleFail, "ended "+day(s.ExtendedEnd))}
	case apidoc.SupportStandard:
		return Line{tx("standard until " + day(s.StandardEnd))}
	default:
		return Line{dim("unknown")}
	}
}

// day formats a date, or "?" for a date that is not known.
func day(t time.Time) string {
	if t.IsZero() {
		return "?"
	}
	return t.Format("2006-01-02")
}

// readinessVerdict is the one-token verdict of a readiness run.
func (m Model) readinessVerdict(r *state.Readiness) Line {
	switch {
	case r == nil:
		return Line{dim("not run · press r")}
	case r.Running():
		return Line{m.tok(view.Progress, "checking "+dur(m.now.Sub(r.StartedAt)))}
	case r.Err != "":
		return Line{m.tok(view.Fail, "could not read the cluster")}
	}
	return Line{m.tok(view.ReadinessStatus(r.Report.Readiness), strings.ToLower(string(r.Report.Readiness)))}
}

// fleetFeed is the fleet feed, newest first.
func (m Model) fleetFeed(w, h int) Block {
	// With no cluster to scope to, the feed shows everything.
	all := m.feedAll || len(m.st.Clusters) == 0
	scope := "all clusters"
	if !all {
		scope = string(m.cluster().Name)
	}
	out := Block{{}, joinRight(Line{sp(1), m.heading("Feed")}, Line{dim(scope), sp(1), chip("f"), sp(1)}, w)}
	nameW := m.metrics.nameWidth
	sel := m.cluster().Key
	for i := len(m.st.Feed) - 1; i >= 0 && len(out) < h; i-- {
		e := m.st.Feed[i]
		if !all && e.Cluster != sel && e.Cluster.Name != "" {
			continue
		}
		l := Line{sp(1), dim(clock(e.At)), sp(1)}
		if all && e.Cluster.Name != "" {
			l = append(l, role(view.RoleInfo, padRight(string(e.Cluster.Name), nameW)), sp(1))
		}
		l = append(l, m.mark(e.Status), sp(1), sub(e.Text))
		out = append(out, l)
	}
	if len(out) == 2 {
		out = append(out, Line{sp(1), dim("no events yet")})
	}
	return out.fit(w, h)
}
