// Package health runs the checks that say whether a cluster can take a
// change, and turns their results into one verdict for every changing
// command: Go, Ask, or Block.
//
// A check is a value with a Run function. The runner gives every check the
// same Input, skips a check whose needs the input lacks, and runs the rest
// at once. Gate folds the results into a Verdict under the policy of the
// command's flags. Nothing here writes to a terminal.
package health

import (
	"context"
	"slices"
	"sync"
	"time"

	"k8s.io/client-go/kubernetes"
	metricsv1beta1 "k8s.io/metrics/pkg/client/clientset/versioned/typed/metrics/v1beta1"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/awsx"
	"github.com/dantech2000/refresh/internal/fleet"
)

// Check is one health check. The checks are a closed list in this package,
// so a struct with a function is enough: a table of values, and nothing to
// vary between implementations. A test builds a Check with its own Run.
type Check struct {
	Name string
	// Blocking says that a Fail blocks the change. A Fail of a check that
	// is not blocking is a warning.
	Blocking bool
	// FailClosed says that an Unreadable blocks too: the check reads what
	// a roll can break. Without it an Unreadable asks.
	FailClosed bool
	// Forceable says that --force turns a Fail of this check that blocks,
	// or an Unreadable that fails closed, into a warning. The drain-blocker
	// checks and the quota checks set it.
	Forceable bool
	Needs     Needs
	Run       func(ctx context.Context, in *Input) Result
}

// Needs says what a check reads. The runner skips a check whose input
// lacks one of them, and the check never runs.
type Needs struct {
	// Kube: the check reads the Kubernetes API.
	Kube bool
	// Metrics: the check reads the metrics.k8s.io API.
	Metrics bool
}

// Input is everything the checks read. A command builds it once per run,
// and nothing sets a field after Run starts.
type Input struct {
	// Snapshot is the whole cluster as the command read it, with every
	// nodegroup: the checks judge the cluster that absorbs a drain, not
	// only the targets.
	Snapshot *fleet.Snapshot
	// Targets names the nodegroups about to roll. Empty means the whole
	// cluster. Only the drain-blocker check, the target rule of the node
	// check, and the surge rule of the quota check read it.
	Targets []string
	// RollTogether says that the targets roll at once, as nodegroup
	// update rolls them, so the quota check adds up the nodes that they
	// launch. Without it the targets roll one after another, as the
	// phases of an upgrade do, and the largest launch counts.
	RollTogether bool
	// Clients are the AWS clients of the region of the cluster.
	Clients *awsx.Clients
	// Kube is nil without Kubernetes access. NoKube then says why, in the
	// words of a message to the user.
	Kube   kubernetes.Interface
	NoKube string
	// KubeNotRequested says that the user did not ask for the Kubernetes
	// checks, such as "cluster describe" without --check-readiness. With
	// no client, the result about the access is then Skipped with NoKube
	// as its message, and not a warning.
	KubeNotRequested bool
	// Metrics is nil without a metrics.k8s.io client.
	Metrics metricsv1beta1.NodeMetricsInterface
	// Now is the time of the run.
	Now time.Time

	// reads are the Kubernetes reads of one run, shared between the
	// checks. Run sets it.
	reads *reads
}

// Outcome is what a check found.
type Outcome string

// The outcomes.
const (
	Pass Outcome = "Pass"
	Warn Outcome = "Warn"
	Fail Outcome = "Fail"
	// Skipped: a need of the check is missing, or the check does not
	// apply to the cluster.
	Skipped Outcome = "Skipped"
	// Unreadable: a read that the verdict needs failed. Failures names it.
	Unreadable Outcome = "Unreadable"
)

// Result is what one check found. The runner fills Name, Blocking,
// FailClosed, and Forceable from the Check, so a check cannot contradict
// its own declaration. A check can only make one of its Fails advisory.
type Result struct {
	Name       string
	Outcome    Outcome
	Blocking   bool
	FailClosed bool
	Forceable  bool
	// Message is one line. For Skipped it is the reason. For Unreadable
	// it says what was read and what was not.
	Message string
	Details []string
	// Findings are the named things behind a Warn or a Fail, sorted: node
	// names, "namespace/pod", "namespace/pdb". Worse compares them. A check
	// that measures a number leaves them empty.
	Findings []string
	// Failures are the reads that failed. Non-empty for Unreadable, and
	// for a Fail whose reads partly failed.
	Failures []apidoc.Failure

	// advisory says that this Fail does not block, though the check is
	// Blocking: the quota check blocks on a surge, and only asks about the
	// current use. The runner then clears Blocking.
	advisory bool
	// whenUnreachable is the result of a check that needs no client, for
	// when its Kubernetes read failed and the run finds the API
	// unreachable: the Nodes check then estimates, as it does without a
	// client.
	whenUnreachable *Result
}

// finding is one named thing behind a Warn or a Fail, with the words that
// the message shows for it, such as "kube-system/coredns-1" and
// "kube-system/coredns-1 (Pending)". A check builds its Findings from the
// names and its message from the texts, so it never cuts a name out of a
// text.
type finding struct {
	name, text string
	// refused is the rule by which the eviction API refuses every pod that
	// the budget of a drain blocker gates; refusesNone otherwise.
	refused refusal
}

// findingNames returns the names of fs, sorted, or nil for none.
func findingNames(fs []finding) []string {
	var out []string
	for _, f := range fs {
		out = append(out, f.name)
	}
	slices.Sort(out)
	return out
}

// findingTexts returns the texts of fs, in their order.
func findingTexts(fs []finding) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = f.text
	}
	return out
}

// AccessCheck is the name of the result that the runner adds about the
// Kubernetes access of the run.
const AccessCheck = "Kubernetes"

// Run runs checks against in, all at once, and returns one Result per
// check in the order of checks. A check whose Needs the input lacks
// returns Skipped with in.NoKube or "no metrics client" as its message. A
// check whose context ends returns Unreadable with the reason of the
// context.
//
// When a check of the run needs Kubernetes, a result named AccessCheck
// follows the others: a warning without a client, or when a client is set
// and the API could not be reached at all: no read got an answer, every
// read that failed could not connect, and the run's context has not
// ended. The checks are then as without a client: a check that needs
// Kubernetes is Skipped, and the Nodes check estimates from the
// nodegroups. An unreachable API is one question, not a block. A dial
// that timed out could not connect either. Any other failure, such as a
// credential plugin that fails, a certificate that does not verify, a
// connection reset, a timeout after the connection was made, the user's
// own deadline, or a read that failed after another answered, keeps the
// checks Unreadable, with their failures, so a fail-closed check blocks.
func Run(ctx context.Context, checks []Check, in *Input) []Result {
	run := *in
	run.reads = newReads(ctx, &run)
	results := make([]Result, len(checks))
	var wg sync.WaitGroup
	for i, c := range checks {
		if r, skipped := skip(c, &run); skipped {
			results[i] = r
			continue
		}
		wg.Go(func() { results[i] = c.Run(ctx, &run) })
	}
	wg.Wait()
	for i, c := range checks {
		results[i].Name, results[i].Blocking, results[i].FailClosed, results[i].Forceable = c.Name, c.Blocking && !results[i].advisory, c.FailClosed, c.Forceable
		if results[i].Outcome == "" {
			// Every check of the package decides; this is a check that a
			// test built and that returned nothing.
			results[i].Outcome, results[i].Message = Unreadable, "the check returned no result"
		}
		Locate(results[i].Failures, in.Snapshot.Cluster.Name, in.Snapshot.Cluster.Region)
	}
	if !slices.ContainsFunc(checks, func(c Check) bool { return c.Needs.Kube }) {
		return results
	}
	access, unreachable := run.reads.access()
	if unreachable {
		for i, c := range checks {
			switch r := results[i]; {
			case r.Outcome != Unreadable:
			case r.whenUnreachable != nil:
				results[i] = *r.whenUnreachable
				results[i].Name, results[i].Blocking, results[i].FailClosed, results[i].Forceable = c.Name, c.Blocking, c.FailClosed, c.Forceable
			case c.Needs.Kube:
				results[i] = Result{
					Name: c.Name, Blocking: c.Blocking, FailClosed: c.FailClosed, Forceable: c.Forceable,
					Outcome: Skipped, Message: access.Message,
				}
			}
		}
	}
	return append(results, access)
}

// skip returns the Skipped result of a check whose needs in lacks.
func skip(c Check, in *Input) (Result, bool) {
	switch {
	case c.Needs.Kube && in.Kube == nil:
		return Result{Outcome: Skipped, Message: in.NoKube}, true
	case c.Needs.Metrics && in.Metrics == nil:
		return Result{Outcome: Skipped, Message: "no metrics client"}, true
	}
	return Result{}, false
}

// document returns the document form of a result.
func document(r Result) apidoc.HealthResult {
	return apidoc.HealthResult{
		Name:     r.Name,
		Outcome:  apidoc.HealthOutcome(r.Outcome),
		Blocking: r.Blocking,
		Message:  r.Message,
		Details:  nonNil(r.Details),
		Findings: nonNil(r.Findings),
	}
}

// Documents returns the document form of every result.
func Documents(results []Result) []apidoc.HealthResult {
	out := make([]apidoc.HealthResult, len(results))
	for i, r := range results {
		out[i] = document(r)
	}
	return out
}

// Doc returns the health part of a describe document: the results and
// their Summary.
func Doc(results []Result) apidoc.Health {
	return apidoc.Health{Summary: apidoc.HealthOutcome(Summary(results)), Checks: Documents(results)}
}

// Summary returns the worst outcome of results, in the order Fail,
// Unreadable, Warn, Pass. A Skipped check does not count, and results in
// which no check ran are Skipped: what was not measured is not healthy.
func Summary(results []Result) Outcome {
	worst := Skipped
	for _, r := range results {
		if r.Outcome == Skipped {
			continue
		}
		if worst == Skipped || severity(r.Outcome) > severity(worst) {
			worst = r.Outcome
		}
	}
	return worst
}

// severity orders the outcomes for a summary. Skipped and Pass are 0.
func severity(o Outcome) int {
	switch o {
	case Warn:
		return 1
	case Unreadable:
		return 2
	case Fail:
		return 3
	}
	return 0
}

// Failures returns the failures of every result, in order, each once.
// The checks share their reads, so a read that failed is a failure of
// every check that needed it: one read, one failure.
func Failures(results []Result) []apidoc.Failure {
	var out []apidoc.Failure
	for _, r := range results {
		out = appendNew(out, r.Failures)
	}
	return out
}

// appendNew appends the failures that out does not hold yet.
func appendNew(out, failures []apidoc.Failure) []apidoc.Failure {
	for _, f := range failures {
		if !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

// nonNil returns s, or an empty list for nil: a document prints [] and
// never null.
func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// Locate says where each of failures happened, for the ones that do not
// say it yet: the cluster, and its region. A failure of the cluster itself
// names the cluster already, in its name. Run does this for the failures
// of its checks, and a caller does it for the failures that it adds beside
// them, so that every failure of one verification reads the same.
func Locate(failures []apidoc.Failure, cluster, region string) {
	for i := range failures {
		f := &failures[i]
		if f.Cluster == "" && f.Kind != apidoc.FailureCluster {
			f.Cluster = cluster
		}
		if f.Region == "" {
			f.Region = region
		}
	}
}
