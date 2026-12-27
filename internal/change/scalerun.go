package change

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/awsx"
)

// runScaleStep runs the step of a scale: a fresh read of the nodegroup,
// the request, the wait for the update, and the wait for the nodegroup to
// hold the new sizes. Nothing is sent when the fresh read shows a
// nodegroup that is already changing (Busy), one that is not ACTIVE
// (Blocked), one whose sizes EKS did not return (Failed, as a read that
// failed), or one whose sizes are not the ones of the plan any more
// (Failed): the gate ran for another direction.
func (r *runner) runScaleStep(cp *ClusterPlan, s Step) StepResult {
	res := StepResult{Ref: s.Ref}
	resource := s.Ref.Resource()
	clients := r.d.AWS.Clients(cp.Region)
	req, _ := r.req.(ScaleRequest)
	// The read is fresh: after the gate.
	fresh, err := describe(r.readCtx, clients, resource)
	original, planned := cp.Nodegroup(s.Ref.Name)
	switch {
	case err != nil:
		return r.unsent(cp, res, err)
	case planned && !original.CreatedAt.Equal(fresh.CreatedAt):
		return r.blockStep(cp, res, StepBlocked, apidoc.ReasonUnknown, "nodegroup "+s.Ref.Name+" was replaced since the plan. Plan again")
	case nodegroupInFlight(apidoc.NodegroupStatus(fresh.Status)):
		return r.busyTarget(cp, res, clients, resource, fresh)
	case apidoc.NodegroupStatus(fresh.Status) != apidoc.NodegroupStatusActive:
		res.Status = StepBlocked
		res.Failure = stepFailure(cp.Target, res, apidoc.ReasonUnknown, notActive(s.Ref.Name, apidoc.NodegroupStatus(fresh.Status)))
		return res
	case fresh.Sizes == s.Sizes.After:
		r.notice(fmt.Sprintf("nodegroup %s has %s now; nothing was sent", s.Ref.Name, fresh.Sizes))
		res.Status = StepSkipped
		return res
	case fresh.Sizes != s.Sizes.Before:
		res.Status, res.FinishedAt = StepFailed, r.d.now()
		res.Failure = stepFailure(cp.Target, res, apidoc.ReasonUnknown,
			fmt.Sprintf("nodegroup %s changed to %s since the plan; nothing was sent. Run the command again", s.Ref.Name, fresh.Sizes))
		return res
	}
	// A run that ended sends nothing: the step was not attempted.
	if err := r.readCtx.Err(); err != nil {
		return r.unsent(cp, res, err)
	}
	res.StartedAt = r.d.now()
	id, err := submitScale(r.readCtx, clients, resource, req)
	res, ok := r.submitted(cp, res, id, err)
	if !ok {
		return res
	}
	// The read budget stops here: the wait has its own.
	r.read.pause()
	// Without a wait, this is the result of the step, and the phase
	// reports it.
	if r.common.NoWait {
		return res
	}
	r.emit(Event{Kind: StepChanged, Phase: s.Ref.Phase, Step: s.Ref, Result: &res})
	ctx, wait := r.waitBudget()
	defer wait.stop()
	poll := r.d.AWS.PollClients(cp.Region)
	opts := r.waitOptions(s, wait)
	if err := waitUpdate(ctx, poll, resource, id, opts); err != nil {
		return r.waitFailed(ctx, cp, res, err)
	}
	settled, err := settleNow(ctx, poll, resource, scaleSettled(s.Ref.Name, id, req), opts)
	if err != nil {
		return r.waitFailed(ctx, cp, res, err)
	}
	res.Status, res.FinishedAt = StepSucceeded, r.d.now()
	if req.Desired != nil && settled.Sizes.Desired != *req.Desired {
		res.Note = fmt.Sprintf("the desired size of nodegroup %s is %d now, not %d: something else changed it after the update", s.Ref.Name, settled.Sizes.Desired, *req.Desired)
		r.notice(res.Note)
	}
	return res
}

// settleNow waits for the resource of an update that EKS reported
// Successful until done reports true, and returns the state that done
// accepted.
//
// After Successful the nodegroup has nearly always settled, so it is
// read at once, as waitSettled reads it, and polled only while it is
// still changing. Permanent errors end the wait immediately.
func settleNow(ctx context.Context, poll awsx.PollClients, r Resource, done func(settledResource) (bool, error), o waitOptions) (settledResource, error) {
	return followResource(ctx, poll, r, done, o, immediately)
}

// submitScale sends UpdateNodegroupConfig with a scaling config of the
// sizes that the request gives, and no other. A size that was not given
// keeps its value in EKS. The SDK sets the client request token once, in
// the input, so the retries of the call carry one token and start one
// update.
func submitScale(ctx context.Context, c *awsx.Clients, r Resource, req ScaleRequest) (updateID string, err error) {
	out, err := c.EKS.UpdateNodegroupConfig(ctx, &eks.UpdateNodegroupConfigInput{
		ClusterName:   aws.String(r.Cluster),
		NodegroupName: aws.String(r.Name),
		ScalingConfig: &ekstypes.NodegroupScalingConfig{DesiredSize: req.Desired, MinSize: req.Min, MaxSize: req.Max},
	})
	if err != nil {
		return "", err
	}
	return updateIDOf(out.Update), nil
}

// scaleSettled is the done function of the wait after a scale update
// that EKS reported Successful. It judges every answer on the sizes and
// the status together.
//
//   - A min or max size that was sent and that the nodegroup does not
//     have: an error at once. The update did not do what it reported.
//     Every answer that reaches this function has all three sizes:
//     describe turns one without them into a poll that says nothing.
//   - A desired size that was sent and that the nodegroup does not have:
//     an error only when it is outside the min and max of the nodegroup.
//     Inside them, something else changed it after the update, such as
//     Cluster Autoscaler, which sets the desired capacity of the Auto
//     Scaling group on its own schedule. The update did what it reported,
//     and the step says what the size is now.
//   - ACTIVE: done.
//   - DEGRADED, a failed status, or DELETING: an error.
//   - No desired size was sent: done. Only the bounds changed.
//   - Anything else: the nodegroup is still changing.
func scaleSettled(nodegroup, updateID string, req ScaleRequest) func(settledResource) (bool, error) {
	return func(s settledResource) (bool, error) {
		for _, size := range []struct {
			name string
			want *int32
			got  int32
		}{{"desired", req.Desired, s.Sizes.Desired}, {"min", req.Min, s.Sizes.Min}, {"max", req.Max, s.Sizes.Max}} {
			moved := size.name == "desired" && s.Sizes.Min <= size.got && size.got <= s.Sizes.Max
			if size.want != nil && *size.want != size.got && !moved {
				return false, fmt.Errorf("update %s of nodegroup %s reported Successful, but the %s size of the nodegroup is %d, not %d",
					updateID, nodegroup, size.name, size.got, *size.want)
			}
		}
		switch ekstypes.NodegroupStatus(s.Status) {
		case ekstypes.NodegroupStatusActive:
			return true, nil
		case ekstypes.NodegroupStatusDegraded, ekstypes.NodegroupStatusCreateFailed,
			ekstypes.NodegroupStatusDeleteFailed, ekstypes.NodegroupStatusDeleting:
			if req.Desired == nil {
				return false, fmt.Errorf("nodegroup %s is %s after changing its scaling bounds", nodegroup, s.Status)
			}
			return false, fmt.Errorf("nodegroup %s is %s after the scale to %d nodes", nodegroup, s.Status, *req.Desired)
		}
		return req.Desired == nil, nil
	}
}
