// Package domain defines identifiers and versions shared across Refresh.
// CLI parsing and SDK conversion belong at the edges of the application.
package domain

type (
	// Region identifies an AWS region.
	Region string
	// ClusterName identifies an EKS cluster within a region.
	ClusterName string
	// NodegroupName identifies a managed nodegroup within a cluster.
	NodegroupName string
	// AddonName identifies an EKS add-on.
	AddonName string
	// AMIID identifies an Amazon Machine Image.
	AMIID string
	// UpdateID identifies an EKS update.
	UpdateID string
)

// ClusterRef identifies a cluster within one AWS session.
type ClusterRef struct {
	Region Region
	Name   ClusterName
}

// NodegroupRef identifies a managed nodegroup within a cluster.
type NodegroupRef struct {
	Cluster ClusterRef
	Name    NodegroupName
}
