package health

import (
	"context"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/dantech2000/refresh/internal/awsx"
	"github.com/dantech2000/refresh/internal/fleet"
)

// InstanceTypeNotices checks that EC2 offers every instance type of the
// target nodegroups in each availability zone of their subnets. New nodes
// cannot launch in a zone that does not offer their type, so a roll or a
// scale-up can hang there.
//
// It is advice beside the gate, and no check of the gate: a change shows
// what it finds as notices. It returns one line for each nodegroup with a
// missing offering, and the error of a read that failed. It checks that a
// type is offered, and not that EC2 has capacity for it now: only a launch
// shows that.
//
// It makes one DescribeSubnets call and one paged
// DescribeInstanceTypeOfferings call for all the targets together, and
// none when no target reports its instance types and its subnets.
func InstanceTypeNotices(ctx context.Context, c *awsx.Clients, snap *fleet.Snapshot, targetNames []string) ([]string, error) {
	var targets []fleet.Nodegroup
	var subnetIDs, types []string
	for _, n := range snap.Nodegroups {
		// A nodegroup with a custom launch template reports no instance
		// types.
		if !slices.Contains(targetNames, n.Name) || len(n.InstanceTypes) == 0 || len(n.Subnets) == 0 {
			continue
		}
		targets = append(targets, n)
		subnetIDs = append(subnetIDs, n.Subnets...)
		types = append(types, n.InstanceTypes...)
	}
	if len(targets) == 0 {
		return nil, nil
	}
	zoneOf, err := subnetZones(ctx, c, sortedSet(subnetIDs))
	if err != nil {
		return nil, err
	}
	offered, err := typeOfferings(ctx, c, sortedSet(types))
	if err != nil {
		return nil, err
	}
	var notices []string
	for _, n := range targets {
		missing := missingOfferings(n, zoneOf, offered)
		if len(missing) == 0 {
			continue
		}
		notices = append(notices, "EC2 does not offer every instance type of nodegroup "+n.Name+" in each of its availability zones ("+
			strings.Join(missing, ", ")+"); new nodes may fail to launch there. This checks the offering, and not the capacity that is free now")
	}
	return notices, nil
}

// offering is an instance type in an availability zone.
type offering struct{ instanceType, zone string }

// subnetZones returns the availability zone of each of the subnets, by
// subnet ID.
func subnetZones(ctx context.Context, c *awsx.Clients, subnetIDs []string) (map[string]string, error) {
	subnets, err := awsx.ListAll(ctx,
		func(ctx context.Context, token *string) (*ec2.DescribeSubnetsOutput, error) {
			return c.EC2.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{SubnetIds: subnetIDs, NextToken: token})
		},
		func(out *ec2.DescribeSubnetsOutput) ([]ec2types.Subnet, *string) { return out.Subnets, out.NextToken },
	)
	if err != nil {
		return nil, err
	}
	zoneOf := make(map[string]string, len(subnets))
	for _, s := range subnets {
		zoneOf[aws.ToString(s.SubnetId)] = aws.ToString(s.AvailabilityZone)
	}
	return zoneOf, nil
}

// typeOfferings returns the availability zones in which EC2 offers each of
// the instance types, as a set of offerings.
func typeOfferings(ctx context.Context, c *awsx.Clients, types []string) (map[offering]bool, error) {
	offerings, err := awsx.ListAll(ctx,
		func(ctx context.Context, token *string) (*ec2.DescribeInstanceTypeOfferingsOutput, error) {
			return c.EC2.DescribeInstanceTypeOfferings(ctx, &ec2.DescribeInstanceTypeOfferingsInput{
				LocationType: ec2types.LocationTypeAvailabilityZone,
				Filters:      []ec2types.Filter{{Name: aws.String("instance-type"), Values: types}},
				NextToken:    token,
			})
		},
		func(out *ec2.DescribeInstanceTypeOfferingsOutput) ([]ec2types.InstanceTypeOffering, *string) {
			return out.InstanceTypeOfferings, out.NextToken
		},
	)
	if err != nil {
		return nil, err
	}
	offered := make(map[offering]bool, len(offerings))
	for _, o := range offerings {
		offered[offering{string(o.InstanceType), aws.ToString(o.Location)}] = true
	}
	return offered, nil
}

// missingOfferings names each instance type of a nodegroup that EC2 does
// not offer in a zone of its subnets, as "type in zone", by type and then
// by zone. A subnet whose zone is not in zoneOf does not count.
func missingOfferings(n fleet.Nodegroup, zoneOf map[string]string, offered map[offering]bool) []string {
	var zones []string
	for _, id := range n.Subnets {
		if zone := zoneOf[id]; zone != "" {
			zones = append(zones, zone)
		}
	}
	zones = sortedSet(zones)
	var missing []string
	for _, instanceType := range sortedSet(n.InstanceTypes) {
		for _, zone := range zones {
			if !offered[offering{instanceType, zone}] {
				missing = append(missing, instanceType+" in "+zone)
			}
		}
	}
	return missing
}

// sortedSet returns the distinct values of in, sorted.
func sortedSet(in []string) []string {
	return slices.Compact(slices.Sorted(slices.Values(in)))
}
