package fleet

import "github.com/dantech2000/refresh/internal/domain"

// InventoryRead collects nodegroups and add-ons for change gates.
func InventoryRead() Need { return Need{Nodegroups: true, Addons: true} }

// RollRead includes instance IDs and AMI information for a roll.
func RollRead() Need { return Need{Nodegroups: true, Addons: true, AMI: true, InstanceIDs: true} }

// UpgradeAssessmentRead includes support dates and update history for readiness checks.
func UpgradeAssessmentRead() Need {
	return Need{Nodegroups: true, Addons: true, LatestAddons: true, Support: true, Updates: true}
}

// BackgroundRead keeps update history, compute details and AMI age out of periodic sweeps.
func BackgroundRead() Need { return Need{AMI: true, LatestAddons: true, Support: true} }

// ClusterNodesRead includes instance IDs for the cluster list.
func ClusterNodesRead() Need { return Need{Nodegroups: true, InstanceIDs: true} }

// ClusterOverviewRead includes networking and support details for a single cluster.
func ClusterOverviewRead() Need {
	return Need{Nodegroups: true, InstanceIDs: true, Addons: true, Support: true, VPC: true}
}

// StatusRead includes compute details and AMI ages for the status command.
func StatusRead() Need {
	return Need{AMI: true, AMIAge: true, LatestAddons: true, Support: true, Compute: true}
}

// AddonListRead lists installed add-ons without looking up available versions.
func AddonListRead() Need { return Need{Addons: true} }

// NodegroupListRead filters names before requesting nodegroup details.
func NodegroupListRead(match func(string) bool) Need {
	return Need{AMI: true, MatchNodegroupName: match}
}

// NodegroupDetailRead scopes instance and AMI lookups to one nodegroup.
func NodegroupDetailRead(name domain.NodegroupName, instances bool) Need {
	return Need{OnlyNodegroups: []string{string(name)}, AMI: true, Instances: instances}
}

// AddonDetailRead requests a single installed add-on.
func AddonDetailRead(name domain.AddonName) Need { return Need{OnlyAddons: []string{string(name)}} }
