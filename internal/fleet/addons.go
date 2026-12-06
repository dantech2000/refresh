package fleet

import (
	"context"
	"fmt"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/awsx"
	"github.com/dantech2000/refresh/internal/fanout"
)

// addonsResult is the add-on group of a snapshot.
type addonsResult struct {
	addons   []Addon
	state    State
	failures []apidoc.Failure
}

// addonKey is the key of the memo for the newest version of an add-on.
type addonKey struct {
	region, addon string
	version       Version
}

// fetchAddons reads the add-ons of a cluster: the ones in need.OnlyAddons,
// or every add-on that EKS lists. The describe calls run together, and
// with need.LatestAddons the lookups of the newest versions run next to
// them. clusterVersion returns the Kubernetes version of the cluster once
// the cluster is described, or the zero value when it could not be.
func (f *Fetcher) fetchAddons(ctx context.Context, c *awsx.Clients, cluster string, need Need, clusterVersion func() Version) addonsResult {
	names := need.OnlyAddons
	if len(names) == 0 {
		var err error
		if names, err = addonNames(ctx, c, cluster); err != nil {
			// The list is a fact about the cluster, so the failure names
			// the cluster.
			return addonsResult{
				state:    stateOf(err),
				failures: []apidoc.Failure{inRegion(c, FailureFromError(apidoc.FailureCluster, cluster, err))},
			}
		}
	}

	// In name order from here on.
	names = slices.Sorted(slices.Values(names))

	// One task for each add-on, and with need.LatestAddons one more for
	// its newest version. They run in one fan-out, so the lookups of the
	// newest versions run next to the describe calls.
	type task struct {
		index  int
		newest bool // the lookup of the newest version, not the describe
	}
	type result struct {
		addon   Addon  // of a describe
		version string // of a lookup
		err     error
		skipped bool // of a lookup: the cluster has no version
	}
	tasks := make([]task, 0, 2*len(names))
	for i := range names {
		tasks = append(tasks, task{index: i})
	}
	for i, name := range names {
		if need.LatestAddons || slices.Contains(need.LatestFor, name) {
			tasks = append(tasks, task{index: i, newest: true})
		}
	}
	results, started := fanout.ForEachIn(ctx, f.tickets(c), tasks, func(ctx context.Context, t task) result {
		name := names[t.index]
		if !t.newest {
			addon, err := describeAddon(ctx, c, cluster, name)
			return result{addon: addon, err: err}
		}
		// The cluster is described in the first wave, so this wait is
		// over when the task starts, or soon after.
		version := clusterVersion()
		if version.IsZero() {
			return result{skipped: true}
		}
		latest, err := f.latestAddon(ctx, c, name, version)
		return result{version: latest, err: err}
	})

	res := addonsResult{addons: make([]Addon, len(names)), state: Collected}
	fail := func(failure apidoc.Failure) {
		failure.Cluster = cluster
		res.failures = append(res.failures, inRegion(c, failure))
		res.state = Partial
	}
	describes, lookups := results[:len(names)], results[len(names):]
	for i, r := range describes {
		switch {
		case i >= started:
			// The context ended before this add-on started.
			r.addon = Addon{Name: names[i], State: NotAttempted}
			fail(notAttempted(ctx, apidoc.FailureAddon, names[i]))
		case r.err != nil:
			fail(FailureFromError(apidoc.FailureAddon, names[i], r.err))
		}
		res.addons[i] = r.addon
	}
	for i, l := range lookups {
		at := len(names) + i // the place of the lookup in tasks
		a := &res.addons[tasks[at].index]
		if a.State != Collected || l.skipped {
			continue
		}
		err := l.err
		if at >= started {
			err = notSent(ctx)
		}
		if err != nil {
			a.LatestState = stateOf(err)
			fail(FailureFromError(apidoc.FailureAddon, a.Name, err))
			continue
		}
		a.Latest, a.LatestState = l.version, Collected
	}
	return res
}

// describeAddon reads one add-on of a cluster. With an error, the add-on
// has its name and the state of the error.
func describeAddon(ctx context.Context, c *awsx.Clients, cluster, name string) (Addon, error) {
	out, err := c.EKS.DescribeAddon(ctx, &eks.DescribeAddonInput{ClusterName: aws.String(cluster), AddonName: aws.String(name)})
	if err == nil && out.Addon == nil {
		err = fmt.Errorf("describing add-on %s: %w", name, errEmptyAnswer)
	}
	if err != nil {
		return Addon{Name: name, State: stateOf(err)}, err
	}
	return newAddon(name, out.Addon), nil
}

// newAddon copies what DescribeAddon returned.
func newAddon(name string, in *ekstypes.Addon) Addon {
	addon := Addon{
		Name:                  name,
		State:                 Collected,
		Version:               aws.ToString(in.AddonVersion),
		Status:                string(in.Status),
		ARN:                   aws.ToString(in.AddonArn),
		ServiceAccountRoleARN: aws.ToString(in.ServiceAccountRoleArn),
		Configuration:         aws.ToString(in.ConfigurationValues),
		CreatedAt:             aws.ToTime(in.CreatedAt),
		ModifiedAt:            aws.ToTime(in.ModifiedAt),
	}
	if in.Health != nil {
		for _, issue := range in.Health.Issues {
			addon.Issues = append(addon.Issues, Issue{Code: string(issue.Code), Message: aws.ToString(issue.Message), ResourceIDs: issue.ResourceIds})
		}
	}
	return addon
}

// AddonNames returns the names of the add-ons of a cluster, in the order
// that EKS lists them.
func (f *Fetcher) AddonNames(ctx context.Context, c *awsx.Clients, cluster string) ([]string, error) {
	return addonNames(ctx, c, cluster)
}

func addonNames(ctx context.Context, c *awsx.Clients, cluster string) ([]string, error) {
	return awsx.ListAll(ctx,
		func(ctx context.Context, token *string) (*eks.ListAddonsOutput, error) {
			return c.EKS.ListAddons(ctx, &eks.ListAddonsInput{ClusterName: aws.String(cluster), NextToken: token})
		},
		func(out *eks.ListAddonsOutput) ([]string, *string) { return out.Addons, out.NextToken },
	)
}

// AddonVersions returns the versions of an add-on that a Kubernetes version
// can run, newest first. It is empty when EKS publishes none. A change
// reads it to check a version that the user named.
func (f *Fetcher) AddonVersions(ctx context.Context, c *awsx.Clients, addon string, version Version) ([]string, error) {
	infos, err := addonCatalogue(ctx, c, addon, version)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, info := range infos {
		for _, v := range info.AddonVersions {
			out = append(out, aws.ToString(v.AddonVersion))
		}
	}
	slices.SortFunc(out, func(a, b string) int { return CompareAddonVersions(b, a) })
	return slices.Compact(out), nil
}

// addonCatalogue reads the catalogue entries of an add-on for a Kubernetes
// version.
func addonCatalogue(ctx context.Context, c *awsx.Clients, addon string, version Version) ([]ekstypes.AddonInfo, error) {
	return awsx.ListAll(ctx,
		func(ctx context.Context, token *string) (*eks.DescribeAddonVersionsOutput, error) {
			return c.EKS.DescribeAddonVersions(ctx, &eks.DescribeAddonVersionsInput{
				AddonName:         aws.String(addon),
				KubernetesVersion: aws.String(version.String()),
				NextToken:         token,
			})
		},
		func(out *eks.DescribeAddonVersionsOutput) ([]ekstypes.AddonInfo, *string) {
			return out.Addons, out.NextToken
		},
	)
}

// latestAddon returns the newest version of an add-on that is compatible
// with a Kubernetes version, or "" when EKS publishes none. Every cluster
// of the run in the same region and on the same version shares one call
// for an add-on. EKS documents no order for the versions, so the newest is
// found by comparison.
func (f *Fetcher) latestAddon(ctx context.Context, c *awsx.Clients, addon string, version Version) (string, error) {
	key := addonKey{region: c.Region, addon: addon, version: version}
	return f.latestAddons.Get(ctx, key, func(ctx context.Context) (string, error) {
		infos, err := addonCatalogue(ctx, c, addon, version)
		if err != nil {
			return "", err
		}
		latest := ""
		for _, info := range infos {
			for _, v := range info.AddonVersions {
				if candidate := aws.ToString(v.AddonVersion); latest == "" || CompareAddonVersions(candidate, latest) > 0 {
					latest = candidate
				}
			}
		}
		return latest, nil
	})
}
