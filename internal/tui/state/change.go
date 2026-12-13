package state

import (
	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/change"
	"github.com/dantech2000/refresh/internal/domain"
	"github.com/dantech2000/refresh/internal/noderoll"
)

// ChangeID names one change that the UI started or watches.
type ChangeID uint64

// Action describes one proposed change.
type Action interface {
	action()
	Kind() change.Kind
	Target() Key
	Describe(withCluster bool) string
}

// RollNodegroup proposes a roll of one managed nodegroup.
type RollNodegroup domain.NodegroupRef

func (RollNodegroup) action() {}

// Kind identifies the change operation.
func (RollNodegroup) Kind() change.Kind { return change.NodegroupUpdate }

// Target returns the cluster of the proposed change.
func (a RollNodegroup) Target() Key { return a.Cluster }

// Describe names the action for a notice, optionally including the cluster.
func (a RollNodegroup) Describe(withCluster bool) string {
	c := string(a.Cluster.Name)
	if withCluster {
		return "the roll of " + string(a.Name) + " in " + c
	}
	return "the roll of nodegroup " + string(a.Name)
}

// UpdateAddons proposes an update of every installed add-on.
type UpdateAddons struct{ Cluster Key }

func (UpdateAddons) action() {}

// Kind identifies the change operation.
func (UpdateAddons) Kind() change.Kind { return change.AddonUpdate }

// Target returns the cluster of the proposed change.
func (a UpdateAddons) Target() Key { return a.Cluster }

// Describe names the action for a notice, optionally including the cluster.
func (a UpdateAddons) Describe(withCluster bool) string {
	c := string(a.Cluster.Name)
	if withCluster {
		return "the add-on update of " + c
	}
	return "the update of the add-ons"
}

// UpgradeCluster proposes an upgrade or a catch-up at the current version.
type UpgradeCluster struct {
	Cluster   Key
	To        domain.Version
	Only      []change.Part
	Nodegroup domain.NodegroupName
}

func (UpgradeCluster) action() {}

// Kind identifies the change operation.
func (UpgradeCluster) Kind() change.Kind { return change.ClusterUpgrade }

// Target returns the cluster of the proposed change.
func (a UpgradeCluster) Target() Key { return a.Cluster }

// Describe names the action for a notice, optionally including the cluster.
func (a UpgradeCluster) Describe(withCluster bool) string {
	c := string(a.Cluster.Name)
	if withCluster {
		return "the upgrade of " + c + " to " + a.To.String()
	}
	return "the upgrade to " + a.To.String()
}

// RollbackCluster proposes a control plane rollback.
type RollbackCluster struct{ Cluster Key }

func (RollbackCluster) action() {}

// Kind identifies the change operation.
func (RollbackCluster) Kind() change.Kind { return change.ClusterRollback }

// Target returns the cluster of the proposed change.
func (a RollbackCluster) Target() Key { return a.Cluster }

// Describe names the action for a notice, optionally including the cluster.
func (a RollbackCluster) Describe(withCluster bool) string {
	c := string(a.Cluster.Name)
	if withCluster {
		return "the rollback of " + c
	}
	return "the rollback"
}

// Proposal is a dry run that the dialog shows. Starting it is consent to
// this plan and to no other: the backend passes it to the run as the
// reviewed plan.
type Proposal struct {
	ID     ProposalID
	Action Action
	Plan   *change.Plan
	Doc    apidoc.Plan
	// Command is the CLI command that makes the same change, with the
	// profile and the Kubernetes access of this UI.
	Command string
	// Blocked says that the plan cannot run; the dialog offers no start.
	Blocked bool
}

// Change is one handle as the backend last read it.
type Change struct {
	ID ChangeID
	change.View
	// Log is the whole log of the handle as the backend has read it,
	// oldest first, each entry with its Seq. It is append-only across
	// versions: a pane frozen at a Seq shows the same lines on every later
	// version.
	Log []change.LogEntry
	// Nodes is the node lifecycle feed of each roll step: every tracker
	// event that the latest node view carried.
	Nodes map[change.StepRef][]noderoll.Event
	// Command is the CLI command of the dry run that started a change of
	// this UI, or "" for a change started elsewhere.
	Command string
}

// Running reports whether the change has not finished.
func (c Change) Running() bool { return c.State != change.Finished }
