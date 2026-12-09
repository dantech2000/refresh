package apidoc

// The statuses below are the values that EKS reports, as it spells them.
// They are open sets: EKS may add a value, and a document carries it as
// EKS sent it. So they are not an Enum, and code that judges a status
// compares it with these constants and treats any other value as unknown.

// ClusterStatus is the status of an EKS cluster.
type ClusterStatus string

// The cluster statuses.
const (
	ClusterStatusCreating ClusterStatus = "CREATING"
	ClusterStatusActive   ClusterStatus = "ACTIVE"
	ClusterStatusDeleting ClusterStatus = "DELETING"
	ClusterStatusFailed   ClusterStatus = "FAILED"
	ClusterStatusUpdating ClusterStatus = "UPDATING"
	ClusterStatusPending  ClusterStatus = "PENDING"
)

// NodegroupStatus is the status of an EKS managed nodegroup.
type NodegroupStatus string

// The nodegroup statuses.
const (
	NodegroupStatusCreating     NodegroupStatus = "CREATING"
	NodegroupStatusActive       NodegroupStatus = "ACTIVE"
	NodegroupStatusUpdating     NodegroupStatus = "UPDATING"
	NodegroupStatusDeleting     NodegroupStatus = "DELETING"
	NodegroupStatusCreateFailed NodegroupStatus = "CREATE_FAILED"
	NodegroupStatusDeleteFailed NodegroupStatus = "DELETE_FAILED"
	NodegroupStatusDegraded     NodegroupStatus = "DEGRADED"
)

// AddonStatus is the status of an EKS add-on.
type AddonStatus string

// The add-on statuses.
const (
	AddonStatusCreating     AddonStatus = "CREATING"
	AddonStatusActive       AddonStatus = "ACTIVE"
	AddonStatusCreateFailed AddonStatus = "CREATE_FAILED"
	AddonStatusUpdating     AddonStatus = "UPDATING"
	AddonStatusDeleting     AddonStatus = "DELETING"
	AddonStatusDeleteFailed AddonStatus = "DELETE_FAILED"
	AddonStatusDegraded     AddonStatus = "DEGRADED"
	AddonStatusUpdateFailed AddonStatus = "UPDATE_FAILED"
)

// InsightStatus is the status of an EKS cluster insight.
type InsightStatus string

// The insight statuses.
const (
	InsightStatusPassing InsightStatus = "PASSING"
	InsightStatusWarning InsightStatus = "WARNING"
	InsightStatusError   InsightStatus = "ERROR"
	InsightStatusUnknown InsightStatus = "UNKNOWN"
)

// UpdateStatus is the status of an EKS update.
type UpdateStatus string

// The update statuses.
const (
	UpdateStatusInProgress UpdateStatus = "InProgress"
	UpdateStatusFailed     UpdateStatus = "Failed"
	UpdateStatusCancelled  UpdateStatus = "Cancelled"
	UpdateStatusSuccessful UpdateStatus = "Successful"
)

// AMITypeCustom is the AMI type of a nodegroup whose launch template names
// the AMI. EKS has no recommended AMI for it.
const AMITypeCustom = "CUSTOM"
