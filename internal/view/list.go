package view

import (
	"fmt"
	"io"
	"strings"

	"github.com/dantech2000/refresh/internal/apidoc"
)

// Align is the side of a column that its cells stand on.
type Align int

// The alignments.
const (
	AlignLeft Align = iota
	AlignRight
)

// Truncate says how a column gives up width on a narrow terminal.
type Truncate int

// The truncation modes.
const (
	// TruncateEnd cuts the end of a cell and adds an ellipsis.
	TruncateEnd Truncate = iota
	// TruncateNever keeps every cell whole.
	TruncateNever
)

// Column is one column of a list. Value is the only source of the text of
// a cell, for the table and for plain output, so the two cannot differ in a
// word. Status can add a glyph and a color in the table and nothing else.
type Column[T any] struct {
	ID    ColumnID
	Title string
	// PlainTitle preserves a stable TSV header when the display label differs.
	PlainTitle string
	// Value returns the text of the cell. "" means an empty cell.
	Value func(row T) string
	// Status, when set, returns the status whose glyph stands before the
	// text in the table. NoStatus draws no glyph for that row.
	Status   func(row T) Status
	MinWidth int
	// MaxWidth is the widest the column gets on a terminal. 0 means no
	// limit.
	MaxWidth int
	Align    Align
	Truncate Truncate
}

// List is the view of a list command: a table for a person, and tab-separated
// values for a script.
type List[T any] struct {
	// Title and Subtitle make the first line of the table: "CLUSTERS" and
	// "12 · 3 regions".
	Title    string
	Subtitle string
	Columns  []Column[T]
	Rows     []T
	// Empty is the line that the table shows in place of the rows when
	// there are none.
	Empty string
	// Notes are lines after the table. Plain output does not have them.
	Notes []string
	// Failures are listed in a section after the table. Plain output does
	// not have them: the command writes them to stderr.
	Failures []apidoc.Failure
}

// emptyCell stands for an empty value. In plain output an empty cell would
// put two tabs side by side, which a shell "read" takes as one separator.
const emptyCell = "-"

// ColumnGap separates the columns of a table.
const ColumnGap = "  "

// Render returns the lines of the table. width is the width of the
// terminal: cells are cut to fit it. A width of 0 means that the output is
// not a terminal, and nothing is cut.
func (l List[T]) Render(th Theme, width int) []string {
	out := make([]string, 0, len(l.Rows)+len(l.Notes)+len(l.Failures)+6)
	if l.Title != "" {
		head := th.Heading(l.Title)
		if l.Subtitle != "" {
			head += "  " + th.Strong(l.Subtitle)
		}
		out = append(out, head, "")
	}
	if len(l.Rows) == 0 && l.Empty != "" {
		out = append(out, l.Empty)
	} else {
		out = append(out, l.table(th, width)...)
	}
	if len(l.Notes) > 0 {
		out = append(out, "")
		out = append(out, l.Notes...)
	}
	return append(out, FailureSection(th, l.Failures)...)
}

// table returns the header line and one line for each row.
func (l List[T]) table(th Theme, width int) []string {
	layout := l.Layout(th, width)
	// When even the minimum column widths overflow, use the same field
	// layout as describe. Keep every value, including the row identity.
	if width > 0 && layout.Width > width && len(l.Rows) > 0 {
		var out []string
		for i, row := range l.Rows {
			if i > 0 {
				out = append(out, "")
			}
			fields := make([]Field, len(l.Columns))
			for j, col := range l.Columns {
				fields[j] = Field{Name: col.Title, Value: plainCell(col.Value(row)), Status: layout.Rows[i+1][j].Status}
			}
			out = append(out, fieldLines(th, fields, width)...)
		}
		return out
	}
	lines := make([]string, 0, len(layout.Rows))
	for i, row := range layout.Rows {
		cells := make([]string, len(row))
		for j, c := range row {
			cell := c.Text
			if i == 0 {
				cell = th.paint(colorWhite, cell, true)
			} else if c.Empty {
				cell = th.Dim(cell)
			}
			if c.Status != NoStatus {
				cell = th.Glyph(c.Status) + " " + cell
			}
			cells[j] = cell
		}
		lines = append(lines, trimLine(strings.Join(cells, ColumnGap)))
	}
	return lines
}

// TableCell holds fitted text without terminal styling. Status reserves
// space for a mark and a space before Text.
type TableCell struct {
	Text   string
	Status Status
	Empty  bool
}

// TableLayout includes the header row and the width including column gaps.
type TableLayout struct {
	Rows  [][]TableCell
	Width int
}

// Layout sizes and aligns a list for both the CLI and interactive screens.
func (l List[T]) Layout(th Theme, width int) TableLayout {
	return l.FitColumns(th, width)
}

// FitColumns measures each value once and drops optional columns in the
// supplied order only when the minimum widths cannot fit.
func (l List[T]) FitColumns(th Theme, width int, drop ...ColumnID) TableLayout {
	if len(l.Columns) == 0 {
		return TableLayout{}
	}
	rows := make([][]TableCell, len(l.Rows)+1)
	rows[0] = make([]TableCell, len(l.Columns))
	for i, row := range l.Rows {
		rows[i+1] = make([]TableCell, len(l.Columns))
		for j, col := range l.Columns {
			cell := &rows[i+1][j]
			cell.Text = plainCell(col.Value(row))
			cell.Empty = cell.Text == emptyCell
			if col.Status != nil {
				cell.Status = col.Status(row)
			}
		}
	}
	widths, floors := l.columnWidths(th, rows[1:], width)
	if width > 0 {
		minimum := len(ColumnGap) * (len(l.Columns) - 1)
		for _, n := range floors {
			minimum += n
		}
		for _, id := range drop {
			if minimum <= width {
				break
			}
			for j, col := range l.Columns {
				if col.ID == id && widths[j] > 0 {
					minimum -= floors[j] + len(ColumnGap)
					widths[j], floors[j] = 0, 0
					break
				}
			}
		}
	}
	visible := 0
	for _, n := range widths {
		if n > 0 {
			visible++
		}
	}
	total := len(ColumnGap) * max(0, visible-1)
	if width > 0 {
		shrink(widths, floors, width-total)
	}
	dest := 0
	for j, col := range l.Columns {
		if widths[j] == 0 {
			continue
		}
		total += widths[j]
		right := col.Align == AlignRight
		rows[0][dest].Text = pad(col.Title, widths[j], right)
		for _, row := range rows[1:] {
			row[dest] = row[j]
			c := &row[dest]
			room := widths[j] - glyphWidth(th.Mark(c.Status))
			c.Text = pad(truncate(c.Text, room, th.Unicode), room, right)
		}
		dest++
	}
	for i := range rows {
		rows[i] = rows[i][:dest]
	}
	return TableLayout{Rows: rows, Width: total}
}

// columnWidths returns the width of every column: the widest cell with
// its glyph, at least the floor of the column, which is its MinWidth, its
// title, and the cells that a glyph takes. On a terminal, where width is
// above 0, a column stops at its MaxWidth, and the columns shrink to fit
// width; one with TruncateNever gives up nothing.
func (l List[T]) columnWidths(th Theme, rows [][]TableCell, width int) ([]int, []int) {
	widths := make([]int, len(l.Columns))
	floors := make([]int, len(l.Columns))
	for j, col := range l.Columns {
		prefix := 0
		for _, row := range rows {
			gw := glyphWidth(th.Mark(row[j].Status))
			prefix = max(prefix, gw)
			widths[j] = max(widths[j], gw+Width(row[j].Text))
		}
		floors[j] = max(col.MinWidth, Width(col.Title), prefix+1)
		widths[j] = max(widths[j], floors[j])
		if width > 0 && col.MaxWidth > 0 {
			widths[j] = max(min(widths[j], col.MaxWidth), floors[j])
		}
		if col.Truncate == TruncateNever {
			floors[j] = widths[j]
		}
	}
	return widths, floors
}

// glyphWidth returns the cells that a painted glyph and the space after it
// take, or 0 when there is no glyph.
func glyphWidth(glyph string) int {
	if glyph == "" {
		return 0
	}
	return visibleWidth(glyph) + 1
}

// shrink lowers widths until their sum is at most total: it takes one cell
// at a time from the widest column that is still above its floor. When
// every column is at its floor it stops, and the lines stay too long.
func shrink(widths, floors []int, total int) {
	sum := 0
	for _, w := range widths {
		sum += w
	}
	for sum > total {
		widest := -1
		for j, w := range widths {
			if w > floors[j] && (widest < 0 || w > widths[widest]) {
				widest = j
			}
		}
		if widest < 0 {
			return
		}
		widths[widest]--
		sum--
	}
}

// trimLine removes the padding at the end of a line. A color reset may
// follow the padding of a dimmed cell.
func trimLine(line string) string {
	const reset = "\x1b[0m"
	if strings.HasSuffix(line, reset) {
		return strings.TrimRight(strings.TrimSuffix(line, reset), " ") + reset
	}
	return strings.TrimRight(line, " ")
}

// Plain writes the list as tab-separated values: the column titles, then
// one line for each row. Nothing is cut, and there is no title, no note,
// and no color.
func (l List[T]) Plain(w io.Writer) error {
	cells := make([]string, len(l.Columns))
	for j, col := range l.Columns {
		cells[j] = col.Title
		if col.PlainTitle != "" {
			cells[j] = col.PlainTitle
		}
	}
	var b strings.Builder
	b.WriteString(strings.Join(cells, "\t"))
	b.WriteByte('\n')
	for _, row := range l.Rows {
		for j, col := range l.Columns {
			cells[j] = plainCell(col.Value(row))
		}
		b.WriteString(strings.Join(cells, "\t"))
		b.WriteByte('\n')
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// plainCell returns the text of a cell on one line with no tab, so that a
// value cannot split a row or a column. An empty value is "-".
func plainCell(s string) string {
	s = strings.Join(strings.Fields(TerminalText(s)), " ")
	if s == "" {
		return emptyCell
	}
	return s
}

// FailureLine returns one line for a failure, for people:
//
//	nodegroup prod/web (us-east-1): Throttled (eks:DescribeNodegroup): ThrottlingException: Rate exceeded
//	cluster prod (us-east-1): AccessDenied (grant eks:ListAddons): AccessDeniedException: ...
//
// The call that failed is named, because one item is read with several
// calls: a cluster whose add-ons could not be listed is not a cluster that
// could not be described. For a denial the call is the IAM action to grant.
// The cluster, the region, the call, and the error are left out when they
// are empty, and the region is left out when it is the name of the item.
func FailureLine(f apidoc.Failure) string {
	var b strings.Builder
	b.WriteString(f.Kind.Noun())
	b.WriteByte(' ')
	if f.Cluster != "" {
		b.WriteString(f.Cluster)
		b.WriteByte('/')
	}
	b.WriteString(f.Name)
	if f.Region != "" && f.Region != f.Name {
		fmt.Fprintf(&b, " (%s)", f.Region)
	}
	b.WriteString(": ")
	b.WriteString(string(f.Reason))
	switch {
	case f.Operation == "":
	case f.Reason == apidoc.ReasonAccessDenied:
		b.WriteString(" (grant " + f.Operation + ")")
	default:
		b.WriteString(" (" + f.Operation + ")")
	}
	if f.Error != "" {
		b.WriteString(": ")
		b.WriteString(f.Error)
	}
	return b.String()
}

// FailureSection returns the lines that list the failures of a run after a
// table: a blank line, a heading, and one line for each failure, in the
// order of fs. What the user stopped is under INTERRUPTED, and everything
// else under INCOMPLETE DATA. It returns nil when fs is empty.
func FailureSection(th Theme, fs []apidoc.Failure) []string {
	return failureSection(th, "", fs)
}

// failureSection is FailureSection with another heading than INCOMPLETE
// DATA when title is set. A run uses it: a change that AWS refused is not
// data that is missing.
func failureSection(th Theme, title string, fs []apidoc.Failure) []string {
	if title == "" {
		title = "INCOMPLETE DATA"
	}
	var stopped, missing []string
	for _, f := range fs {
		if f.Reason == apidoc.ReasonInterrupted {
			stopped = append(stopped, th.Token(Warn, FailureLine(f)))
		} else {
			missing = append(missing, th.Token(Unknown, FailureLine(f)))
		}
	}
	var out []string
	if len(stopped) > 0 {
		out = append(out, "", th.paint(colorYellow, "INTERRUPTED", true))
		out = append(out, stopped...)
	}
	if len(missing) > 0 {
		out = append(out, "", th.paint(colorPeach, title, true))
		out = append(out, missing...)
	}
	return out
}
