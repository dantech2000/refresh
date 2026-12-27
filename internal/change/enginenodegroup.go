package change

import (
	"context"
	"fmt"

	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"

	"github.com/dantech2000/refresh/internal/apidoc"
)

// maxAttachRounds is how often a nodegroup step waits for an update that
// someone else started before it gives up.
const maxAttachRounds = 2

// runEngineNodegroup runs the step of one nodegroup inside an upgrade or
// a rollback. The first row that matches the fresh read of the nodegroup
// decides, and the
// version is judged before the status:
//
//  1. DELETING: blocked.
//  2. At the goal and ACTIVE, for a step that the plan would roll:
//     nothing is sent.
//  3. At the goal: the run waits while the nodegroup is changing, and
//     then verifies it with no baseline, because the roll began before
//     this run. A nodegroup that is not ACTIVE is a verification issue.
//     While it is UPDATING, the update in flight must be a roll to the
//     goal (see foreignRoll); any other update blocks the step under the
//     busy rule, and nothing is sent. A nodegroup that settles away from
//     the goal is not done: the next round decides again.
//  4. Below the goal and UPDATING: the run waits for that update and
//     reads again.
//  5. Otherwise the roll: a batch of one. The batch takes the baseline,
//     runs guardSubmit, sends the roll with the version of the plan,
//     waits, and verifies. guardSubmit reads the cluster again and runs
//     the health gate with this nodegroup as its target, compared with
//     the health that the consent covers. A nodegroup that is not ACTIVE
//     is refused by the gate, and by guardSubmit with --skip-health-check.
//
// The goal has a direction: see versionDone. reported says that the batch
// sent the events of the step.
func (r *runner) runEngineNodegroup(cp *ClusterPlan, ph Phase, s Step) (res StepResult, reported bool) {
	res = StepResult{Ref: s.Ref}
	name, resource := s.Ref.Name, s.Ref.Resource()
	clients, poll := r.d.AWS.Clients(cp.Region), r.d.AWS.PollClients(cp.Region)
	kind := r.req.kind()
	for round := 0; ; round++ {
		if err := r.readCtx.Err(); err != nil {
			return r.unsent(cp, res, err), false
		}
		fresh, err := describe(r.readCtx, clients, resource)
		if err != nil {
			return r.unsent(cp, res, err), false
		}
		atGoal := versionDone(kind, fresh.Version, s.To)
		switch {
		case apidoc.NodegroupStatus(fresh.Status) == apidoc.NodegroupStatusDeleting:
			res.Status = StepBlocked
			res.Failure = stepFailure(cp.Target, res, apidoc.ReasonBusy, "nodegroup "+name+" is DELETING; it was not changed")
			return res, false
		case atGoal && apidoc.NodegroupStatus(fresh.Status) == apidoc.NodegroupStatusActive && s.Action == Submit && !res.Attached:
			r.notice(fmt.Sprintf("nodegroup %s is at %s already; nothing was sent", name, fresh.Version))
			res.Status = StepSkipped
			return res, false
		case atGoal:
			out, done := r.settleAtGoal(cp, ph, s, res, fresh, round)
			if done {
				return out, false
			}
			res = out
			continue
		case apidoc.NodegroupStatus(fresh.Status) == apidoc.NodegroupStatusUpdating:
			if round >= maxAttachRounds {
				res = r.keepsChanging(cp, res)
				return res, false
			}
			r.notice(fmt.Sprintf("nodegroup %s is UPDATING already; waiting for that update", name))
			res.Attached, res.StartedAt = true, r.d.now()
			ctx, wait := r.waitBudget()
			r.read.pause()
			settled, err := waitSettled(ctx, poll, resource, nodegroupSettled, r.waitOptions(s, wait))
			if err != nil {
				return r.waitFailed(ctx, cp, res, err), false
			}
			r.newRead(r.common.Limits.Read)
			if !versionDone(kind, settled.Version, s.To) {
				// The roll that follows reads the cluster again: guardSubmit.
				r.notice(rollNotReached(name, s.To, settled))
			}
			continue
		}
		break
	}
	// The roll is this run's own request, with the force of the request:
	// the step may have been planned as an attachment.
	if s.Action != Submit {
		r.notice(fmt.Sprintf("nodegroup %s is not at %s and no update of it is running, so the run rolls it to %s itself; the plan would %s",
			name, s.To, s.To, map[Action]string{Attach: "wait for an update that was running", Verify: "only verify it"}[s.Action]))
	}
	s.Action, s.Force = Submit, ownedForce(r.req, StepNodegroup)
	batch := Phase{Ref: ph.Ref, Batch: true, Steps: []Step{s}}
	return r.runBatch(cp, batch)[0], true
}

// settleAtGoal runs the row of a nodegroup that is at the goal of its
// step: it waits while the nodegroup is changing, and then verifies it.
// While it is UPDATING, the update in flight must be a roll to the goal
// (see foreignRoll); any other update blocks the step under the busy
// rule, and nothing is sent. done is false when the nodegroup settled away
// from the goal: the caller reads it again and decides from that, and
// out carries what the step has so far.
func (r *runner) settleAtGoal(cp *ClusterPlan, ph Phase, s Step, res StepResult, fresh settledResource, round int) (out StepResult, done bool) {
	kind, name, resource := r.req.kind(), s.Ref.Name, s.Ref.Resource()
	if settled, _ := nodegroupSettled(fresh); settled {
		return r.verifySettled(r.readCtx, cp, ph, s, res, nil), true
	}
	if apidoc.NodegroupStatus(fresh.Status) == apidoc.NodegroupStatusUpdating {
		u, err := inFlightUpdate(r.readCtx, r.d.AWS.Clients(cp.Region), resource)
		if ended := r.readCtx.Err(); ended != nil {
			return r.unsent(cp, res, ended), true
		}
		if msg := foreignRoll(kind, name, s.To, u, err); msg != "" {
			res.Status, res.InFlight = StepBlocked, u.Type
			res.Failure = stepFailure(cp.Target, res, apidoc.ReasonBusy, msg+"; it was not changed. Run the command again once that finishes")
			return res, true
		}
	}
	if round >= maxAttachRounds {
		res = r.keepsChanging(cp, res)
		return res, true
	}
	r.notice(fmt.Sprintf("nodegroup %s is %s at %s; waiting for it to settle", name, fresh.Status, fresh.Version))
	res.Attached = true
	if res.StartedAt.IsZero() {
		res.StartedAt = r.d.now()
	}
	ctx, wait := r.waitBudget()
	r.read.pause()
	settled, err := waitSettled(ctx, r.d.AWS.PollClients(cp.Region), resource, nodegroupSettled, r.waitOptions(s, wait))
	if err != nil {
		return r.waitFailed(ctx, cp, res, err), true
	}
	if !versionDone(kind, settled.Version, s.To) {
		// Never done away from the goal: the step plans again from the
		// version that it settled at.
		r.newRead(r.common.Limits.Read)
		r.notice(rollNotReached(name, s.To, settled))
		return res, false
	}
	return r.verifySettled(ctx, cp, ph, s, res, wait), true
}

// verifySettled verifies a nodegroup that is at its goal and was not
// rolled by this run: the checks of a roll with no baseline, so only the
// status of the nodegroup is judged. wait is the wait budget, or nil when
// the step waited for nothing. With --skip-verify the step succeeds
// unchecked.
func (r *runner) verifySettled(ctx context.Context, cp *ClusterPlan, ph Phase, s Step, res StepResult, wait *budget) StepResult {
	res.Status, res.FinishedAt = StepSucceeded, r.d.now()
	if r.common.SkipVerify {
		return res
	}
	results := []StepResult{res}
	kube, _, noKube := kubeAccess(r.d, cp.snapshot)
	one := Phase{Ref: ph.Ref, Steps: []Step{s}}
	r.verifyRoll(ctx, cp, one, []int{0}, results, false, verifyAccess{kube: kube, noKube: noKube, wait: wait})
	return results[0]
}

// rollNotReached is the notice of an update of a nodegroup that someone
// else started, and that settled away from the goal of the step.
func rollNotReached(name, goal string, settled settledResource) string {
	return fmt.Sprintf("the update of nodegroup %s that was already running did not reach %s (it is %s at %s)", name, goal, settled.Status, orUnknown(settled.Version))
}

// submitEngineRoll starts the roll of one nodegroup to the version of an
// upgrade hop or of a rollback, after the baseline of the batch:
// guardSubmit, and then the request. guardSubmit reads the cluster again
// and decides whether the roll may start: the control plane, the health
// gate, and the nodegroup itself. sendRoll sends the request with the
// version and the force of the step.
func (r *runner) submitEngineRoll(cp *ClusterPlan, s Step) StepResult {
	res := StepResult{Ref: s.Ref}
	if out, ok := r.guardSubmit(cp, s, res); !ok {
		return out
	}
	return r.sendRoll(cp, res, s, s.To)
}

// foreignRoll returns why the update in flight on a nodegroup that is at
// the goal of its step and UPDATING is not the roll to that goal, and ""
// when it is. Only a version update whose target version meets the goal,
// by the direction of the run, is attached to: the tail of a roll of an
// earlier run. err is the error of the lookup of the update.
func foreignRoll(kind Kind, name, goal string, u inFlight, err error) string {
	switch {
	case err != nil:
		return fmt.Sprintf("nodegroup %s is UPDATING and its update could not be read (%v)", name, err)
	case u.ID == "":
		return fmt.Sprintf("nodegroup %s is UPDATING and EKS lists no update in progress for it", name)
	case u.Type != string(ekstypes.UpdateTypeVersionUpdate):
		return fmt.Sprintf("nodegroup %s is UPDATING with a %s (update %s), not rolling to %s", name, u.Type, u.ID, goal)
	case u.Version == "":
		return fmt.Sprintf("nodegroup %s is rolling with no target version (update %s), not to %s", name, u.ID, goal)
	case !versionDone(kind, u.Version, goal):
		return fmt.Sprintf("nodegroup %s is rolling to %s (update %s), not to %s", name, u.Version, u.ID, goal)
	}
	return ""
}

// keepsChanging fails the roll of a nodegroup that is still changing after
// maxAttachRounds waits for what someone else started.
func (r *runner) keepsChanging(cp *ClusterPlan, res StepResult) StepResult {
	res.Status, res.FinishedAt = StepFailed, r.d.now()
	res.Failure = stepFailure(cp.Target, res, apidoc.ReasonBusy, stepName(res.Ref)+" keeps changing; it was not rolled. Run the command again")
	return res
}
