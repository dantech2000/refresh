package change

import (
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/awsx"
	"github.com/dantech2000/refresh/internal/fleet"
)

// runControlPlane runs the control-plane step of an upgrade hop or of a
// rollback. snap is the read of the phase.
//
//  1. A fresh read of the cluster.
//  2. At the goal: nothing is sent.
//  3. UPDATING: the gate of the phase, on the read of the phase (see
//     controlPlaneGate), and then the run attaches to the update in
//     flight and waits for it. At the goal after it, the step is done.
//     Otherwise a notice says that the update did not reach the goal, and
//     the step goes on to send its own.
//  4. guardSubmit: a new read of the cluster, the busy rule, the version
//     that the request starts from, and the gate of the phase. An upgrade
//     never sends a version below the live one.
//  5. The request: the version of the step, the force of the request,
//     and for a rollback the timeout of the request.
//  6. The wait for the update, the wait for ACTIVE, and the version by
//     direction.
func (r *runner) runControlPlane(cp *ClusterPlan, s Step, snap *fleet.Snapshot, approved Action) StepResult {
	res := StepResult{Ref: s.Ref}
	kind := r.req.kind()
	clients, poll := r.d.AWS.Clients(cp.Region), r.d.AWS.PollClients(cp.Region)
	resource := s.Ref.Resource()
	if err := r.readCtx.Err(); err != nil {
		return r.unsent(cp, res, err)
	}
	fresh, err := describe(r.readCtx, clients, resource)
	if err != nil {
		return r.unsent(cp, res, err)
	}
	if versionDone(kind, fresh.Version, s.To) && apidoc.ClusterStatus(fresh.Status) == apidoc.ClusterStatusActive {
		r.notice(fmt.Sprintf("the control plane of %s is at %s already; nothing was sent", cp.Cluster, fresh.Version))
		res.Status = StepSkipped
		return res
	}
	if apidoc.ClusterStatus(fresh.Status) == apidoc.ClusterStatusUpdating {
		// The gate of the phase decides whether the run waits for an
		// update that it did not start.
		insights, _ := r.gateInsights(cp, s, snap)
		if out, ok := r.controlPlaneGate(cp, res, s, snap, insights); !ok {
			return out
		}
		out, done := r.attachControlPlane(cp, res, s, clients, poll)
		if done {
			return out
		}
		res = out
		// From here the step is its own request, which has not started.
		res.Attached, res.StartedAt = false, time.Time{}
	}
	// Consent to wait does not authorize a new request, even when the
	// attachment ended between the question and the first fresh read.
	if approved == Attach && !r.common.Policy.Yes {
		q := Question{Kind: PlanChanged, Step: s.Ref, Text: fmt.Sprintf("The existing update did not reach %s. Start a new control-plane update of %s to %s?", s.To, cp.Cluster, s.To)}
		if r.hooks.Ask == nil {
			return r.blockStep(cp, res, StepBlocked, apidoc.ReasonUnknown, unanswered(q.Kind))
		}
		a, _ := r.askDuringRun(q)
		if a != answeredYes {
			if a == askInterrupted {
				r.endAtHook("the question about " + stepName(s.Ref))
			}
			res.Status = StepNotAttempted
			return res
		}
	}
	// The request of the run, with the force of the request.
	s.Force = ownedForce(r.req, StepControlPlane)
	if out, ok := r.guardSubmit(cp, s, res); !ok {
		return out
	}
	res.StartedAt = r.d.now()
	id, err := r.submitControlPlane(clients, cp.Target, s)
	res, ok := r.submitted(cp, res, id, err)
	if !ok {
		return res
	}
	r.reportStep(res)
	ctx, wait := r.waitBudget()
	r.read.pause()
	if err := waitUpdate(ctx, poll, resource, id, r.waitOptions(s, wait)); err != nil {
		return r.waitFailed(ctx, cp, res, err)
	}
	settled, err := waitSettled(ctx, poll, resource, clusterSettled, r.waitOptions(s, wait))
	switch {
	case err != nil:
		return r.waitFailed(ctx, cp, res, err)
	case !versionDone(kind, settled.Version, s.To):
		res.Status, res.FinishedAt = StepFailed, r.d.now()
		res.Failure = stepFailure(cp.Target, res, apidoc.ReasonUpdateFailed,
			fmt.Sprintf("update %s reported Successful, but the control plane of %s reports version %s, not %s", id, cp.Cluster, orUnknown(settled.Version), s.To))
		return res
	}
	res.Status, res.FinishedAt = StepSucceeded, r.d.now()
	return res
}

// controlPlaneGate is the gate of a control-plane phase, on the read of
// the phase. It returns false with the Blocked result when the control
// plane must not move.
//
// An upgrade judges the readiness of the hop again, live: the plan judged
// a later hop from versions that it only predicted. readinessForHop applies
// the kubelet skew rule of the planner, and after it the insights, which
// a real run refreshed before the gate (gateInsights). A hop that the
// skew blocks sends no insights refresh. The step is sent only from the
// minor version before its goal, so the rule blocks a nodegroup three or
// more minor versions behind the live control plane, as
// health.VersionSkew does.
//
// A rollback checks that no managed nodegroup is above its target.
func (r *runner) controlPlaneGate(cp *ClusterPlan, res StepResult, s Step, snap *fleet.Snapshot, insights func(fleet.Version) insightsRead) (StepResult, bool) {
	var blockers []Blocker
	switch req := r.req.(type) {
	case UpgradeRequest:
		hop, err := fleet.ParseVersion(s.To)
		if err != nil || atLeast(snap.Cluster.Version, hop) {
			// The control plane is at the hop: the fresh read decides.
			return res, true
		}
		ready := readinessForHop(snap, hop, req.SkipInsights, insights)
		if err := r.readCtx.Err(); err != nil {
			return r.unsent(cp, res, err), false
		}
		for _, n := range ready.Notices {
			r.notice(n)
		}
		r.addFailures(ready.Failures)
		if ready.Blocker != nil {
			blockers = append(blockers, *ready.Blocker)
		}
	case RollbackRequest:
		blockers = rollbackControlPlaneBlockers(snap, cp.To)
		if len(blockers) > 0 {
			r.addFailures(snap.Failures)
		}
	}
	if len(blockers) == 0 {
		return res, true
	}
	res.Status = StepBlocked
	res.Failure = stepFailure(cp.Target, res, apidoc.ReasonUnknown, blockerMessages(blockers)+"; the control plane of "+cp.Cluster+" was not changed")
	return res, false
}

// attachControlPlane waits for the update of the control plane that is
// running already. It looks the update up, so that it can follow it by
// its ID and say how it ended. An update that EKS does not list yet is
// followed by the status of the cluster alone.
//
// done says that the step ends here, with out as its result: the update
// reached the goal, or the wait did not end in a state that the run can
// go on from. Otherwise the cluster is ACTIVE after the update and not at
// the goal, and a notice has said so: the caller sends its own update,
// after guardSubmit. An update that ended Failed or Cancelled gets its own notice
// first, with its ID.
func (r *runner) attachControlPlane(cp *ClusterPlan, res StepResult, s Step, clients *awsx.Clients, poll awsx.PollClients) (out StepResult, done bool) {
	resource := s.Ref.Resource()
	u, err := inFlightUpdate(r.readCtx, clients, resource)
	if err != nil && r.readCtx.Err() != nil {
		return r.unsent(cp, res, err), true
	}
	res.Attached, res.StartedAt = true, r.d.now()
	if err == nil {
		res.UpdateID = u.ID
	}
	r.notice(fmt.Sprintf("cluster %s is UPDATING already; waiting for that update", cp.Cluster))
	ctx, wait := r.waitBudget()
	r.read.pause()
	if res.UpdateID != "" {
		err := waitUpdate(ctx, poll, resource, res.UpdateID, r.waitOptions(s, wait))
		var ended *UpdateError
		switch {
		case errors.As(err, &ended):
			r.notice(fmt.Sprintf("the control-plane update %s that was already running %s", res.UpdateID, ended.Outcome()))
		case err != nil:
			return r.waitFailed(ctx, cp, res, err), true
		}
	}
	settled, err := waitSettled(ctx, poll, resource, clusterSettled, r.waitOptions(s, wait))
	if err != nil {
		return r.waitFailed(ctx, cp, res, err), true
	}
	if versionDone(r.req.kind(), settled.Version, s.To) {
		res.Status, res.FinishedAt = StepSucceeded, r.d.now()
		return res, true
	}
	msg := fmt.Sprintf("the control-plane update that was already running did not reach %s (the cluster is %s at %s)", s.To, settled.Status, orUnknown(settled.Version))
	if r.common.Policy.Yes {
		msg += "; starting a new one"
	}
	r.notice(msg)
	// The step now sends its own request, under a new read budget.
	r.newRead(r.common.Limits.Read)
	res.UpdateID = ""
	return res, false
}

// submitControlPlane sends UpdateClusterVersion with the fields of the
// plan and nothing else: the version of the step, force when the step has
// it, which only a rollback with --skip-insights-check does, and the
// rollback timeout of a rollback request. The SDK sets the client request
// token once, so the retries of the call start one update.
func (r *runner) submitControlPlane(clients *awsx.Clients, t Target, s Step) (updateID string, err error) {
	in := &eks.UpdateClusterVersionInput{Name: aws.String(t.Cluster), Version: aws.String(s.To), Force: s.Force}
	if req, ok := r.req.(RollbackRequest); ok && req.RollbackTimeout > 0 {
		in.RollbackConfig = &ekstypes.RollbackConfig{TimeoutMinutes: aws.Int32(rollbackMinutes(req))}
	}
	out, err := clients.EKS.UpdateClusterVersion(r.readCtx, in)
	if err != nil {
		return "", err
	}
	return updateIDOf(out.Update), nil
}
