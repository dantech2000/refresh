package change

import (
	"context"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eks"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/awsx"
	"github.com/dantech2000/refresh/internal/fleet"
	"github.com/dantech2000/refresh/internal/health"
)

// addonCheck is the name of the check that confirms an add-on after its
// update. The result of one add-on is named addonCheck/<add-on>: a run
// of several add-ons has one result for each, and a name must tell them
// apart, as the FIELD of a plain row does.
const addonCheck = "AddonHealth"

// runAddonStep runs the step of one add-on: for a Submit step a read of
// the cluster when a step before it waited, a fresh read of the add-on,
// and the request; then the wait, and the confirmation. An add-on that is
// already changing is not touched, unless it is changing to the version
// of the step: the run then waits for that update and sends none.
func (r *runner) runAddonStep(cp *ClusterPlan, s Step) StepResult {
	res := StepResult{Ref: s.Ref}
	resource := s.Ref.Resource()
	clients := r.d.AWS.Clients(cp.Region)
	if s.Action == Submit {
		// The steps before this one waited, so the read of the plan is old.
		if r.waited {
			if out, ok := r.recheck(cp, res, r.remainingAddons); !ok {
				return out
			}
		}
		out, d, ok := r.freshAddon(cp, res, s, clients, resource)
		if !ok {
			return out
		}
		s.Action, s.To = d.Action, d.To
	}
	res.Attached = s.Action == Attach
	if s.Action == Submit {
		// A run that ended sends nothing: the step was not attempted.
		if err := r.readCtx.Err(); err != nil {
			return r.unsent(cp, res, err)
		}
		res.StartedAt = r.d.now()
		id, err := submitAddon(r.readCtx, clients, resource, s.To)
		var ok bool
		if res, ok = r.submitted(cp, res, id, err); !ok {
			return res
		}
		// Without a wait, this is the result of the step, and the phase
		// reports it.
		if !r.common.NoWait {
			r.emit(Event{Kind: StepChanged, Phase: s.Ref.Phase, Step: s.Ref, Result: &res})
		}
	}
	if res.Attached {
		res.StartedAt = r.d.now()
	}
	// The read budget stops here: the wait has its own.
	r.read.pause()
	if r.common.NoWait {
		if res.Attached {
			res.Status = StepInProgress
		}
		return res
	}
	ctx, wait := r.waitBudget()
	defer wait.stop()
	poll := r.d.AWS.PollClients(cp.Region)
	if res.Attached {
		settled, err := waitSettled(ctx, poll, resource, addonSettled, r.waitOptions(s, wait))
		if err == nil && fleet.CompareAddonVersions(settled.Version, s.To) != 0 {
			err = fmt.Errorf("add-on %s settled at %s, not %s", s.Ref.Name, settled.Version, s.To)
		}
		if err != nil {
			return r.waitFailed(ctx, cp, res, err)
		}
		return r.confirmAddon(cp, res, s, settled, nil)
	}
	if err := waitUpdate(ctx, poll, resource, res.UpdateID, r.waitOptions(s, wait)); err != nil {
		return r.waitFailed(ctx, cp, res, err)
	}
	settled, err := describe(ctx, clients, resource)
	return r.confirmAddon(cp, res, s, settled, err)
}

// freshAddon is the fresh read of an add-on before its submit: after the
// gate, and after the waits of the steps before this one. It runs the
// step table on what it reads, and then the policy of the run on the
// health that it reads: an add-on that was ACTIVE in the plan and is
// DEGRADED now is a warning that nobody accepted. See regate.
//
// An add-on that still needs a request, at a version other than the one
// that the plan read, fails the step and nothing is sent, as a roll and a
// scale do: the person accepted a change from the version of the plan,
// and the same request from another version can be a downgrade.
//
// After a person accepted such a warning it reads again, as Run does
// after every answer. It asks at most maxQuestions times: a read after
// that which is worse again fails the step, with no question. It returns false when the step ends here, with its
// result. Otherwise the decision is Submit or Attach.
func (r *runner) freshAddon(cp *ClusterPlan, res StepResult, s Step, clients *awsx.Clients, resource Resource) (StepResult, addonDecision, bool) {
	name := res.Ref.Name
	for asked := 0; ; asked++ {
		fresh, err := describe(r.readCtx, clients, resource)
		if err != nil {
			return r.unsent(cp, res, err), addonDecision{}, false
		}
		d := decideAddon(fleet.Addon{Name: name, Version: fresh.Version, Status: apidoc.AddonStatus(fresh.Status)}, cp.addonTargets[name], "")
		switch {
		case d.Action == Skip && d.Reason == InFlight:
			return r.busyTarget(cp, res, clients, resource, fresh), d, false
		case d.Action == Skip:
			r.notice(fmt.Sprintf("add-on %s is %s at %s now; nothing was sent", name, fresh.Status, fresh.Version))
			res.Status = StepSkipped
			return res, d, false
		case d.Action == Attach:
			r.notice(fmt.Sprintf("add-on %s is already %s to %s; waiting for that update", name, fresh.Status, d.To))
			return res, d, true
		case d.Action != Submit:
			// The plan recorded no target that this read can be held to.
			res.Status, res.FinishedAt = StepFailed, r.d.now()
			res.Failure = stepFailure(cp.Target, res, apidoc.ReasonUnknown,
				fmt.Sprintf("add-on %s cannot be updated from what was read now (%s at %s); nothing was sent. Run the command again", name, fresh.Status, fresh.Version))
			return res, d, false
		case fleet.CompareAddonVersions(fresh.Version, s.From) != 0:
			res.Status, res.FinishedAt = StepFailed, r.d.now()
			res.Failure = stepFailure(cp.Target, res, apidoc.ReasonUnknown,
				fmt.Sprintf("add-on %s changed to %s since the plan, which read %s; nothing was sent. Run the command again", name, orUnknown(fresh.Version), orUnknown(s.From)))
			return res, d, false
		case r.common.Policy.Skip:
			return res, d, true
		}
		// The budget of questions is checked before one is asked, as
		// prepare does: a person is not asked for an answer that the step
		// then throws away.
		out, action := r.regate(cp, res, r.freshAddonHealth(cp, name, fresh), asked < maxQuestions)
		switch action {
		case gateStop:
			return out, d, false
		case gateProceed:
			return res, d, true
		case gateReadAgain:
		}
		// While the prompt was open another change could have started
		// elsewhere on the cluster. Reapply the busy rule before retrying.
		if out, ok := r.recheck(cp, res, r.remainingAddons); !ok {
			return out, d, false
		}
	}
}

// submitAddon sends UpdateAddon with the version and nothing else. The
// SDK sets the client request token once, in the input, so the retries of
// the call carry one token and start one update.
func submitAddon(ctx context.Context, c *awsx.Clients, r Resource, version string) (updateID string, err error) {
	out, err := c.EKS.UpdateAddon(ctx, &eks.UpdateAddonInput{
		ClusterName:  aws.String(r.Cluster),
		AddonName:    aws.String(r.Name),
		AddonVersion: aws.String(version),
	})
	if err != nil {
		return "", err
	}
	return updateIDOf(out.Update), nil
}

// addonSettled is the done function of a wait for an add-on that is
// already changing: ACTIVE is done, and a failed status is an error.
func addonSettled(s settledResource) (bool, error) {
	switch apidoc.AddonStatus(s.Status) {
	case apidoc.AddonStatusActive:
		return true, nil
	case apidoc.AddonStatusDegraded, apidoc.AddonStatusCreateFailed,
		apidoc.AddonStatusUpdateFailed, apidoc.AddonStatusDeleteFailed:
		return false, fmt.Errorf("the add-on update failed: status %s", s.Status)
	}
	return false, nil
}

// confirmAddon judges the add-on after a wait that succeeded. got is the
// add-on as it is now, and err the error of its read.
//
//   - The read failed: the step succeeded, and the failure makes the run
//     incomplete.
//   - The version is not the target: the step failed.
//   - The add-on is not ACTIVE, or has a health issue: the step
//     succeeded with an issue, which is exit code 5.
func (r *runner) confirmAddon(cp *ClusterPlan, res StepResult, s Step, got settledResource, err error) StepResult {
	name := s.Ref.Name
	res.Status, res.FinishedAt = StepSucceeded, r.d.now()
	r.recordInterrupt()
	row := addonCheck + "/" + name
	if hop := s.Ref.Phase.Hop; !hop.IsZero() {
		// An upgrade over several hops updates an add-on once for each.
		row += "@" + hop.String()
	}
	check := health.Result{Name: row, Outcome: health.Pass, Message: fmt.Sprintf("%s is %s at %s", name, got.Status, got.Version)}
	switch {
	case err != nil:
		f := fleet.FailureFromError(apidoc.FailureAddon, name, err)
		f.Cluster, f.Region, f.UpdateID = cp.Cluster, cp.Region, res.UpdateID
		f.Error = "the update of add-on " + name + " succeeded, and the add-on could not be read after it: " + f.Error
		r.failures = append(r.failures, f)
		r.step.unverified = true
		check.Outcome, check.Message = health.Unreadable, "could not read "+name+" after its update"
	case fleet.CompareAddonVersions(got.Version, s.To) != 0:
		res.Status = StepFailed
		res.Failure = stepFailure(cp.Target, res, apidoc.ReasonUpdateFailed,
			fmt.Sprintf("update %s of add-on %s reported Successful, but the add-on is at %s, not %s", res.UpdateID, name, got.Version, s.To))
		check.Outcome, check.Message = health.Fail, fmt.Sprintf("%s is at %s, not %s", name, got.Version, s.To)
	case apidoc.AddonStatus(got.Status) != apidoc.AddonStatusActive:
		res.VerifyIssue = fmt.Sprintf("add-on %s ended in status %s (expected ACTIVE)", name, got.Status)
	case len(got.Issues) > 0:
		issues := make([]string, len(got.Issues))
		for i, issue := range got.Issues {
			issues[i] = issue.Code + ": " + issue.Message
		}
		res.VerifyIssue = fmt.Sprintf("add-on %s is ACTIVE but has %d health issue(s): %s", name, len(got.Issues), strings.Join(issues, "; "))
	}
	if res.VerifyIssue != "" {
		check.Outcome, check.Message, check.Findings = health.Fail, res.VerifyIssue, []string{name}
	}
	r.verification = append(r.verification, check)
	// The check is reported after the result of its step: see stepEnded.
	r.step.after = append(r.step.after, Event{Kind: VerifyReport, Phase: s.Ref.Phase, Step: s.Ref, Checks: []health.Result{check}})
	return res
}
