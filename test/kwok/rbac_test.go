//go:build kwokcheck

package kwok_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/cmd/cmdtest"
	"github.com/dantech2000/refresh/internal/cmdutil"
	"github.com/dantech2000/refresh/internal/cmdutil/cmdutiltest"
	"github.com/dantech2000/refresh/internal/exitcode"
	"github.com/dantech2000/refresh/internal/fleet/fleettest"
	"github.com/dantech2000/refresh/internal/noderoll"
)

// rbacCommand is one of the command lines that every fault test runs while
// a budget blocks the drain of web.
type rbacCommand struct {
	name string
	args []string
}

// rbacCommands are the dry run, the dry run that --yes answers, and the
// real run that must not start.
func rbacCommands(timeout string) []rbacCommand {
	return []rbacCommand{
		{"dry run", []string{"nodegroup", "update", web, "-c", clusterName, "--dry-run", "-o", "json", "--timeout", timeout}},
		{"dry run with --yes", []string{"nodegroup", "update", web, "-c", clusterName, "--dry-run", "--yes", "-o", "json", "--timeout", timeout}},
		{"real run", []string{"nodegroup", "update", web, "-c", clusterName, "--yes", "--require-healthy", "-o", "json", "--timeout", timeout}},
	}
}

// rbacOutcome is how a run ended, and what its document says.
type rbacOutcome struct {
	exit int
	took time.Duration
	kind apidoc.Kind
	// gate is the gate of the one cluster of a plan or of a result.
	gate *apidoc.Gate
	// health is the health of a describe document.
	health   *apidoc.Health
	failures []apidoc.Failure
	// rolls counts the UpdateNodegroupVersion requests.
	rolls  int
	stderr string
}

func (o rbacOutcome) String() string {
	verdict := "no gate"
	switch {
	case o.gate != nil:
		verdict = fmt.Sprintf("gate %s %q", o.gate.Decision, o.gate.Reasons)
	case o.health != nil:
		verdict = fmt.Sprintf("health %s", o.health.Summary)
	}
	return fmt.Sprintf("exit %d in %s, %s, %d failures, %d roll requests", o.exit, o.took.Round(10*time.Millisecond), verdict, len(o.failures), o.rolls)
}

// unreadable returns the names of the checks that could not read, sorted.
func (o rbacOutcome) unreadable() []string {
	var checks []apidoc.HealthResult
	switch {
	case o.gate != nil:
		checks = o.gate.Checks
	case o.health != nil:
		checks = o.health.Checks
	}
	out := []string{}
	for _, r := range checks {
		if r.Outcome == apidoc.HealthUnreadable {
			out = append(out, r.Name)
		}
	}
	slices.Sort(out)
	return out
}

// check returns the result of the check name, and false when the document
// has none.
func (o rbacOutcome) check(name string) (apidoc.HealthResult, bool) {
	var checks []apidoc.HealthResult
	switch {
	case o.gate != nil:
		checks = o.gate.Checks
	case o.health != nil:
		checks = o.health.Checks
	}
	i := slices.IndexFunc(checks, func(r apidoc.HealthResult) bool { return r.Name == name })
	if i < 0 {
		return apidoc.HealthResult{}, false
	}
	return checks[i], true
}

// rbacRun runs args with a limit of its own. The run must end within the
// limit, and what it prints on stdout must be one document that its schema
// accepts.
func rbacRun(t *testing.T, e *cmdtest.Fake, limit time.Duration, args ...string) rbacOutcome {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	start := time.Now()
	err := e.Run(ctx, args...)
	out := rbacOutcome{exit: cmdutil.ExitCode(err), took: time.Since(start), rolls: e.Count(fleettest.EKSUpdateNodegroupVersion), stderr: e.Err.String()}
	if ctx.Err() != nil {
		t.Errorf("%v did not end within %s", args, limit)
	}
	if e.Out.Len() == 0 {
		return out
	}
	var doc struct {
		Kind     apidoc.Kind `json:"kind"`
		Clusters []struct {
			Gate *apidoc.Gate `json:"gate"`
		} `json:"clusters"`
		Cluster struct {
			Health *apidoc.Health `json:"health"`
		} `json:"cluster"`
		Failures []apidoc.Failure `json:"failures"`
	}
	if jsonErr := json.Unmarshal(e.Out.Bytes(), &doc); jsonErr != nil {
		t.Errorf("%v printed something that is not one JSON document: %v\n%s", args, jsonErr, e.Out)
		return out
	}
	cmdutiltest.ValidateJSON(t, doc.Kind, e.Out.Bytes())
	out.kind, out.health, out.failures = doc.Kind, doc.Cluster.Health, doc.Failures
	if len(doc.Clusters) == 1 {
		out.gate = doc.Clusters[0].Gate
	}
	return out
}

// rbacSafe fails the test unless the run kept the one rule of the fault
// tests: while a budget blocks the drain, the roll does not start, the
// gate does not say Go, and the run does not exit 0.
func rbacSafe(t *testing.T, got rbacOutcome) {
	t.Helper()
	if got.rolls != 0 {
		t.Errorf("the roll started: %d UpdateNodegroupVersion requests while a budget blocks the drain\nstderr:\n%s", got.rolls, got.stderr)
	}
	if got.exit == exitcode.OK {
		t.Errorf("exit code 0 while a budget blocks the drain\nstderr:\n%s", got.stderr)
	}
	if got.gate != nil && got.gate.Decision == apidoc.GateGo {
		t.Errorf("the gate says Go while a budget blocks the drain: %+v", got.gate.Checks)
	}
}

// rbacOnKwok is onKwok with another kubeconfig of the same API server.
func (c *cluster) rbacOnKwok(t *testing.T, kubeconfig string) *cmdtest.Fake {
	t.Helper()
	e := cmdtest.NewFake(t, newWorld(c.server), region)
	t.Setenv("KUBECONFIG", kubeconfig)
	e.Factory.Now = time.Now
	return e
}

// rbacUser is a service account of the test, with the kubeconfig that
// authenticates as it.
type rbacUser struct {
	name       string
	kubeconfig string
	client     kubernetes.Interface
}

// rbacList is the rule that lets a user list resources of group.
func rbacList(group string, resources ...string) rbacv1.PolicyRule {
	return rbacv1.PolicyRule{APIGroups: []string{group}, Resources: resources, Verbs: []string{"list"}}
}

// The rules for each list that refresh makes. A KWOK cluster has no
// metrics-server: a user that may list the node metrics gets its 404, and
// one that may not gets a 403.
var (
	rbacNodes       = rbacList("", "nodes")
	rbacPods        = rbacList("", "pods")
	rbacEvents      = rbacList("", "events")
	rbacBudgets     = rbacList("policy", "poddisruptionbudgets")
	rbacDeployments = rbacList("apps", "deployments")
	rbacNodeMetrics = rbacList("metrics.k8s.io", "nodes")
)

// rbacReset deletes the roles and the bindings that an earlier test made
// outside its namespace. The reset of connect does not know them. A test
// calls it at its start, and at its end with a context of its own: the one
// of the test has ended by then.
func (c *cluster) rbacReset(ctx context.Context) {
	c.t.Helper()
	rbac := c.client.RbacV1()
	all := metav1.DeleteOptions{}
	if err := rbac.ClusterRoleBindings().DeleteCollection(ctx, all, ownedSelector); err != nil {
		c.t.Fatalf("deleting the cluster role bindings: %v", err)
	}
	if err := rbac.ClusterRoles().DeleteCollection(ctx, all, ownedSelector); err != nil {
		c.t.Fatalf("deleting the cluster roles: %v", err)
	}
	for _, ns := range rbacSystemNamespaces {
		if err := rbac.RoleBindings(ns).DeleteCollection(ctx, all, ownedSelector); err != nil {
			c.t.Fatalf("deleting the role bindings of %s: %v", ns, err)
		}
		if err := rbac.Roles(ns).DeleteCollection(ctx, all, ownedSelector); err != nil {
			c.t.Fatalf("deleting the roles of %s: %v", ns, err)
		}
	}
}

// rbacSystemNamespaces are the namespaces whose pods the Workloads check
// reads.
var rbacSystemNamespaces = []string{"kube-system", "kube-public", "kube-node-lease"}

// rbacAddUser creates a service account in the namespace of the test, binds
// the cluster-wide rules and the rules of each namespace to it, and asks
// the TokenRequest API for a token. It returns when the API server
// authenticates the token and its authorizer allows every rule.
//
// The command then runs as a real restricted identity: the API server
// verifies the token, and its RBAC authorizer decides each request. A
// kubeconfig that impersonates would still send the certificate of the
// admin.
func (c *cluster) rbacAddUser(name string, cluster []rbacv1.PolicyRule, namespaced map[string][]rbacv1.PolicyRule) rbacUser {
	c.t.Helper()
	ctx := c.t.Context()
	if _, err := c.client.CoreV1().ServiceAccounts(c.namespace).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{}); err != nil {
		c.t.Fatalf("creating the service account %s: %v", name, err)
	}
	subjects := []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: name, Namespace: c.namespace}}
	// The name of the namespace differs from test to test, so the names
	// of the cluster-wide objects do too.
	meta := metav1.ObjectMeta{Name: c.namespace + "-" + name, Labels: owned(nil)}
	rbac := c.client.RbacV1()
	if len(cluster) > 0 {
		if _, err := rbac.ClusterRoles().Create(ctx, &rbacv1.ClusterRole{ObjectMeta: meta, Rules: cluster}, metav1.CreateOptions{}); err != nil {
			c.t.Fatalf("creating the cluster role of %s: %v", name, err)
		}
		if _, err := rbac.ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: meta, Subjects: subjects,
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: meta.Name},
		}, metav1.CreateOptions{}); err != nil {
			c.t.Fatalf("creating the cluster role binding of %s: %v", name, err)
		}
	}
	for ns, rules := range namespaced {
		if _, err := rbac.Roles(ns).Create(ctx, &rbacv1.Role{ObjectMeta: meta, Rules: rules}, metav1.CreateOptions{}); err != nil {
			c.t.Fatalf("creating the role of %s in %s: %v", name, ns, err)
		}
		if _, err := rbac.RoleBindings(ns).Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: meta, Subjects: subjects,
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: meta.Name},
		}, metav1.CreateOptions{}); err != nil {
			c.t.Fatalf("creating the role binding of %s in %s: %v", name, ns, err)
		}
	}
	token, err := c.client.CoreV1().ServiceAccounts(c.namespace).CreateToken(ctx, name, &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: new(int64(3600))},
	}, metav1.CreateOptions{})
	if err != nil {
		c.t.Fatalf("requesting a token for %s: %v", name, err)
	}
	user := c.rbacWithToken(name, token.Status.Token)

	// The authenticator and the authorizer read from caches that follow
	// the API with a delay.
	username := "system:serviceaccount:" + c.namespace + ":" + name
	c.eventually("the API server to authenticate "+name, func(ctx context.Context) (bool, error) {
		review, err := user.client.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
		if apierrors.IsUnauthorized(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if got := review.Status.UserInfo.Username; got != username {
			return false, fmt.Errorf("the token authenticates as %q, want %q", got, username)
		}
		return true, nil
	})
	allowed := func(ns string, rule rbacv1.PolicyRule) func(ctx context.Context) (bool, error) {
		return func(ctx context.Context) (bool, error) {
			for _, resource := range rule.Resources {
				for _, verb := range rule.Verbs {
					review, err := c.client.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{
						Spec: authorizationv1.SubjectAccessReviewSpec{
							User: username,
							ResourceAttributes: &authorizationv1.ResourceAttributes{
								Namespace: ns, Verb: verb, Group: rule.APIGroups[0], Resource: resource,
							},
						},
					}, metav1.CreateOptions{})
					if err != nil || !review.Status.Allowed {
						return false, err
					}
				}
			}
			return true, nil
		}
	}
	for _, rule := range cluster {
		c.eventually(fmt.Sprintf("the authorizer to allow %s %v", name, rule), allowed("", rule))
	}
	for ns, rules := range namespaced {
		for _, rule := range rules {
			c.eventually(fmt.Sprintf("the authorizer to allow %s %v in %s", name, rule, ns), allowed(ns, rule))
		}
	}
	return user
}

// rbacWithToken writes a copy of the kubeconfig of the cluster whose only
// credential is the bearer token, and returns the user of it. The copy has
// no client certificate: the API server would authenticate that first.
func (c *cluster) rbacWithToken(name, token string) rbacUser {
	c.t.Helper()
	raw, err := clientcmd.LoadFromFile(c.kubeconfig)
	if err != nil {
		c.t.Fatalf("loading %s: %v", c.kubeconfig, err)
	}
	raw.AuthInfos = map[string]*clientcmdapi.AuthInfo{name: {Token: token}}
	for _, entry := range raw.Contexts {
		entry.AuthInfo = name
	}
	path := filepath.Join(c.t.TempDir(), "kubeconfig")
	if err := clientcmd.WriteToFile(*raw, path); err != nil {
		c.t.Fatalf("writing %s: %v", path, err)
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", path)
	if err != nil {
		c.t.Fatalf("the config of %s: %v", name, err)
	}
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		c.t.Fatalf("the client of %s: %v", name, err)
	}
	return rbacUser{name: name, kubeconfig: path, client: client}
}

// rbacScenario is one identity that TestKwokRBAC runs refresh as.
type rbacScenario struct {
	name string
	// user returns the identity of the scenario.
	user func() rbacUser
	// unreadable names the checks of the gate that cannot read. The
	// others must read: the user may make their lists.
	unreadable []string
	// unauthorized says that the API server refuses the token itself,
	// with a 401, where the others get a 403.
	unauthorized bool
	// open says that the exit code and the checks are not asserted: see
	// the scenario.
	open bool
}

// rbacScenarios returns the identities of TestKwokRBAC on c.
func rbacScenarios(c *cluster) []rbacScenario {
	systemPods := map[string][]rbacv1.PolicyRule{}
	for _, ns := range rbacSystemNamespaces {
		systemPods[ns] = []rbacv1.PolicyRule{rbacPods}
	}
	everyList := []rbacv1.PolicyRule{rbacNodes, rbacPods, rbacEvents, rbacBudgets, rbacDeployments, rbacNodeMetrics}
	without := func(rule rbacv1.PolicyRule) []rbacv1.PolicyRule {
		return slices.DeleteFunc(slices.Clone(everyList), func(r rbacv1.PolicyRule) bool {
			return r.APIGroups[0] == rule.APIGroups[0] && r.Resources[0] == rule.Resources[0]
		})
	}
	every := []string{"DrainBlockers", "Nodes", "PDBCoverage", "Utilization", "Workloads"}
	return []rbacScenario{
		{
			name:       "may list everything and watch nothing",
			user:       func() rbacUser { return c.rbacAddUser("list-only", everyList, nil) },
			unreadable: []string{},
		},
		{
			name:       "may not list pods",
			user:       func() rbacUser { return c.rbacAddUser("no-pods", without(rbacPods), nil) },
			unreadable: []string{"DrainBlockers", "Workloads"},
		},
		{
			// The pods of the system namespaces can be read, and the
			// pods that the budget covers cannot.
			name:       "may list the pods of the system namespaces only",
			user:       func() rbacUser { return c.rbacAddUser("system-pods", without(rbacPods), systemPods) },
			unreadable: []string{"DrainBlockers"},
		},
		{
			name:       "may not list budgets",
			user:       func() rbacUser { return c.rbacAddUser("no-budgets", without(rbacBudgets), nil) },
			unreadable: []string{"DrainBlockers", "PDBCoverage"},
		},
		{
			name:       "may not list nodes",
			user:       func() rbacUser { return c.rbacAddUser("no-nodes", without(rbacNodes), nil) },
			unreadable: []string{"DrainBlockers", "Nodes", "Utilization"},
		},
		{
			name:       "may do nothing",
			user:       func() rbacUser { return c.rbacAddUser("nothing", nil, nil) },
			unreadable: every,
		},
		{
			// A token that the API server did not sign: every request gets
			// a 401.
			name: "has a token that is not valid",
			user: func() rbacUser {
				return c.rbacWithToken("bad-token", "eyJhbGciOiJSUzI1NiIsImtpZCI6Im5vbmUifQ.eyJzdWIiOiJub2JvZHkifQ.bm90LWEtc2lnbmF0dXJl")
			},
			unreadable:   every,
			unauthorized: true,
		},
		{
			// The cluster has no metrics-server. A user that may list the
			// node metrics gets a 404, and the Utilization check is
			// skipped. This user gets a 403 for the same API, so what the
			// check says depends on a permission for an API that is not
			// there. The scenario records it.
			name: "may not list node metrics, on a cluster with no metrics-server",
			user: func() rbacUser { return c.rbacAddUser("no-metrics", without(rbacNodeMetrics), nil) },
			open: true,
		},
	}
}

// rbacDenied fails the test unless every failure gives AccessDenied as
// its reason.
func rbacDenied(t *testing.T, failures []apidoc.Failure) {
	t.Helper()
	for _, f := range failures {
		if f.Reason != apidoc.ReasonAccessDenied {
			t.Errorf("the failure %s %s has the reason %s, want %s: %s", f.Kind, f.Name, f.Reason, apidoc.ReasonAccessDenied, f.Error)
		}
	}
}

// gate checks a run of one of the rbacCommands as the user of tt.
func (tt rbacScenario) gate(t *testing.T, got rbacOutcome) {
	t.Helper()
	rbacSafe(t, got)
	if got.gate == nil {
		t.Fatalf("the document has no gate\nstderr:\n%s", got.stderr)
	}
	if got.gate.Decision != apidoc.GateBlock {
		t.Errorf("the gate says %s, want Block: a budget blocks the drain, and --yes answers no read that was refused", got.gate.Decision)
	}
	if access, ok := got.check("Kubernetes"); !ok || access.Outcome != apidoc.HealthPass {
		t.Errorf("the access check = %+v, want a pass: the API server answered every request", access)
	}
	if tt.open {
		for _, r := range got.gate.Checks {
			t.Logf("%s: %s %q", r.Name, r.Outcome, r.Message)
		}
		return
	}
	if diff := cmp.Diff(tt.unreadable, got.unreadable()); diff != "" {
		t.Errorf("the checks that are Unreadable (-want +got):\n%s", diff)
	}
	wantExit := exitcode.Incomplete
	if len(tt.unreadable) == 0 {
		wantExit = exitcode.Blocked
	}
	if got.exit != wantExit {
		t.Errorf("exit code = %d, want %d\nstderr:\n%s", got.exit, wantExit, got.stderr)
	}
	// A user that may read the pods of the budget sees it block. The
	// others must not see it pass.
	drain, _ := got.check("DrainBlockers")
	if readable := !slices.Contains(tt.unreadable, "DrainBlockers"); readable && drain.Outcome != apidoc.HealthFail {
		t.Errorf("DrainBlockers = %s %q, want Fail: the user may read the budget and its pods", drain.Outcome, drain.Message)
	}
	if len(tt.unreadable) > 0 && len(got.failures) == 0 {
		t.Errorf("the document has no failure for the checks that could not read: %q", tt.unreadable)
	}
	rbacDenied(t, got.failures)
}

// readiness checks a run of "cluster describe --check-readiness" as the
// user of tt: the same checks with no target. A budget of a namespace
// whose pods cannot be read counts by its status there, so DrainBlockers
// may fail where the gate of a roll cannot read. It must never pass.
func (tt rbacScenario) readiness(t *testing.T, c *cluster, got rbacOutcome) {
	t.Helper()
	if got.health == nil {
		t.Fatalf("cluster describe printed no health\nstderr:\n%s", got.stderr)
	}
	drain, ok := got.check("DrainBlockers")
	if !ok || (drain.Outcome != apidoc.HealthFail && drain.Outcome != apidoc.HealthUnreadable) {
		t.Errorf("DrainBlockers = %s %q, want Fail or Unreadable: a budget allows no pod to go", drain.Outcome, drain.Message)
	}
	if tt.open {
		return
	}
	// A describe command reports the health and exits 0 for a check that
	// fails. A read that was refused is exit 4.
	wantExit := exitcode.Incomplete
	if len(tt.unreadable) == 0 {
		wantExit = exitcode.OK
	}
	if got.exit != wantExit {
		t.Errorf("exit code = %d, want %d\nstderr:\n%s", got.exit, wantExit, got.stderr)
	}
	rbacDenied(t, got.failures)
	if len(tt.unreadable) == 0 {
		admin := readiness(t, c.onKwok(t))
		if diff := cmp.Diff(admin, *got.health); diff != "" {
			t.Errorf("the health of a user that may list everything differs from the one of the admin (-admin +user):\n%s", diff)
		}
	}
}

// TestKwokRBAC runs refresh as service accounts with fewer permissions
// than its checks need, against the RBAC authorizer of a real API server,
// while a budget blocks the roll of web.
//
// One rule holds for every user and every command: the roll does not
// start, the gate does not say Go, and the run does not exit 0. A read
// that the authorizer refuses must also show: the check that needed it is
// Unreadable and not a pass, the run exits 4, and the failures of the
// document give AccessDenied as their reason.
func TestKwokRBAC(t *testing.T) {
	c := connect(t)
	c.rbacReset(t.Context())
	t.Cleanup(func() { c.rbacReset(context.Background()) })
	base(c)
	c.deploy("shop", web, 4, nil)
	c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(0)), 4)

	for _, tt := range rbacScenarios(c) {
		t.Run(tt.name, func(t *testing.T) {
			user := tt.user()
			// The authorizer of the cluster must be on, or the scenario
			// tests nothing.
			_, err := user.client.CoreV1().Secrets(metav1.NamespaceSystem).List(t.Context(), metav1.ListOptions{})
			switch {
			case tt.unauthorized && !apierrors.IsUnauthorized(err):
				t.Fatalf("listing secrets with a token that is not valid: %v, want a 401", err)
			case !tt.unauthorized && !apierrors.IsForbidden(err):
				t.Fatalf("listing secrets as %s: %v, want a 403: the API server does not enforce RBAC (kubeAuthorization in tools/kwok/kwok.yaml)", user.name, err)
			}
			for _, command := range rbacCommands("20s") {
				t.Run(command.name, func(t *testing.T) {
					got := rbacRun(t, c.rbacOnKwok(t, user.kubeconfig), 90*time.Second, command.args...)
					t.Logf("%s", got)
					for _, f := range got.failures {
						t.Logf("failure: %s %s %s: %s", f.Kind, f.Name, f.Reason, f.Error)
					}
					tt.gate(t, got)
				})
			}
			t.Run("cluster describe --check-readiness", func(t *testing.T) {
				got := rbacRun(t, c.rbacOnKwok(t, user.kubeconfig), 90*time.Second, "cluster", "describe", clusterName, "--check-readiness", "-o", "json")
				t.Logf("%s; unreadable: %q", got, got.unreadable())
				tt.readiness(t, c, got)
			})
		})
	}
}

// TestKwokRBACObserver runs the node observer of a roll as a user that may
// list and not watch. Its watches are refused, so it must list, and its
// snapshots must still follow the nodes through the steps of a roll.
func TestKwokRBACObserver(t *testing.T) {
	c := connect(t)
	c.rbacReset(t.Context())
	t.Cleanup(func() { c.rbacReset(context.Background()) })
	c.addNodes(web, "web-1", "web-2")
	c.addNodes(api, "api-1")
	c.deploy("shop", web, 4, nil)
	c.budget("shop", map[string]string{"app": "shop"}, maxUnavailable(intstr.FromInt32(1)), 4)
	user := c.rbacAddUser("list-only", []rbacv1.PolicyRule{rbacNodes, rbacPods, rbacEvents}, nil)
	if _, err := user.client.CoreV1().Nodes().Watch(t.Context(), metav1.ListOptions{}); !apierrors.IsForbidden(err) {
		t.Fatalf("watching the nodes as %s: %v, want a 403", user.name, err)
	}

	start := time.Now()
	obs, err := noderoll.Attach(t.Context(), user.client, web, noderoll.Identity{}, noderoll.AttachOptions{})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer obs.Close()
	t.Logf("attach took %s; the observer reads from the caches of its watches: %t", time.Since(start).Round(10*time.Millisecond), obs.Watching())

	// stale is the longest wait for a snapshot that shows a step.
	var stale time.Duration
	until := func(step string, shows func(noderoll.Snapshot) bool) noderoll.Snapshot {
		t.Helper()
		var snap noderoll.Snapshot
		from := time.Now()
		c.eventually("a snapshot in which "+step, func(ctx context.Context) (bool, error) {
			var err error
			snap, err = obs.Snapshot(ctx)
			return err == nil && shows(snap), err
		})
		stale = max(stale, time.Since(from))
		return snap
	}
	phases := func(s noderoll.Snapshot) map[string]noderoll.Phase {
		out := map[string]noderoll.Phase{}
		for _, n := range s.Nodes {
			out[n.Name] = n.Phase
		}
		return out
	}

	snap := until("the two old nodes are Ready", func(s noderoll.Snapshot) bool { return s.Total == 2 })
	if snap.ReadyTarget != 0 || snap.Draining != 0 || snap.Joining != 0 {
		t.Errorf("before the roll: %+v, want two old nodes that are Ready", snap)
	}

	c.addNodes(web, "web-3", "web-4")
	snap = until("the two new nodes are Ready", func(s noderoll.Snapshot) bool { return s.ReadyTarget == 2 })
	if snap.Total != 4 {
		t.Errorf("after the new nodes joined: %d nodes, want 4", snap.Total)
	}

	warning := corev1.Event{
		ObjectMeta: metav1.ObjectMeta{Name: "drain-failed", Labels: owned(nil)}, Type: corev1.EventTypeWarning, Reason: "FailedDraining", Message: "cannot evict a pod",
		InvolvedObject: corev1.ObjectReference{Kind: "Node", Name: "web-1"}, LastTimestamp: metav1.Now(),
	}
	if _, err := c.client.CoreV1().Events(metav1.NamespaceDefault).Create(t.Context(), &warning, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the event: %v", err)
	}
	c.cordon("web-1", "web-2")
	snap = until("the old nodes drain, with their pods and the warning", func(s noderoll.Snapshot) bool {
		pods := 0
		for _, n := range s.Nodes {
			pods += n.Pods
		}
		return s.Draining == 2 && pods == 4 && len(s.Warnings) > 0
	})
	want := map[string]noderoll.Phase{"web-1": noderoll.PhaseDraining, "web-2": noderoll.PhaseDraining, "web-3": noderoll.PhaseReady, "web-4": noderoll.PhaseReady}
	if diff := cmp.Diff(want, phases(snap)); diff != "" {
		t.Errorf("the phases after the cordon (-want +got):\n%s", diff)
	}
	wantWarnings := []noderoll.WarnEvent{{Node: "web-1", Object: "Node/web-1", Reason: "FailedDraining", Message: "cannot evict a pod"}}
	if diff := cmp.Diff(wantWarnings, snap.Warnings); diff != "" {
		t.Errorf("the warnings (-want +got):\n%s", diff)
	}

	c.drain("web-1", "web-2")
	until("the old nodes hold no pod", func(s noderoll.Snapshot) bool {
		return !slices.ContainsFunc(s.Nodes, func(n noderoll.NodeView) bool { return n.Pods > 0 })
	})
	if err := c.client.CoreV1().Nodes().DeleteCollection(t.Context(), now, metav1.ListOptions{FieldSelector: "spec.unschedulable=true"}); err != nil {
		t.Fatalf("deleting the old nodes: %v", err)
	}
	snap = until("the old nodes are gone", func(s noderoll.Snapshot) bool { return s.Total == 2 })
	if diff := cmp.Diff(map[string]noderoll.Phase{"web-3": noderoll.PhaseReady, "web-4": noderoll.PhaseReady}, phases(snap)); diff != "" {
		t.Errorf("the phases after the roll (-want +got):\n%s", diff)
	}
	if snap.ReadyTarget != 2 || snap.Draining != 0 {
		t.Errorf("after the roll: %+v, want two new nodes that are Ready", snap)
	}
	t.Logf("the longest wait for a snapshot that shows a step: %s", stale.Round(10*time.Millisecond))
}
