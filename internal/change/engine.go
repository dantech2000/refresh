package change

import (
	"fmt"
	"slices"
	"strings"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/exitcode"
	"github.com/dantech2000/refresh/internal/fleet"
	"github.com/dantech2000/refresh/internal/health"
)

// runEngine runs the phases of an upgrade or a rollback, in plan order,
// and returns one result per step of the plan.
//
// The phases are a sequence. The first step that does not end clean ends
// the run: nothing more is read or sent, and every later step is
// NotAttempted. Clean means Succeeded or Skipped, with no verification
// issue and with a verification that could read. So a failed phase is a
// failed run, exit code 1, whatever the phases before it did.
//
// Each phase with work runs in this order:
//
//  1. The checkpoint hook. It runs before every phase, the first
//     included, so a stop there ends the run before its first submit.
//  2. With ConfirmPhases, the question of the phase, unless the start
//     question was about this phase.
//  3. One read of the whole cluster. It is always a new read: time
//     passed in the plan, at the question, and in the phases before.
//  4. The steps are derived again from that read. A phase in which no
//     step has work any more is skipped, and the busy rule does not run.
//  5. The busy rule, with the steps of the phase as the steps of the run.
//  6. The steps, one after another. Each has its gate, its own fresh read
//     of its target, its submit, its wait, and its check. Before each
//     step after the first: the checkpoint hook, and steps 3 and 5 again.
//
// A phase of the plan with no step that submits, attaches, or verifies is
// skipped at once, with no read.
func (r *runner) runEngine(cp *ClusterPlan) []StepResult {
	var out []StepResult
	halted := false
	for _, ph := range cp.Phases {
		results := make([]StepResult, len(ph.Steps))
		for i, s := range ph.Steps {
			results[i] = StepResult{Ref: s.Ref, Status: StepNotAttempted}
		}
		if !halted {
			halted = !r.runEnginePhase(cp, ph, results)
		} else {
			// A step that the plan gave no work was never going to be
			// attempted: it is Skipped, whatever ended the run.
			r.skipIdle(ph, results)
		}
		out = append(out, results...)
	}
	return out
}

// skipStep makes row i of results Skipped, and reports it.
func (r *runner) skipStep(results []StepResult, i int) {
	results[i].Status = StepSkipped
	r.reportStep(results[i])
}

// skipIdle skips the row of each step of the phase that the plan gave no
// work.
func (r *runner) skipIdle(ph Phase, results []StepResult) {
	for i, s := range ph.Steps {
		if !s.work() {
			r.skipStep(results, i)
		}
	}
}

// engineEnded reports whether the run can start nothing more: a question
// or a checkpoint stopped it, the user interrupted it, or the wait budget
// of the run passed. what names what would have come next.
func (r *runner) engineEnded(cp *ClusterPlan, what string) bool {
	switch {
	case r.stop != nil || r.interrupted:
		return true
	case r.recordInterrupt():
		return true
	}
	r.runWait.check()
	if r.ctx.Err() == nil && (r.runWaitCtx == nil || r.runWaitCtx.Err() == nil) {
		return false
	}
	f := apidoc.NewFailure(apidoc.FailureCluster, cp.Cluster, apidoc.ReasonTimeout, waitPassedBefore(what))
	f.Region = cp.Region
	r.addFailures([]apidoc.Failure{f})
	return true
}

// waitPassedBefore is the failure of a run whose wait budget passed
// before what.
func waitPassedBefore(what string) string {
	return "--wait-timeout passed before " + what + "; nothing more was started"
}

// runEnginePhase runs one phase and fills results, which has one
// NotAttempted row per step. It returns false when the run ends here.
//
// The plan has no Blocked step: a Blocked step comes with a blocker, and a
// plan with a blocker is refused before it runs (runner.next).
func (r *runner) runEnginePhase(cp *ClusterPlan, ph Phase, results []StepResult) bool {
	if !slices.ContainsFunc(ph.Steps, Step.work) {
		// Nothing to run or to attach to: skipped, with no read and no
		// busy rule.
		r.skipIdle(ph, results)
		r.emit(Event{Kind: PhaseEnded, Phase: ph.Ref, Skipped: true})
		return true
	}
	title := phaseTitle(ph)
	if r.engineEnded(cp, title) || !r.checkpoint(StepRef{Phase: ph.Ref}, title) || !r.confirmPhase(cp, &ph) {
		return false
	}
	r.emit(Event{Kind: PhaseStarted, Phase: ph.Ref})
	ok := r.runEngineSteps(cp, ph, results)
	if ok {
		// The steps that the phase did not have to run.
		for i := range results {
			if results[i].Status == StepNotAttempted {
				r.skipStep(results, i)
			}
		}
	}
	skipped := !slices.ContainsFunc(results, func(s StepResult) bool { return s.Status != StepSkipped && s.Status != StepNotAttempted })
	r.emit(Event{Kind: PhaseEnded, Phase: ph.Ref, Skipped: ok && skipped})
	return ok
}

// runEngineSteps runs the steps of a phase one after another, and returns
// false when the run ends in the phase.
func (r *runner) runEngineSteps(cp *ClusterPlan, ph Phase, results []StepResult) bool {
	first := true
	for i, planned := range ph.Steps {
		if !planned.work() {
			r.skipStep(results, i)
			continue
		}
		ref := planned.Ref
		if !first && (r.engineEnded(cp, stepName(ref)) || !r.checkpoint(ref, stepName(ref))) {
			return false
		}
		// Each step starts a read budget: its reads follow a wait.
		r.newRead(r.common.Limits.Read)
		res := StepResult{Ref: ref}
		snap, err := r.phaseRead(cp)
		if err != nil {
			results[i] = r.unsent(cp, res, err)
			r.reportStep(results[i])
			return false
		}
		steps := rederive(r.req.kind(), ph, snap)
		r.startStep(steps, i)
		if first && !slices.ContainsFunc(steps, Step.work) {
			// Everything of the phase was done since the plan.
			r.notice(nothingLeft(ph))
			return true
		}
		first = false
		if blocked, stop := r.phaseBusy(cp, res, snap, steps); stop {
			results[i] = blocked
			r.reportStep(results[i])
			return false
		}
		s := steps[i]
		if !s.work() {
			if s.Action == Skip {
				r.notice(noChangeLeft(s.Ref))
			}
			r.skipStep(results, i)
			continue
		}
		reported := false
		results[i], reported = r.runEngineStep(cp, ph, s, snap)
		if !reported {
			r.reportStep(results[i])
		}
		if !cleanStep(results[i]) || r.step.unverified || r.stop != nil || r.interrupted {
			return false
		}
	}
	return true
}

// nothingLeft is the notice of a phase whose steps were all done since
// the plan.
func nothingLeft(ph Phase) string {
	return capitalize(phaseTitle(ph)) + ": nothing is left to do"
}

// noChangeLeft is the notice of a step that the plan gave work and that
// needs none at its fresh read.
func noChangeLeft(ref StepRef) string {
	return stepName(ref) + " needs no change any more; nothing was sent"
}

// reportStep sends the result of a step to the event hook, and after it
// the check that the step held back: see stepEnded.
func (r *runner) reportStep(res StepResult) {
	r.stepEnded(res.Ref.Phase, &res)
}

// cleanStep reports whether a step ended in a way that lets the next
// step of a sequence run.
func cleanStep(res StepResult) bool {
	code, ok := stepCode(res)
	return ok && code == exitcode.OK && (res.Status == StepSucceeded || res.Status == StepSkipped)
}

// phaseRead reads the whole cluster for a phase or a step of an engine.
// Its snapshot goes to rederive, the busy rule, and the gate of the
// control plane, and none of them counts instances, so it reads no
// instance IDs.
func (r *runner) phaseRead(cp *ClusterPlan) (*fleet.Snapshot, error) {
	fetch := r.d.fetcher()
	return fetch.Fresh().Fetch(r.readCtx, r.d.AWS.Clients(cp.Region), cp.Cluster, engineNeed(false, false))
}

// phaseBusy applies the busy rule to the read of a phase, with the steps
// of the phase as the steps of the run. A cluster that someone else is
// changing blocks the step, and a read that is not complete blocks it
// too: nothing then shows that no change is running. It returns true
// with the result when the run must stop.
func (r *runner) phaseBusy(cp *ClusterPlan, res StepResult, snap *fleet.Snapshot, steps []Step) (StepResult, bool) {
	refuse, notices := busyRefusals(snap, r.req.kind(), steps)
	for _, n := range notices {
		// It is said once for the step.
		if !slices.Contains(r.step.busySaid, n) {
			r.step.busySaid = append(r.step.busySaid, n)
			r.notice(n)
		}
	}
	if len(refuse) == 0 {
		return res, false
	}
	reason := apidoc.ReasonBusy
	parts := make([]string, len(refuse))
	for i, b := range refuse {
		parts[i] = busyStepMessage(b, res.Ref)
		if b.Kind != BlockerBusy {
			reason = apidoc.ReasonUnknown
			r.addFailures(snap.Failures)
		}
	}
	res.Status = StepBlocked
	res.Failure = stepFailure(cp.Target, res, reason, strings.Join(parts, "; "))
	return res, true
}

// busyStepMessage is the message of a blocker of the busy rule for the
// step that it stopped: the step names itself where the plan says that
// nothing was started.
func busyStepMessage(b Blocker, ref StepRef) string {
	if b.cause == "" {
		return b.Message
	}
	return b.cause + "; " + stepName(ref) + " was not changed" + busyAgain
}

// rederive derives the steps of a phase again from a read of the cluster.
// The version that a step moves to is the one of the plan, and never
// changes here: what changes is whether the step still has work. Each kind
// of step has its own rows: see rederiveControlPlane, rederiveAddon, and
// rederiveNodegroup.
//
// The goal has a direction: an upgrade is done at the version of the step
// or above it, and a rollback at it or below it. A rollback never takes a
// newer version as done.
func rederive(kind Kind, ph Phase, snap *fleet.Snapshot) []Step {
	out := slices.Clone(ph.Steps)
	for i := range out {
		s := &out[i]
		if !s.work() {
			continue
		}
		switch s.Ref.Kind {
		case StepControlPlane:
			rederiveControlPlane(kind, s, snap)
		case StepAddon:
			rederiveAddon(kind, s, snap)
		case StepNodegroup:
			rederiveNodegroup(kind, s, snap)
		}
	}
	return out
}

// rederiveControlPlane is rederive for the step of the control plane: Skip
// at the goal, Attach while the cluster is UPDATING, and Submit otherwise.
func rederiveControlPlane(kind Kind, s *Step, snap *fleet.Snapshot) {
	switch {
	case snap.Have.Cluster == fleet.Collected && snap.Cluster.Status == apidoc.ClusterStatusActive && versionDone(kind, snap.Cluster.Version.String(), s.To):
		s.Action, s.Reason = Skip, AlreadyAtTarget
	case snap.Cluster.Status == apidoc.ClusterStatusUpdating:
		s.Action, s.Reason = Attach, InFlight
	default:
		s.Action = Submit
	}
}

// rederiveAddon is rederive for the step of an add-on: Skip when it is
// gone or at the goal, Attach while it is CREATING or UPDATING at any
// version, and Submit otherwise.
func rederiveAddon(kind Kind, s *Step, snap *fleet.Snapshot) {
	i := slices.IndexFunc(snap.Addons, func(a fleet.Addon) bool { return a.Name == s.Ref.Name })
	if i < 0 {
		// With an unread list the target may still exist. Keep the work
		// so phaseBusy reports the missing read.
		if snap.Have.Addons.Listed() {
			s.Action, s.Reason = Skip, NoChange
		}
		return
	}
	addon := snap.Addons[i]
	done, bad := addonDone(kind, s.Ref.Name, addon.Version, s.To)
	switch {
	case addon.State != fleet.Collected || addon.Status == apidoc.AddonStatusDeleting:
		// Keep the target for the busy rule.
	case addon.Status == apidoc.AddonStatusCreating || addon.Status == apidoc.AddonStatusUpdating:
		s.Action, s.Reason = Attach, InFlight
	case bad != nil:
		// A version that does not parse: the fresh read of the
		// step decides, and blocks it.
	case done && addon.Status == apidoc.AddonStatusActive && fleet.CompareAddonVersions(addon.Version, s.To) == 0:
		s.Action, s.Reason = Skip, AlreadyAtTarget
	default:
		s.Action = Submit
	}
}

// rederiveNodegroup is rederive for the step of a nodegroup: Skip when it
// is gone, or at the goal and ACTIVE. Verify at the goal and not ACTIVE,
// and at the goal for a step that the plan would attach to or verify: its
// roll ended since the plan, and no run verified it. Attach below the goal
// while UPDATING, and Submit otherwise: a nodegroup that is CREATING below
// the goal is not attached to, and its gate refuses it.
func rederiveNodegroup(kind Kind, s *Step, snap *fleet.Snapshot) {
	i := slices.IndexFunc(snap.Nodegroups, func(n fleet.Nodegroup) bool { return n.Name == s.Ref.Name })
	if i < 0 {
		// With an unread list the target may still exist. Keep the work
		// so phaseBusy reports the missing read.
		if snap.Have.Nodegroups.Listed() {
			s.Action, s.Reason = Skip, NoChange
		}
		return
	}
	nodegroup := snap.Nodegroups[i]
	atGoal := versionDone(kind, nodegroup.Version.String(), s.To)
	switch {
	case nodegroup.State != fleet.Collected:
	case atGoal && unsettled(nodegroup):
		s.Action, s.Reason = Verify, Unsettled
	case atGoal && (s.Action == Attach || s.Action == Verify):
		// The roll that the plan would wait for ended since the
		// plan. Nobody verified it: this run does.
		s.Action, s.Reason = Verify, Unsettled
	case atGoal:
		s.Action, s.Reason = Skip, AlreadyAtTarget
	case nodegroup.Status == apidoc.NodegroupStatusUpdating:
		s.Action, s.Reason = Attach, InFlight
	default:
		s.Action = Submit
	}
}

// runEngineStep runs one step with work. reported says that the step
// sent its own last StepChanged event.
func (r *runner) runEngineStep(cp *ClusterPlan, ph Phase, s Step, snap *fleet.Snapshot) (res StepResult, reported bool) {
	switch s.Ref.Kind {
	case StepControlPlane:
		return r.runControlPlane(cp, s, snap, ph.Steps[0].Action), false
	case StepAddon:
		return r.runEngineAddon(cp, s), false
	case StepNodegroup:
		return r.runEngineNodegroup(cp, ph, s)
	}
	res = StepResult{Ref: s.Ref, Status: StepFailed}
	res.Failure = stepFailure(cp.Target, res, apidoc.ReasonUnknown, "this build cannot run a "+string(s.Ref.Kind)+" step")
	return res, false
}

// confirmPhase asks the question of a phase of an upgrade with
// ConfirmPhases, and reports whether the run may go on. --yes answers it.
// The question comes before any request of the phase. Only steps named in
// it can run. Each step reads again, and guardSubmit reads
// once more right before each request.
// The phase that the start question named is confirmed already. A no ends
// the run as Declined: nothing of the phase was read or sent.
func (r *runner) confirmPhase(cp *ClusterPlan, phase *Phase) bool {
	ph := *phase
	up, ok := r.req.(UpgradeRequest)
	if !ok || !up.ConfirmPhases || r.common.Policy.Yes {
		return true
	}
	if r.confirmedPhase != nil && *r.confirmedPhase == ph.Ref {
		return true
	}
	// The question names what the phase does now, and not what the plan
	// said: the steps are derived again from a read of the cluster. A
	// phase with nothing left asks nothing. When the read fails, the
	// question is the one of the plan: consent still comes first.
	r.newRead(r.common.Limits.Read)
	if snap, err := r.phaseRead(cp); err == nil {
		ph.Steps = rederive(r.req.kind(), ph, snap)
		// A later read may show work again. Never submit for a target
		// omitted from the question. Preserve the original plan and
		// the verification obligations of the steps still in scope.
		phase.Steps = slices.Clone(phase.Steps)
		for i, s := range ph.Steps {
			if !s.work() || s.Ref.Kind == StepControlPlane {
				phase.Steps[i] = s
			}
		}
		if !slices.ContainsFunc(ph.Steps, Step.work) {
			r.notice(nothingLeft(ph))
			return true
		}
	}
	if r.engineEnded(cp, phaseTitle(ph)) {
		return false
	}
	q := Question{Kind: ConfirmPhase, Step: StepRef{Phase: ph.Ref}, Text: phaseText(cp, ph) + "?"}
	if r.hooks.Ask == nil {
		r.stop = &stop{status: Failed, err: phaseUnanswered(ph)}
		return false
	}
	switch a, _ := r.askDuringRun(q); a {
	case askInterrupted:
		r.endAtHook("the question about " + phaseTitle(ph))
		return false
	case askFailed:
		return false
	case answeredNo:
		// The message names the phase that was declined.
		r.stop.err = phaseDeclined(ph)
		return false
	case answeredYes:
	}
	return true
}

// phaseUnanswered is the error of a run that stopped before a phase whose
// question nobody can answer.
func phaseUnanswered(ph Phase) error {
	return fmt.Errorf("%s needs an answer and nobody can be asked; pass --yes. Nothing more was changed", phaseTitle(ph))
}

// phaseDeclined is the error of a run that stopped because the question
// of a phase was answered no.
func phaseDeclined(ph Phase) error {
	return fmt.Errorf("declined before %s; nothing more was changed", phaseTitle(ph))
}

// workNames returns the names of the steps with work.
func workNames(steps []Step) []string {
	var out []string
	for _, s := range steps {
		if s.work() {
			out = append(out, s.Ref.Name)
		}
	}
	return out
}

// phaseTitle names a phase in a message: "the control plane to 1.33".
func phaseTitle(ph Phase) string {
	to := ""
	if !ph.Ref.Hop.IsZero() {
		to = " to " + ph.Ref.Hop.String()
	}
	switch ph.Ref.Kind {
	case PhaseControlPlane:
		for _, s := range ph.Steps {
			to = " to " + s.To
		}
		return "the control plane" + to
	case PhaseAddonsBefore:
		return "the add-ons that " + ph.Ref.Hop.String() + " needs before the nodegroup rolls"
	case PhaseNodegroups:
		for _, s := range ph.Steps {
			to = " to " + s.To
		}
		return "the nodegroup rolls" + to
	}
	if ph.Ref.Hop.IsZero() {
		return "the add-on downgrades"
	}
	return "the add-on updates for " + ph.Ref.Hop.String()
}

// phaseText is the question before one phase of an upgrade, without its
// question mark: the first question of a run adds the gate warnings.
func phaseText(cp *ClusterPlan, ph Phase) string {
	names := workNames(ph.Steps)
	list := strings.Join(names, ", ")
	switch ph.Ref.Kind {
	case PhaseControlPlane:
		// The phase has one step.
		if s := ph.Steps[0]; s.Action == Attach {
			return fmt.Sprintf("Wait for the running update of %s and check whether the control plane reaches %s", cp.Cluster, s.To)
		}
		return fmt.Sprintf("Upgrade the control plane of %s from %s to %s", cp.Cluster, ph.Steps[0].From, ph.Steps[0].To)
	case PhaseAddonsBefore:
		return fmt.Sprintf("Update %d add-on(s) of %s that Kubernetes %s cannot run as they are (%s)", len(names), cp.Cluster, ph.Ref.Hop, list)
	case PhaseNodegroups:
		return fmt.Sprintf("Roll %d nodegroup(s) of %s to Kubernetes %s (%s)", len(names), cp.Cluster, ph.Ref.Hop, list)
	}
	return fmt.Sprintf("Update %d add-on(s) of %s for Kubernetes %s (%s)", len(names), cp.Cluster, ph.Ref.Hop, list)
}

// engineQuestion is the question before the first change of an upgrade
// or a rollback, for a plan that nobody confirmed yet.
//
// A rollback asks once, with the whole order in the question. An upgrade
// with ConfirmPhases asks about its first phase with work, and each later
// phase asks for itself. When the gate has warnings, the question names
// them, and a yes accepts them.
func (r *runner) engineQuestion(p *Plan) *Question {
	cp := &p.Clusters[0]
	q := &Question{Kind: ConfirmStart}
	var text string
	up, _ := r.req.(UpgradeRequest)
	switch {
	case p.Kind == ClusterRollback:
		text = sequenceText("Roll back", cp)
	case up.ConfirmPhases:
		for _, ph := range cp.Phases {
			if slices.ContainsFunc(ph.Steps, Step.work) {
				q.Kind, q.Step = ConfirmPhase, StepRef{Phase: ph.Ref}
				text = phaseText(cp, ph)
				break
			}
		}
	default:
		text = sequenceText("Upgrade", cp)
	}
	if v := cp.Gate; v.Decision == health.Ask {
		q.Reasons = reasonStrings(v.Reasons)
		if q.Kind == ConfirmStart {
			q.Kind = GateWarnings
		}
		text += despiteWarnings(q.Reasons)
	}
	q.Text = text + "?"
	return q
}

// sequenceText is the start of the question of a whole upgrade or
// rollback: the verb, the cluster, the versions, and the phases in run
// order.
func sequenceText(verb string, cp *ClusterPlan) string {
	return verb + " " + cp.Cluster + " from " + cp.From.String() + " to " + cp.To.String() + ": " + strings.Join(orderOf(cp), ", then ")
}

// orderOf lists the phases of a plan that have work, in run order, for a
// question: "2 nodegroup roll(s) to 1.32 (ng-a, ng-b)".
func orderOf(cp *ClusterPlan) []string {
	var out []string
	for _, ph := range cp.Phases {
		names := workNames(ph.Steps)
		if len(names) == 0 {
			continue
		}
		switch ph.Ref.Kind {
		case PhaseControlPlane:
			out = append(out, phaseTitle(ph))
		case PhaseNodegroups:
			out = append(out, fmt.Sprintf("%d nodegroup roll(s)%s (%s)", len(names), hopWords(ph), strings.Join(names, ", ")))
		default:
			out = append(out, fmt.Sprintf("%d add-on update(s)%s (%s)", len(names), hopWords(ph), strings.Join(names, ", ")))
		}
	}
	return out
}

func hopWords(ph Phase) string {
	if ph.Ref.Hop.IsZero() {
		return ""
	}
	return " for " + ph.Ref.Hop.String()
}

// resumeHint is the end of the message of an upgrade or a rollback that
// stopped part way: the phases that completed, and the command that goes
// on from there. A run derives its plan from live state, so the same
// command resumes it. It is "" for every other run.
func (r *runner) resumeHint(res Result) string {
	if res.Plan == nil || independent(res.Plan.Kind) || len(res.Clusters) != 1 {
		return ""
	}
	statuses := map[StepRef]StepStatus{}
	for _, s := range res.Clusters[0].Steps {
		if cleanStep(s) {
			statuses[s.Ref] = s.Status
		}
	}
	var done []string
	left := false
	for _, ph := range res.Plan.Clusters[0].Phases {
		worked, complete := false, true
		for _, s := range ph.Steps {
			switch statuses[s.Ref] {
			case StepSucceeded:
				worked = true
			case StepSkipped:
			default:
				complete = false
			}
		}
		if worked && complete {
			done = append(done, phaseTitle(ph))
		}
		left = left || !complete
	}
	if !left {
		return ""
	}
	completed := "no phase completed"
	if len(done) > 0 {
		completed = "completed: " + strings.Join(done, ", ")
	}
	return completed + "; to go on from the live state of the cluster, run: " + Command(r.d.FollowUp, r.req)
}

// clusterSettled is the done function of a wait for a control plane:
// ACTIVE is done, and a cluster that is FAILED or DELETING never becomes
// ACTIVE.
func clusterSettled(s settledResource) (bool, error) {
	switch apidoc.ClusterStatus(s.Status) {
	case apidoc.ClusterStatusActive:
		return true, nil
	case apidoc.ClusterStatusFailed, apidoc.ClusterStatusDeleting:
		return false, fmt.Errorf("the cluster is %s; it will not become ACTIVE", s.Status)
	}
	return false, nil
}

// nodegroupSettled is the done function of a wait for a nodegroup that is
// changing: any status but UPDATING and CREATING ends it, and the caller
// judges the version first and the status second.
func nodegroupSettled(s settledResource) (bool, error) {
	status := apidoc.NodegroupStatus(s.Status)
	return status != apidoc.NodegroupStatusUpdating && status != apidoc.NodegroupStatusCreating, nil
}
