package fleet

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	asgtypes "github.com/aws/aws-sdk-go-v2/service/autoscaling/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/awsx"
	"github.com/dantech2000/refresh/internal/domain"
	"github.com/dantech2000/refresh/internal/fanout"
	"github.com/dantech2000/refresh/internal/fleet/fleetdata"
)

// The most items of one batched call. A DescribeAutoScalingGroups call
// names at most 50 groups. A filter of an EC2 call carries at most 100
// values here; EC2 accepts 200 for one filter.
const (
	groupsPerCall       = 50
	filterValuesPerCall = 100
)

// nodegroupsResult is the nodegroup group of a snapshot.
type nodegroupsResult struct {
	nodegroups []Nodegroup
	state      State
	failures   []apidoc.Failure
}

// fetchNodegroups reads the nodegroups of a cluster: the ones in
// need.OnlyNodegroups, or every nodegroup that EKS lists. The describe
// calls run together. With need.AMI or need.Instances, the calls for the
// AMIs and the instances follow, batched for the cluster.
func (f *Fetcher) fetchNodegroups(ctx context.Context, c *awsx.Clients, cluster string, need Need) nodegroupsResult {
	names := need.OnlyNodegroups
	if len(names) == 0 {
		var err error
		if names, err = f.NodegroupNames(ctx, c, cluster); err != nil {
			// The list is a fact about the cluster, so the failure names
			// the cluster.
			return nodegroupsResult{
				state:    stateOf(err),
				failures: []apidoc.Failure{inRegion(c, FailureFromError(apidoc.FailureCluster, cluster, err))},
			}
		}
	}

	if need.MatchNodegroupName != nil {
		names = slices.DeleteFunc(slices.Clone(names), func(name string) bool { return !need.MatchNodegroupName(name) })
	}

	type described struct {
		nodegroup Nodegroup
		err       error
	}
	results, started := fanout.ForEachIn(ctx, f.tickets(c), names, func(ctx context.Context, name string) described {
		out, err := c.EKS.DescribeNodegroup(ctx, &eks.DescribeNodegroupInput{ClusterName: aws.String(cluster), NodegroupName: aws.String(name)})
		if err == nil && out.Nodegroup == nil {
			err = fmt.Errorf("describing nodegroup %s: %w", name, errEmptyAnswer)
		}
		if err != nil {
			return described{nodegroup: Nodegroup{Name: name, State: stateOf(err)}, err: err}
		}
		return described{nodegroup: newNodegroup(name, out.Nodegroup)}
	})

	res := nodegroupsResult{nodegroups: make([]Nodegroup, len(names)), state: Collected}
	fail := func(failure apidoc.Failure) {
		failure.Cluster = cluster
		res.failures = append(res.failures, inRegion(c, failure))
		res.state = Partial
	}
	for i, r := range results {
		switch {
		case i >= started:
			// The context ended before this nodegroup started.
			r.nodegroup = Nodegroup{Name: names[i], State: NotAttempted}
			fail(notAttempted(ctx, apidoc.FailureNodegroup, names[i]))
		case r.err != nil:
			fail(FailureFromError(apidoc.FailureNodegroup, names[i], r.err))
		}
		res.nodegroups[i] = r.nodegroup
	}
	if need.MatchNodegroup != nil {
		res.nodegroups = slices.DeleteFunc(res.nodegroups, func(n Nodegroup) bool { return !need.MatchNodegroup(n) })
	}
	slices.SortFunc(res.nodegroups, func(a, b Nodegroup) int { return cmp.Compare(a.Name, b.Name) })

	if need.AMI || need.AMIAge || need.Instances || need.InstanceIDs {
		need.AMI = need.AMI || need.AMIAge
		for _, failure := range f.fetchAMIs(ctx, c, res.nodegroups, need) {
			fail(failure)
		}
	}
	if need.AMIAge {
		imageAges(ctx, c, res.nodegroups)
	}
	return res
}

// NodegroupNames returns the names of the nodegroups of a cluster, in the
// order that EKS lists them.
func (f *Fetcher) NodegroupNames(ctx context.Context, c *awsx.Clients, cluster string) ([]string, error) {
	return awsx.ListAll(ctx,
		func(ctx context.Context, token *string) (*eks.ListNodegroupsOutput, error) {
			return c.EKS.ListNodegroups(ctx, &eks.ListNodegroupsInput{ClusterName: aws.String(cluster), NextToken: token})
		},
		func(out *eks.ListNodegroupsOutput) ([]string, *string) { return out.Nodegroups, out.NextToken },
	)
}

// newNodegroup returns the nodegroup that DescribeNodegroup returned.
func newNodegroup(name string, in *ekstypes.Nodegroup) Nodegroup {
	n := Nodegroup{
		Name:           name,
		State:          Collected,
		Status:         apidoc.NodegroupStatus(in.Status),
		AMIType:        string(in.AmiType),
		ReleaseVersion: aws.ToString(in.ReleaseVersion),
		CapacityType:   string(in.CapacityType),
		InstanceTypes:  in.InstanceTypes,
		Subnets:        in.Subnets,
		CreatedAt:      aws.ToTime(in.CreatedAt),
		ModifiedAt:     aws.ToTime(in.ModifiedAt),
	}
	// A version that does not parse stays the zero value: not known.
	n.Version, _ = ParseVersion(aws.ToString(in.Version))
	if sc := in.ScalingConfig; sc != nil {
		n.Desired, n.Min, n.Max = aws.ToInt32(sc.DesiredSize), aws.ToInt32(sc.MinSize), aws.ToInt32(sc.MaxSize)
		n.SizesKnown = sc.DesiredSize != nil && sc.MinSize != nil && sc.MaxSize != nil
	}
	if uc := in.UpdateConfig; uc != nil {
		n.MaxUnavailable, n.MaxUnavailablePercentage = aws.ToInt32(uc.MaxUnavailable), aws.ToInt32(uc.MaxUnavailablePercentage)
		n.UpdateStrategy = string(uc.UpdateStrategy)
	}
	if in.Resources != nil {
		for _, g := range in.Resources.AutoScalingGroups {
			if name := aws.ToString(g.Name); name != "" {
				n.AutoScalingGroups = append(n.AutoScalingGroups, name)
			}
		}
	}
	if lt := in.LaunchTemplate; lt != nil {
		n.LaunchTemplate = LaunchTemplate{ID: aws.ToString(lt.Id), Version: aws.ToString(lt.Version)}
	}
	if in.Health != nil {
		for _, issue := range in.Health.Issues {
			n.HealthIssues = append(n.HealthIssues, Issue{Code: string(issue.Code), Message: aws.ToString(issue.Message), ResourceIDs: issue.ResourceIds})
		}
	}
	return n
}

// amiKey is the key of the memo for the latest AMI. The version is the
// nodegroup's own: an AMI update keeps a nodegroup on its minor version, so
// the AMI for the version of the cluster may be one it cannot reach.
type amiKey struct {
	region  domain.Region
	version Version
	amiType string
}

// lookup is what one nodegroup learned in the calls after its describe.
type lookup struct {
	latest    string // the latest recommended AMI
	latestErr error
	template  string // the image of the launch template version
	templErr  error
}

// fetchAMIs fills the AMI group and the instances of the nodegroups that
// were described, and returns the failures. The calls are, in two steps:
//
//  1. For each nodegroup the latest AMI from SSM, shared between the
//     nodegroups and the clusters of the run, and for a CUSTOM nodegroup
//     the image of its launch template version. For the cluster, the instances of every Auto
//     Scaling group, in one call for each 50 groups.
//  2. For the cluster, the instances that are needed, in one filtered call
//     for each 100 instances: one of each group whose launch template
//     names no image, or all of them for need.Instances.
//
// The current AMI is the image of the launch template when it names one,
// and the image of an instance of the first Auto Scaling group otherwise.
// One source that answers is enough.
func (f *Fetcher) fetchAMIs(ctx context.Context, c *awsx.Clients, nodegroups []Nodegroup, need Need) []apidoc.Failure {
	lookups := make([]lookup, len(nodegroups))
	var (
		wg        sync.WaitGroup
		groups    map[string][]string // the instance IDs of each group
		zones     map[string][]string // the Availability Zones of each group
		groupsErr error
	)
	tasks, groupNames := amiReads(nodegroups, need)
	if len(groupNames) > 0 {
		wg.Go(func() { groups, zones, groupsErr = groupInstances(ctx, c, groupNames) })
	}
	_, started := fanout.ForEachIn(ctx, f.tickets(c), tasks, func(ctx context.Context, t amiTask) struct{} {
		// Each task writes its own fields of its own nodegroup.
		n, l := &nodegroups[t.index], &lookups[t.index]
		if t.template {
			l.template, l.templErr = templateImage(ctx, c, n.LaunchTemplate)
		} else {
			l.latest, l.latestErr = f.latestAMI(ctx, c, n, t.path)
		}
		return struct{}{}
	})
	wg.Wait()
	for _, t := range tasks[started:] {
		// A task that never started, because the context ended, did not
		// find "no AMI": it was not sent.
		if t.template {
			lookups[t.index].templErr = notSent(ctx)
		} else {
			lookups[t.index].latestErr = notSent(ctx)
		}
	}

	instances, instancesErr := instancesByID(ctx, c, instancesToRead(nodegroups, lookups, groups, need))

	var failures []apidoc.Failure
	for i := range nodegroups {
		n := &nodegroups[i]
		if n.State != Collected {
			continue
		}
		var members []string
		if len(n.AutoScalingGroups) > 0 {
			members = groups[n.AutoScalingGroups[0]]
		}
		// The read of the group, and the read of the group and of its
		// instances as one error. A group with no instance had nothing to
		// read in the second call.
		var groupErr, fromGroupErr error
		switch {
		case len(n.AutoScalingGroups) == 0:
		case groupsErr != nil:
			groupErr, fromGroupErr = groupsErr, groupsErr
		case len(members) > 0 && (need.Instances || need.AMI):
			fromGroupErr = instancesErr
		}
		failures = append(failures, n.fill(lookups[i], members, instances, groups, zones, groupErr, fromGroupErr, need)...)
	}
	return failures
}

// amiTask is one lookup of a nodegroup in the first step of fetchAMIs.
type amiTask struct {
	index    int    // of the nodegroup
	template bool   // the image of the launch template, not the latest AMI
	path     string // the SSM parameter of the latest AMI
}

// amiReads returns what the first step of fetchAMIs reads for the
// nodegroups that were described: the lookups, one task each, started as
// the region has tickets, and the names of the Auto Scaling groups.
func amiReads(nodegroups []Nodegroup, need Need) (tasks []amiTask, groupNames []string) {
	for i := range nodegroups {
		n := &nodegroups[i]
		if n.State != Collected {
			continue
		}
		switch {
		case need.InstanceIDs:
			groupNames = append(groupNames, n.AutoScalingGroups...)
		case len(n.AutoScalingGroups) > 0:
			groupNames = append(groupNames, n.AutoScalingGroups[0])
		}
		if !need.AMI {
			continue
		}
		if path, ok := fleetdata.AMIParameter(n.Version.String(), n.AMIType); ok {
			tasks = append(tasks, amiTask{index: i, path: path})
		}
		// Only a CUSTOM nodegroup can name an image in its launch
		// template: for every other AMI type EKS chooses the image, and a
		// nodegroup cannot switch between the two.
		if n.AMIType == apidoc.AMITypeCustom && n.LaunchTemplate.ID != "" && n.LaunchTemplate.Version != "" {
			tasks = append(tasks, amiTask{index: i, template: true})
		}
	}
	return tasks, groupNames
}

// instancesToRead returns the IDs of the instances that the second step
// reads: all of a group for the instance list, and one for the AMI of a
// nodegroup whose template names no image.
func instancesToRead(nodegroups []Nodegroup, lookups []lookup, groups map[string][]string, need Need) []string {
	var ids []string
	for i, n := range nodegroups {
		if n.State != Collected || len(n.AutoScalingGroups) == 0 {
			continue
		}
		members := groups[n.AutoScalingGroups[0]]
		switch {
		case need.Instances:
			ids = append(ids, members...)
		case need.AMI && lookups[i].template == "" && len(members) > 0:
			ids = append(ids, members[0])
		}
	}
	return ids
}

// fill sets the instances and the AMI group of n from what the calls
// returned, and returns its failures. groupErr is the error of the group
// call, which alone gives the instance IDs and the zones. fromGroupErr is
// the error of the group call or of the instance call after it. A failure
// of the AMI that repeats the failure of the instance list is reported one
// time.
func (n *Nodegroup) fill(l lookup, members []string, instances map[string]Instance, groups, zones map[string][]string, groupErr, fromGroupErr error, need Need) []apidoc.Failure {
	var failures []apidoc.Failure
	if need.InstanceIDs {
		n.InstanceIDsState = Collected
		if groupErr != nil {
			n.InstanceIDsState = stateOf(groupErr)
			failures = append(failures, FailureFromError(apidoc.FailureNodegroup, n.Name, groupErr))
		}
		n.InstanceIDs = make([]string, 0, len(members))
		for _, g := range n.AutoScalingGroups {
			n.InstanceIDs = append(n.InstanceIDs, groups[g]...)
			n.Zones = append(n.Zones, zones[g]...)
		}
		n.Zones = slices.Compact(slices.Sorted(slices.Values(n.Zones)))
	}
	if need.Instances {
		n.InstancesState = Collected
		if fromGroupErr != nil {
			n.InstancesState = stateOf(fromGroupErr)
			if f := FailureFromError(apidoc.FailureNodegroup, n.Name, fromGroupErr); !slices.Contains(failures, f) {
				failures = append(failures, f)
			}
		}
		for _, id := range members {
			if inst, ok := instances[id]; ok {
				n.Instances = append(n.Instances, inst)
			}
		}
	}
	if need.AMI {
		if failure := n.setAMI(l, members, instances, fromGroupErr); failure != nil && !slices.Contains(failures, *failure) {
			failures = append(failures, *failure)
		}
	}
	return failures
}

// setAMI fills the AMI group of n from what the lookups returned, and
// returns the failure when a lookup that matters failed.
func (n *Nodegroup) setAMI(l lookup, members []string, instances map[string]Instance, fromGroupErr error) *apidoc.Failure {
	n.AMI = AMI{State: Collected, Latest: l.latest, Current: l.template}
	var currentErr error
	if n.AMI.Current == "" {
		for _, id := range members {
			if inst, ok := instances[id]; ok && inst.ImageID != "" {
				n.AMI.Current = inst.ImageID
				break
			}
		}
		if n.AMI.Current == "" {
			// The template is asked first, so its error is the one to
			// report when both sources failed.
			currentErr = cmp.Or(l.templErr, fromGroupErr)
		}
	}
	// The status of a nodegroup that is updating, or that has a custom
	// AMI, does not depend on the AMIs. A lookup that failed changes
	// nothing for it.
	if n.Status == apidoc.NodegroupStatusUpdating || n.AMIType == apidoc.AMITypeCustom {
		return nil
	}
	err := cmp.Or(l.latestErr, currentErr)
	if err == nil {
		return nil
	}
	n.AMI.State = stateOf(err)
	failure := FailureFromError(apidoc.FailureNodegroup, n.Name, err)
	return &failure
}

// latestAMI returns the latest recommended AMI for the nodegroup, from the
// SSM parameter at path. Every nodegroup of the run with the same region,
// version, and AMI type shares one call.
func (f *Fetcher) latestAMI(ctx context.Context, c *awsx.Clients, n *Nodegroup, path string) (string, error) {
	key := amiKey{region: domain.Region(c.Region), version: n.Version, amiType: n.AMIType}
	return f.releases().amis.Get(ctx, key, func(ctx context.Context) (string, error) {
		out, err := c.SSM.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(path)})
		if err != nil {
			return "", err
		}
		if out.Parameter == nil || aws.ToString(out.Parameter.Value) == "" {
			return "", fmt.Errorf("reading the SSM parameter %s: %w", path, errEmptyAnswer)
		}
		return aws.ToString(out.Parameter.Value), nil
	})
}

// templateImage returns the image of a launch template version, or "" when
// the version names none: EKS then chooses the AMI.
func templateImage(ctx context.Context, c *awsx.Clients, lt LaunchTemplate) (string, error) {
	out, err := c.EC2.DescribeLaunchTemplateVersions(ctx, &ec2.DescribeLaunchTemplateVersionsInput{
		LaunchTemplateId: aws.String(lt.ID),
		Versions:         []string{lt.Version},
	})
	if err != nil {
		return "", err
	}
	for _, v := range out.LaunchTemplateVersions {
		if v.LaunchTemplateData != nil {
			return aws.ToString(v.LaunchTemplateData.ImageId), nil
		}
	}
	return "", nil
}

// groupInstances returns the instance IDs of each Auto Scaling group, in
// the order of the group, and the Availability Zones of each group. The
// chunks of names run together.
func groupInstances(ctx context.Context, c *awsx.Clients, names []string) (ids, zones map[string][]string, err error) {
	chunks := slices.Collect(slices.Chunk(names, groupsPerCall))
	type answer struct {
		groups []asgtypes.AutoScalingGroup
		err    error
	}
	answers, started := fanout.ForEachIn(ctx, nil, chunks, func(ctx context.Context, chunk []string) answer {
		groups, err := awsx.ListAll(ctx,
			func(ctx context.Context, token *string) (*autoscaling.DescribeAutoScalingGroupsOutput, error) {
				return c.AutoScaling.DescribeAutoScalingGroups(ctx, &autoscaling.DescribeAutoScalingGroupsInput{
					AutoScalingGroupNames: chunk, NextToken: token,
				})
			},
			func(out *autoscaling.DescribeAutoScalingGroupsOutput) ([]asgtypes.AutoScalingGroup, *string) {
				return out.AutoScalingGroups, out.NextToken
			},
		)
		return answer{groups: groups, err: err}
	})
	ids, zones = map[string][]string{}, map[string][]string{}
	for _, a := range answers[:started] {
		err = cmp.Or(err, a.err)
		for _, g := range a.groups {
			members := make([]string, 0, len(g.Instances))
			for _, inst := range g.Instances {
				members = append(members, aws.ToString(inst.InstanceId))
			}
			name := aws.ToString(g.AutoScalingGroupName)
			ids[name], zones[name] = members, g.AvailabilityZones
		}
	}
	if started < len(answers) {
		err = cmp.Or(err, notSent(ctx))
	}
	return ids, zones, err
}

// notSent returns the error of a call that never started because ctx ended
// first.
func notSent(ctx context.Context) error {
	return fmt.Errorf("%w: %w", awsx.ErrNotSent, ctx.Err())
}

// instancesByID returns the instances with the IDs. It selects them with
// the instance-id filter and not with the InstanceIds list: with the list,
// one ID of an instance that is gone fails the whole call, and during a
// roll instances go all the time. With the filter, an instance that is gone
// is not in the answer.
func instancesByID(ctx context.Context, c *awsx.Clients, ids []string) (map[string]Instance, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	chunks := slices.Collect(slices.Chunk(ids, filterValuesPerCall))
	type answer struct {
		reservations []ec2types.Reservation
		err          error
	}
	answers, started := fanout.ForEachIn(ctx, nil, chunks, func(ctx context.Context, chunk []string) answer {
		reservations, err := awsx.ListAll(ctx,
			func(ctx context.Context, token *string) (*ec2.DescribeInstancesOutput, error) {
				return c.EC2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
					Filters:   []ec2types.Filter{{Name: aws.String("instance-id"), Values: chunk}},
					NextToken: token,
				})
			},
			func(out *ec2.DescribeInstancesOutput) ([]ec2types.Reservation, *string) {
				return out.Reservations, out.NextToken
			},
		)
		return answer{reservations: reservations, err: err}
	})
	out := map[string]Instance{}
	var firstErr error
	for _, a := range answers[:started] {
		firstErr = cmp.Or(firstErr, a.err)
		for _, r := range a.reservations {
			for _, in := range r.Instances {
				inst := newInstance(in)
				out[inst.ID] = inst
			}
		}
	}
	if started < len(answers) {
		firstErr = cmp.Or(firstErr, notSent(ctx))
	}
	return out, firstErr
}

// newInstance returns the instance that DescribeInstances returned.
func newInstance(in ec2types.Instance) Instance {
	inst := Instance{
		ID:         aws.ToString(in.InstanceId),
		ImageID:    aws.ToString(in.ImageId),
		Type:       string(in.InstanceType),
		Lifecycle:  "on-demand",
		LaunchTime: aws.ToTime(in.LaunchTime),
	}
	if in.InstanceLifecycle != "" {
		inst.Lifecycle = string(in.InstanceLifecycle)
	}
	if in.State != nil {
		inst.State = string(in.State.Name)
	}
	if in.Placement != nil {
		inst.AvailabilityZone = aws.ToString(in.Placement.AvailabilityZone)
	}
	return inst
}

// imageAges fills when the AMI of each nodegroup with an outdated AMI was
// created, in one filtered call for each 100 AMIs. The image-id filter is
// used and not the ImageIds list: with the list, one AMI that was
// deregistered fails the whole call. The read is advisory: when it fails,
// the output shows the stale AMIs without their age.
func imageAges(ctx context.Context, c *awsx.Clients, nodegroups []Nodegroup) {
	var ids []string
	for _, n := range nodegroups {
		if status, _ := n.AMIStatus(); status == apidoc.AMIOutdated && !slices.Contains(ids, n.AMI.Current) {
			ids = append(ids, n.AMI.Current)
		}
	}
	if len(ids) == 0 {
		return
	}
	created := map[domain.AMIID]time.Time{}
	for chunk := range slices.Chunk(ids, filterValuesPerCall) {
		images, err := awsx.ListAll(ctx,
			func(ctx context.Context, token *string) (*ec2.DescribeImagesOutput, error) {
				return c.EC2.DescribeImages(ctx, &ec2.DescribeImagesInput{
					Filters:   []ec2types.Filter{{Name: aws.String("image-id"), Values: chunk}},
					NextToken: token,
				})
			},
			func(out *ec2.DescribeImagesOutput) ([]ec2types.Image, *string) { return out.Images, out.NextToken },
		)
		if err != nil {
			slog.DebugContext(ctx, "could not read the age of the stale AMIs", "operation", awsx.Operation(err), "class", awsx.Classify(err))
			return
		}
		for _, image := range images {
			if t, err := time.Parse(time.RFC3339, aws.ToString(image.CreationDate)); err == nil {
				created[domain.AMIID(aws.ToString(image.ImageId))] = t
			}
		}
	}
	for i := range nodegroups {
		if status, _ := nodegroups[i].AMIStatus(); status == apidoc.AMIOutdated {
			nodegroups[i].AMI.CurrentCreatedAt = created[domain.AMIID(nodegroups[i].AMI.Current)]
		}
	}
}
