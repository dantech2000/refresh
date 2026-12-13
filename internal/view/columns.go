package view

// ColumnID keeps layout decisions independent of display titles.
type ColumnID uint8

// Column identifiers used by the fleet and resource tables.
const (
	ColumnMarker ColumnID = iota + 1
	ColumnCluster
	ColumnRegion
	ColumnVersion
	ColumnNodegroups
	ColumnAddons
	ColumnStatus
	ColumnName
	ColumnInstance
	ColumnAMI
	ColumnNodes
	ColumnHealth
	ColumnMinMax
	ColumnLatest
)
