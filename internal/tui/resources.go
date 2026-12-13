package tui

import (
	"fmt"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/fleet"
	"github.com/dantech2000/refresh/internal/view"
)

// Snapshots are immutable. Keep only the selected cluster's last layout
// so ticks and cursor motion can reuse it without retaining old sweeps.
type resourceTables struct {
	snap               *fleet.Snapshot
	width, height      int
	groups, extensions Block
}

func (m Model) tables(snap *fleet.Snapshot, w, h int) *resourceTables {
	if m.tablesCache == nil {
		return &resourceTables{snap: snap, width: w, height: h}
	}
	t := m.tablesCache
	if t.snap != snap || t.width != w || t.height != h {
		*t = resourceTables{snap: snap, width: w, height: h}
	}
	return t
}

func (t *resourceTables) nodegroups(m Model) Block {
	if t.groups == nil {
		t.groups = m.nodegroupRows(t.snap, t.width, t.height)
	}
	return t.groups
}

func (t *resourceTables) addons(m Model) Block {
	if t.extensions == nil {
		t.extensions = m.addonRows(t.snap.Addons, t.width, t.height)
	}
	return t.extensions
}

// nodegroupRows keeps the scaling bounds alongside the CLI's node count.
func (m Model) nodegroupRows(snap *fleet.Snapshot, w, h int) Block {
	visible := snap.Nodegroups[:min(max(h, 0), len(snap.Nodegroups))]
	rows := make([]apidoc.Nodegroup, len(visible))
	for i, item := range visible {
		rows[i] = snap.NodegroupDoc(item)
	}
	cols := append(view.NodegroupColumns(), view.Column[apidoc.Nodegroup]{ID: view.ColumnMinMax, Title: "MIN-MAX", Truncate: view.TruncateNever, Value: func(n apidoc.Nodegroup) string {
		if n.Scaling == nil {
			return view.UnknownCell
		}
		return fmt.Sprintf("%d-%d", n.Scaling.Min, n.Scaling.Max)
	}})
	return resourceTable(m, w, len(snap.Nodegroups), "Nodegroups", "nodegroup", view.List[apidoc.Nodegroup]{Rows: rows, Columns: cols}, view.ColumnInstance, view.ColumnMinMax, view.ColumnNodes, view.ColumnVersion, view.ColumnAMI)
}

// addonRows keeps the compatible release visible alongside installed versions.
func (m Model) addonRows(addons []fleet.Addon, w, h int) Block {
	visible := addons[:min(max(h, 0), len(addons))]
	rows := make([]apidoc.Addon, len(visible))
	for i, item := range visible {
		rows[i] = fleet.AddonDoc(item)
	}
	cols := view.AddonColumns()
	// A shortened build suffix can make different releases look identical.
	for i := range cols {
		if cols[i].ID == view.ColumnVersion {
			cols[i].Truncate = view.TruncateNever
		}
	}
	cols = append(cols, view.Column[apidoc.Addon]{ID: view.ColumnLatest, Title: "LATEST", Truncate: view.TruncateNever, Value: func(a apidoc.Addon) string {
		if a.Latest == nil || a.Latest.Behind == nil {
			return view.UnknownCell
		}
		if *a.Latest.Behind {
			return a.Latest.Version
		}
		return "current"
	}, Status: func(a apidoc.Addon) view.Status {
		if a.Latest == nil || a.Latest.Behind == nil {
			return view.Unknown
		}
		if *a.Latest.Behind {
			return view.Warn
		}
		return view.Healthy
	}})
	return resourceTable(m, w, len(addons), "Add-ons", "add-on", view.List[apidoc.Addon]{Rows: rows, Columns: cols}, view.ColumnHealth, view.ColumnVersion, view.ColumnLatest)
}

// resourceTable drops secondary columns before clipping a status. Always
// keep the resource name and EKS status together.
func resourceTable[T any](m Model, w, total int, title, noun string, list view.List[T], drop ...view.ColumnID) Block {
	out := Block{{sp(1), m.heading(title), sp(2), dim(view.Plural(total, noun))}}
	if len(list.Rows) == 0 {
		return append(out, Line{sp(1), dim("No " + noun + "s found")})
	}
	room := max(1, w-1)
	// Reserve enough of the name to distinguish similar resources before
	// spending space on secondary details.
	if room >= 48 {
		list.Columns[0].MinWidth = 12
	}
	table := list.FitColumns(m.th, room, drop...)
	for i, row := range table.Rows {
		line := Line{sp(1)}
		for j, c := range row {
			if j > 0 {
				line = append(line, sp(len(view.ColumnGap)))
			}
			switch {
			case i == 0:
				line = append(line, bold(view.RoleDim, c.Text))
			case c.Status != view.NoStatus:
				line = append(line, m.tok(c.Status, c.Text))
			case c.Empty:
				line = append(line, dim(c.Text))
			default:
				line = append(line, tx(c.Text))
			}
		}
		out = append(out, line.Fit(w))
	}
	return out
}
