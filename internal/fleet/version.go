// Package fleet reads EKS clusters into snapshots shared by commands and checks.
package fleet

import "github.com/dantech2000/refresh/internal/domain"

// KubeletSkew is the supported kubelet version skew: the nodes may trail
// the control plane by at most this many minor versions. A nodegroup at
// the limit blocks the next upgrade of the control plane.
const KubeletSkew = 3

// Version is the Kubernetes version used by fleet snapshots.
type Version = domain.Version

// ParseVersion parses an EKS Kubernetes version.
func ParseVersion(s string) (Version, error) { return domain.ParseVersion(s) }
