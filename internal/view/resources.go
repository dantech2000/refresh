package view

import (
	"strings"

	"github.com/dantech2000/refresh/internal/apidoc"
)

// amiText returns the text of the AMI status of a nodegroup: "" when the
// AMIs were not asked for, and "unknown" when they could not be read.
func amiText(n apidoc.Nodegroup) string {
	if n.AMI == nil {
		return OrUnknown(n.Incomplete, "")
	}
	return string(n.AMI.Status)
}

// AMIStatus returns the status that draws the AMI of a nodegroup.
func AMIStatus(n apidoc.Nodegroup) Status {
	if n.AMI == nil {
		return Unknown
	}
	switch n.AMI.Status {
	case apidoc.AMILatest:
		return Healthy
	case apidoc.AMIOutdated:
		return Warn
	case apidoc.AMIUpdating:
		return Progress
	case apidoc.AMICustom:
		return Neutral
	}
	return Unknown
}

// NodegroupColumns defines the resource table for both terminal interfaces.
func NodegroupColumns() []Column[apidoc.Nodegroup] {
	return []Column[apidoc.Nodegroup]{
		{ID: ColumnName, Title: "NAME", MinWidth: 8, Value: func(n apidoc.Nodegroup) string { return n.Name }},
		{
			ID: ColumnStatus, Title: "STATUS", Truncate: TruncateNever,
			Value:  func(n apidoc.Nodegroup) string { return OrUnknown(n.Incomplete, n.Status) },
			Status: func(n apidoc.Nodegroup) Status { return StatusOf(n.Status) },
		},
		{ID: ColumnInstance, Title: "INSTANCE", MinWidth: 10, MaxWidth: 30, Value: func(n apidoc.Nodegroup) string {
			return OrUnknown(n.Incomplete, strings.Join(n.InstanceTypes, ","))
		}},
		{
			ID: ColumnVersion, Title: "VERSION", Truncate: TruncateNever,
			Value:  func(n apidoc.Nodegroup) string { return OrUnknown(n.Incomplete, n.Version) },
			Status: BehindStatus,
		},
		{ID: ColumnAMI, Title: "AMI", Truncate: TruncateNever, Value: amiText, Status: AMIStatus},
		{ID: ColumnNodes, Title: "NODES", Align: AlignRight, Truncate: TruncateNever, Value: NodesCell},
	}
}

// AddonColumns defines the resource table for both terminal interfaces.
func AddonColumns() []Column[apidoc.Addon] {
	return []Column[apidoc.Addon]{
		{ID: ColumnName, Title: "NAME", MinWidth: 8, Value: func(a apidoc.Addon) string { return a.Name }},
		{ID: ColumnVersion, Title: "VERSION", MinWidth: 8, Value: func(a apidoc.Addon) string { return OrUnknown(a.Incomplete, a.Version) }},
		{
			ID: ColumnStatus, Title: "STATUS", Truncate: TruncateNever,
			Value:  func(a apidoc.Addon) string { return OrUnknown(a.Incomplete, a.Status) },
			Status: func(a apidoc.Addon) Status { return StatusOf(a.Status) },
		},
		{
			ID: ColumnHealth, Title: "HEALTH", Truncate: TruncateNever,
			Value:  func(a apidoc.Addon) string { return OrUnknown(a.Incomplete, string(a.Health)) },
			Status: func(a apidoc.Addon) Status { return AddonHealthStatus(a.Health) },
		},
	}
}
