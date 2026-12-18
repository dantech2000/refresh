//go:build emulatorcheck

package emulator_test

import (
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eks"
)

// fromVersion is the Kubernetes version of a seeded cluster, and toVersion
// the one an upgrade moves it to. Both must be in the EKS calendar of
// refresh (internal/fleet/fleetdata/calendar.go): move them when fromVersion
// leaves extended support.
const (
	fromVersion = "1.33"
	toVersion   = "1.34"
)

// The exit codes of internal/exitcode, as CONTRACT.md lists them.
const (
	exitOK             = 0
	exitNeedsAttention = 2
	exitBlocked        = 3
)

// plan is the part of a Plan or a Run document that the checks read.
type plan struct {
	Status   string `json:"status"`
	Clusters []struct {
		Cluster  string `json:"cluster"`
		Decision string `json:"decision"`
		Status   string `json:"status"`
		Steps    []struct {
			Kind   string `json:"kind"`
			Name   string `json:"name"`
			Action string `json:"action"`
		} `json:"steps"`
		Results []struct {
			Kind   string `json:"kind"`
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"results"`
	} `json:"clusters"`
}

// steps returns the names of the steps of kind in the plan of cluster.
func (p plan) steps(cluster, kind string) []string {
	var names []string
	for _, c := range p.Clusters {
		if c.Cluster != cluster {
			continue
		}
		for _, s := range c.Steps {
			if s.Kind == kind {
				names = append(names, s.Name)
			}
		}
	}
	return names
}

// TestEmulatorReads runs every read command on a seeded cluster. Each must
// read all it needs, with no failure in its document, and find the
// resources that were seeded. The exit code may say that the cluster needs
// attention or is out of standard support, never that a read failed.
func TestEmulatorReads(t *testing.T) {
	t.Parallel()
	c := seed(t, "emu-reads", fromVersion, "coredns", "vpc-cni")
	read := func(args ...string) result {
		t.Helper()
		r := run(t, append(args, "-r", region, "-o", "json")...)
		wantCode(t, r, exitOK, exitNeedsAttention, exitBlocked)
		return r
	}

	var status struct {
		Clusters []struct {
			Name       string                  `json:"name"`
			Version    string                  `json:"version"`
			Nodegroups []struct{ Name string } `json:"nodegroups"`
			Addons     []struct{ Name string } `json:"addons"`
		} `json:"clusters"`
	}
	document(t, read("status"), &status)
	found := false
	for _, got := range status.Clusters {
		if got.Name != c.name {
			continue
		}
		found = true
		if got.Version != c.version {
			t.Errorf("status: %s is at %s, want %s", c.name, got.Version, c.version)
		}
		if len(got.Nodegroups) != 1 || got.Nodegroups[0].Name != c.nodegroup {
			t.Errorf("status: the nodegroups of %s are %v, want [%s]", c.name, got.Nodegroups, c.nodegroup)
		}
		if len(got.Addons) != len(c.addons) {
			t.Errorf("status: %s has %d add-ons, want %d", c.name, len(got.Addons), len(c.addons))
		}
	}
	if !found {
		t.Errorf("status does not list %s", c.name)
	}

	document(t, read("cluster", "list"), nil)
	document(t, read("cluster", "describe", c.name), nil)
	document(t, read("cluster", "upgrade-check", c.name), nil)
	document(t, read("nodegroup", "list", "-c", c.name), nil)
	document(t, read("nodegroup", "describe", c.nodegroup, "-c", c.name), nil)
	document(t, read("addon", "list", "-c", c.name), nil)
	for addon := range c.addons {
		document(t, read("addon", "describe", addon, "-c", c.name), nil)
	}
}

// TestEmulatorDryRuns plans every change on a seeded cluster. A plan must
// read all it needs and name the resources that were seeded. It may be
// blocked or ask, since the emulator has no Kubernetes for the gate.
func TestEmulatorDryRuns(t *testing.T) {
	t.Parallel()
	c := seed(t, "emu-dry", fromVersion, "coredns")
	dry := func(args ...string) plan {
		t.Helper()
		r := run(t, append(args, "-r", region, "--dry-run", "-o", "json")...)
		wantCode(t, r, exitOK, exitNeedsAttention, exitBlocked)
		var p plan
		document(t, r, &p)
		return p
	}

	if got := dry("addon", "update", "--all", "-c", c.name).steps(c.name, "Addon"); !slices.Equal(got, []string{"coredns"}) {
		t.Errorf("addon update plans %v, want [coredns]", got)
	}
	// The nodegroup is on the release of its creation, and the emulator
	// publishes a newer one, so the plan rolls it.
	if got := dry("nodegroup", "update", "-c", c.name).steps(c.name, "Nodegroup"); !slices.Equal(got, []string{c.nodegroup}) {
		t.Errorf("nodegroup update plans %v, want [%s]", got, c.nodegroup)
	}
	p := dry("cluster", "upgrade", c.name, "--to", toVersion)
	if got := p.steps(c.name, "ControlPlane"); len(got) != 1 {
		t.Errorf("cluster upgrade plans the control plane %d times, want once", len(got))
	}
	if got := p.steps(c.name, "Nodegroup"); len(got) != 1 {
		t.Errorf("cluster upgrade plans the nodegroups %v, want one", got)
	}
}

// TestEmulatorAddonUpdate updates an add-on, waits for it, and checks that
// the emulator holds the version that refresh reports.
func TestEmulatorAddonUpdate(t *testing.T) {
	t.Parallel()
	c := seed(t, "emu-addon", fromVersion, "coredns")
	r := run(t, "addon", "update", "coredns", "-c", c.name, "-r", region, "--yes", "--poll-interval", "1s", "-o", "json")
	wantCode(t, r, exitOK)
	var p plan
	document(t, r, &p)
	if p.Status != "Succeeded" {
		t.Errorf("the run is %s, want Succeeded\n%s", p.Status, r)
	}
	out, err := eks.NewFromConfig(cfg).DescribeAddon(t.Context(), &eks.DescribeAddonInput{
		ClusterName: aws.String(c.name), AddonName: aws.String("coredns"),
	})
	if err != nil {
		t.Fatalf("reading coredns: %v", err)
	}
	if got := aws.ToString(out.Addon.AddonVersion); got == c.addons["coredns"] {
		t.Errorf("coredns is still at %s after the update", got)
	}
}

// TestEmulatorClusterUpgrade upgrades a seeded cluster to the next version:
// the control plane, then the add-ons, then the nodegroup. The emulator
// then holds the new version for the control plane and the nodegroup.
func TestEmulatorClusterUpgrade(t *testing.T) {
	t.Parallel()
	c := seed(t, "emu-upgrade", fromVersion, "coredns")
	// The emulator reports an ERROR insight about add-on compatibility on
	// a cluster whose add-ons are behind, and the insight blocks the
	// upgrade. That insight is data of the emulator, not a fault of the
	// request, so the check skips the insights.
	r := run(t, "cluster", "upgrade", c.name, "--to", toVersion, "-r", region,
		"--yes", "--skip-insights-check", "--poll-interval", "1s", "-o", "json")
	wantCode(t, r, exitOK)
	var p plan
	document(t, r, &p)
	if p.Status != "Succeeded" {
		t.Errorf("the run is %s, want Succeeded\n%s", p.Status, r)
	}

	eksc := eks.NewFromConfig(cfg)
	cl, err := eksc.DescribeCluster(t.Context(), &eks.DescribeClusterInput{Name: aws.String(c.name)})
	if err != nil {
		t.Fatalf("reading %s: %v", c.name, err)
	}
	if got := aws.ToString(cl.Cluster.Version); got != toVersion {
		t.Errorf("the control plane is at %s, want %s", got, toVersion)
	}
	ng, err := eksc.DescribeNodegroup(t.Context(), &eks.DescribeNodegroupInput{
		ClusterName: aws.String(c.name), NodegroupName: aws.String(c.nodegroup),
	})
	if err != nil {
		t.Fatalf("reading the nodegroup: %v", err)
	}
	if got := aws.ToString(ng.Nodegroup.Version); got != toVersion {
		t.Errorf("the nodegroup is at %s, want %s", got, toVersion)
	}
}

// TestEmulatorClusterRollback upgrades a cluster and rolls it back. EKS
// rolls a nodegroup back to the version before an upgrade (seen live on
// 2026-09-30), and AWS Emulator 1.0.1312 refuses it.
func TestEmulatorClusterRollback(t *testing.T) {
	skipKnown(t, "1.0.1312 refuses UpdateNodegroupVersion to the version before an upgrade")
	t.Parallel()
	c := seed(t, "emu-rollback", fromVersion)
	up := run(t, "cluster", "upgrade", c.name, "--to", toVersion, "-r", region,
		"--yes", "--skip-insights-check", "--poll-interval", "1s", "-o", "json")
	wantCode(t, up, exitOK)
	back := run(t, "cluster", "rollback", c.name, "-r", region, "--yes", "--poll-interval", "1s", "-o", "json")
	wantCode(t, back, exitOK)
	var p plan
	document(t, back, &p)
	cl, err := eks.NewFromConfig(cfg).DescribeCluster(t.Context(), &eks.DescribeClusterInput{Name: aws.String(c.name)})
	if err != nil {
		t.Fatalf("reading %s: %v", c.name, err)
	}
	if got := aws.ToString(cl.Cluster.Version); got != fromVersion {
		t.Errorf("the control plane is at %s after the rollback, want %s", got, fromVersion)
	}
}
