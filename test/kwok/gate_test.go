//go:build kwokcheck

package kwok_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/util/retry"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/cmd/cmdtest"
	"github.com/dantech2000/refresh/internal/cmdutil"
	"github.com/dantech2000/refresh/internal/cmdutil/cmdutiltest"
	"github.com/dantech2000/refresh/internal/fleet/fleettest"
)

// base gives the cluster what every scenario starts from: two Ready nodes
// in each nodegroup, and two system pods that run.
func base(c *cluster) {
	c.addNodes(web, "web-1", "web-2")
	c.addNodes(api, "api-1", "api-2")
	c.addSystemPods("dns", web, 2, true)
}

func maxUnavailable(v intstr.IntOrString) policyv1.PodDisruptionBudgetSpec {
	return policyv1.PodDisruptionBudgetSpec{MaxUnavailable: &v}
}

func minAvailable(v intstr.IntOrString) policyv1.PodDisruptionBudgetSpec {
	return policyv1.PodDisruptionBudgetSpec{MinAvailable: &v}
}

// healthy is how many pods of a budget are healthy, for waitBudget.
func healthy(n int32) func(policyv1.PodDisruptionBudgetStatus) bool {
	return func(s policyv1.PodDisruptionBudgetStatus) bool { return s.CurrentHealthy == n }
}

// TestKwokGate runs the health gate of a dry run against a real control
// plane, in a list of situations. For each one it checks three things.
//
// The result of each Kubernetes check is the one the table names. A check
// that the table does not name must pass.
//
// The DrainBlockers check of a roll agrees with the eviction API: it fails
// when, and only when, the API refuses to evict a pod on the nodes of the
// target. The rules of the check were written from the source of that API,
// and here the API itself answers.
//
// The gate says the same when kubetest serves a copy of the cluster. So
// the fake API that the other tests use renders these objects as a real
// API server does.
func TestKwokGate(t *testing.T) {
	roll := []string{"nodegroup", "update", web, "-c", clusterName, "--dry-run", "-o", "json"}
	scaleDown := []string{"nodegroup", "scale", web, "-c", clusterName, "--desired", "1", "--dry-run", "-o", "json"}
	stall := " on the target nodegroups; the roll would stall on eviction"
	blocked := "PDB NS/shop allows 0 disruptions" + stall
	shop := map[string]string{"app": "shop"}
	// synced is for a budget whose counts the test does not wait on.
	synced := func(policyv1.PodDisruptionBudgetStatus) bool { return true }
	tier := map[string]string{"tier": "shop"}
	alwaysAllow := policyv1.AlwaysAllow

	type want = gateWant
	tests := []gateScenario{
		{
			name: "a budget with room",
			build: func(c *cluster) {
				c.deploy("shop", web, 4, nil)
				c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(1)), 4)
			},
			exit: cmdutil.ExitOK,
		},
		{
			name: "a budget that allows no pod to go",
			build: func(c *cluster) {
				c.deploy("shop", web, 4, nil)
				c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(0)), 4)
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]want{"DrainBlockers": {apidoc.HealthFail, blocked}},
		},
		{
			name: "a budget that needs every pod, as a percentage",
			build: func(c *cluster) {
				c.deploy("shop", web, 3, nil)
				c.budget("shop", map[string]string{"app": "shop"}, minAvailable(intstr.FromString("100%")), 3)
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]want{"DrainBlockers": {apidoc.HealthFail, blocked}},
		},
		{
			name: "a budget with no room, on the pods of another nodegroup",
			build: func(c *cluster) {
				c.deploy("shop", web, 2, nil)
				c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(1)), 2)
				c.deploy("ledger", api, 2, nil)
				c.budget("ledger", map[string]string{"app": "ledger"}, maxUnavailable(intstr.FromInt32(0)), 2)
			},
			exit: cmdutil.ExitOK,
		},
		{
			name: "two budgets over the same pods",
			build: func(c *cluster) {
				c.deploy("shop", web, 2, tier)
				c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(1)), 2)
				c.budget("tier", tier, maxUnavailable(intstr.FromInt32(1)), 2)
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]want{"DrainBlockers": {apidoc.HealthFail, "2 pods covered by more than one PDB on the target nodegroups; the roll would stall on eviction"}},
		},
		{
			name: "unready pods under a budget that is not met",
			build: func(c *cluster) {
				c.deploy("shop", web, 2, nil)
				c.budget("shop", map[string]string{"app": "shop"}, minAvailable(intstr.FromInt32(2)), 2)
				c.makeUnready("shop")
				c.waitBudget("shop", healthy(0))
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]want{"DrainBlockers": {apidoc.HealthFail, blocked}},
		},
		{
			// The budget allows no disruption, and it is met. The eviction
			// API lets an unready pod of such a budget go, and the only pod
			// of the budget on web is the unready one.
			name: "an unready pod under a budget that is met",
			build: func(c *cluster) {
				c.deploy("shop-web", web, 1, tier)
				c.deploy("shop-api", api, 2, tier)
				c.budget("shop", tier, minAvailable(intstr.FromInt32(2)), 3)
				c.makeUnready("shop-web")
				c.waitBudget("shop", healthy(2))
			},
			exit: cmdutil.ExitOK,
		},
		{
			// The budget is not met, and its policy lets an unready pod go
			// anyway.
			name: "an unready pod under a budget with the AlwaysAllow policy",
			build: func(c *cluster) {
				c.deploy("shop-web", web, 1, tier)
				c.deploy("shop-api", api, 1, tier)
				spec := minAvailable(intstr.FromInt32(2))
				spec.UnhealthyPodEvictionPolicy = &alwaysAllow
				c.budget("shop", tier, spec, 2)
				c.makeUnready("shop-web")
				c.waitBudget("shop", healthy(1))
			},
			exit: cmdutil.ExitOK,
		},
		{
			name: "a node whose kubelet stopped",
			build: func(c *cluster) {
				c.addLostNode(web, "web-lost")
			},
			exit: cmdutil.ExitNeedsAttention,
			want: map[string]want{"Nodes": {apidoc.HealthWarn, "4/5 nodes ready; issues: web-lost"}},
		},
		{
			name: "system pods that the scheduler cannot place",
			build: func(c *cluster) {
				c.addSystemPods("stuck", "no-such-nodegroup", 2, false)
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]want{"Workloads": {apidoc.HealthFail, "2/4 system pods running; kube-system/stuck-1 (Pending), kube-system/stuck-2 (Pending)"}},
		},
		{
			name: "a deployment with no budget",
			build: func(c *cluster) {
				c.deploy("shop", web, 2, nil)
			},
			exit: cmdutil.ExitNeedsAttention,
			want: map[string]want{"PDBCoverage": {apidoc.HealthWarn, "1 of 1 deployment without a PodDisruptionBudget: NS/shop"}},
		},
		{
			name: "a stateful set under a budget with no room",
			build: func(c *cluster) {
				c.statefulSet("shop", web, 2)
				c.budget("shop", shop, maxUnavailable(intstr.FromInt32(0)), 2)
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]want{"DrainBlockers": {apidoc.HealthFail, blocked}},
		},
		{
			name: "pods with no controller under a budget with no room",
			build: func(c *cluster) {
				c.barePods("shop", web, 2)
				c.budget("shop", shop, minAvailable(intstr.FromInt32(2)), 2)
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]want{"DrainBlockers": {apidoc.HealthFail, blocked}},
		},
		{
			// A percentage needs the size of the controller of the pods.
			// These pods have none, so the disruption controller cannot
			// compute the budget. It allows nothing, and its status counts
			// no expected pod.
			name: "pods with no controller under a percentage budget",
			build: func(c *cluster) {
				c.barePods("shop", web, 2)
				spec := minAvailable(intstr.FromString("50%"))
				spec.Selector = &metav1.LabelSelector{MatchLabels: shop}
				c.createBudget("shop", spec)
				c.waitBudget("shop", func(s policyv1.PodDisruptionBudgetStatus) bool {
					return meta.FindStatusCondition(s.Conditions, policyv1.DisruptionAllowedCondition) != nil
				})
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]want{"DrainBlockers": {apidoc.HealthFail, blocked}},
		},
		{
			// An empty selector selects every pod of the namespace.
			name: "a budget with an empty selector",
			build: func(c *cluster) {
				c.deploy("shop", web, 2, nil)
				c.budget("all", map[string]string{}, maxUnavailable(intstr.FromInt32(0)), 2)
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]want{"DrainBlockers": {apidoc.HealthFail, "PDB NS/all allows 0 disruptions" + stall}},
		},
		{
			name: "a budget with a set-based selector",
			build: func(c *cluster) {
				c.deploy("shop", web, 2, nil)
				spec := maxUnavailable(intstr.FromInt32(0))
				spec.Selector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: "app", Operator: metav1.LabelSelectorOpIn, Values: []string{"shop", "cart"}},
				}}
				c.createBudget("shop", spec)
				c.waitBudget("shop", func(s policyv1.PodDisruptionBudgetStatus) bool { return s.ExpectedPods == 2 })
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]want{"DrainBlockers": {apidoc.HealthFail, blocked}},
		},
		{
			name: "a deployment scaled to zero, under a budget",
			build: func(c *cluster) {
				c.deploy("shop", web, 0, nil)
				c.budget("shop", shop, minAvailable(intstr.FromInt32(1)), 0)
			},
			exit: cmdutil.ExitOK,
		},
		{
			// The budget allows nothing, and the only pod it covers on web
			// has a deletion timestamp. The eviction API lets such a pod go
			// without a look at the budget.
			name: "a pod that is ending, under a budget with no room",
			build: func(c *cluster) {
				c.barePods("shop", web, 1, "refresh.drod.dev/hold")
				c.budget("shop", shop, minAvailable(intstr.FromInt32(1)), 1)
				c.deletePods("shop")
				c.waitBudget("shop", synced)
			},
			exit: cmdutil.ExitOK,
		},
		{
			// A pod that succeeded is done. The eviction API deletes it
			// without a look at the budget.
			name: "the pod of a finished job, under a budget with no room",
			build: func(c *cluster) {
				c.job("batch", web)
				spec := minAvailable(intstr.FromInt32(1))
				spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "batch"}}
				c.createBudget("batch", spec)
				c.waitBudget("batch", synced)
			},
			exit: cmdutil.ExitOK,
		},
		{
			// The budget asks for no pod at all, and still no pod can go:
			// the eviction API lets an unready pod go only under a budget
			// that asks for one pod or more and has them.
			name: "unready pods under a budget that asks for no pod",
			build: func(c *cluster) {
				c.deploy("shop", web, 2, nil)
				c.budget("shop", shop, minAvailable(intstr.FromInt32(0)), 2)
				c.makeUnready("shop")
				c.waitBudget("shop", healthy(0))
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]want{"DrainBlockers": {apidoc.HealthFail, blocked}},
		},
		{
			// The eviction API refuses these pods. Whether the drain of EKS
			// asks it to evict the pod of a daemon set is not documented,
			// so this records what the check says today.
			name: "a daemon set under a budget with no room",
			build: func(c *cluster) {
				c.daemonSet("agent", web, 2)
				c.budget("agent", map[string]string{"app": "agent"}, minAvailable(intstr.FromInt32(2)), 2)
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]want{"DrainBlockers": {apidoc.HealthFail, "PDB NS/agent allows 0 disruptions" + stall}},
		},
		{
			// The controller manager is paused, so the new budget has no
			// status. The eviction API refuses every pod of such a budget.
			name: "a budget that its controller has not processed",
			build: func(c *cluster) {
				c.deploy("shop", web, 2, nil)
				c.pauseControllers()
				spec := maxUnavailable(intstr.FromInt32(1))
				spec.Selector = &metav1.LabelSelector{MatchLabels: shop}
				c.createBudget("shop", spec)
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]want{"DrainBlockers": {apidoc.HealthFail, "PDB NS/shop refuses evictions (not processed since its last change)" + stall}},
		},
		{
			// The budget lets one pod go, and one eviction took it. The
			// controller manager is paused, so nothing confirms the
			// eviction and nothing makes the pod again: the API server
			// itself counted the budget down to zero.
			name: "an eviction that the controller has not confirmed",
			build: func(c *cluster) {
				c.deploy("shop", web, 3, nil)
				c.budget("shop", shop, maxUnavailable(intstr.FromInt32(1)), 3)
				c.pauseControllers()
				c.evict("shop")
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]want{"DrainBlockers": {apidoc.HealthFail, blocked}},
		},
		{
			// web has two nodes and four pods, so one of its nodes holds
			// two pods or more. The Auto Scaling group picks the node that
			// a scale-down removes, and the budget lets one pod go.
			name: "a scale-down that takes more pods than the budget allows",
			args: scaleDown,
			build: func(c *cluster) {
				c.deploy("shop", web, 4, nil)
				c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(1)), 4)
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]want{"DrainBlockers": {apidoc.HealthFail, "removing 1 node from web could evict more pods than PDB NS/shop allows"}},
		},
	}
	tests = append(tests, shapeScenarios()...)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := connect(t)
			base(c)
			tt.build(c)
			run := gateRun{args: tt.args, exit: tt.exit, want: tt.want, drains: tt.drains, noFake: tt.noFake, edit: tt.edit}
			if run.args == nil {
				run.args, run.drains = roll, []string{web}
			}
			if tt.known != "" {
				c.shapeRecord(t, run)
				t.Skip("known: " + tt.known)
			}
			c.gate(t, run)
			if tt.after != nil {
				tt.after(t, c)
			}
		})
	}
}

// gateWant is the outcome of a check, and its message with NS for the
// namespace of the test.
type gateWant struct {
	outcome apidoc.HealthOutcome
	message string
}

// gateScenario is one situation of TestKwokGate.
type gateScenario struct {
	name  string
	build func(c *cluster)
	// args is the dry run. Nil is the roll of web.
	args []string
	exit int
	// want names the checks that do not pass.
	want map[string]gateWant
	// drains names the nodegroups that the dry run of args would drain. The
	// eviction API answers for the pods on their nodes. The roll of web
	// drains web. A scale-down drains none: it has another rule, because
	// EKS ends the node after 15 minutes whatever the eviction API says.
	drains []string
	// noFake, when set, says why kubetest cannot serve a copy of the
	// cluster. The scenario then leaves that comparison out.
	noFake string
	// known, when set, is a disagreement that is reported and not fixed
	// yet. The scenario builds the cluster, logs what the gate and the
	// eviction API say, and skips.
	known string
	// after runs when the checks are done, for what one scenario records
	// more.
	after func(t *testing.T, c *cluster)
	// edit changes the AWS side before the run.
	edit func(s *fleettest.State)
}

// gateRun is one dry run, and what its gate must say.
type gateRun struct {
	args   []string
	exit   int
	want   map[string]gateWant
	drains []string
	noFake string
	// edit changes the AWS side before the run.
	edit func(s *fleettest.State)
}

// gate runs the dry run on KWOK and compares its gate with the three
// things that the comment of TestKwokGate names. It returns the plan.
func (c *cluster) gate(t *testing.T, run gateRun) apidoc.ClusterPlan {
	t.Helper()
	exit, onKwok := plan(t, c.shapeOnKwok(t, run.edit), run.args...)
	if exit != run.exit {
		t.Errorf("exit code = %d, want %d; the gate: %s %q", exit, run.exit, onKwok.Gate.Decision, onKwok.Gate.Reasons)
	}
	for _, got := range kubeResults(onKwok.Gate) {
		w, named := run.want[got.Name]
		if !named {
			w.outcome = apidoc.HealthPass
		}
		w.message = strings.ReplaceAll(w.message, "NS", c.namespace)
		if got.Outcome != w.outcome || (named && got.Message != w.message) {
			t.Errorf("%s = %s %q, want %s %q\ndetails: %q", got.Name, got.Outcome, got.Message, w.outcome, w.message, got.Details)
		}
	}
	if len(run.drains) > 0 {
		// The plan rolls the nodegroups that the eviction API answers for.
		if rolls := shapeRolls(onKwok); !slices.Equal(rolls, slices.Sorted(slices.Values(run.drains))) {
			t.Errorf("the plan would roll %q, want %q; the steps: %+v", rolls, run.drains, onKwok.Steps)
		}
		agreesWithEvictions(t, c, onKwok.Gate, run.drains...)
		clusterWideAgrees(t, c)
	}
	if run.noFake != "" {
		t.Logf("not compared with kubetest: %s", run.noFake)
		return onKwok
	}
	fakeExit, onFake := plan(t, c.shapeOnFake(t, run.edit), run.args...)
	if fakeExit != exit {
		t.Errorf("exit code = %d on kubetest and %d on KWOK", fakeExit, exit)
	}
	if diff := cmp.Diff(kubeResults(onKwok.Gate), kubeResults(onFake.Gate)); diff != "" {
		t.Errorf("the Kubernetes checks differ on a copy of the cluster that kubetest serves (-KWOK +kubetest):\n%s", diff)
	}
	return onKwok
}

// shapeRolls returns the nodegroups that a plan would roll, sorted.
func shapeRolls(plan apidoc.ClusterPlan) []string {
	var out []string
	for _, step := range plan.Steps {
		if step.Kind == apidoc.StepNodegroup && step.Action == apidoc.ActionSubmit {
			out = append(out, step.Name)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// agreesWithEvictions fails the test unless the DrainBlockers check of a
// roll of nodegroups failed when, and only when, the eviction API refuses
// a pod on their nodes.
func agreesWithEvictions(t *testing.T, c *cluster, gate *apidoc.Gate, nodegroups ...string) {
	t.Helper()
	var refused []string
	for _, name := range nodegroups {
		refused = append(refused, c.refusedEvictions(name)...)
	}
	drain := result(t, gate, "DrainBlockers")
	if says := drain.Outcome == apidoc.HealthFail; says != (len(refused) > 0) {
		t.Errorf("DrainBlockers = %s %q, and the eviction API refuses %d pods on %q: %q", drain.Outcome, drain.Message, len(refused), nodegroups, refused)
	}
}

// clusterWideAgrees runs the same check with no target, as "cluster
// describe --check-readiness" does. It must fail when, and only when, the
// eviction API refuses a pod of the cluster.
func clusterWideAgrees(t *testing.T, c *cluster) {
	t.Helper()
	refused := c.refusedEvictions("")
	health := readiness(t, c.onKwok(t))
	i := slices.IndexFunc(health.Checks, func(r apidoc.HealthResult) bool { return r.Name == "DrainBlockers" })
	if i < 0 {
		t.Fatalf("cluster describe has no DrainBlockers check: %+v", health.Checks)
	}
	drain := health.Checks[i]
	if says := drain.Outcome == apidoc.HealthFail; says != (len(refused) > 0) {
		t.Errorf("cluster describe: DrainBlockers = %s %q, and the eviction API refuses %d pods of the cluster: %q", drain.Outcome, drain.Message, len(refused), refused)
	}
}

// TestKwokReads runs the two read commands that count nodes and pods, and
// compares what they print on KWOK with what they print on a copy of the
// cluster that kubetest serves.
func TestKwokReads(t *testing.T) {
	c := connect(t)
	base(c)
	c.deploy("shop", web, 3, nil)
	c.addLostNode(api, "api-lost")
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "nodegroup list --check-readiness",
			args: []string{"nodegroup", "list", "-c", clusterName, "--check-readiness", "-o", "plain"},
			want: []string{"web\tACTIVE\tm5.large\t1.32\tOutdated\t2/2\n", "api\tACTIVE\tm5.large\t1.32\tLatest\t2/2\n"},
		},
		{
			name: "nodegroup describe --show-workloads",
			args: []string{"nodegroup", "describe", web, "-c", clusterName, "--show-workloads", "-o", "plain"},
			want: []string{"workloads.pods\t5\n", "workloads.system_pods\t2\n"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			onKwok := c.onKwok(t)
			if err := onKwok.Run(t.Context(), tt.args...); err != nil {
				t.Fatalf("run on KWOK: %v\n%s", err, onKwok.Err)
			}
			for _, want := range tt.want {
				if !strings.Contains(onKwok.Out.String(), want) {
					t.Errorf("stdout has no %q:\n%s", want, onKwok.Out)
				}
			}
			onFake := c.onFake(t)
			if err := onFake.Run(t.Context(), tt.args...); err != nil {
				t.Fatalf("run on kubetest: %v\n%s", err, onFake.Err)
			}
			if diff := cmp.Diff(onKwok.Out.String(), onFake.Out.String()); diff != "" {
				t.Errorf("stdout differs on a copy of the cluster that kubetest serves (-KWOK +kubetest):\n%s", diff)
			}
		})
	}
}

// The words of the DrainBlockers message of a roll.
const (
	shapeStall   = " on the target nodegroups; the roll would stall on eviction"
	shapeBlocked = "PDB NS/shop allows 0 disruptions" + shapeStall
)

// shapeHold is a finalizer that holds an object in its end.
const shapeHold = "refresh.drod.dev/hold"

// shapeGate is the condition of the readiness gate of a pod of these
// scenarios.
const shapeGate corev1.PodConditionType = "refresh.drod.dev/gate"

// shapeCounts are the four counts of the status of a budget.
type shapeCounts struct{ expected, desired, healthy, allowed int32 }

// shapeWantBudget returns when the disruption controller has written
// exactly these counts for the budget. The test fails when it does not.
func (c *cluster) shapeWantBudget(name string, want shapeCounts) {
	c.t.Helper()
	c.waitBudget(name, func(s policyv1.PodDisruptionBudgetStatus) bool {
		return shapeCounts{s.ExpectedPods, s.DesiredHealthy, s.CurrentHealthy, s.DisruptionsAllowed} == want
	})
}

// shapeOnKwok is onKwok with a change of the AWS side.
func (c *cluster) shapeOnKwok(t *testing.T, edit func(*fleettest.State)) *cmdtest.Fake {
	t.Helper()
	e := c.onKwok(t)
	if edit != nil {
		e.World.Edit(edit)
	}
	return e
}

// shapeOnFake is onFake with a change of the AWS side.
func (c *cluster) shapeOnFake(t *testing.T, edit func(*fleettest.State)) *cmdtest.Fake {
	t.Helper()
	e := c.onFake(t)
	if edit != nil {
		e.World.Edit(edit)
	}
	return e
}

// shapeNode adds a Ready node of no managed nodegroup, with the labels of
// more: it has no eks.amazonaws.com/nodegroup label, as a Fargate, a
// Karpenter, or a self-managed node. KWOK plays its kubelet.
func (c *cluster) shapeNode(name string, more map[string]string) {
	c.t.Helper()
	n := node("", name)
	delete(n.Labels, labelNodegroup)
	delete(n.Labels, labelImage)
	maps.Copy(n.Labels, more)
	n.Annotations = map[string]string{annotationFake: "fake"}
	if _, err := c.client.CoreV1().Nodes().Create(c.t.Context(), n, metav1.CreateOptions{}); err != nil {
		c.t.Fatalf("creating the node %s: %v", name, err)
	}
	c.eventually("the node "+name+" to be Ready", func(ctx context.Context) (bool, error) {
		n, err := c.client.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
		return err == nil && nodeReady(n), err
	})
}

// shapeOnNode makes the scheduler place the pods of a deployment on one
// node, by its host name.
func shapeOnNode(name string) func(*appsv1.Deployment) {
	return func(d *appsv1.Deployment) {
		d.Spec.Template.Spec.NodeSelector = map[string]string{corev1.LabelHostname: name}
	}
}

// shapeLabels adds labels to the pods of a deployment.
func shapeLabels(more map[string]string) func(*appsv1.Deployment) {
	return func(d *appsv1.Deployment) { maps.Copy(d.Spec.Template.Labels, more) }
}

// shapeSidecar gives the pods of a deployment a second container.
func shapeSidecar(d *appsv1.Deployment) {
	d.Spec.Template.Spec.Containers = append(d.Spec.Template.Spec.Containers, corev1.Container{Name: "sidecar", Image: "fake"})
}

// shapeGated gives the pods of a deployment a readiness gate.
func shapeGated(d *appsv1.Deployment) {
	d.Spec.Template.Spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: shapeGate}}
}

// shapeDeploy is deploy with changes to the deployment before it is
// created. It returns when the pods are Running and Ready.
func (c *cluster) shapeDeploy(name, nodegroup string, replicas int32, edits ...func(*appsv1.Deployment)) {
	c.t.Helper()
	selector, template := workload(name, nodegroup)
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: selector.MatchLabels},
		Spec:       appsv1.DeploymentSpec{Replicas: &replicas, Selector: selector, Template: template},
	}
	for _, edit := range edits {
		edit(d)
	}
	if _, err := c.client.AppsV1().Deployments(c.namespace).Create(c.t.Context(), d, metav1.CreateOptions{}); err != nil {
		c.t.Fatalf("creating the deployment %s: %v", name, err)
	}
	c.waitRunning(c.namespace, selector.MatchLabels, int(replicas))
}

// shapePods creates one pod that no controller owns on each of nodes, with
// the label app=name, and returns when they are Running and Ready. A node
// that is named twice gets two pods.
func (c *cluster) shapePods(name string, nodes ...string) {
	c.t.Helper()
	app := map[string]string{"app": name}
	for i, n := range nodes {
		spec := podSpec("")
		spec.NodeSelector = map[string]string{corev1.LabelHostname: n}
		_, err := c.client.CoreV1().Pods(c.namespace).Create(c.t.Context(), &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", name, i+1), Labels: app}, Spec: spec,
		}, metav1.CreateOptions{})
		if err != nil {
			c.t.Fatalf("creating the pod %s-%d: %v", name, i+1, err)
		}
	}
	c.waitRunning(c.namespace, app, len(nodes))
}

// shapeStatus changes the status of the pods of namespace that selector
// selects, as their kubelet would write it.
func (c *cluster) shapeStatus(namespace string, selector map[string]string, set func(*corev1.Pod)) {
	c.t.Helper()
	pods, err := c.pods(c.t.Context(), namespace, selector)
	if err != nil || len(pods) == 0 {
		c.t.Fatalf("no pod with %v in %s: %v", selector, namespace, err)
	}
	for i := range pods {
		// KWOK writes to the pod too.
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			pod, err := c.client.CoreV1().Pods(namespace).Get(c.t.Context(), pods[i].Name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			set(pod)
			_, err = c.client.CoreV1().Pods(namespace).UpdateStatus(c.t.Context(), pod, metav1.UpdateOptions{})
			return err
		})
		if err != nil {
			c.t.Fatalf("setting the status of the pod %s: %v", pods[i].Name, err)
		}
	}
}

// shapeCondition sets one condition of a pod, and adds it when the pod
// does not have it.
func shapeCondition(pod *corev1.Pod, kind corev1.PodConditionType, status corev1.ConditionStatus, reason string) {
	cond := corev1.PodCondition{Type: kind, Status: status, Reason: reason, LastTransitionTime: metav1.Now()}
	i := slices.IndexFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool { return c.Type == kind })
	if i < 0 {
		pod.Status.Conditions = append(pod.Status.Conditions, cond)
		return
	}
	pod.Status.Conditions[i] = cond
}

// shapeUnready is the status of a pod whose containers all fail their
// readiness probe.
func shapeUnready(pod *corev1.Pod) {
	for i := range pod.Status.ContainerStatuses {
		pod.Status.ContainerStatuses[i].Ready = false
	}
	shapeCondition(pod, corev1.ContainersReady, corev1.ConditionFalse, "ContainersNotReady")
	shapeCondition(pod, corev1.PodReady, corev1.ConditionFalse, "ContainersNotReady")
}

// shapeSidecarDown is the status of a pod whose sidecar fails its
// readiness probe while its main container is ready. The kubelet then
// reports the pod not Ready.
func shapeSidecarDown(pod *corev1.Pod) {
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == "sidecar" {
			pod.Status.ContainerStatuses[i].Ready = false
		}
	}
	shapeCondition(pod, corev1.ContainersReady, corev1.ConditionFalse, "ContainersNotReady")
	shapeCondition(pod, corev1.PodReady, corev1.ConditionFalse, "ContainersNotReady")
}

// shapeGateDown is the status of a pod whose containers are all ready and
// whose readiness gate is false. The kubelet then reports the pod not
// Ready, with ContainersReady still True.
func shapeGateDown(pod *corev1.Pod) {
	shapeCondition(pod, shapeGate, corev1.ConditionFalse, "")
	shapeCondition(pod, corev1.ContainersReady, corev1.ConditionTrue, "")
	shapeCondition(pod, corev1.PodReady, corev1.ConditionFalse, "ReadinessGatesNotReady")
}

// shapeStuckRollout changes the pod template of the deployment name, so
// that its controller starts a rollout, and makes the new pods fail their
// readiness probe, so that the rollout cannot go on. It returns when the
// deployment has old pods of the first replica set, all Ready, and fresh
// pods of the second one, none Ready.
//
// minReadySeconds keeps the controller from counting a new pod as
// available in the moment before the test makes it unready.
func (c *cluster) shapeStuckRollout(name string, old, fresh int) {
	c.t.Helper()
	patch := []byte(`{"spec":{"minReadySeconds":3600,"progressDeadlineSeconds":7200,"template":{"metadata":{"labels":{"version":"v2"}}}}}`)
	if _, err := c.client.AppsV1().Deployments(c.namespace).Patch(c.t.Context(), name, types.StrategicMergePatchType, patch, metav1.PatchOptions{}); err != nil {
		c.t.Fatalf("changing the template of %s: %v", name, err)
	}
	v2 := map[string]string{"app": name, "version": "v2"}
	c.waitRunning(c.namespace, v2, fresh)
	c.waitRunning(c.namespace, map[string]string{"app": name}, old+fresh)
	c.shapeStatus(c.namespace, v2, shapeUnready)
	sets, err := c.client.AppsV1().ReplicaSets(c.namespace).List(c.t.Context(), metav1.ListOptions{LabelSelector: "app=" + name})
	if err != nil || len(sets.Items) != 2 {
		c.t.Fatalf("the deployment %s has %d replica sets, want 2: %v", name, len(sets.Items), err)
	}
}

// shapeScale sets the replicas of the deployment name, as an autoscaler
// does. It does not wait for the pods.
func (c *cluster) shapeScale(name string, replicas int32) {
	c.t.Helper()
	patch := fmt.Appendf(nil, `{"spec":{"replicas":%d}}`, replicas)
	if _, err := c.client.AppsV1().Deployments(c.namespace).Patch(c.t.Context(), name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		c.t.Fatalf("scaling %s to %d: %v", name, replicas, err)
	}
}

// shapeDelete deletes one pod of the namespace of the test, with its grace
// period, and returns when the pod has a deletion timestamp. A finalizer
// keeps the pod.
func (c *cluster) shapeDelete(name string) {
	c.t.Helper()
	if err := c.client.CoreV1().Pods(c.namespace).Delete(c.t.Context(), name, metav1.DeleteOptions{}); err != nil {
		c.t.Fatalf("deleting the pod %s: %v", name, err)
	}
	c.eventually("the pod "+name+" to have a deletion timestamp", func(ctx context.Context) (bool, error) {
		pod, err := c.client.CoreV1().Pods(c.namespace).Get(ctx, name, metav1.GetOptions{})
		return err == nil && pod.DeletionTimestamp != nil, err
	})
}

// shapeEndingNamespace makes a second namespace with count pods on web
// under a budget that needs them all, deletes the namespace, and returns
// its name when the namespace is Terminating. A finalizer holds each pod,
// so the namespace cannot end.
//
// The namespace controller deletes the pods of a namespace first, and the
// other objects when the pods are gone. So the pods have a deletion
// timestamp, and the budget has none: it stays as it is, and its
// controller counts no healthy pod.
func (c *cluster) shapeEndingNamespace(count int32) string {
	c.t.Helper()
	ctx := c.t.Context()
	ns, err := c.client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "kwokcheck-ending-", Labels: owned(nil)},
	}, metav1.CreateOptions{})
	if err != nil {
		c.t.Fatalf("creating the namespace: %v", err)
	}
	in := *c
	in.namespace = ns.Name
	in.barePods("held", web, int(count), shapeHold)
	in.budget("held", map[string]string{"app": "held"}, minAvailable(intstr.FromInt32(count)), count)
	in.shapeWantBudget("held", shapeCounts{expected: count, desired: count, healthy: count, allowed: 0})
	if err := c.client.CoreV1().Namespaces().Delete(ctx, ns.Name, metav1.DeleteOptions{}); err != nil {
		c.t.Fatalf("deleting the namespace %s: %v", ns.Name, err)
	}
	c.eventually("the namespace "+ns.Name+" to be Terminating with its pods held", func(ctx context.Context) (bool, error) {
		got, err := c.client.CoreV1().Namespaces().Get(ctx, ns.Name, metav1.GetOptions{})
		if err != nil || got.Status.Phase != corev1.NamespaceTerminating {
			return false, err
		}
		pods, err := c.pods(ctx, ns.Name, nil)
		if err != nil || len(pods) != int(count) {
			return false, err
		}
		return !slices.ContainsFunc(pods, func(p corev1.Pod) bool { return p.DeletionTimestamp == nil }), nil
	})
	// An API server from 1.33 deletes the pods of a namespace first, and
	// the budget stays until they are gone. An older one deletes the budget
	// at once. The scenario holds in both cases.
	budget, err := c.client.PolicyV1().PodDisruptionBudgets(ns.Name).Get(ctx, "held", metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		c.t.Logf("the API server deleted the budget of the ending namespace before its pods")
	case err != nil:
		c.t.Fatalf("the budget of the ending namespace: %v", err)
	case budget.DeletionTimestamp != nil:
		c.t.Fatalf("the budget of the ending namespace has a deletion timestamp; want it gone, or there with none")
	default:
		in.shapeWantBudget("held", shapeCounts{expected: count, desired: count, healthy: 0, allowed: 0})
	}
	return ns.Name
}

// shapeEvict asks the eviction API to evict one pod, with no retry of the
// client. A dry run makes every check of an eviction and changes nothing.
func (c *cluster) shapeEvict(namespace, name string, dryRun bool) error {
	eviction := &policyv1.Eviction{
		TypeMeta:   metav1.TypeMeta{APIVersion: "policy/v1", Kind: "Eviction"},
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
	}
	if dryRun {
		eviction.DeleteOptions = &metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}}
	}
	return c.client.CoreV1().RESTClient().Post().Namespace(namespace).Resource("pods").Name(name).SubResource("eviction").
		Body(eviction).MaxRetries(0).Do(c.t.Context()).Error()
}

// shapeAnswer words the answer of the eviction API.
func shapeAnswer(err error) string {
	var status apierrors.APIStatus
	switch {
	case err == nil:
		return "evicts"
	case errors.As(err, &status):
		s := status.Status()
		causes := ""
		if s.Details != nil {
			for _, cause := range s.Details.Causes {
				causes += fmt.Sprintf(" [%s: %s]", cause.Type, cause.Message)
			}
		}
		return fmt.Sprintf("%d %s: %s%s", s.Code, s.Reason, s.Message, causes)
	}
	return err.Error()
}

// shapeAnswers asks the eviction API, with a dry run, about each pod that
// the test made, and returns the answers by namespace/name with the node
// of the pod.
func (c *cluster) shapeAnswers() map[string]string {
	c.t.Helper()
	namespaces, err := c.client.CoreV1().Namespaces().List(c.t.Context(), ownedSelector)
	if err != nil {
		c.t.Fatalf("listing the namespaces: %v", err)
	}
	out := map[string]string{}
	for _, ns := range namespaces.Items {
		pods, err := c.pods(c.t.Context(), ns.Name, nil)
		if err != nil {
			c.t.Fatalf("listing the pods of %s: %v", ns.Name, err)
		}
		for _, pod := range pods {
			out[pod.Namespace+"/"+pod.Name+" on "+pod.Spec.NodeName] = shapeAnswer(c.shapeEvict(pod.Namespace, pod.Name, true))
		}
	}
	return out
}

// shapeRecord logs what a real cluster holds and says: the status of
// every budget of the test, the gate of the dry run, and the answer of
// the eviction API for every pod of the test.
func (c *cluster) shapeRecord(t *testing.T, run gateRun) {
	t.Helper()
	c.shapeLogBudgets(t)
	exit, got := plan(t, c.shapeOnKwok(t, run.edit), run.args...)
	t.Logf("refresh: exit %d, gate %s %q", exit, got.Gate.Decision, got.Gate.Reasons)
	for _, r := range kubeResults(got.Gate) {
		t.Logf("refresh: %s = %s %q %q", r.Name, r.Outcome, r.Message, r.Details)
	}
	answers := c.shapeAnswers()
	for _, pod := range slices.Sorted(maps.Keys(answers)) {
		t.Logf("the eviction API: %s: %s", pod, answers[pod])
	}
}

// shapeLogBudgets logs the status that the disruption controller wrote
// for each budget of the cluster.
func (c *cluster) shapeLogBudgets(t *testing.T) {
	t.Helper()
	budgets, err := c.client.PolicyV1().PodDisruptionBudgets("").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("listing the budgets: %v", err)
	}
	for _, b := range budgets.Items {
		s := b.Status
		reason := ""
		if cond := meta.FindStatusCondition(s.Conditions, policyv1.DisruptionAllowedCondition); cond != nil {
			reason = cond.Reason
		}
		spec := "no spec"
		switch {
		case b.Spec.MinAvailable != nil:
			spec = "minAvailable " + b.Spec.MinAvailable.String()
		case b.Spec.MaxUnavailable != nil:
			spec = "maxUnavailable " + b.Spec.MaxUnavailable.String()
		}
		t.Logf("the budget %s/%s (%s): expectedPods %d, desiredHealthy %d, currentHealthy %d, disruptionsAllowed %d, %d disrupted pods, generation %d observed %d, %s, deleting %t",
			b.Namespace, b.Name, spec, s.ExpectedPods, s.DesiredHealthy, s.CurrentHealthy, s.DisruptionsAllowed, len(s.DisruptedPods), b.Generation, s.ObservedGeneration, reason, b.DeletionTimestamp != nil)
	}
}

// shapePercent is a deployment under a budget with a percentage, and the
// counts that the disruption controller must write for it.
type shapePercent struct {
	replicas int32
	percent  string
	desired  int32
	allowed  int32
}

// shapePercents builds one deployment on web for each case, with a budget
// that spec makes from the percentage, and waits for the exact status.
// The names are prefix-<replicas>-<percentage>.
func (c *cluster) shapePercents(prefix string, spec func(intstr.IntOrString) policyv1.PodDisruptionBudgetSpec, cases []shapePercent) {
	c.t.Helper()
	for _, p := range cases {
		name := fmt.Sprintf("%s-%d-%s", prefix, p.replicas, strings.TrimSuffix(p.percent, "%"))
		c.deploy(name, web, p.replicas, nil)
		c.budget(name, map[string]string{"app": name}, spec(intstr.FromString(p.percent)), p.replicas)
		c.shapeWantBudget(name, shapeCounts{expected: p.replicas, desired: p.desired, healthy: p.replicas, allowed: p.allowed})
	}
}

// shapeUpgrade is the dry run of an upgrade of prod to the next minor
// version. It would roll web and api, one after the other.
func shapeUpgrade(more ...string) []string {
	return append([]string{"cluster", "upgrade", clusterName, "--to", "1.33", "--dry-run", "-o", "json"}, more...)
}

// shapeScenarios are the scenarios of TestKwokGate for the shapes of a
// cluster that the first table does not have.
func shapeScenarios() []gateScenario {
	return slices.Concat(shapeRounding(), shapeBare(), shapeRollouts(), shapeEndings(), shapeUnmanaged(), shapeReadiness(), shapeOverlaps(), shapeUpgrades())
}

// shapeBare has pods that no controller owns.
func shapeBare() []gateScenario {
	return []gateScenario{{
		// A maxUnavailable needs the size of the controller of the pods,
		// also as a count. These pods have none, so the disruption
		// controller allows nothing, and its status expects no pod.
		name: "pods with no controller under a maxUnavailable count",
		build: func(c *cluster) {
			c.barePods("shop", web, 2)
			spec := maxUnavailable(intstr.FromInt32(1))
			spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "shop"}}
			c.createBudget("shop", spec)
			c.shapeWantBudget("shop", shapeCounts{expected: 0, desired: 0, healthy: 2, allowed: 0})
		},
		exit: cmdutil.ExitBlocked,
		want: map[string]gateWant{"DrainBlockers": {apidoc.HealthFail, shapeBlocked}},
	}}
}

// shapeRounding has the budgets with a percentage of a replica count that
// does not divide. The disruption controller rounds every percentage up
// (GetScaledValueFromIntOrPercent with roundUp): a minAvailable rounds up
// the pods that it needs, so it allows less, and a maxUnavailable rounds
// up the pods that may go, so it allows more.
func shapeRounding() []gateScenario {
	fail := apidoc.HealthFail
	return []gateScenario{
		{
			// 50% of 3 is 1.5 and 34% of 3 is 1.02: both need 2 pods. 67% of
			// 3 is 2.01: it needs all 3. 50% of 1 needs the one pod. 15% of
			// 7 is 1.05: it needs 2.
			name: "minAvailable percentages that round up",
			build: func(c *cluster) {
				c.shapePercents("min", minAvailable, []shapePercent{
					{replicas: 3, percent: "50%", desired: 2, allowed: 1},
					{replicas: 3, percent: "34%", desired: 2, allowed: 1},
					{replicas: 3, percent: "67%", desired: 3, allowed: 0},
					{replicas: 1, percent: "50%", desired: 1, allowed: 0},
					{replicas: 7, percent: "15%", desired: 2, allowed: 5},
				})
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]gateWant{"DrainBlockers": {fail, "PDBs NS/min-1-50, NS/min-3-67 allow 0 disruptions" + shapeStall}},
		},
		{
			// 50% of 3 and 34% of 3 let 2 pods go. 67% of 3 lets all 3 go,
			// so the budget needs no pod. 50% of 1 lets the one pod go. 15%
			// of 7 lets 2 go.
			name: "maxUnavailable percentages that round up",
			build: func(c *cluster) {
				c.shapePercents("max", maxUnavailable, []shapePercent{
					{replicas: 3, percent: "50%", desired: 1, allowed: 2},
					{replicas: 3, percent: "34%", desired: 1, allowed: 2},
					{replicas: 3, percent: "67%", desired: 0, allowed: 3},
					{replicas: 1, percent: "50%", desired: 0, allowed: 1},
					{replicas: 7, percent: "15%", desired: 5, allowed: 2},
				})
			},
			exit: cmdutil.ExitOK,
		},
	}
}

// shapeRollouts has a deployment in the middle of a rollout of its own
// that cannot finish: 3 pods of the old replica set, Ready, and 2 of the
// new one, not Ready. The budget counts the 4 replicas of the deployment
// as expected, and the 3 Ready pods as healthy.
func shapeRollouts() []gateScenario {
	return []gateScenario{
		{
			// The rollout took the one pod that the budget lets go.
			name: "a rollout that is stuck, under a budget that it used up",
			build: func(c *cluster) {
				c.deploy("shop", web, 4, nil)
				c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(1)), 4)
				c.shapeStuckRollout("shop", 3, 2)
				c.shapeWantBudget("shop", shapeCounts{expected: 4, desired: 3, healthy: 3, allowed: 0})
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]gateWant{"DrainBlockers": {apidoc.HealthFail, shapeBlocked}},
		},
		{
			name: "a rollout that is stuck, under a budget with room left",
			build: func(c *cluster) {
				c.deploy("shop", web, 4, nil)
				c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(2)), 4)
				c.shapeStuckRollout("shop", 3, 2)
				c.shapeWantBudget("shop", shapeCounts{expected: 4, desired: 2, healthy: 3, allowed: 1})
			},
			exit: cmdutil.ExitOK,
		},
	}
}

// shapeEndings has the objects that are in their end.
func shapeEndings() []gateScenario {
	return []gateScenario{
		{
			// The budget lets one of 3 pods go. One pod is deleted and held
			// by a finalizer. The disruption controller still expects it,
			// and does not count it as healthy: the pod that is ending took
			// the room, and the API refuses the two others.
			name: "a pod stuck in its end takes the room of its budget",
			build: func(c *cluster) {
				c.barePods("shop", web, 3, shapeHold)
				c.budget("shop", map[string]string{"app": "shop"}, minAvailable(intstr.FromInt32(2)), 3)
				c.shapeWantBudget("shop", shapeCounts{expected: 3, desired: 2, healthy: 3, allowed: 1})
				c.shapeDelete("shop-1")
				c.shapeWantBudget("shop", shapeCounts{expected: 3, desired: 2, healthy: 2, allowed: 0})
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]gateWant{"DrainBlockers": {apidoc.HealthFail, shapeBlocked}},
			after: func(t *testing.T, c *cluster) {
				t.Helper()
				for pod, answer := range c.shapeAnswers() {
					ending := strings.Contains(pod, "/shop-1 ")
					if (answer == "evicts") != ending {
						t.Errorf("the eviction API: %s: %s; want the pod that is ending to go and the two others refused", pod, answer)
					}
				}
			},
		},
		{
			// Every pod of the namespace has a deletion timestamp, so the
			// check takes the eviction API to let it go, as it does in a
			// namespace that is Active. In a namespace that is Terminating
			// the API refuses to create anything, an eviction included: it
			// answers 403 with the cause NamespaceTerminating before it
			// looks at the pod or the budget. kubectl drain takes that
			// answer as "the pod is going" and waits for it, and so does
			// the eviction oracle of these tests (see refusedEvictions).
			// What the drain of EKS does with it is not documented.
			name: "a namespace that is ending, with pods under a budget with no room",
			build: func(c *cluster) {
				c.shapeEndingNamespace(2)
			},
			exit: cmdutil.ExitOK,
		},
	}
}

// shapeUnmanaged has pods on nodes of no managed nodegroup: a Fargate
// node, a Karpenter node, and a self-managed node. A roll of web does not
// drain them.
func shapeUnmanaged() []gateScenario {
	tier := map[string]string{"tier": "shop"}
	nodes := func(c *cluster) {
		c.shapeNode("fargate-1", map[string]string{"eks.amazonaws.com/compute-type": "fargate"})
		c.shapeNode("karpenter-1", map[string]string{"karpenter.sh/nodepool": "default"})
		c.shapeNode("self-1", nil)
		for _, n := range []string{"fargate-1", "karpenter-1", "self-1"} {
			c.shapeDeploy("shop-"+n, "", 1, shapeOnNode(n), shapeLabels(tier))
		}
	}
	return []gateScenario{
		{
			name: "pods on nodes of no managed nodegroup, under a budget with no room",
			build: func(c *cluster) {
				nodes(c)
				c.budget("shop", tier, minAvailable(intstr.FromInt32(3)), 3)
			},
			exit: cmdutil.ExitOK,
		},
		{
			name: "pods on nodes of no managed nodegroup and on api, under a budget with no room",
			build: func(c *cluster) {
				nodes(c)
				c.deploy("shop-api", api, 1, tier)
				c.budget("shop", tier, minAvailable(intstr.FromInt32(4)), 4)
			},
			exit: cmdutil.ExitOK,
		},
		{
			name: "pods on nodes of no managed nodegroup and on web, under a budget with no room",
			build: func(c *cluster) {
				nodes(c)
				c.deploy("shop-web", web, 1, tier)
				c.budget("shop", tier, minAvailable(intstr.FromInt32(4)), 4)
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]gateWant{"DrainBlockers": {apidoc.HealthFail, shapeBlocked}},
		},
	}
}

// shapeReadiness has the pods that are Running and not Ready for a reason
// that is not "every container fails".
func shapeReadiness() []gateScenario {
	shop := map[string]string{"app": "shop"}
	return []gateScenario{
		{
			// One of two pods has a sidecar that is not ready, so the pod is
			// not Ready. The budget needs one pod and has one: the Ready pod
			// cannot go, and the API lets the other one go.
			name: "a pod with one container that is not ready, under a budget",
			build: func(c *cluster) {
				c.shapeDeploy("shop", web, 2, shapeSidecar)
				c.budget("shop", shop, minAvailable(intstr.FromInt32(1)), 2)
				pods, err := c.pods(c.t.Context(), c.namespace, shop)
				if err != nil {
					c.t.Fatal(err)
				}
				c.shapeStatus(c.namespace, shop, func(pod *corev1.Pod) {
					if pod.Name == pods[0].Name {
						shapeSidecarDown(pod)
					}
				})
				c.shapeWantBudget("shop", shapeCounts{expected: 2, desired: 1, healthy: 1, allowed: 0})
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]gateWant{"DrainBlockers": {apidoc.HealthFail, shapeBlocked}},
		},
		{
			// The containers of both pods are ready, and the readiness gate
			// of each is false. Such a pod is not Ready, so it is not
			// healthy for the budget.
			name: "pods with a readiness gate that is false, under a budget that is not met",
			build: func(c *cluster) {
				c.shapeDeploy("shop", web, 2, shapeGated)
				c.budget("shop", shop, minAvailable(intstr.FromInt32(1)), 2)
				c.shapeStatus(c.namespace, shop, shapeGateDown)
				c.shapeWantBudget("shop", shapeCounts{expected: 2, desired: 1, healthy: 0, allowed: 0})
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]gateWant{"DrainBlockers": {apidoc.HealthFail, shapeBlocked}},
		},
		{
			name: "a system pod with one container that is not ready",
			build: func(c *cluster) {
				c.shapeSystemPod("mesh", func(pod *corev1.Pod) {
					pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: "sidecar", Image: "fake"})
				}, shapeSidecarDown)
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]gateWant{"Workloads": {apidoc.HealthFail, "2/3 system pods running; kube-system/mesh (containers not ready)"}},
		},
		{
			// The Workloads check reads the containers of a pod, and these
			// are ready. The pod is not Ready.
			name: "a system pod with a readiness gate that is false",
			build: func(c *cluster) {
				c.shapeSystemPod("gated", func(pod *corev1.Pod) {
					pod.Spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: shapeGate}}
				}, shapeGateDown)
			},
			exit:   cmdutil.ExitOK,
			noFake: "a pod of a world has one container and no readiness gate: a pod that is not Ready has a container that is not ready",
		},
	}
}

// shapeSystemPod creates one pod in kube-system on web, changed by edit,
// waits until it runs, and then sets its status.
func (c *cluster) shapeSystemPod(name string, edit, status func(*corev1.Pod)) {
	c.t.Helper()
	group := map[string]string{"group": name}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: owned(group)}, Spec: podSpec(web)}
	edit(pod)
	if _, err := c.client.CoreV1().Pods(metav1.NamespaceSystem).Create(c.t.Context(), pod, metav1.CreateOptions{}); err != nil {
		c.t.Fatalf("creating the system pod %s: %v", name, err)
	}
	c.waitRunning(metav1.NamespaceSystem, group, 1)
	c.shapeStatus(metav1.NamespaceSystem, group, status)
}

// shapeOverlaps has the budgets that share pods.
func shapeOverlaps() []gateScenario {
	shop, tier, team := map[string]string{"app": "shop"}, map[string]string{"tier": "front"}, map[string]string{"team": "store"}
	multi := "2 pods covered by more than one PDB"
	return []gateScenario{
		{
			name: "three budgets over the same pods",
			build: func(c *cluster) {
				c.shapeDeploy("shop", web, 2, shapeLabels(tier), shapeLabels(team))
				c.budget("shop", shop, maxUnavailable(intstr.FromInt32(1)), 2)
				c.budget("tier", tier, maxUnavailable(intstr.FromInt32(1)), 2)
				c.budget("team", team, maxUnavailable(intstr.FromInt32(1)), 2)
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]gateWant{"DrainBlockers": {apidoc.HealthFail, multi + shapeStall}},
		},
		{
			name: "two budgets over the same pods, one with no room",
			build: func(c *cluster) {
				c.shapeDeploy("shop", web, 2, shapeLabels(tier))
				c.budget("shop", shop, maxUnavailable(intstr.FromInt32(0)), 2)
				c.budget("tier", tier, maxUnavailable(intstr.FromInt32(1)), 2)
			},
			exit: cmdutil.ExitBlocked,
			want: map[string]gateWant{"DrainBlockers": {apidoc.HealthFail, "PDB NS/shop allows 0 disruptions and " + multi + shapeStall}},
		},
		{
			// The budget lets one pod go, and web-1 holds two of its pods.
			// The gate reads one moment: the API evicts either pod now, so
			// the check passes. The drain of web-1 then evicts one, and the
			// API refuses the other until the pod that went runs again
			// somewhere else. EKS tries an eviction again, so the drain
			// waits and does not stall.
			name: "a budget that lets one pod go, with two of its pods on one node",
			build: func(c *cluster) {
				c.shapeDeploy("shop-web", "", 2, shapeOnNode("web-1"), shapeLabels(tier))
				c.deploy("shop-api", api, 2, tier)
				c.budget("shop", tier, maxUnavailable(intstr.FromInt32(1)), 4)
				c.shapeWantBudget("shop", shapeCounts{expected: 4, desired: 3, healthy: 4, allowed: 1})
			},
			exit:  cmdutil.ExitOK,
			after: shapeSecondEviction,
		},
	}
}

// shapeSecondEviction evicts one of the two pods of shop-web, for real,
// while the controller manager is paused, and asks the eviction API about
// the other one. The API server itself counted the budget down, so it
// must refuse.
func shapeSecondEviction(t *testing.T, c *cluster) {
	t.Helper()
	pods, err := c.pods(t.Context(), c.namespace, map[string]string{"app": "shop-web"})
	if err != nil || len(pods) != 2 {
		t.Fatalf("shop-web has %d pods, want 2: %v", len(pods), err)
	}
	for _, pod := range pods {
		if answer := shapeAnswer(c.shapeEvict(c.namespace, pod.Name, true)); answer != "evicts" {
			t.Errorf("before any eviction, the API refuses %s: %s", pod.Name, answer)
		}
	}
	c.pauseControllers()
	if err := c.shapeEvict(c.namespace, pods[0].Name, false); err != nil {
		t.Fatalf("the first eviction: %v", err)
	}
	err = c.shapeEvict(c.namespace, pods[1].Name, true)
	t.Logf("after one eviction on web-1, the second pod of the budget on that node: %s", shapeAnswer(err))
	if !apierrors.IsTooManyRequests(err) {
		t.Errorf("the second eviction = %v, want a 429: the budget let one pod go", err)
	}
	exit, got := plan(t, c.onKwok(t), "nodegroup", "update", web, "-c", clusterName, "--dry-run", "-o", "json")
	drain := result(t, got.Gate, "DrainBlockers")
	t.Logf("the gate after one eviction: exit %d, DrainBlockers %s %q", exit, drain.Outcome, drain.Message)
	if exit != cmdutil.ExitBlocked || drain.Outcome != apidoc.HealthFail {
		t.Errorf("after one eviction: exit %d and DrainBlockers %s, want %d and Fail", exit, drain.Outcome, cmdutil.ExitBlocked)
	}
}

// shapeOffers133 makes EKS offer Kubernetes 1.33, with a version of the
// add-on of prod for it.
func shapeOffers133(s *fleettest.State) {
	s.ClusterVersions = []fleettest.ClusterVersion{{Version: "1.33"}, {Version: "1.32"}}
	s.AddonVersions = []fleettest.AddonVersion{{Addon: "vpc-cni", Version: "v1.19.0-eksbuild.1", ClusterVersions: []string{"1.32", "1.33"}}}
}

// shapeUpgrades has the dry run of a cluster upgrade, which would roll web
// and then api. Its gate reads the budgets for both.
func shapeUpgrades() []gateScenario {
	both := []string{web, api}
	build := func(webBudget int32) func(c *cluster) {
		return func(c *cluster) {
			c.deploy("shop", web, 2, nil)
			c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(webBudget)), 2)
			c.deploy("ledger", api, 2, nil)
			c.budget("ledger", map[string]string{"app": "ledger"}, maxUnavailable(intstr.FromInt32(0)), 2)
		}
	}
	return []gateScenario{
		{
			name:  "an upgrade, with a budget with no room on api only",
			args:  shapeUpgrade(),
			build: build(1), drains: both, edit: shapeOffers133,
			exit: cmdutil.ExitBlocked,
			want: map[string]gateWant{"DrainBlockers": {apidoc.HealthFail, "PDB NS/ledger allows 0 disruptions" + shapeStall}},
		},
		{
			name:  "an upgrade, with budgets with no room on web and on api",
			args:  shapeUpgrade(),
			build: build(0), drains: both, edit: shapeOffers133,
			exit: cmdutil.ExitBlocked,
			want: map[string]gateWant{"DrainBlockers": {apidoc.HealthFail, "PDBs NS/ledger, NS/shop allow 0 disruptions" + shapeStall}},
		},
		{
			// -n web leaves api alone, so the budget on api does not count.
			name:  "an upgrade of web only, with a budget with no room on api only",
			args:  shapeUpgrade("-n", web),
			build: build(1), drains: []string{web}, edit: shapeOffers133,
			exit: cmdutil.ExitOK,
		},
		{
			name:  "an upgrade of api only, with a budget with no room on api only",
			args:  shapeUpgrade("-n", api),
			build: build(1), drains: []string{api}, edit: shapeOffers133,
			exit: cmdutil.ExitBlocked,
			want: map[string]gateWant{"DrainBlockers": {apidoc.HealthFail, "PDB NS/ledger allows 0 disruptions" + shapeStall}},
		},
	}
}

// TestKwokGateRescale changes the size of a deployment after the
// disruption controller wrote the status of its budget, as an autoscaler
// does. The gate runs twice for each change: at once, while the controller
// manager is paused and the status is the one of before, and after the
// controllers settled. Each time it must agree with the eviction API,
// which reads the same status.
func TestKwokGateRescale(t *testing.T) {
	c := connect(t)
	base(c)
	shop := map[string]string{"app": "shop"}
	c.deploy("shop", web, 2, nil)
	c.budget("shop", shop, minAvailable(intstr.FromInt32(2)), 2)
	c.shapeWantBudget("shop", shapeCounts{expected: 2, desired: 2, healthy: 2, allowed: 0})

	roll := []string{"nodegroup", "update", web, "-c", clusterName, "--dry-run", "-o", "json"}
	blocked := gateRun{args: roll, drains: []string{web}, exit: cmdutil.ExitBlocked, want: map[string]gateWant{"DrainBlockers": {apidoc.HealthFail, shapeBlocked}}}
	open := gateRun{args: roll, drains: []string{web}, exit: cmdutil.ExitOK}
	steps := []struct {
		name     string
		replicas int32
		// settled is the status after the controllers saw the change. The
		// zero value is the moment before: the controller manager is paused.
		settled shapeCounts
		run     gateRun
	}{
		// Two more pods are on their way. The budget still has no room.
		{name: "scaled up, before the controllers saw it", replicas: 4, run: blocked},
		{name: "scaled up, settled", settled: shapeCounts{expected: 4, desired: 2, healthy: 4, allowed: 2}, run: open},
		// Two pods are about to go. The budget still says that two may.
		{name: "scaled down, before the controllers saw it", replicas: 2, run: open},
		{name: "scaled down, settled", settled: shapeCounts{expected: 2, desired: 2, healthy: 2, allowed: 0}, run: blocked},
	}
	for _, step := range steps {
		ok := t.Run(step.name, func(t *testing.T) {
			at := *c
			at.t = t
			if step.settled == (shapeCounts{}) {
				at.pauseControllers()
				at.shapeScale("shop", step.replicas)
			} else {
				at.waitRunning(c.namespace, shop, int(step.settled.expected))
				at.shapeWantBudget("shop", step.settled)
			}
			at.shapeLogBudgets(t)
			at.gate(t, step.run)
		})
		if !ok {
			t.FailNow()
		}
	}
}

// TestKwokGateScaleDown runs the dry run of a scale-down of web, by one
// node and by more, on four nodes with budgets of several shapes. The
// DrainBlockers check of a scale-down must name the budgets that the rule
// of docs/concepts/health-checks.md names: take the nodes with the most
// covered pods, as many as the scale removes, and fail if a budget could
// lose more pods than it allows. shapeScaleDownRule works that out from
// the objects of the real API.
func TestKwokGateScaleDown(t *testing.T) {
	c := connect(t)
	base(c)
	c.addNodes(web, "web-3", "web-4")
	// The pods have no controller, so each budget is a minAvailable count:
	// the disruption controller cannot compute a maxUnavailable for them.
	budget := func(name string, spec policyv1.PodDisruptionBudgetSpec, want shapeCounts) {
		c.budget(name, map[string]string{"app": name}, spec, want.expected)
		c.shapeWantBudget(name, want)
	}
	// One pod on each node, and one may go.
	c.shapePods("spread", "web-1", "web-2", "web-3", "web-4")
	budget("spread", minAvailable(intstr.FromInt32(3)), shapeCounts{expected: 4, desired: 3, healthy: 4, allowed: 1})
	// Three pods on one node, and two may go: fewer than the node holds.
	c.shapePods("dense", "web-3", "web-3", "web-3")
	budget("dense", minAvailable(intstr.FromInt32(1)), shapeCounts{expected: 3, desired: 1, healthy: 3, allowed: 2})
	// Four pods on two nodes, and all four may go.
	c.shapePods("loose", "web-1", "web-1", "web-2", "web-2")
	budget("loose", minAvailable(intstr.FromInt32(0)), shapeCounts{expected: 4, desired: 0, healthy: 4, allowed: 4})
	// No room, and no pod on web.
	c.shapePods("ledger", "api-1", "api-2")
	budget("ledger", minAvailable(intstr.FromInt32(2)), shapeCounts{expected: 2, desired: 2, healthy: 2, allowed: 0})

	// EKS reports four nodes for web, and lets it go down to none.
	four := func(s *fleettest.State) {
		for _, ng := range s.Cluster(region, clusterName).Nodegroups {
			if ng.Name == web {
				ng.Desired, ng.Min, ng.Max = 4, 0, 6
			}
		}
	}
	tests := []struct {
		name    string
		desired string
		remove  int
		// without is a budget that the step deletes first.
		without string
		exit    int
		message string
	}{
		{name: "one node", desired: "3", remove: 1, exit: cmdutil.ExitBlocked, message: "removing 1 node from web could evict more pods than PDB NS/dense allows"},
		{name: "two nodes", desired: "2", remove: 2, exit: cmdutil.ExitBlocked, message: "removing 2 nodes from web could evict more pods than PDBs NS/dense, NS/spread allow"},
		{name: "three nodes", desired: "1", remove: 3, exit: cmdutil.ExitBlocked, message: "removing 3 nodes from web could evict more pods than PDBs NS/dense, NS/spread allow"},
		{name: "every node", desired: "0", remove: 4, exit: cmdutil.ExitBlocked, message: "removing 4 nodes from web could evict more pods than PDBs NS/dense, NS/spread allow"},
		{name: "one node, without the budget that it breaks", desired: "3", remove: 1, without: "dense", exit: cmdutil.ExitOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			at := *c
			at.t = t
			if tt.without != "" {
				if err := c.client.PolicyV1().PodDisruptionBudgets(c.namespace).Delete(t.Context(), tt.without, metav1.DeleteOptions{}); err != nil {
					t.Fatalf("deleting the budget %s: %v", tt.without, err)
				}
			}
			run := gateRun{
				args: []string{"nodegroup", "scale", web, "-c", clusterName, "--desired", tt.desired, "--dry-run", "-o", "json"},
				exit: tt.exit, edit: four,
			}
			if tt.message != "" {
				run.want = map[string]gateWant{"DrainBlockers": {apidoc.HealthFail, tt.message}}
			}
			got := at.gate(t, run)
			drain := result(t, got.Gate, "DrainBlockers")
			if diff := cmp.Diff(at.shapeScaleDownRule(web, tt.remove), drain.Findings); diff != "" {
				t.Errorf("the budgets that removing %d nodes breaks (-the documented rule +DrainBlockers):\n%s\ndetails: %q", tt.remove, diff, drain.Details)
			}
		})
	}
}

// shapeScaleDownRule returns the budgets that a scale-down of nodegroup by
// remove nodes can break, as namespace/name, by the documented rule: for
// each budget, count its pods that an eviction would ask it about on each
// node of the nodegroup, add up the remove largest counts, and name the
// budget when that is more than status.disruptionsAllowed. Every pod of
// these scenarios is Running and Ready.
func (c *cluster) shapeScaleDownRule(nodegroup string, remove int) []string {
	c.t.Helper()
	ctx := c.t.Context()
	nodes, err := c.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: labelNodegroup + "=" + nodegroup})
	if err != nil {
		c.t.Fatalf("listing the nodes of %s: %v", nodegroup, err)
	}
	budgets, err := c.client.PolicyV1().PodDisruptionBudgets("").List(ctx, metav1.ListOptions{})
	if err != nil {
		c.t.Fatalf("listing the budgets: %v", err)
	}
	out := []string{}
	for _, b := range budgets.Items {
		selector, err := metav1.LabelSelectorAsSelector(b.Spec.Selector)
		if err != nil {
			c.t.Fatalf("the selector of %s: %v", b.Name, err)
		}
		pods, err := c.client.CoreV1().Pods(b.Namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
		if err != nil {
			c.t.Fatalf("listing the pods of %s: %v", b.Name, err)
		}
		perNode := map[string]int32{}
		for _, pod := range pods.Items {
			onNodegroup := slices.ContainsFunc(nodes.Items, func(n corev1.Node) bool { return n.Name == pod.Spec.NodeName })
			if onNodegroup && selector.Matches(labels.Set(pod.Labels)) {
				perNode[pod.Spec.NodeName]++
			}
		}
		counts := slices.Sorted(maps.Values(perNode))
		slices.Reverse(counts)
		var loss int32
		for _, n := range counts[:min(remove, len(counts))] {
			loss += n
		}
		if loss > b.Status.DisruptionsAllowed {
			out = append(out, b.Namespace+"/"+b.Name)
		}
	}
	slices.Sort(out)
	return out
}

// TestKwokGateUpgradeCheck runs "cluster upgrade-check" while a budget with
// no room covers pods on both nodegroups, and then the dry run of the
// upgrade itself. upgrade-check judges the insights, the version skew, and
// the control plane, and reads no budget: the dry run of the upgrade is
// the command that finds the drain blocker.
func TestKwokGateUpgradeCheck(t *testing.T) {
	c := connect(t)
	base(c)
	c.deploy("shop", web, 2, nil)
	c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(0)), 2)
	c.deploy("ledger", api, 2, nil)
	c.budget("ledger", map[string]string{"app": "ledger"}, maxUnavailable(intstr.FromInt32(0)), 2)

	e := c.onKwok(t)
	start := time.Now()
	err := e.Run(cmdutiltest.Context(t), "cluster", "upgrade-check", clusterName, "-o", "json")
	var doc apidoc.UpgradeCheck
	if jsonErr := json.Unmarshal(e.Out.Bytes(), &doc); jsonErr != nil {
		t.Fatalf("upgrade-check printed no document: %v (the run: %v)\nstdout:\n%s\nstderr:\n%s", jsonErr, err, e.Out, e.Err)
	}
	var names []string
	for _, check := range doc.Checks {
		names = append(names, check.Name)
	}
	t.Logf("upgrade-check: exit %d in %s, readiness %s %q, checks %q", cmdutil.ExitCode(err), time.Since(start).Round(time.Millisecond), doc.Readiness, doc.Reasons, names)
	if slices.Contains(names, "DrainBlockers") {
		t.Errorf("upgrade-check has a DrainBlockers check now: compare it with the eviction API here")
	}
	if doc.Readiness == apidoc.ReadinessBlocked {
		t.Errorf("upgrade-check is Blocked %q: it reads no budget, and nothing else of this cluster blocks", doc.Reasons)
	}

	exit, got := plan(t, c.shapeOnKwok(t, shapeOffers133), shapeUpgrade()...)
	drain := result(t, got.Gate, "DrainBlockers")
	want := "PDBs " + c.namespace + "/ledger, " + c.namespace + "/shop allow 0 disruptions" + shapeStall
	if exit != cmdutil.ExitBlocked || drain.Outcome != apidoc.HealthFail || drain.Message != want {
		t.Errorf("the dry run of the upgrade: exit %d, DrainBlockers %s %q; want %d, Fail %q", exit, drain.Outcome, drain.Message, cmdutil.ExitBlocked, want)
	}
}
