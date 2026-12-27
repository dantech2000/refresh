package change

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/fleet"
	"github.com/dantech2000/refresh/internal/health"
)

// guardSubmit is the one boundary before every request that an upgrade or
// a rollback sends of its own: the update of the control plane, of an
// add-on, and the roll of a nodegroup. The caller sends the request right
// after it, with nothing in between. Time passed before it: a phase before
// this one, an update of someone else that the step waited for, a question
// that a person answered. So nothing that was read before counts here.
//
//  1. One read of the whole cluster. A rollback reads the update history
//     too.
//  2. A rollback is judged again against the target of the plan: the
//     rollback window, the offer of the target version, and the rollback
//     insights. See rollbackStillEligible. A target that changed refuses,
//     and no answer accepts it.
//  3. The busy rule on that read, with the steps of the phase as the
//     steps of the run, and this step as a Submit: an update of the
//     control plane that someone else started refuses the request.
//  4. What the step itself needs, on that read: see guardControlPlane,
//     guardAddon, and guardNodegroup.
//  5. After a person answered a question of the gate, and after an
//     insights refresh for the gate of the control plane waited (see
//     gateInsights), everything runs once more: both took time. After the
//     health checks of a nodegroup passed, the read and every rule but
//     the checks run once more for the same reason.
//
// It returns false with the result of the step when nothing must be sent:
// Blocked or Failed, Skipped when the target met its goal in the meantime,
// and NotAttempted when the run ended.
func (r *runner) guardSubmit(cp *ClusterPlan, s Step, res StepResult) (StepResult, bool) {
	steps := slices.Clone(r.step.steps)
	for i := range steps {
		if steps[i].Ref == s.Ref {
			steps[i].Action = Submit
		}
	}
	gated := false
	asked := 0
	for {
		if err := r.readCtx.Err(); err != nil {
			return r.unsent(cp, res, err), false
		}
		snap, err := r.guardRead(cp, s.Ref.Kind == StepNodegroup && !gated && !r.common.Policy.Skip)
		if err != nil {
			return r.unsent(cp, res, err), false
		}
		if out, ok := r.guardRollback(cp, res, snap); !ok {
			return out, false
		}
		if blocked, stop := r.phaseBusy(cp, res, snap, steps); stop {
			return blocked, false
		}
		out, ok := res, true
		switch s.Ref.Kind {
		case StepControlPlane:
			// An insights refresh takes minutes: after one, everything is
			// read and judged once more, and the gate reuses the refresh.
			insights, waited := r.gateInsights(cp, s, snap)
			if waited {
				continue
			}
			out, ok = r.guardControlPlane(cp, res, s, snap, insights)
		case StepAddon:
			out, ok = r.guardAddon(cp, res, s, snap)
		case StepNodegroup:
			result, action := r.guardNodegroup(cp, res, s, snap, asked < maxQuestions, gated)
			// The health checks call AWS and Kubernetes, which takes
			// time: everything is read and judged once more, without the
			// checks, so the request follows a read with no wait after it.
			switch action {
			case gateStop:
				return result, false
			case gateReadAgain:
				asked++
				continue
			case gateProceed:
			}
			if !gated && !r.common.Policy.Skip {
				gated = true
				continue
			}
		}
		if !ok {
			return out, false
		}
		// A run that ended sends nothing.
		if err := r.readCtx.Err(); err != nil {
			return r.unsent(cp, res, err), false
		}
		return res, true
	}
}

// gateInsights returns the insights read of the gate of a control-plane
// step on snap. It decides with hopReadsInsights whether the gate reads
// the insights, and when it does and no refresh is current, it refreshes
// them first and says that it waited: the caller reads the cluster again,
// and the gate on that read reuses the refresh. A refresh that failed is
// the read: the gate blocks on it, and nothing is tried again.
func (r *runner) gateInsights(cp *ClusterPlan, s Step, snap *fleet.Snapshot) (insights func(fleet.Version) insightsRead, waited bool) {
	live := snap.Cluster.Version.String()
	insights = upgradeInsights(r.readCtx, r.d.AWS.Clients(cp.Region), cp.Target, live, r.refresh)
	req, ok := r.req.(UpgradeRequest)
	hop, err := fleet.ParseVersion(s.To)
	if !ok || r.refresh == nil || err != nil || !hopReadsInsights(snap, hop, req.SkipInsights) || r.refresh.current(cp.Target, live) {
		return insights, false
	}
	if err := r.refresh.refresh(r.readCtx, cp.Target, live); err != nil {
		return func(fleet.Version) insightsRead { return insightsRead{Refreshed: true, RefreshErr: err} }, false
	}
	return insights, true
}

// guardRead reads the whole cluster for guardSubmit. checks says that the
// health checks of a nodegroup run on the read: only then are the
// instance IDs read.
func (r *runner) guardRead(cp *ClusterPlan, checks bool) (*fleet.Snapshot, error) {
	fetch := r.d.fetcher()
	return fetch.Fresh().Fetch(r.readCtx, r.d.AWS.Clients(cp.Region), cp.Cluster, engineNeed(r.req.kind() == ClusterRollback, checks))
}

// blockStep returns the result of a step that guardSubmit refuses.
func (r *runner) blockStep(cp *ClusterPlan, res StepResult, status StepStatus, reason apidoc.Reason, message string) StepResult {
	res.Status = status
	if status == StepFailed {
		res.FinishedAt = r.d.now()
	}
	res.Failure = stepFailure(cp.Target, res, reason, message)
	return res
}

// guardRollback judges the rollback again on the read of guardSubmit. It
// does nothing for an upgrade.
func (r *runner) guardRollback(cp *ClusterPlan, res StepResult, snap *fleet.Snapshot) (StepResult, bool) {
	req, ok := r.req.(RollbackRequest)
	if !ok {
		return res, true
	}
	blockers, failures, err := rollbackStillEligible(snap, req, rollbackInputs(r.readCtx, r.d, r.d.AWS.Clients(cp.Region), cp.Cluster, nil), cp.To)
	if ended := r.readCtx.Err(); ended != nil {
		return r.unsent(cp, res, ended), false
	}
	name := stepName(res.Ref)
	var changed *RefusalError
	if errors.As(err, &changed) {
		return r.blockStep(cp, res, StepBlocked, apidoc.ReasonUnknown, changed.Message+"; "+name+" was not changed"), false
	}
	r.addFailures(failures)
	if len(blockers) == 0 {
		return res, true
	}
	return r.blockStep(cp, res, StepBlocked, apidoc.ReasonUnknown,
		"the cluster can no longer roll back to "+cp.To.String()+" ("+blockerMessages(blockers)+"); "+name+" was not changed"), false
}

// blockerMessages joins the messages of blockers.
func blockerMessages(blockers []Blocker) string {
	out := ""
	for i, b := range blockers {
		if i > 0 {
			out += "; "
		}
		out += b.Message
	}
	return out
}

// guardControlPlane is what the request of a control-plane step needs, on
// the read of guardSubmit. The busy rule has shown that the cluster is
// ACTIVE. The first row that matches decides:
//
//  1. At the goal: Skipped.
//  2. The version is not the one that the request starts from: Failed.
//     EKS moves one minor version at a time, so an upgrade is sent only
//     from the minor version before its goal, and a rollback only from
//     the one after it.
//  3. The gate of the phase refuses: Blocked. See controlPlaneGate.
func (r *runner) guardControlPlane(cp *ClusterPlan, res StepResult, s Step, snap *fleet.Snapshot, insights func(fleet.Version) insightsRead) (StepResult, bool) {
	kind, live := r.req.kind(), snap.Cluster.Version.String()
	switch {
	case versionDone(kind, live, s.To):
		r.notice(fmt.Sprintf("the control plane of %s is at %s already; nothing was sent", cp.Cluster, live))
		res.Status = StepSkipped
		return res, false
	case !adjacent(kind, live, s.To):
		return r.blockStep(cp, res, StepFailed, apidoc.ReasonUnknown,
			fmt.Sprintf("the control plane of %s runs %s now, and the plan moves it from %s to %s; nothing was sent. Run the command again", cp.Cluster, orUnknown(live), s.From, s.To)), false
	}
	if out, ok := r.controlPlaneGate(cp, res, s, snap, insights); !ok {
		return out, false
	}
	return r.guardHopAddons(cp, res, s, snap)
}

// guardHopAddons checks the versions used to plan this hop. The upgrade
// may deliberately schedule an incompatible build for immediate repair.
// A rollback must have completed all repairs before the control plane.
func (r *runner) guardHopAddons(cp *ClusterPlan, res StepResult, s Step, snap *fleet.Snapshot) (StepResult, bool) {
	up, upgrade := r.req.(UpgradeRequest)
	expected := map[string]Step{}
	for _, step := range cp.Steps() {
		if step.Ref.Kind == StepAddon && step.Ref.Phase.Hop == s.Ref.Phase.Hop {
			expected[step.Ref.Name] = step
		}
	}
	for _, a := range snap.Addons {
		if slices.Contains(up.SkipAddons, a.Name) {
			continue
		}
		step, planned := expected[a.Name]
		if planned && a.State == fleet.Collected && !addonInFlight(a.Status) && (a.Version == step.To || (upgrade && a.Version == step.From)) {
			continue
		}
		target := cp.To
		if upgrade {
			target = s.Ref.Phase.Hop
		}
		if a.State == fleet.Collected && !addonInFlight(a.Status) && fleet.ValidAddonVersion(a.Version) {
			versions, err := r.d.fetcher().Fresh().AddonVersions(r.readCtx, r.d.AWS.Clients(cp.Region), a.Name, target)
			if err != nil {
				return r.unsent(cp, res, err), false
			}
			if addonVersionListed(a.Version, versions) {
				continue
			}
		}
		return r.blockStep(cp, res, StepBlocked, apidoc.ReasonUnknown, fmt.Sprintf("cannot confirm add-on %s at %s is compatible with %s after the plan changed. Plan again", a.Name, a.Version, target)), false
	}
	return res, true
}

// guardAddon is what the request of an add-on step needs, on the read of
// guardSubmit. The first row that matches decides:
//
//  1. The add-on was not read: Blocked.
//  2. EKS is changing it: Blocked. Someone started a change after the
//     fresh read of the step. The next run attaches to it.
//  3. Its version, or the version of the step, does not parse: Blocked.
//     It is neither at the goal nor behind it.
//  4. Its version meets the phase now: Skipped.
//  5. An upgrade, and the control plane does not run the version of the
//     hop of the step: Blocked. The version of the step was chosen from
//     the catalogue of that hop. A plan with --only addons has no
//     control-plane step, and its plan read the control plane some time
//     ago. A rollback judges its target in guardRollback.
//  6. A rollback, and the request would go the wrong way: Blocked. A
//     rollback never sends a version above the live one. Someone moved
//     the add-on since the plan. An upgrade needs no such row: an add-on
//     at or above its goal is Skipped by row 4.
func (r *runner) guardAddon(cp *ClusterPlan, res StepResult, s Step, snap *fleet.Snapshot) (StepResult, bool) {
	name := s.Ref.Name
	i := slices.IndexFunc(snap.Addons, func(a fleet.Addon) bool { return a.Name == name })
	if i < 0 || snap.Addons[i].State != fleet.Collected {
		return r.blockStep(cp, res, StepBlocked, apidoc.ReasonUnknown, "could not read add-on "+name+" before its update; it was not changed"), false
	}
	a := snap.Addons[i]
	if addonInFlight(a.Status) {
		return r.blockStep(cp, res, StepBlocked, apidoc.ReasonBusy,
			fmt.Sprintf("add-on %s started changing before its update was sent (%s); it was not changed. Run the command again to wait for that change", name, a.Status)), false
	}
	keep, err := r.keepsAddon(cp, s, a.Version)
	var bad *AddonVersionError
	switch {
	case errors.As(err, &bad):
		return r.blockStep(cp, res, StepBlocked, apidoc.ReasonUnknown, bad.Error()+"; it was not changed"), false
	case err != nil:
		return r.unsent(cp, res, err), false
	case keep && a.Status != apidoc.AddonStatusActive:
		return r.blockStep(cp, res, StepBlocked, apidoc.ReasonUnknown, fmt.Sprintf("add-on %s is %s, expected ACTIVE", name, a.Status)), false
	case keep:
		r.notice(fmt.Sprintf("add-on %s is at %s now; nothing was sent", name, a.Version))
		res.Status = StepSkipped
		return res, false
	case r.req.kind() == ClusterUpgrade && !s.Ref.Phase.Hop.IsZero() && snap.Cluster.Version.Compare(s.Ref.Phase.Hop) != 0:
		hop := s.Ref.Phase.Hop.String()
		return r.blockStep(cp, res, StepBlocked, apidoc.ReasonUnknown, fmt.Sprintf(
			"the control plane of %s runs %s, and add-on %s would move to %s, a version for Kubernetes %s: the control plane must be at %s; it was not changed",
			cp.Cluster, orUnknown(snap.Cluster.Version.String()), name, s.To, hop, hop)), false
	case r.req.kind() == ClusterRollback && !addonDirection(ClusterRollback, a.Version, s.To):
		return r.blockStep(cp, res, StepBlocked, apidoc.ReasonUnknown, fmt.Sprintf(
			"add-on %s is at %s now, and the plan moves it to %s, which is newer: a rollback does not upgrade an add-on; it was not changed. Run the command again",
			name, a.Version, s.To)), false
	}
	return res, true
}

// guardNodegroup is what the roll of a nodegroup needs, on the read of
// guardSubmit. gateReadAgain says that a person accepted a warning of the
// gate, so the caller reads and judges once more. The first row that
// matches decides:
//
//  1. The nodegroup was not read: Blocked.
//  2. The control plane is below the version of the roll: Blocked. Nodes
//     are never newer than the control plane. A plan with --only
//     nodegroups has no control-plane step, and its plan read the control
//     plane some time ago. The rule holds with --skip-health-check too.
//  3. The health gate, with this nodegroup as its target, compared with
//     the health that the consent covers: see regate. --skip-health-check
//     skips this row and no other, and so does gated: the checks passed
//     on the read before this one.
//  4. The nodegroup is changing: Blocked. Someone started a change after
//     the step read it. The next run attaches to it.
//  5. The nodegroup is not ACTIVE: Blocked.
//  6. Its version meets the goal already: Skipped.
//  7. The roll would go the wrong way: Failed. An upgrade never sends a
//     version below the live one, and a rollback never one above it.
//  8. EKS reports a health issue for the nodegroup: Blocked. A nodegroup
//     can be ACTIVE with issues, and the gate of row 3 judges its status.
func (r *runner) guardNodegroup(cp *ClusterPlan, res StepResult, s Step, snap *fleet.Snapshot, mayAsk, gated bool) (StepResult, gateAction) {
	name, kind := s.Ref.Name, r.req.kind()
	i := slices.IndexFunc(snap.Nodegroups, func(n fleet.Nodegroup) bool { return n.Name == name })
	if i < 0 || snap.Nodegroups[i].State != fleet.Collected {
		return r.blockStep(cp, res, StepBlocked, apidoc.ReasonUnknown, "could not read nodegroup "+name+" before its roll; it was not rolled"), gateStop
	}
	n := snap.Nodegroups[i]
	original, planned := cp.Nodegroup(name)
	switch {
	case planned && (!original.CreatedAt.Equal(n.CreatedAt) || original.AMIType != n.AMIType):
		return r.blockStep(cp, res, StepBlocked, apidoc.ReasonUnknown, "nodegroup "+name+" changed identity or AMI type since the plan. Plan again"), gateStop
	case n.AMIType == apidoc.AMITypeCustom:
		return r.blockStep(cp, res, StepBlocked, apidoc.ReasonUnknown, "nodegroup "+name+" uses a custom AMI and must be rolled manually"), gateStop
	case kind == ClusterUpgrade && strings.HasPrefix(n.AMIType, al2AMIPrefix) && !versionDone(ClusterUpgrade, al2LastVersion.String(), s.To):
		return r.blockStep(cp, res, StepBlocked, apidoc.ReasonUnknown, "nodegroup "+name+" uses Amazon Linux 2, which has no AMI for "+s.To), gateStop
	}
	if goal, err := fleet.ParseVersion(s.To); err != nil || !atLeast(snap.Cluster.Version, goal) {
		return r.blockStep(cp, res, StepBlocked, apidoc.ReasonUnknown, fmt.Sprintf(
			"the control plane of %s runs %s, and nodegroup %s would roll to %s: the control plane must be at %s first; it was not rolled",
			cp.Cluster, orUnknown(snap.Cluster.Version.String()), name, s.To, s.To)), gateStop
	}
	if !r.common.Policy.Skip && !gated {
		in := &health.Input{Snapshot: snap, Targets: []string{name}, Clients: r.d.AWS.Clients(cp.Region), Now: snap.FetchedAt}
		in.Kube, in.Metrics, in.NoKube = kubeAccess(r.d, snap)
		checks := health.Run(r.readCtx, health.Preflight(), in)
		if err := r.readCtx.Err(); err != nil {
			return r.unsent(cp, res, err), gateStop
		}
		if out, action := r.regate(cp, res, checks, mayAsk); action != gateProceed {
			return out, action
		}
	}
	version := n.Version.String()
	switch {
	case nodegroupInFlight(n.Status):
		return r.blockStep(cp, res, StepBlocked, apidoc.ReasonBusy,
			fmt.Sprintf("nodegroup %s started changing before its roll was sent (%s); it was not rolled. Run the command again to wait for that change", name, n.Status)), gateStop
	case n.Status != apidoc.NodegroupStatusActive:
		return r.blockStep(cp, res, StepBlocked, apidoc.ReasonUnknown, notRollable(name, n.Status)), gateStop
	case versionDone(kind, version, s.To):
		r.notice(fmt.Sprintf("nodegroup %s is at %s already; nothing was sent", name, version))
		res.Status = StepSkipped
		return res, gateStop
	case !rollDirection(kind, version, s.To):
		return r.blockStep(cp, res, StepFailed, apidoc.ReasonUnknown,
			fmt.Sprintf("nodegroup %s runs Kubernetes %s now, and the plan moves it to %s; nothing was sent. Run the command again", name, orUnknown(version), s.To)), gateStop
	case len(n.HealthIssues) > 0:
		first := n.HealthIssues[0]
		return r.blockStep(cp, res, StepBlocked, apidoc.ReasonUnknown,
			fmt.Sprintf("nodegroup %s has %d health issue(s), first: %s: %s; it was not rolled", name, len(n.HealthIssues), first.Code, first.Message)), gateStop
	}
	return res, gateProceed
}

// ownedForce returns the force of a request that the run sends of its
// own for a step, from the request of the run: --force for the roll of a
// nodegroup, and --skip-insights-check for the control plane of a
// rollback. The planners set the same value on the step, also on a step
// that attaches, so the plan shows what a submit after the attachment
// would send.
func ownedForce(req Request, kind StepKind) bool {
	switch r := req.(type) {
	case UpgradeRequest:
		return kind == StepNodegroup && r.Policy.Force
	case RollbackRequest:
		return (kind == StepNodegroup && r.Policy.Force) || (kind == StepControlPlane && r.SkipInsights)
	}
	return false
}
