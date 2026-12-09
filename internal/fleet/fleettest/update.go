package fleettest

import (
	"cmp"
	"fmt"
	"slices"
	"time"
)

// UpdateIDPrefix begins the ID of every update that a World starts.
const UpdateIDPrefix = "00000000-0000-4000-8000-"

// UpdateID returns the ID of the nth update that a World starts.
func UpdateID(nth int) string { return fmt.Sprintf("%s%012d", UpdateIDPrefix, nth) }

// UpdateStatus is the status of an EKS update.
type UpdateStatus string

// The EKS update statuses.
const (
	UpdateInProgress UpdateStatus = "InProgress"
	UpdateSuccessful UpdateStatus = "Successful"
	UpdateFailed     UpdateStatus = "Failed"
	UpdateCancelled  UpdateStatus = "Cancelled"
)

// UpdateType is the type of an EKS update.
type UpdateType string

// The EKS update types the world starts.
const (
	TypeVersionUpdate   UpdateType = "VersionUpdate"
	TypeVersionRollback UpdateType = "VersionRollback"
	TypeConfigUpdate    UpdateType = "ConfigUpdate"
	TypeAddonUpdate     UpdateType = "AddonUpdate"
)

// Update is an EKS update of a cluster, a nodegroup, or an add-on.
type Update struct {
	ID   string
	Type UpdateType
	// Status defaults to Successful for a seeded update.
	Status UpdateStatus
	// Nodegroup or Addon names what the update changes. Both are empty for
	// an update of the cluster itself.
	Nodegroup string
	Addon     string
	Params    []UpdateParam
	CreatedAt time.Time
	Errors    []UpdateError
	// Force and RollbackTimeoutMinutes record what the request that started
	// the update asked for. EKS does not report them back; they are here so
	// a test can check what the product sent. Force also lets the drain of
	// a nodegroup roll pass the PodDisruptionBudgets (see RollScript).
	Force                  bool
	RollbackTimeoutMinutes int32

	// op, token, and request identify the call that started the update,
	// for a retry with the same client request token. request is the
	// request as it was sent, before any default was filled in.
	op      Operation
	token   string
	request string
	// scheduled is set for an update the world started and has not
	// finished. A seeded InProgress update is not scheduled and never ends.
	scheduled bool
	ends      time.Time
	script    UpdateScript
	finish    func(now time.Time, ok bool)
	// roll moves the nodes of a nodegroup version update. Nil for the rest.
	roll *roll
}

// UpdateParam is one parameter of an update, such as the target version.
type UpdateParam struct {
	Type  string
	Value string
}

// UpdateError is why an update failed.
type UpdateError struct {
	Code        string
	Message     string
	ResourceIDs []string
}

// UpdateScript says how an update ends.
type UpdateScript struct {
	// After is how long the update stays InProgress on the world's clock.
	// Zero ends it at once: the call that starts it still answers
	// InProgress, and the next read sees the result.
	After time.Duration
	// Never keeps the update InProgress whatever the clock reads.
	Never bool
	// Result is the final status. "" means Successful. Only a Successful
	// update applies its change to the resource.
	Result UpdateStatus
	// Errors are what a Failed or Cancelled update reports. Empty reports
	// one error with the code Unknown.
	Errors []UpdateError
	// ResourceStatus is the status the resource has when the update ends,
	// whatever the result. "" means ACTIVE after a Successful update and
	// the status from before the update otherwise. Set it for an update
	// that fails part way, such as a nodegroup left DEGRADED or an add-on
	// left UPDATE_FAILED.
	ResourceStatus ResourceStatus
	// ResourceIssues, when not nil, replace the health issues of the
	// resource when the update ends.
	ResourceIssues []Issue
	// Roll says what a nodegroup version update does to the nodegroup's
	// nodes and pods. Other updates ignore it.
	Roll RollScript
}

func (s UpdateScript) clone() UpdateScript {
	s.Errors = cloneErrors(s.Errors)
	s.ResourceIssues = cloneIssues(s.ResourceIssues)
	return s
}

func cloneErrors(errs []UpdateError) []UpdateError {
	out := slices.Clone(errs)
	for i := range out {
		out[i].ResourceIDs = slices.Clone(out[i].ResourceIDs)
	}
	return out
}

func cloneIssues(issues []Issue) []Issue {
	out := slices.Clone(issues)
	for i := range out {
		out[i].ResourceIDs = slices.Clone(out[i].ResourceIDs)
	}
	return out
}

// The request types below keep, for every optional field, whether the
// request had it: a nil pointer is a field that was left out. A field that
// is set to its empty value resolves like one that was left out, but it is
// another request as far as a client request token goes.

// ClusterVersionRequest is the input of World.UpdateClusterVersion.
type ClusterVersionRequest struct {
	// Version is the target Kubernetes version. EKS requires it.
	Version *string
	// Force is the request's force flag, which a rollback sets to skip the
	// insights check.
	Force *bool
	// Rollback is the request's rollbackConfig.
	Rollback *RollbackRequest
	// Token is the client request token. A second request for the same
	// operation and resource with the token of an earlier one returns that
	// update and starts nothing, whatever happened to the resource since.
	// The requests are compared as they were sent, before defaults: if a
	// field differs, or is set in one and not in the other, the second
	// request is an *InvalidError.
	Token string
}

// RollbackRequest is the rollbackConfig of an UpdateClusterVersion request.
type RollbackRequest struct {
	TimeoutMinutes *int32
}

// NodegroupVersionRequest is the input of World.UpdateNodegroupVersion.
type NodegroupVersionRequest struct {
	// Version is the target Kubernetes version. Nil keeps the nodegroup's.
	Version *string
	// ReleaseVersion is the target AMI release. Nil means LatestRelease.
	ReleaseVersion *string
	// Force is the request's force flag: roll even when a pod disruption
	// budget blocks a drain.
	Force *bool
	// Token is the client request token. See ClusterVersionRequest.
	Token string
}

// NodegroupConfigRequest is the input of World.UpdateNodegroupConfig.
type NodegroupConfigRequest struct {
	// Scaling is the request's scalingConfig.
	Scaling *ScalingRequest
	// Token is the client request token. See ClusterVersionRequest.
	Token string
}

// ScalingRequest is the scalingConfig of an UpdateNodegroupConfig request.
// A nil size keeps the current one.
type ScalingRequest struct {
	Desired, Min, Max *int32
}

// AddonRequest is the input of World.UpdateAddon.
type AddonRequest struct {
	// Version is the target add-on version. Nil keeps the add-on's.
	Version *string
	// ConfigurationValues, when not nil, replace the add-on's configuration.
	ConfigurationValues *string
	// Token is the client request token. See ClusterVersionRequest.
	Token string
}

// sent renders an optional request field, so that a field that was left
// out differs from one that was sent empty.
func sent[T any](p *T) string {
	if p == nil {
		return "unset"
	}
	return fmt.Sprintf("%q", fmt.Sprint(*p))
}

// value returns what an optional request field holds, or the zero value.
func value[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}

// target is the resource an update changes.
type target struct {
	// kind is "cluster", "nodegroup", or "addon".
	kind     string
	name     string
	status   *ResourceStatus
	issues   *[]Issue
	scripts  *[]UpdateScript
	modified *time.Time // nil for a cluster, which has no such field
	// begin, when set, runs when the update starts, and revert when it ends
	// without success. They are for a resource that shows its target while
	// the update runs.
	begin, revert func()
}

// UpdateClusterVersion starts a control-plane version update, or a rollback
// when the version is lower than the cluster's. It returns the update as the
// call that started it sees it: InProgress.
//
// The error is a *NotFoundError, an *InUseError when the control plane has
// an update in progress or is not ACTIVE, or an *InvalidError. An update of
// a nodegroup or an add-on is also an *InUseError while the control plane
// updates.
//
// The version must be the cluster's minor plus one, or minus one for a
// rollback: "you can update only one minor version at a time", and "you
// can only roll back by one minor version (N to N-1)"
// (https://docs.aws.amazon.com/eks/latest/userguide/update-cluster.html,
// https://docs.aws.amazon.com/eks/latest/userguide/rollback-cluster.html).
// Any other version is an *InvalidError with the message EKS gives,
// "Unsupported Kubernetes minor version update from X to Y". The other
// conditions of a rollback (the 7-day window, a cluster that was upgraded
// in place) are not modeled.
func (w *World) UpdateClusterVersion(region, cluster string, req ClusterVersionRequest) (Update, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	c, err := w.cluster(region, cluster)
	if err != nil {
		return Update{}, err
	}
	// EKS rejects other lengths. A real upgrade failed on a 32-character
	// token.
	if n := len(req.Token); req.Token != "" && (n < 33 || n > 126) {
		return Update{}, &InvalidError{Message: "The client request token parameter must be between 33 and 126 characters."}
	}
	if req.Version == nil {
		return Update{}, &InvalidError{Message: "The version parameter is required."}
	}
	rollback := "unset"
	if req.Rollback != nil {
		rollback = "{timeoutMinutes=" + sent(req.Rollback.TimeoutMinutes) + "}"
	}
	request := fmt.Sprintf("version=%s force=%s rollbackConfig=%s", sent(req.Version), sent(req.Force), rollback)
	if u, ok, err := replay(c, EKSUpdateClusterVersion, "", "", req.Token, request); ok {
		return u, err
	}
	version := *req.Version
	kind, err := clusterVersionStep(c.Version, version)
	if err != nil {
		return Update{}, err
	}
	u := &Update{
		Type: kind, op: EKSUpdateClusterVersion, token: req.Token, request: request, Force: value(req.Force),
		Params: []UpdateParam{{Type: "Version", Value: version}},
	}
	if req.Rollback != nil {
		u.RollbackTimeoutMinutes = value(req.Rollback.TimeoutMinutes)
	}
	t := target{kind: "cluster", name: c.Name, status: &c.Status, issues: &c.HealthIssues, scripts: &c.UpdateScripts}
	return w.start(c, u, t, func() { c.Version = version })
}

// clusterVersionStep returns the type of an update of a control plane at
// from to the version to: one minor up or one minor down. See
// UpdateClusterVersion.
func clusterVersionStep(from, to string) (UpdateType, error) {
	fromMajor, fromMinor, okFrom := parseVersion(from)
	toMajor, toMinor, okTo := parseVersion(to)
	switch {
	case okFrom && okTo && fromMajor == toMajor && toMinor == fromMinor+1:
		return TypeVersionUpdate, nil
	case okFrom && okTo && fromMajor == toMajor && toMinor == fromMinor-1:
		return TypeVersionRollback, nil
	}
	return "", &InvalidError{Message: fmt.Sprintf("Unsupported Kubernetes minor version update from %s to %s", from, to)}
}

// UpdateNodegroupVersion starts a nodegroup roll. See UpdateClusterVersion
// for the result.
//
// The version must not be above the cluster's: "worker nodes can't run a
// version newer than the control plane"
// (https://docs.aws.amazon.com/eks/latest/userguide/rollback-cluster.html),
// and the API reference offers only the nodegroup's own version or the
// cluster's. A higher one is an *InvalidError; its message is not EKS's
// own, which the documentation does not give. The nodegroup must be ACTIVE
// or DEGRADED (see accepts).
func (w *World) UpdateNodegroupVersion(region, cluster, nodegroup string, req NodegroupVersionRequest) (Update, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	c, ng, err := w.nodegroup(region, cluster, nodegroup)
	if err != nil {
		return Update{}, err
	}
	request := fmt.Sprintf("version=%s releaseVersion=%s force=%s", sent(req.Version), sent(req.ReleaseVersion), sent(req.Force))
	if u, ok, err := replay(c, EKSUpdateNodegroupVersion, ng.Name, "", req.Token, request); ok {
		return u, err
	}
	version := cmp.Or(value(req.Version), ng.Version)
	if above(version, c.Version) {
		return Update{}, &InvalidError{Message: fmt.Sprintf("Requested Kubernetes version %s is newer than the cluster's version %s", version, c.Version)}
	}
	release := cmp.Or(value(req.ReleaseVersion), LatestRelease(version))
	u := &Update{
		Type: TypeVersionUpdate, Nodegroup: ng.Name, op: EKSUpdateNodegroupVersion, token: req.Token, request: request, Force: value(req.Force),
		Params: []UpdateParam{{Type: "Version", Value: version}, {Type: "ReleaseVersion", Value: release}},
	}
	t := ng.target()
	// The roll is planned once the update has its script and its number.
	t.begin = func() { u.roll = w.startRoll(c, ng, u, version) }
	return w.start(c, u, t, func() { ng.Version, ng.ReleaseVersion = version, release })
}

// UpdateNodegroupConfig starts a change of a nodegroup's scaling config. See
// UpdateClusterVersion for the result.
func (w *World) UpdateNodegroupConfig(region, cluster, nodegroup string, req NodegroupConfigRequest) (Update, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	c, ng, err := w.nodegroup(region, cluster, nodegroup)
	if err != nil {
		return Update{}, err
	}
	request, scaling := "scalingConfig=unset", ScalingRequest{}
	if req.Scaling != nil {
		scaling = *req.Scaling
		request = fmt.Sprintf("scalingConfig={desiredSize=%s minSize=%s maxSize=%s}", sent(scaling.Desired), sent(scaling.Min), sent(scaling.Max))
	}
	if u, ok, err := replay(c, EKSUpdateNodegroupConfig, ng.Name, "", req.Token, request); ok {
		return u, err
	}
	// The sizes that the request sets, in the order of the parameters of
	// the update. They are read now: the caller owns the pointers.
	type size struct {
		name  string
		field *int32 // of the nodegroup
		to    int32
	}
	var sizes []size
	// resize notes a size that the request sets, and returns the size the
	// nodegroup would have.
	resize := func(name string, field, to *int32) int32 {
		if to == nil {
			return *field
		}
		sizes = append(sizes, size{name, field, *to})
		return *to
	}
	desired := resize("DesiredSize", &ng.Desired, scaling.Desired)
	lowest := resize("MinSize", &ng.Min, scaling.Min)
	highest := resize("MaxSize", &ng.Max, scaling.Max)
	// EKS checks the sizes the nodegroup would have.
	if err := checkSizes(desired, lowest, highest); err != nil {
		return Update{}, err
	}
	u := &Update{Type: TypeConfigUpdate, Nodegroup: ng.Name, op: EKSUpdateNodegroupConfig, token: req.Token, request: request}
	for _, s := range sizes {
		u.Params = append(u.Params, UpdateParam{Type: s.name, Value: fmt.Sprint(s.to)})
	}
	return w.start(c, u, ng.target(), func() {
		for _, s := range sizes {
			*s.field = s.to
		}
	})
}

// checkSizes returns an *InvalidError when a nodegroup cannot have these
// sizes.
func checkSizes(desired, lowest, highest int32) error {
	switch {
	case lowest < 0 || highest < 1:
		return &InvalidError{Message: fmt.Sprintf("Minimum capacity %d and maximum capacity %d are not valid sizes", lowest, highest)}
	case lowest > highest:
		return &InvalidError{Message: fmt.Sprintf("Minimum capacity %d can't be greater than maximum size %d", lowest, highest)}
	case desired < lowest:
		return &InvalidError{Message: fmt.Sprintf("Minimum capacity %d can't be greater than desired size %d", lowest, desired)}
	case desired > highest:
		return &InvalidError{Message: fmt.Sprintf("Desired capacity %d can't be greater than max size %d", desired, highest)}
	}
	return nil
}

// above reports whether the Kubernetes version v is a later minor than of.
// A version that does not parse is above nothing.
func above(v, of string) bool {
	major, minor, ok := parseVersion(v)
	ofMajor, ofMinor, okOf := parseVersion(of)
	return ok && okOf && (major > ofMajor || major == ofMajor && minor > ofMinor)
}

// UpdateAddon starts an add-on update. See UpdateClusterVersion for the
// result.
//
// "The version must match one of the versions returned by
// DescribeAddonVersions"
// (https://docs.aws.amazon.com/eks/latest/APIReference/API_UpdateAddon.html).
// When State.AddonVersions lists the add-on in the cluster's region, a
// version that it does not list is an *InvalidError, "Addon version
// specified is not supported". A world with no catalog entry for the add-on
// takes any version. The compatibility with the cluster's Kubernetes version
// is not checked: the reference does not say it is, and the rollback guide
// has the user downgrade an add-on to a version for N-1 while the control
// plane is still at N
// (https://docs.aws.amazon.com/eks/latest/userguide/rollback-cluster.html).
func (w *World) UpdateAddon(region, cluster, addon string, req AddonRequest) (Update, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	c, err := w.cluster(region, cluster)
	if err != nil {
		return Update{}, err
	}
	a := c.Addon(addon)
	if a == nil {
		return Update{}, &NotFoundError{Kind: "addon", Name: addon}
	}
	request := fmt.Sprintf("addonVersion=%s configurationValues=%s", sent(req.Version), sent(req.ConfigurationValues))
	if u, ok, err := replay(c, EKSUpdateAddon, "", a.Name, req.Token, request); ok {
		return u, err
	}
	version := cmp.Or(value(req.Version), a.Version)
	if req.Version != nil && !w.state.addonVersionOffered(c, a.Name, version) {
		return Update{}, &InvalidError{Message: "Addon version specified is not supported"}
	}
	u := &Update{
		Type: TypeAddonUpdate, Addon: a.Name, op: EKSUpdateAddon, token: req.Token, request: request,
		Params: []UpdateParam{{Type: "AddonVersion", Value: version}},
	}
	// The configuration is read now: the caller owns the pointer.
	configure := func() {}
	if req.ConfigurationValues != nil {
		values := *req.ConfigurationValues
		u.Params = append(u.Params, UpdateParam{Type: "ConfigurationValues", Value: values})
		configure = func() { a.ConfigurationValues = values }
	}
	// An add-on reports the version it is moving to while it is UPDATING,
	// which is how refresh recognises an update of its own that is still in
	// flight. A cluster and a nodegroup keep their old version until the
	// update ends. An update that fails puts the old version back.
	previous := a.Version
	t := target{
		kind: "addon", name: a.Name, status: &a.Status, issues: &a.HealthIssues, scripts: &a.UpdateScripts, modified: &a.ModifiedAt,
		begin: func() { a.Version = version }, revert: func() { a.Version = previous },
	}
	return w.start(c, u, t, configure)
}

// StartInsightsRefresh starts an insights refresh of the cluster. It stays
// IN_PROGRESS for State.InsightsRefreshTime on the world's clock.
func (w *World) StartInsightsRefresh(region, cluster string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	c, err := w.cluster(region, cluster)
	if err != nil {
		return err
	}
	c.InsightsRefresh = InsightsRefresh{Status: RefreshInProgress, StartedAt: w.now, EndsAt: w.now.Add(w.state.InsightsRefreshTime)}
	w.settle()
	return nil
}

func (w *World) cluster(region, name string) (*Cluster, error) {
	c := w.state.Cluster(region, name)
	if c == nil {
		return nil, &NotFoundError{Kind: "cluster", Name: name}
	}
	return c, nil
}

func (w *World) nodegroup(region, cluster, name string) (*Cluster, *Nodegroup, error) {
	c, err := w.cluster(region, cluster)
	if err != nil {
		return nil, nil, err
	}
	ng := c.Nodegroup(name)
	if ng == nil {
		return nil, nil, &NotFoundError{Kind: "nodegroup", Name: name}
	}
	return c, ng, nil
}

// addonVersionOffered reports whether the catalog offers version of the
// add-on in the cluster's region, or has no entry for the add-on at all.
func (s *State) addonVersionOffered(c *Cluster, addon, version string) bool {
	listed := false
	for _, av := range s.AddonVersions {
		if av.Addon != addon || !Visible(av.Region, c.Region) {
			continue
		}
		listed = true
		if av.Version == version {
			return true
		}
	}
	return !listed
}

func (ng *Nodegroup) target() target {
	return target{kind: "nodegroup", name: ng.Name, status: &ng.Status, issues: &ng.HealthIssues, scripts: &ng.UpdateScripts, modified: &ng.ModifiedAt}
}

// replay answers a request that repeats an earlier one: the same client
// request token for the same operation on the same resource. It returns the
// update the first call started, as that call saw it, and ok. A request
// that reuses the token with other fields is an *InvalidError. It runs
// before any default is resolved, so the answer does not depend on what
// happened to the resource since the first call.
func replay(c *Cluster, op Operation, nodegroup, addon, token, request string) (u Update, ok bool, err error) {
	if token == "" {
		return Update{}, false, nil
	}
	for _, old := range c.Updates {
		if old.token != token || old.op != op || old.Nodegroup != nodegroup || old.Addon != addon {
			continue
		}
		if old.request != request {
			return Update{}, true, &InvalidError{Message: "The client request token was used before with different parameters."}
		}
		started := old.snapshot()
		started.Status, started.Errors = UpdateInProgress, nil
		return started, true, nil
	}
	return Update{}, false, nil
}

// accepts holds, for each kind of resource, the statuses in which EKS starts
// an update of it. A resource in another status answers
// ResourceInUseException. Sources: "The cluster must be in ACTIVE status"
// (https://docs.aws.amazon.com/eks/latest/userguide/rollback-cluster.html),
// and "Nodegroup cannot be updated as it is currently not in Active State",
// the answer EKS gives for a nodegroup that is updating or CREATE_FAILED
// (https://repost.aws/questions/QUkO8ku3PVSs2uyjxw9AEBOg). DEGRADED is
// accepted for a nodegroup, because an update is how one is repaired. An
// add-on refuses only while EKS changes it (CREATING, UPDATING, DELETING):
// whether EKS takes an UpdateAddon for an add-on that is CREATE_FAILED or
// DELETE_FAILED is not documented, and refresh sends one to repair it. Both
// are listed in internal/awsx/awsxtest/COVERAGE.md as not verified
// against EKS.
var accepts = map[string][]ResourceStatus{
	"cluster":   {StatusActive},
	"nodegroup": {StatusActive, StatusDegraded},
	"addon":     {StatusActive, StatusDegraded, StatusCreateFailed, StatusUpdateFailed, StatusFailed, StatusDeleteFailed},
}

// start records u as an update of t and returns it as InProgress. apply is
// the change a Successful update makes. The caller holds w.mu and has
// called replay.
func (w *World) start(c *Cluster, u *Update, t target, apply func()) (Update, error) {
	if err := inUse(c, u, t); err != nil {
		return Update{}, err
	}

	w.lastUpdate++
	u.ID = UpdateID(w.lastUpdate)
	u.Status, u.CreatedAt = UpdateInProgress, w.now
	u.script = w.nextScript(u, t)
	u.scheduled, u.ends = !u.script.Never, w.now.Add(u.script.After)

	before := *t.status
	*t.status = StatusUpdating
	script := u.script
	u.finish = func(now time.Time, ok bool) {
		*t.status = before
		if ok {
			apply()
			*t.status = StatusActive
			if t.modified != nil {
				*t.modified = now
			}
		} else if t.revert != nil {
			t.revert()
		}
		if script.ResourceStatus != "" {
			*t.status = script.ResourceStatus
		}
		if script.ResourceIssues != nil {
			*t.issues = cloneIssues(script.ResourceIssues)
		}
	}
	if t.begin != nil {
		t.begin()
	}
	c.Updates = append(c.Updates, u)

	started := u.snapshot()
	w.settle()
	w.changedState()
	return started, nil
}

// inUse returns the *InUseError that refuses the update u of t, or nil when
// the cluster and the resource are free.
func inUse(c *Cluster, u *Update, t target) error {
	// EKS refuses a second update of a resource that has one in progress.
	// It also refuses to update a nodegroup or an add-on while the control
	// plane is updating, which the legacy busy check relies on. The reverse
	// is not modeled: a control-plane update starts while a nodegroup or an
	// add-on updates, because nothing the product does depends on a
	// refusal there, and the rule has not been checked against EKS.
	for _, old := range c.Updates {
		if old.Status != UpdateInProgress {
			continue
		}
		controlPlane := old.Nodegroup == "" && old.Addon == ""
		if old.Nodegroup == u.Nodegroup && old.Addon == u.Addon {
			return &InUseError{Kind: t.kind, Name: t.name, UpdateID: old.ID}
		}
		if controlPlane {
			return &InUseError{Kind: "cluster", Name: c.Name, UpdateID: old.ID}
		}
	}
	// A status that a test seeded with no update behind it refuses too. A
	// nodegroup or an add-on waits for a control plane that is busy.
	if busy := []ResourceStatus{StatusCreating, StatusUpdating, StatusDeleting}; t.kind != "cluster" && slices.Contains(busy, c.Status) {
		return &InUseError{Kind: "cluster", Name: c.Name, Status: c.Status}
	}
	if !slices.Contains(accepts[t.kind], *t.status) {
		return &InUseError{Kind: t.kind, Name: t.name, Status: *t.status}
	}
	return nil
}

// nextScript returns the script of the update u of t: the next of the
// resource's own scripts, which it uses up, or the default for the kind of
// resource.
func (w *World) nextScript(u *Update, t target) UpdateScript {
	if scripts := *t.scripts; len(scripts) > 0 {
		*t.scripts = scripts[1:]
		return scripts[0].clone()
	}
	switch {
	case u.Nodegroup != "" && w.state.DefaultNodegroupUpdate != nil:
		return w.state.DefaultNodegroupUpdate.clone()
	case u.Addon != "" && w.state.DefaultAddonUpdate != nil:
		return w.state.DefaultAddonUpdate.clone()
	}
	return w.state.DefaultUpdate.clone()
}

// snapshot returns a copy of u that shares no memory with the world.
func (u *Update) snapshot() Update {
	return Update{
		ID: u.ID, Type: u.Type, Status: u.Status, Nodegroup: u.Nodegroup, Addon: u.Addon,
		Params: slices.Clone(u.Params), CreatedAt: u.CreatedAt, Errors: cloneErrors(u.Errors),
		Force: u.Force, RollbackTimeoutMinutes: u.RollbackTimeoutMinutes,
	}
}

// Pending returns how many updates and insights refreshes are waiting for
// the clock: in progress, and due to end when it has advanced far enough.
// An update that never ends does not count. A harness uses it to tell a
// binary that waits for the world from a world that waits for the binary.
func (w *World) Pending() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, c := range w.state.Clusters {
		if c.InsightsRefresh.Status == RefreshInProgress {
			n++
		}
		for _, u := range c.Updates {
			if u.scheduled {
				n++
			}
		}
	}
	return n
}

// settle finishes every update and insights refresh that is due, in the
// order they are due. The caller holds w.mu.
func (w *World) settle() {
	var due []*Update
	for _, c := range w.state.Clusters {
		if r := &c.InsightsRefresh; r.Status == RefreshInProgress && !r.EndsAt.After(w.now) {
			r.Status, r.EndedAt = RefreshCompleted, r.EndsAt
		}
		for _, u := range c.Updates {
			if u.roll != nil && u.Status == UpdateInProgress {
				u.roll.advance(&w.state, c, w.now)
			}
			if u.scheduled && !u.ends.After(w.now) {
				due = append(due, u)
			}
		}
	}
	slices.SortStableFunc(due, func(a, b *Update) int {
		return cmp.Or(a.ends.Compare(b.ends), cmp.Compare(a.ID, b.ID))
	})
	for _, u := range due {
		u.scheduled = false
		u.Status = cmp.Or(u.script.Result, UpdateSuccessful)
		// A drain that the budgets still block fails the update, whatever
		// the script says.
		evictionFailed := u.roll != nil && len(u.roll.blocked) > 0
		if evictionFailed {
			u.Status = UpdateFailed
		}
		ok := u.Status == UpdateSuccessful
		u.finish(w.now, ok)
		if ok {
			continue
		}
		if evictionFailed {
			u.Errors = []UpdateError{u.roll.evictionFailure()}
			continue
		}
		u.Errors = cloneErrors(u.script.Errors)
		if len(u.Errors) == 0 {
			u.Errors = []UpdateError{{Code: "Unknown", Message: "the update did not complete"}}
		}
	}
}
