//go:build kwokcheck

package kwok_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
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
)

const (
	// envRandomSeed replays one case of TestKwokRandom, and envRandomCases
	// is how many cases a run makes. With both, the run makes that many
	// cases from the seed on, which is a fixed list.
	envRandomSeed  = "REFRESH_KWOK_SEED"
	envRandomCases = "REFRESH_KWOK_RANDOM_CASES"

	// randomDefaultCases keeps a run under a minute: a case takes between
	// one and two seconds.
	randomDefaultCases = 30

	// randomHold is the finalizer that holds a pod in its end.
	randomHold = "refresh.drod.dev/hold"

	// randomNoNodegroup is a nodegroup with no node: the scheduler cannot
	// place a pod that asks for it.
	randomNoNodegroup = "no-such-nodegroup"

	// randomAttempts is how many times a case measures before it gives up
	// on a cluster that does not hold still.
	randomAttempts = 5
)

// randomKind is what makes the pods of a workload.
type randomKind int

const (
	randomDeployment randomKind = iota
	randomStatefulSet
	randomBarePods
	randomJob
	randomDaemonSet
)

func (k randomKind) String() string {
	return [...]string{"deployment", "statefulset", "barepods", "job", "daemonset"}[k]
}

// randomPlace is where the pods of a workload run.
type randomPlace int

const (
	randomWeb randomPlace = iota
	randomAPI
	// randomBoth is half of the pods on each nodegroup.
	randomBoth
	// randomNowhere leaves the pods Pending: no node takes them.
	randomNowhere
)

func (p randomPlace) String() string {
	return [...]string{web, api, "web+api", "nowhere"}[p]
}

// randomWorkload is one generated workload. Its pods have the label
// app=name, and tier=tier when tier is set, so that one budget can select
// the pods of several workloads.
type randomWorkload struct {
	name string
	// namespace is an index into the namespaces of the case.
	namespace int
	kind      randomKind
	place     randomPlace
	// replicas is the size of the controller, or the number of pods of a
	// kind that has none. A daemon set has one pod on each node of place.
	replicas int
	tier     string
	// unready pods report that their containers are not ready. ending pods
	// have a deletion timestamp and a finalizer that holds them. The two
	// sets do not overlap. The pods are ordered by nodegroup, web first,
	// then by name: the unready ones come from the front and the ending
	// ones from the back. apiFirst orders the pods of api first.
	unready, ending int
	apiFirst        bool
	// failed makes the unready pods Failed pods in place of Running ones.
	// Only pods with no controller fail: a controller would replace them.
	failed bool
	// late makes the workload after the disruption controller has computed
	// the budgets once. A budget that it can no longer compute then keeps
	// its old counts under a SyncFailed condition.
	late bool
}

func (w randomWorkload) String() string {
	s := fmt.Sprintf("%s: %s in ns%d on %s, replicas=%d", w.name, w.kind, w.namespace, w.place, w.replicas)
	if w.tier != "" {
		s += ", tier=" + w.tier
	}
	if w.unready+w.ending > 0 {
		s += fmt.Sprintf(", unready=%d, ending=%d, apiFirst=%t", w.unready, w.ending, w.apiFirst)
	}
	if w.failed {
		s += ", the unready pods are Failed"
	}
	if w.late {
		s += ", made after the budgets"
	}
	return s
}

// labels are the labels of the pods.
func (w randomWorkload) labels() map[string]string {
	out := map[string]string{"app": w.name}
	if w.tier != "" {
		out["tier"] = w.tier
	}
	return out
}

// pods is how many pods the workload has before any of them ends.
func (w randomWorkload) pods() int {
	if w.kind != randomDaemonSet {
		return w.replicas
	}
	switch w.place {
	case randomBoth:
		return 4
	case randomNowhere:
		return 0
	}
	return 2
}

// live is how many pods have no deletion timestamp in the end. A
// deployment makes a new pod for one that ends. A stateful set waits for
// the pod to go.
func (w randomWorkload) live() int {
	if w.kind == randomDeployment {
		return w.pods()
	}
	return w.pods() - w.ending
}

// podSpec is the spec of pod i of the workload.
func (w randomWorkload) podSpec(i int) corev1.PodSpec {
	switch w.place {
	case randomAPI:
		return podSpec(api)
	case randomNowhere:
		return podSpec(randomNoNodegroup)
	case randomBoth:
		if w.kind == randomBarePods {
			return podSpec([]string{web, api}[i%2])
		}
		// Every node of the test, which is web and api.
		spec := podSpec(web)
		spec.NodeSelector = map[string]string{labelOwned: "true"}
		if w.kind == randomDeployment || w.kind == randomStatefulSet {
			// The scheduler puts half of an even count on each nodegroup.
			spec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{
				MaxSkew: 1, TopologyKey: labelNodegroup, WhenUnsatisfiable: corev1.DoNotSchedule,
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": w.name}},
			}}
		}
		return spec
	}
	return podSpec(web)
}

// randomBudget is one generated PodDisruptionBudget.
type randomBudget struct {
	name      string
	namespace int
	spec      policyv1.PodDisruptionBudgetSpec
}

func (b randomBudget) String() string {
	amount := "minAvailable=" + b.spec.MinAvailable.String()
	if b.spec.MaxUnavailable != nil {
		amount = "maxUnavailable=" + b.spec.MaxUnavailable.String()
	}
	policy := "default"
	if b.spec.UnhealthyPodEvictionPolicy != nil {
		policy = string(*b.spec.UnhealthyPodEvictionPolicy)
	}
	return fmt.Sprintf("%s: in ns%d, %s, selector %s, policy %s", b.name, b.namespace, amount, randomSelectorText(b.spec.Selector), policy)
}

// randomSelectorText is a selector in one line. A selector that is nil
// selects no pod, and an empty one selects every pod of the namespace.
func randomSelectorText(s *metav1.LabelSelector) string {
	switch {
	case s == nil:
		return "nil"
	case len(s.MatchLabels)+len(s.MatchExpressions) == 0:
		return "{}"
	}
	return "{" + metav1.FormatLabelSelector(s) + "}"
}

// randomCase is one generated cluster: workloads and budgets in one or two
// namespaces. It is a function of its seed, except for one thing that the
// oracles do not read: the node, within a nodegroup, that a pod runs on.
type randomCase struct {
	seed       uint64
	namespaces int
	workloads  []randomWorkload
	budgets    []randomBudget
}

func (g randomCase) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "seed %d (%s=%d replays it), %d namespaces\n", g.seed, envRandomSeed, g.seed, g.namespaces)
	for _, w := range g.workloads {
		fmt.Fprintf(&b, "  workload %s\n", w)
	}
	for _, p := range g.budgets {
		fmt.Fprintf(&b, "  budget %s\n", p)
	}
	return b.String()
}

// randomPick returns one of choices, each with its weight.
func randomPick[T any](r *rand.Rand, weights []int, choices []T) T {
	total := 0
	for _, w := range weights {
		total += w
	}
	n := r.IntN(total)
	for i, w := range weights {
		if n < w {
			return choices[i]
		}
		n -= w
	}
	return choices[len(choices)-1]
}

// randomGenerate returns the case of a seed.
func randomGenerate(seed uint64) randomCase {
	r := rand.New(rand.NewPCG(seed, 0x6b776f6b))
	g := randomCase{seed: seed, namespaces: 1 + r.IntN(2)}
	for i := range 1 + r.IntN(4) {
		g.workloads = append(g.workloads, randomGenerateWorkload(r, fmt.Sprintf("w%d", i), g.namespaces))
	}
	for i := range randomPick(r, []int{1, 4, 5, 4, 2}, []int{0, 1, 2, 3, 4}) {
		g.budgets = append(g.budgets, randomGenerateBudget(r, fmt.Sprintf("b%d", i), g))
	}
	return g
}

func randomGenerateWorkload(r *rand.Rand, name string, namespaces int) randomWorkload {
	w := randomWorkload{
		name: name, namespace: r.IntN(namespaces),
		kind: randomPick(r, []int{40, 15, 20, 10, 15},
			[]randomKind{randomDeployment, randomStatefulSet, randomBarePods, randomJob, randomDaemonSet}),
		place:    randomPick(r, []int{50, 15, 25, 10}, []randomPlace{randomWeb, randomAPI, randomBoth, randomNowhere}),
		replicas: r.IntN(7),
		tier:     randomPick(r, []int{4, 4, 2}, []string{"", "a", "b"}),
		apiFirst: r.IntN(2) == 0,
		late:     r.IntN(100) < 20,
	}
	// Every draw is made, whatever the kind, so that a change to one rule
	// below does not move the rest of the case.
	unready, all, ending := r.IntN(100) < 35, r.IntN(3) == 0, r.IntN(100) < 20
	share, endShare, failed := r.IntN(6), r.IntN(6), r.IntN(100) < 25
	switch w.kind {
	case randomJob:
		w.replicas = 1 + w.replicas%3
		return w
	case randomDaemonSet:
		w.replicas = w.pods()
	case randomDeployment, randomStatefulSet:
		// The scheduler splits an even count in one way only.
		if w.place == randomBoth && w.replicas%2 == 1 {
			w.replicas++
		}
	}
	n := w.pods()
	if w.place == randomNowhere || n == 0 {
		return w
	}
	if unready {
		w.unready = 1 + share%n
		if all {
			w.unready = n
		}
		w.failed = failed && w.kind == randomBarePods
	}
	// A daemon set is left out, and a deployment on both nodegroups: its
	// new pod could run on either.
	canEnd := w.kind == randomBarePods || w.kind == randomStatefulSet || (w.kind == randomDeployment && w.place != randomBoth)
	if left := n - w.unready; ending && canEnd && left > 0 {
		w.ending = 1 + endShare%left
	}
	return w
}

func randomGenerateBudget(r *rand.Rand, name string, g randomCase) randomBudget {
	anchor := g.workloads[r.IntN(len(g.workloads))]
	other := g.workloads[r.IntN(len(g.workloads))]
	b := randomBudget{name: name, namespace: anchor.namespace}
	if r.IntN(100) < 15 {
		b.namespace = r.IntN(g.namespaces)
	}
	tier := anchor.tier
	if tier == "" {
		tier = "a"
	}
	in := func(key string, op metav1.LabelSelectorOperator, values ...string) *metav1.LabelSelector {
		return &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: key, Operator: op, Values: values}}}
	}
	both := in("app", metav1.LabelSelectorOpIn, anchor.name, other.name)
	both.MatchLabels = map[string]string{"tier": tier}
	selectors := []*metav1.LabelSelector{
		{MatchLabels: map[string]string{"app": anchor.name}},
		{MatchLabels: map[string]string{"tier": tier}},
		in("app", metav1.LabelSelectorOpIn, anchor.name, other.name),
		in("app", metav1.LabelSelectorOpNotIn, other.name),
		in("tier", metav1.LabelSelectorOpExists),
		in("tier", metav1.LabelSelectorOpDoesNotExist),
		both,
		{},
		{MatchLabels: map[string]string{"app": "nobody"}},
		nil,
	}
	b.spec.Selector = randomPick(r, []int{32, 18, 7, 4, 4, 3, 4, 8, 6, 3}, selectors)
	// Two budgets over the same pods: the selector of an earlier budget.
	if earlier := r.IntN(100); earlier < 15 && len(g.budgets) > 0 {
		twin := g.budgets[earlier%len(g.budgets)]
		b.namespace, b.spec.Selector = twin.namespace, twin.spec.Selector.DeepCopy()
	}

	n := anchor.pods()
	count := randomPick(r, []int{2, 2, 2, 3, 1, 3}, []int{0, 1, max(n-1, 0), n, n + 1, r.IntN(8)})
	percent := randomPick(r, []int{1, 1, 1, 2, 2, 2, 1, 2}, []int{0, 1, 25, 34, 50, 67, 99, 100})
	amount := intstr.FromInt32(int32(count))
	if r.IntN(100) < 45 {
		amount = intstr.FromString(strconv.Itoa(percent) + "%")
	}
	if r.IntN(100) < 55 {
		b.spec.MinAvailable = &amount
	} else {
		b.spec.MaxUnavailable = &amount
	}
	b.spec.UnhealthyPodEvictionPolicy = randomPick(r, []int{50, 35, 15},
		[]*policyv1.UnhealthyPodEvictionPolicyType{nil, new(policyv1.AlwaysAllow), new(policyv1.IfHealthyBudget)})
	return b
}

// randomSeeds returns the seeds of the run. With envRandomSeed it is that
// one seed, or as many as envRandomCases says from that seed on. With no
// seed, the first one comes from the clock, so that each run makes other
// cases, and the log names each one.
func randomSeeds(t *testing.T) []uint64 {
	t.Helper()
	first, count := uint64(time.Now().UnixNano()%1_000_000_000), randomDefaultCases
	seeded := os.Getenv(envRandomSeed) != ""
	if seeded {
		v, err := strconv.ParseUint(os.Getenv(envRandomSeed), 10, 64)
		if err != nil {
			t.Fatalf("%s: %v", envRandomSeed, err)
		}
		first, count = v, 1
	}
	if raw := os.Getenv(envRandomCases); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 1 {
			t.Fatalf("%s = %q, want a count above zero", envRandomCases, raw)
		}
		count = v
	}
	seeds := make([]uint64, count)
	for i := range seeds {
		seeds[i] = first + uint64(i)
	}
	return seeds
}

// TestKwokRandom makes random clusters and checks, for each one, the two
// things that TestKwokGate checks with no expectation of its own.
//
// The DrainBlockers check agrees with the eviction API, for the roll of
// web and for the whole cluster. It fails when, and only when, the API
// refuses a pod. It names the budget of each pod that the API refuses with
// a 429, and each pod that the API refuses with a 500. It names no budget
// and no pod that the API refuses nothing of.
//
// The gate and the readiness checks say the same when kubetest serves a
// copy of the cluster.
//
// A case is a function of its seed. The log names the seed of each case,
// and REFRESH_KWOK_SEED runs one case again. A failure prints the case,
// the pods and the budgets as the API server holds them, and each answer
// of the eviction API.
func TestKwokRandom(t *testing.T) {
	seeds := randomSeeds(t)
	t.Logf("%d cases from the seed %d on", len(seeds), seeds[0])
	for _, seed := range seeds {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) { randomCheck(t, randomGenerate(seed)) })
	}
}

// randomRun is a case on the cluster.
type randomRun struct {
	c *cluster
	g randomCase
	// spaces are the names of the namespaces of the case.
	spaces []string
}

// randomCheck builds the case on the cluster and checks it. The oracles
// compare several reads of a cluster whose controllers work on their own
// clock, so a measurement counts only when no pod and no budget changed
// from its start to its end.
func randomCheck(t *testing.T, g randomCase) {
	t.Helper()
	c := connect(t)
	base(c)
	x := &randomRun{c: c, g: g, spaces: []string{c.namespace}}
	// A wait that ends the test says what it waited for. This says on what.
	reported := false
	t.Cleanup(func() {
		if t.Failed() && !reported {
			t.Logf("the case: %sthe cluster:\n%s", g, x.describe())
		}
	})
	x.build()
	for range randomAttempts {
		x.waitBudgets()
		before := x.versions()
		problems, answers, detail := x.measure(t)
		if !maps.Equal(before, x.versions()) {
			t.Logf("a pod or a budget changed during the measurement; again")
			continue
		}
		if len(problems) > 0 {
			reported = true
			t.Errorf("%d disagreements:\n  - %s\nthe case: %sthe cluster:\n%s%s%s", len(problems), strings.Join(problems, "\n  - "), g, x.describe(), answers, detail)
			return
		}
		t.Logf("%s%s", g, answers)
		return
	}
	reported = true
	t.Errorf("the cluster did not hold still for %d measurements\nthe case: %sthe cluster:\n%s", randomAttempts, g, x.describe())
}

// build makes the namespaces, the workloads, and then the budgets of the
// case. The budgets come after the pods are in their final state, so the
// disruption controller computes each status from pods that no longer
// change. The late workloads come after the budgets have a status.
func (x *randomRun) build() {
	t := x.c.t
	t.Helper()
	for len(x.spaces) < x.g.namespaces {
		ns, err := x.c.client.CoreV1().Namespaces().Create(t.Context(), &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "kwokcheck-", Labels: owned(nil)},
		}, metav1.CreateOptions{})
		if err != nil {
			t.Fatalf("creating the namespace: %v", err)
		}
		x.spaces = append(x.spaces, ns.Name)
	}
	var early, late []randomWorkload
	for _, w := range x.g.workloads {
		if w.late {
			late = append(late, w)
		} else {
			early = append(early, w)
		}
	}
	x.make(early)
	for _, b := range x.g.budgets {
		in := *x.c
		in.namespace = x.spaces[b.namespace]
		in.createBudget(b.name, b.spec)
	}
	if len(late) == 0 {
		return
	}
	x.waitBudgets()
	x.make(late)
	// For a pod that more than one budget selects, the disruption
	// controller computes one of them, "arbitrarily" in its own word
	// (getPdbForPod in pkg/controller/disruption), and the others keep the
	// status of before the pod. A change to a budget makes the controller
	// compute that one, so each budget of the case gets one: the status is
	// then a function of the case and not of that choice.
	for _, b := range x.g.budgets {
		patch := []byte(`{"metadata":{"annotations":{"` + labelOwned + `":"compute"}}}`)
		if _, err := x.c.client.PolicyV1().PodDisruptionBudgets(x.spaces[b.namespace]).Patch(t.Context(), b.name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
			t.Fatalf("changing the budget %s: %v", b.name, err)
		}
	}
}

// make creates workloads and returns when their pods are as the case says.
func (x *randomRun) make(workloads []randomWorkload) {
	x.c.t.Helper()
	for _, w := range workloads {
		x.create(w)
	}
	x.waitPods(workloads, false)
	for _, w := range workloads {
		x.disturb(w)
	}
	x.waitPods(workloads, true)
}

// create makes the controller of a workload, or its pods when it has none.
// It does not wait.
func (x *randomRun) create(w randomWorkload) {
	t := x.c.t
	t.Helper()
	ctx, ns := t.Context(), x.spaces[w.namespace]
	apps := x.c.client.AppsV1()
	name := metav1.ObjectMeta{Name: w.name}
	selector := &metav1.LabelSelector{MatchLabels: map[string]string{"app": w.name}}
	template := corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: w.labels()}, Spec: w.podSpec(0)}
	replicas := int32(w.replicas)
	var err error
	switch w.kind {
	case randomDeployment:
		_, err = apps.Deployments(ns).Create(ctx, &appsv1.Deployment{
			ObjectMeta: name, Spec: appsv1.DeploymentSpec{Replicas: &replicas, Selector: selector, Template: template},
		}, metav1.CreateOptions{})
	case randomStatefulSet:
		_, err = apps.StatefulSets(ns).Create(ctx, &appsv1.StatefulSet{
			ObjectMeta: name, Spec: appsv1.StatefulSetSpec{
				Replicas: &replicas, ServiceName: w.name, Selector: selector, Template: template,
				PodManagementPolicy: appsv1.ParallelPodManagement,
			},
		}, metav1.CreateOptions{})
	case randomDaemonSet:
		_, err = apps.DaemonSets(ns).Create(ctx, &appsv1.DaemonSet{
			ObjectMeta: name, Spec: appsv1.DaemonSetSpec{Selector: selector, Template: template},
		}, metav1.CreateOptions{})
	case randomJob:
		template.Spec.RestartPolicy = corev1.RestartPolicyNever
		_, err = x.c.client.BatchV1().Jobs(ns).Create(ctx, &batchv1.Job{
			ObjectMeta: name, Spec: batchv1.JobSpec{Completions: &replicas, Parallelism: &replicas, Template: template},
		}, metav1.CreateOptions{})
	case randomBarePods:
		for i := range w.replicas {
			if _, err = x.c.client.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", w.name, i+1), Labels: w.labels()}, Spec: w.podSpec(i),
			}, metav1.CreateOptions{}); err != nil {
				break
			}
		}
	}
	if err != nil {
		t.Fatalf("creating the workload %s: %v", w, err)
	}
}

// podsOf lists the pods of a workload: by nodegroup, web first unless the
// workload says api first, and then by name.
func (x *randomRun) podsOf(ctx context.Context, w randomWorkload) ([]corev1.Pod, error) {
	pods, err := x.c.pods(ctx, x.spaces[w.namespace], map[string]string{"app": w.name})
	if err != nil {
		return nil, err
	}
	rank := func(p corev1.Pod) int {
		onAPI := strings.HasPrefix(p.Spec.NodeName, api+"-")
		if onAPI == w.apiFirst {
			return 0
		}
		return 1
	}
	slices.SortFunc(pods, func(a, b corev1.Pod) int {
		if d := rank(a) - rank(b); d != 0 {
			return d
		}
		return strings.Compare(a.Name, b.Name)
	})
	return pods, nil
}

// waitPods returns when the pods of the workloads are as the case says:
// before the pods were disturbed, or after.
func (x *randomRun) waitPods(workloads []randomWorkload, disturbed bool) {
	x.c.t.Helper()
	var last string
	x.c.t.Cleanup(func() {
		if x.c.t.Failed() && last != "" {
			x.c.t.Logf("the last wait for the pods (disturbed: %t): %s", disturbed, last)
		}
	})
	x.c.eventually("the pods of the case", func(ctx context.Context) (bool, error) {
		for _, w := range workloads {
			pods, err := x.podsOf(ctx, w)
			if err != nil {
				return false, err
			}
			if last = randomPodsWrong(w, pods, disturbed); last != "" {
				return false, nil
			}
		}
		return true, nil
	})
}

// randomPodsWrong returns what is not yet as the workload says, or "".
func randomPodsWrong(w randomWorkload, pods []corev1.Pod, disturbed bool) string {
	wantLive, wantEnding, wantUnready := w.pods(), 0, 0
	if disturbed {
		wantLive, wantEnding, wantUnready = w.live(), w.ending, w.unready
	}
	live, ending, unready := 0, 0, 0
	for i := range pods {
		pod := &pods[i]
		if pod.DeletionTimestamp != nil {
			ending++
			continue
		}
		live++
		switch {
		case w.place == randomNowhere:
			if !slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
				return c.Type == corev1.PodScheduled && c.Reason == corev1.PodReasonUnschedulable
			}) {
				return fmt.Sprintf("%s: the scheduler has not refused %s", w.name, pod.Name)
			}
		case w.kind == randomJob:
			if pod.Status.Phase != corev1.PodSucceeded || (disturbed && podReady(pod)) {
				return fmt.Sprintf("%s: %s is %s (ready: %t)", w.name, pod.Name, pod.Status.Phase, podReady(pod))
			}
		case disturbed && w.failed && pod.Status.Phase == corev1.PodFailed:
			unready++
		case pod.Status.Phase != corev1.PodRunning:
			return fmt.Sprintf("%s: %s is %s", w.name, pod.Name, pod.Status.Phase)
		case !podReady(pod):
			unready++
		}
	}
	if live != wantLive || ending != wantEnding || unready != wantUnready {
		return fmt.Sprintf("%s: %d live, %d ending, %d unready pods, want %d, %d, %d", w.name, live, ending, unready, wantLive, wantEnding, wantUnready)
	}
	return ""
}

// disturb makes pods of a workload unready, and holds others in their end.
// The pod of a job that succeeded reports not ready too, as a kubelet says
// of a pod that completed: KWOK leaves its Ready condition True.
func (x *randomRun) disturb(w randomWorkload) {
	t := x.c.t
	t.Helper()
	pods, err := x.podsOf(t.Context(), w)
	if err != nil {
		t.Fatalf("listing the pods of %s: %v", w.name, err)
	}
	if w.kind == randomJob && w.place != randomNowhere {
		for i := range pods {
			x.setUnready(&pods[i], "PodCompleted", corev1.PodSucceeded)
		}
		return
	}
	for i := range pods[:w.unready] {
		if w.failed {
			x.setUnready(&pods[i], "PodFailed", corev1.PodFailed)
		} else {
			x.setUnready(&pods[i], "ContainersNotReady", corev1.PodRunning)
		}
	}
	for i := range pods[len(pods)-w.ending:] {
		x.end(&pods[len(pods)-w.ending+i])
	}
}

// setUnready makes a pod report that its containers are not ready, in the
// phase given.
func (x *randomRun) setUnready(pod *corev1.Pod, reason string, phase corev1.PodPhase) {
	t := x.c.t
	t.Helper()
	pods := x.c.client.CoreV1().Pods(pod.Namespace)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		p, err := pods.Get(t.Context(), pod.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		for j := range p.Status.Conditions {
			if kind := p.Status.Conditions[j].Type; kind == corev1.PodReady || kind == corev1.ContainersReady {
				p.Status.Conditions[j].Status, p.Status.Conditions[j].Reason = corev1.ConditionFalse, reason
			}
		}
		for j := range p.Status.ContainerStatuses {
			p.Status.ContainerStatuses[j].Ready = false
		}
		p.Status.Phase = phase
		_, err = pods.UpdateStatus(t.Context(), p, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		t.Fatalf("setting the status of the pod %s: %v", pod.Name, err)
	}
}

// end deletes a pod and holds it in its end with a finalizer.
func (x *randomRun) end(pod *corev1.Pod) {
	t := x.c.t
	t.Helper()
	pods := x.c.client.CoreV1().Pods(pod.Namespace)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		p, err := pods.Get(t.Context(), pod.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		p.Finalizers = append(p.Finalizers, randomHold)
		_, err = pods.Update(t.Context(), p, metav1.UpdateOptions{})
		return err
	})
	if err == nil {
		err = pods.Delete(t.Context(), pod.Name, metav1.DeleteOptions{})
	}
	if err != nil {
		t.Fatalf("ending the pod %s: %v", pod.Name, err)
	}
}

// randomSelects reports whether the selector of a budget selects the pod,
// as the eviction API and the disruption controller read a selector.
func randomSelects(b *policyv1.PodDisruptionBudget, pod *corev1.Pod) bool {
	if b.Spec.Selector == nil || b.Namespace != pod.Namespace {
		return false
	}
	selector, err := metav1.LabelSelectorAsSelector(b.Spec.Selector)
	return err == nil && selector.Matches(labels.Set(pod.Labels))
}

// randomSyncFailed reports whether the disruption controller says that it
// cannot compute the budget.
func randomSyncFailed(b *policyv1.PodDisruptionBudget) bool {
	cond := meta.FindStatusCondition(b.Status.Conditions, policyv1.DisruptionAllowedCondition)
	return cond != nil && cond.Reason == policyv1.SyncFailedReason
}

// waitBudgets returns when the disruption controller has computed every
// budget from the pods as they are now. One of two things says so.
//
// The status is of the current generation, and it counts as healthy the
// pods that the budget selects, that are Ready, and that have no deletion
// timestamp. That count is the one number of a status that needs no
// controller: the expected count of a percentage over pods with no
// controller stays 0, and still the healthy ones are counted.
//
// Or the controller reports SyncFailed. It cannot compute a percentage, or
// a maxUnavailable, over the pods of a job or a daemon set, which have no
// scale. It then writes the condition and nothing else, so such a budget
// never has a status of its generation.
func (x *randomRun) waitBudgets() {
	t := x.c.t
	t.Helper()
	var last string
	t.Cleanup(func() {
		if t.Failed() && last != "" {
			t.Logf("the last wait for the budgets: %s", last)
		}
	})
	x.c.eventually("the status of the budgets", func(ctx context.Context) (bool, error) {
		for _, ns := range x.spaces {
			budgets, err := x.c.client.PolicyV1().PodDisruptionBudgets(ns).List(ctx, metav1.ListOptions{})
			if err != nil {
				return false, err
			}
			pods, err := x.c.client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
			if err != nil {
				return false, err
			}
			for i := range budgets.Items {
				b := &budgets.Items[i]
				healthy := int32(0)
				for j := range pods.Items {
					if pod := &pods.Items[j]; randomSelects(b, pod) && pod.DeletionTimestamp == nil && podReady(pod) {
						healthy++
					}
				}
				if !randomSyncFailed(b) && (b.Status.ObservedGeneration != b.Generation || b.Status.CurrentHealthy != healthy) {
					last = fmt.Sprintf("%s/%s has %d healthy pods by its selector: %s", ns, b.Name, healthy, randomStatusText(b))
					return false, nil
				}
			}
		}
		return true, nil
	})
}

// versions returns the resource version of every pod and every budget of
// the cluster. Two equal results mean that nothing changed in between.
func (x *randomRun) versions() map[string]string {
	t := x.c.t
	t.Helper()
	out := map[string]string{}
	pods, err := x.c.client.CoreV1().Pods("").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("listing the pods: %v", err)
	}
	for _, p := range pods.Items {
		out["pod "+p.Namespace+"/"+p.Name] = p.ResourceVersion
	}
	budgets, err := x.c.client.PolicyV1().PodDisruptionBudgets("").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("listing the budgets: %v", err)
	}
	for _, b := range budgets.Items {
		out["budget "+b.Namespace+"/"+b.Name] = b.ResourceVersion
	}
	return out
}

func randomStatusText(b *policyv1.PodDisruptionBudget) string {
	s := b.Status
	text := fmt.Sprintf("generation %d, observed %d, allowed %d, healthy %d, desired %d, expected %d, disrupted %d",
		b.Generation, s.ObservedGeneration, s.DisruptionsAllowed, s.CurrentHealthy, s.DesiredHealthy, s.ExpectedPods, len(s.DisruptedPods))
	if cond := meta.FindStatusCondition(s.Conditions, policyv1.DisruptionAllowedCondition); cond != nil {
		text += fmt.Sprintf(", DisruptionAllowed=%s (%s)", cond.Status, cond.Reason)
	}
	return text
}

// describe returns the pods and the budgets of the namespaces of the case,
// as the API server holds them, one on a line.
func (x *randomRun) describe() string {
	t := x.c.t
	t.Helper()
	// A test that a wait ended describes its cluster too, after the context
	// of the test is done.
	ctx := context.WithoutCancel(t.Context())
	var out strings.Builder
	for i, ns := range x.spaces {
		fmt.Fprintf(&out, "  ns%d is %s\n", i, ns)
		pods, err := x.c.client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatalf("listing the pods of %s: %v", ns, err)
		}
		for j := range pods.Items {
			p := &pods.Items[j]
			owner := "none"
			if ref := metav1.GetControllerOf(p); ref != nil {
				owner = ref.Kind
			}
			fmt.Fprintf(&out, "    pod %s: node %q, %s, ready %t, ending %t, owner %s, labels %s\n",
				p.Name, p.Spec.NodeName, p.Status.Phase, podReady(p), p.DeletionTimestamp != nil, owner, labels.Set(p.Labels))
		}
		budgets, err := x.c.client.PolicyV1().PodDisruptionBudgets(ns).List(ctx, metav1.ListOptions{})
		if err != nil {
			t.Fatalf("listing the budgets of %s: %v", ns, err)
		}
		for j := range budgets.Items {
			b := &budgets.Items[j]
			fmt.Fprintf(&out, "    budget %s: selector %s, %s\n", b.Name, randomSelectorText(b.Spec.Selector), randomStatusText(b))
		}
	}
	return out.String()
}

// randomEviction is the answer of the eviction API for one pod: the HTTP
// code of its refusal, or 0 when it evicts the pod.
type randomEviction struct {
	pod  corev1.Pod
	code int32
}

// evictions asks the eviction API, with a dry run, to evict each pod on
// the nodes of nodegroup, or on every node of the test when nodegroup is
// "". It is refusedEvictions with the code of each answer.
func (x *randomRun) evictions(nodegroup string) []randomEviction {
	t := x.c.t
	t.Helper()
	ctx := t.Context()
	selector := ownedSelector
	if nodegroup != "" {
		selector = metav1.ListOptions{LabelSelector: labelNodegroup + "=" + nodegroup}
	}
	nodes, err := x.c.client.CoreV1().Nodes().List(ctx, selector)
	if err != nil {
		t.Fatalf("listing the nodes of %q: %v", nodegroup, err)
	}
	var out []randomEviction
	for _, n := range nodes.Items {
		pods, err := x.c.client.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + n.Name})
		if err != nil {
			t.Fatalf("listing the pods of %s: %v", n.Name, err)
		}
		for _, pod := range pods.Items {
			err := x.c.client.CoreV1().RESTClient().Post().Namespace(pod.Namespace).Resource("pods").Name(pod.Name).SubResource("eviction").
				Body(&policyv1.Eviction{
					TypeMeta:      metav1.TypeMeta{APIVersion: "policy/v1", Kind: "Eviction"},
					ObjectMeta:    metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name},
					DeleteOptions: &metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}},
				}).MaxRetries(0).Do(ctx).Error()
			answer := randomEviction{pod: pod}
			var status apierrors.APIStatus
			switch {
			case err == nil:
			case errors.As(err, &status) && (apierrors.IsTooManyRequests(err) || apierrors.IsInternalError(err) || apierrors.IsForbidden(err)):
				answer.code = status.Status().Code
			default:
				t.Fatalf("evicting %s/%s: %v", pod.Namespace, pod.Name, err)
			}
			out = append(out, answer)
		}
	}
	return out
}

// measure runs the oracles once. It returns the disagreements, what
// refresh and the eviction API said in a few lines, and the same in
// detail: each line of the check and each answer of the API.
func (x *randomRun) measure(t *testing.T) (problems []string, answers, detail string) {
	t.Helper()
	c := x.c
	roll := []string{"nodegroup", "update", web, "-c", clusterName, "--dry-run", "-o", "json"}
	list, err := c.client.PolicyV1().PodDisruptionBudgets("").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("listing the budgets: %v", err)
	}
	var text randomReport

	exit, onKwok := plan(t, c.onKwok(t), roll...)
	for _, r := range kubeResults(onKwok.Gate) {
		if r.Outcome == apidoc.HealthUnreadable {
			problems = append(problems, fmt.Sprintf("the roll of web: %s could not read: %s", r.Name, r.Message))
		}
	}
	drain := result(t, onKwok.Gate, "DrainBlockers")
	problems = append(problems, randomCompare(&text, "the roll of web", drain, x.evictions(web), list.Items)...)

	health := readiness(t, c.onKwok(t))
	if i := slices.IndexFunc(health.Checks, func(r apidoc.HealthResult) bool { return r.Name == "DrainBlockers" }); i < 0 {
		problems = append(problems, fmt.Sprintf("cluster describe has no DrainBlockers check: %+v", health.Checks))
	} else {
		problems = append(problems, randomCompare(&text, "cluster describe", health.Checks[i], x.evictions(""), list.Items)...)
	}

	fakeExit, onFake := plan(t, c.onFake(t), roll...)
	if fakeExit != exit {
		problems = append(problems, fmt.Sprintf("the roll of web: exit code = %d on kubetest and %d on KWOK", fakeExit, exit))
	}
	if diff := cmp.Diff(kubeResults(onKwok.Gate), kubeResults(onFake.Gate)); diff != "" {
		problems = append(problems, "the roll of web: the Kubernetes checks differ on a copy of the cluster that kubetest serves (-KWOK +kubetest):\n"+diff)
	}
	fakeHealth := readiness(t, c.onFake(t))
	if diff := cmp.Diff(randomKubeChecks(health.Checks), randomKubeChecks(fakeHealth.Checks)); diff != "" {
		problems = append(problems, "cluster describe: the Kubernetes checks differ on a copy of the cluster that kubetest serves (-KWOK +kubetest):\n"+diff)
	}
	return problems, text.answers.String(), text.detail.String()
}

// randomReport is what refresh and the eviction API said: in a few lines,
// and in detail.
type randomReport struct {
	answers, detail strings.Builder
}

// randomKubeChecks is kubeResults for the checks of a describe document.
func randomKubeChecks(checks []apidoc.HealthResult) []apidoc.HealthResult {
	var out []apidoc.HealthResult
	for _, r := range checks {
		if slices.Contains(kubeChecks, r.Name) {
			out = append(out, r)
		}
	}
	return out
}

// randomCompare compares a DrainBlockers result with the answers of the
// eviction API for the same pods, and returns the disagreements. It
// writes both sides to report.
//
// The API refuses a pod that more than one budget selects with a 500, and
// the check must name the pod. The API refuses a pod with a 429 or a 403
// by the one budget that selects it, and the check must name the budget.
// The other way round, a pod that the check names must be refused with a
// 500, and a budget that it names must select a pod that is refused.
func randomCompare(report *randomReport, scope string, drain apidoc.HealthResult, answers []randomEviction, budgets []policyv1.PodDisruptionBudget) []string {
	var problems []string
	fmt.Fprintf(&report.answers, "%s: DrainBlockers = %s %q, findings %q\n", scope, drain.Outcome, drain.Message, drain.Findings)
	fmt.Fprintf(&report.detail, "%s:\n", scope)
	for _, d := range drain.Details {
		fmt.Fprintf(&report.detail, "    %s\n", d)
	}
	codes := map[int32]int{}
	want := map[string]string{}
	var refused []string
	covered := map[string]bool{}
	for i := range answers {
		a := &answers[i]
		id := a.pod.Namespace + "/" + a.pod.Name
		var selecting []string
		for j := range budgets {
			if randomSelects(&budgets[j], &a.pod) {
				selecting = append(selecting, budgets[j].Namespace+"/"+budgets[j].Name)
			}
		}
		fmt.Fprintf(&report.detail, "    eviction of %s on %s: %d, selected by %q\n", id, a.pod.Spec.NodeName, a.code, selecting)
		codes[a.code]++
		if a.code == 0 {
			continue
		}
		refused = append(refused, id)
		for _, b := range selecting {
			covered[b] = true
		}
		switch {
		case a.code == 500:
			want[id] = fmt.Sprintf("the eviction API refuses the pod %s with a 500", id)
		case len(selecting) == 1:
			want[selecting[0]] = fmt.Sprintf("the eviction API refuses the pod %s of the budget %s with a %d", id, selecting[0], a.code)
		default:
			problems = append(problems, fmt.Sprintf("%s: the eviction API refuses %s with a %d, and %d budgets select it: %q", scope, id, a.code, len(selecting), selecting))
		}
	}
	fmt.Fprintf(&report.answers, "    the eviction API, by code, with 0 for a pod that it evicts: %v\n", codes)
	if drain.Outcome != apidoc.HealthPass && drain.Outcome != apidoc.HealthFail {
		problems = append(problems, fmt.Sprintf("%s: DrainBlockers = %s %q, want Pass or Fail", scope, drain.Outcome, drain.Message))
	}
	if says := drain.Outcome == apidoc.HealthFail; says != (len(refused) > 0) {
		problems = append(problems, fmt.Sprintf("%s: DrainBlockers = %s %q, and the eviction API refuses %d pods: %q", scope, drain.Outcome, drain.Message, len(refused), refused))
	}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if !slices.Contains(drain.Findings, name) {
			problems = append(problems, fmt.Sprintf("%s: %s, and DrainBlockers does not name it: %q", scope, want[name], drain.Findings))
		}
	}
	for _, name := range drain.Findings {
		if _, wanted := want[name]; !wanted && !covered[name] {
			problems = append(problems, fmt.Sprintf("%s: DrainBlockers names %s, and the eviction API refuses no pod of it", scope, name))
		}
	}
	return problems
}
