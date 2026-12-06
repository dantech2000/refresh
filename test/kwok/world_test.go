//go:build kwokcheck

package kwok_test

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/cmd/cmdtest"
	"github.com/dantech2000/refresh/internal/cmdutil"
	"github.com/dantech2000/refresh/internal/cmdutil/cmdutiltest"
	"github.com/dantech2000/refresh/internal/fleet/fleettest"
	"github.com/dantech2000/refresh/internal/kube/kubetest"
)

// The AWS side of every check: the cluster prod in one region.
const (
	region      = "us-east-1"
	clusterName = "prod"
)

// The nodegroups of prod. web runs an old AMI, so a roll has work to do,
// and api runs the latest.
const (
	web = "web"
	api = "api"
)

// newWorld returns the AWS side: prod on Kubernetes 1.32 with the
// nodegroups web and api, two instances each, a vCPU quota with room, and
// the instance type on offer in both zones. It holds no Kubernetes object.
// endpoint is the API server that EKS reports for prod.
func newWorld(endpoint string) *fleettest.World {
	world := fleettest.New()
	world.Edit(func(s *fleettest.State) {
		c := &fleettest.Cluster{
			Name: clusterName, Region: region, Version: "1.32", Endpoint: endpoint, SubnetIDs: []string{"subnet-a", "subnet-b"},
			Addons: []*fleettest.Addon{{Name: "vpc-cni", Version: "v1.19.0-eksbuild.1"}},
		}
		s.Clusters = append(s.Clusters, c)
		for _, name := range []string{web, api} {
			group := "eks-" + clusterName + "-" + name
			ng := &fleettest.Nodegroup{Name: name, Version: "1.32", Subnets: []string{"subnet-a", "subnet-b"}, AutoScalingGroups: []string{group}, Desired: 2, Min: 1, Max: 4}
			image := fleettest.LatestImage("1.32")
			if name == web {
				ng.ReleaseVersion, image = "1.32.0-20250101", "ami-old32x"
			}
			c.Nodegroups = append(c.Nodegroups, ng)
			ids := []string{"i-" + group + "-1", "i-" + group + "-2"}
			s.AutoScalingGroups = append(s.AutoScalingGroups, fleettest.AutoScalingGroup{Name: group, Region: region, InstanceIDs: ids})
			s.Images = append(s.Images, fleettest.Image{ID: image, Name: image, Region: region})
			for _, id := range ids {
				s.Instances = append(s.Instances, fleettest.Instance{ID: id, Region: region, ImageID: image, Type: "m5.large", AvailabilityZone: "us-east-1a"})
				s.Metrics = append(s.Metrics, fleettest.Metric{
					Region: region, Namespace: "AWS/EC2", Name: "CPUUtilization", Dimensions: map[string]string{"InstanceId": id}, Values: []float64{30, 35},
				})
			}
		}
		s.Quotas = []fleettest.Quota{{Region: region, ServiceCode: "ec2", QuotaCode: "L-1216C47A", Value: 128}}
		s.Metrics = append(s.Metrics, fleettest.Metric{
			Region: region, Namespace: "AWS/Usage", Name: "ResourceCount", Values: []float64{40},
			Dimensions: map[string]string{"Service": "EC2", "Type": "Resource", "Resource": "vCPU", "Class": "Standard/OnDemand"},
		})
		s.Subnets = []fleettest.Subnet{{ID: "subnet-a", AvailabilityZone: "us-east-1a"}, {ID: "subnet-b", AvailabilityZone: "us-east-1b"}}
		for _, az := range []string{"us-east-1a", "us-east-1b"} {
			s.Offerings = append(s.Offerings, fleettest.Offering{InstanceType: "m5.large", AvailabilityZone: az})
		}
		s.DefaultUpdate = fleettest.UpdateScript{After: 30 * time.Second}
	})
	return world
}

// onKwok returns a fake AWS whose cluster prod has the KWOK cluster as its
// Kubernetes API. The kubeconfig of the command is the one of KWOK, and its
// server is the endpoint of prod, so refresh finds the context as it finds
// the context of an EKS cluster. The clock of the command is the real one,
// as the timestamps of the API server are.
func (c *cluster) onKwok(t *testing.T) *cmdtest.Fake {
	t.Helper()
	e := cmdtest.NewFake(t, newWorld(c.server), region)
	t.Setenv("KUBECONFIG", c.kubeconfig)
	e.Factory.Now = time.Now
	return e
}

// onFake returns a fake AWS whose cluster prod has a kubetest server as its
// Kubernetes API. The server holds a copy of what the KWOK cluster holds
// now: the same nodes, pods, budgets with their status, and deployments.
func (c *cluster) onFake(t *testing.T) *cmdtest.Fake {
	t.Helper()
	world := newWorld("")
	copied := c.copy(t)
	world.Edit(func(s *fleettest.State) {
		prod := s.Cluster(region, clusterName)
		prod.Nodes, prod.Pods, prod.PDBs, prod.Deployments = copied.Nodes, copied.Pods, copied.PDBs, copied.Deployments
	})
	e := cmdtest.NewFake(t, world, region)
	srv := kubetest.NewServer(world, region, clusterName)
	t.Cleanup(srv.Close)
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := srv.WriteKubeconfig(path); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", path)
	e.Factory.Now = time.Now
	return e
}

// copy reads the nodes, pods, budgets, and deployments of the KWOK cluster
// and returns them as the Kubernetes side of a world cluster. A world says
// less than the API: a budget keeps its selector labels and its status, a
// percentage in its spec becomes a count, and a deployment keeps the labels
// of its pods. No check of refresh reads more than that.
func (c *cluster) copy(t *testing.T) *fleettest.Cluster {
	t.Helper()
	ctx := t.Context()
	out := &fleettest.Cluster{}

	nodes, err := c.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("listing the nodes: %v", err)
	}
	for _, n := range nodes.Items {
		copied := &fleettest.Node{
			Name: n.Name, Nodegroup: n.Labels[labelNodegroup], ImageID: n.Labels[labelImage],
			NotReady: !nodeReady(&n), Unschedulable: n.Spec.Unschedulable, CreatedAt: n.CreationTimestamp.Time,
		}
		for _, cond := range n.Status.Conditions {
			if cond.Type == corev1.NodeReady {
				copied.ReadyReason = cond.Reason
			}
		}
		out.Nodes = append(out.Nodes, copied)
	}

	pods, err := c.client.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("listing the pods: %v", err)
	}
	for _, p := range pods.Items {
		out.Pods = append(out.Pods, &fleettest.Pod{
			Namespace: p.Namespace, Name: p.Name, Node: p.Spec.NodeName, Labels: p.Labels,
			Phase: string(p.Status.Phase), NotReady: p.Status.Phase == corev1.PodRunning && !podReady(&p),
			Reason: p.Status.Reason, Deleting: p.DeletionTimestamp != nil, CreatedAt: p.CreationTimestamp.Time,
		})
	}

	budgets, err := c.client.PolicyV1().PodDisruptionBudgets("").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("listing the budgets: %v", err)
	}
	for _, b := range budgets.Items {
		out.PDBs = append(out.PDBs, copyBudget(b))
	}

	deployments, err := c.client.AppsV1().Deployments("").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("listing the deployments: %v", err)
	}
	for _, d := range deployments.Items {
		out.Deployments = append(out.Deployments, fleettest.Deployment{
			Namespace: d.Namespace, Name: d.Name, Replicas: *d.Spec.Replicas, Selector: d.Spec.Template.Labels,
		})
	}
	return out
}

// copyBudget returns a budget as a world holds it.
func copyBudget(b policyv1.PodDisruptionBudget) fleettest.PDB {
	out := fleettest.PDB{
		Namespace: b.Namespace, Name: b.Name, MinAvailable: b.Status.DesiredHealthy,
		DisruptionsAllowed: b.Status.DisruptionsAllowed, CurrentHealthy: b.Status.CurrentHealthy,
		DesiredHealthy: b.Status.DesiredHealthy, ExpectedPods: b.Status.ExpectedPods,
		Unsynced:      b.Status.ObservedGeneration < b.Generation,
		DisruptedPods: len(b.Status.DisruptedPods),
	}
	if b.Spec.Selector == nil {
		out.NoSelector = true
	} else {
		out.Selector = b.Spec.Selector.MatchLabels
		for _, r := range b.Spec.Selector.MatchExpressions {
			out.Expressions = append(out.Expressions, fleettest.SelectorRequirement{Key: r.Key, Operator: fleettest.SelectorOperator(r.Operator), Values: r.Values})
		}
	}
	if m := b.Spec.MaxUnavailable; m != nil {
		// The world holds a count. A percentage is the count that the
		// status works out to.
		count := b.Status.ExpectedPods - b.Status.DesiredHealthy
		if m.Type == intstr.Int {
			count = m.IntVal
		}
		out.MaxUnavailable = &count
	}
	if p := b.Spec.UnhealthyPodEvictionPolicy; p != nil && *p == policyv1.AlwaysAllow {
		out.AlwaysAllow = true
	}
	if cond := meta.FindStatusCondition(b.Status.Conditions, policyv1.DisruptionAllowedCondition); cond != nil && cond.Reason == policyv1.SyncFailedReason {
		out.SyncFailed = true
	}
	return out
}

// plan runs args, a dry run with -o json, and returns its exit code and the
// plan of prod.
func plan(t *testing.T, e *cmdtest.Fake, args ...string) (int, apidoc.ClusterPlan) {
	t.Helper()
	err := e.Run(cmdutiltest.Context(t), args...)
	var doc apidoc.Plan
	if jsonErr := json.Unmarshal(e.Out.Bytes(), &doc); jsonErr != nil {
		t.Fatalf("%v printed no plan: %v (the run: %v)\nstdout:\n%s\nstderr:\n%s", args, jsonErr, err, e.Out, e.Err)
	}
	if len(doc.Clusters) != 1 || doc.Clusters[0].Gate == nil {
		t.Fatalf("%v: the plan has no gate for one cluster (the run: %v)\n%s", args, err, e.Out)
	}
	return cmdutil.ExitCode(err), doc.Clusters[0]
}

// kubeChecks are the checks of the gate that read Kubernetes and that the
// two APIs can agree on. Utilization is not one of them: it reads
// metrics-server, which a KWOK cluster does not have.
var kubeChecks = []string{"Nodes", "Workloads", "DrainBlockers", "PDBCoverage", "Kubernetes"}

// kubeResults returns the results of the kubeChecks of a gate, in its order.
func kubeResults(gate *apidoc.Gate) []apidoc.HealthResult {
	var out []apidoc.HealthResult
	for _, r := range gate.Checks {
		if slices.Contains(kubeChecks, r.Name) {
			out = append(out, r)
		}
	}
	return out
}

// result returns the result of the check name of a gate.
func result(t *testing.T, gate *apidoc.Gate, name string) apidoc.HealthResult {
	t.Helper()
	i := slices.IndexFunc(gate.Checks, func(r apidoc.HealthResult) bool { return r.Name == name })
	if i < 0 {
		t.Fatalf("the gate has no check %s: %+v", name, gate.Checks)
	}
	return gate.Checks[i]
}

// readiness runs "cluster describe --check-readiness" and returns its
// health checks: the gate with no target, over the whole cluster.
func readiness(t *testing.T, e *cmdtest.Fake) apidoc.Health {
	t.Helper()
	err := e.Run(cmdutiltest.Context(t), "cluster", "describe", clusterName, "--check-readiness", "-o", "json")
	var doc struct {
		Cluster struct {
			Health apidoc.Health `json:"health"`
		} `json:"cluster"`
	}
	if jsonErr := json.Unmarshal(e.Out.Bytes(), &doc); jsonErr != nil || len(doc.Cluster.Health.Checks) == 0 {
		t.Fatalf("cluster describe printed no health: %v (the run: %v)\nstdout:\n%s\nstderr:\n%s", jsonErr, err, e.Out, e.Err)
	}
	return doc.Cluster.Health
}
