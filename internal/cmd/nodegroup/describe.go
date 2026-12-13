package nodegroup

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/awsx"
	"github.com/dantech2000/refresh/internal/cmd/fleetcmd"
	"github.com/dantech2000/refresh/internal/cmdutil"
	"github.com/dantech2000/refresh/internal/domain"
	"github.com/dantech2000/refresh/internal/fleet"
	"github.com/dantech2000/refresh/internal/kube"
	"github.com/dantech2000/refresh/internal/view"
)

type describeOptions struct {
	f   *cmdutil.Factory
	ios *cmdutil.IOStreams

	cluster       string
	nodegroup     string
	showInstances bool
	showWorkloads bool
	output        cmdutil.Format

	// target is the cluster, resolved by complete.
	target cmdutil.Target
}

func newCmdDescribe(f *cmdutil.Factory) *cobra.Command {
	o := &describeOptions{f: f, ios: f.IOStreams}
	cmd := &cobra.Command{
		Use:   "describe <nodegroup>",
		Short: "Describe one nodegroup of a cluster",
		Long: `Describe a managed nodegroup: its status, version, scaling, and the AMI
that its nodes run next to the latest recommended one. With --show-instances
the command also lists the EC2 instances of the nodegroup.

The name is exact. For a name that does not exist, the command lists the
nodegroups whose names are close.

When the AMI, the instances, or the workloads cannot be read, the command
prints what it has, and names the part under INCOMPLETE DATA or in
"failures".

The cluster comes from -c/--cluster, then REFRESH_CLUSTER, then the active
refresh context, then the current kubeconfig context.

Exit codes:
  0  Done.
  1  An error, or an interrupt.
  4  Incomplete: a part of the nodegroup could not be read. The command
     prints what it has.`,
		Example: `  refresh nodegroup describe web -c prod

  # With the EC2 instances
  refresh nodegroup describe web -c prod --show-instances`,
		Args:              cobra.MatchAll(cobra.ExactArgs(1), cmdutil.NoEmptyArgs),
		ValidArgsFunction: fleetcmd.CompleteNodegroups(f, &o.cluster, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := o.complete(args); err != nil {
				return err
			}
			if err := o.validate(); err != nil {
				return err
			}
			return o.run(cmd.Context())
		},
	}
	cmdutil.AddClusterFlag(cmd, &o.cluster)
	fleetcmd.RegisterClusterFlagCompletion(cmd, f)
	cmd.Flags().BoolVar(&o.showInstances, "show-instances", false, "List the EC2 instances of the nodegroup")
	cmd.Flags().BoolVar(&o.showWorkloads, "show-workloads", false, "Count the pods on the nodes of the nodegroup, from the Kubernetes API")
	cmdutil.AddOutputFlag(cmd, &o.output, cmdutil.FormatTable, cmdutil.FormatJSON, cmdutil.FormatYAML, cmdutil.FormatPlain)
	return cmd
}

func (o *describeOptions) complete(args []string) error {
	o.nodegroup = args[0]
	target, err := cmdutil.ResolveCluster(o.f, o.cluster, true)
	o.target = target
	return err
}

// validate checks the nodegroup name and, with --show-workloads, rejects
// a --kube-context that the kubeconfig does not have, before any AWS call.
func (o *describeOptions) validate() error {
	if err := awsx.CheckNodegroupName(o.nodegroup); err != nil {
		return err
	}
	if !o.showWorkloads {
		return nil
	}
	return kube.CheckContext(o.f.Global.Kubeconfig, o.f.Global.KubeContext)
}

func (o *describeOptions) run(ctx context.Context) error {
	ios := o.ios
	ctx, cancel := cmdutil.WithTimeout(ctx, o.f.Global.Timeout)
	defer cancel()
	read, err := fleetcmd.FetchCluster(ctx, o.f, o.target, fleet.NodegroupDetailRead(domain.NodegroupName(o.nodegroup), o.showInstances))
	if err != nil {
		return err
	}
	snap := read.Snapshot
	if snap.Nodegroups[0].State != fleet.Collected {
		return o.nodegroupError(ctx, read)
	}
	if o.showWorkloads {
		access, err := fleetcmd.ConnectKube(o.f.Kube, snap)
		if err != nil {
			return err
		}
		fleetcmd.ReportKube(ios, access)
		if access.Client != nil {
			read.Fetcher.FetchKube(ctx, access.Client, snap, fleet.KubeNeed{WorkloadsOf: o.nodegroup})
		}
	}
	nodegroup := snap.Nodegroups[0]

	doc := apidoc.NodegroupDescription{
		Cluster:   snap.Cluster.Name,
		Region:    snap.Cluster.Region,
		Nodegroup: snap.NodegroupDoc(nodegroup),
		Failures:  snap.Failures,
	}
	apidoc.SortFailures(doc.Failures)
	return cmdutil.PrintResult(ctx, ios, o.output, doc, describeView(doc), doc.Failures)
}

// nodegroupError returns the error for a nodegroup that could not be
// described. One that does not exist gets the names that are close to it,
// which costs one list call.
func (o *describeOptions) nodegroupError(ctx context.Context, read *fleetcmd.Read) error {
	snap := read.Snapshot
	if len(snap.Failures) == 0 {
		return fmt.Errorf("could not read nodegroup %s of cluster %s", o.nodegroup, snap.Cluster.Name)
	}
	failure := snap.Failures[0]
	switch failure.Reason {
	case apidoc.ReasonInterrupted:
		return cmdutil.ErrInterrupted
	case apidoc.ReasonNotFound:
	default:
		return errors.New("could not read " + view.FailureLine(failure))
	}
	// Without the list the error still says what is wrong.
	names, _ := read.Fetcher.NodegroupNames(ctx, read.Clients, snap.Cluster.Name)
	return cmdutil.NotFoundError("nodegroup", o.nodegroup, "cluster "+snap.Cluster.Name, names,
		"refresh nodegroup list -c "+snap.Cluster.Name)
}

// describeView returns the table and plain form of doc.
func describeView(doc apidoc.NodegroupDescription) view.Description {
	n := doc.Nodegroup
	d := view.Description{
		Title:    n.Name,
		Status:   view.StatusOf(n.Status),
		Label:    string(n.Status),
		Subtitle: doc.Cluster + " in " + doc.Region,
		Failures: doc.Failures,
	}
	version := view.Field{Name: "version", Value: n.Version}
	if n.VersionBehind != nil && *n.VersionBehind {
		version = view.Field{Name: "version", Value: n.Version + " (behind the control plane)", Status: view.Warn}
	}
	d.Sections = append(d.Sections, view.Section{Title: "OVERVIEW", Fields: []view.Field{
		{Name: "status", Value: string(n.Status), Status: view.StatusOf(n.Status)},
		version,
		{Name: "instance types", Value: strings.Join(n.InstanceTypes, ", ")},
		{Name: "capacity", Value: n.CapacityType},
		{Name: "created", Value: view.Time(n.CreatedAt)},
		{Name: "modified", Value: view.Time(n.ModifiedAt)},
	}})

	d.Sections = append(d.Sections,
		amiSection(n),
		scalingSection(n.Scaling),
		issuesSection(n.HealthIssues),
		instancesSection(n.Instances),
		workloadsSection(n.Workloads),
	)
	return d
}

// amiSection returns the AMI section: the AMI type and release, and the
// AMI that the nodes run next to the latest one, or unknown when the AMIs
// were not read.
func amiSection(n apidoc.Nodegroup) view.Section {
	s := view.Section{Title: "AMI", Fields: []view.Field{
		{Name: "type", Value: n.AMIType},
		{Name: "release", Value: n.ReleaseVersion},
	}}
	if n.AMI == nil {
		s.Fields = append(s.Fields, view.Field{Name: "status", Value: view.UnknownCell, Status: view.Unknown})
		return s
	}
	s.Fields = append(s.Fields,
		view.Field{Name: "status", Value: string(n.AMI.Status), Status: view.AMIStatus(n)},
		view.Field{Name: "current", Value: n.AMI.Current},
		view.Field{Name: "latest", Value: n.AMI.Latest},
	)
	return s
}

// scalingSection returns the SCALING section: the three sizes.
func scalingSection(scaling *apidoc.Scaling) view.Section {
	if scaling == nil {
		// EKS did not return the sizes: unknown, not 0.
		return view.Section{Title: "SCALING", Fields: []view.Field{
			{Name: "desired", Value: view.UnknownCell, Status: view.Unknown},
			{Name: "min", Value: view.UnknownCell, Status: view.Unknown},
			{Name: "max", Value: view.UnknownCell, Status: view.Unknown},
		}}
	}
	return view.Section{Title: "SCALING", Fields: []view.Field{
		{Name: "desired", Value: strconv.Itoa(int(scaling.Desired))},
		{Name: "min", Value: strconv.Itoa(int(scaling.Min))},
		{Name: "max", Value: strconv.Itoa(int(scaling.Max))},
	}}
}

// issuesSection returns the ISSUES section: one item for each issue that
// EKS reports for the nodegroup.
func issuesSection(issues []apidoc.Issue) view.Section {
	s := view.Section{Title: "ISSUES"}
	for _, issue := range issues {
		s.Items = append(s.Items, view.Item{Name: issue.Code, Fields: []view.Field{{Name: "message", Value: issue.Message}}})
	}
	return s
}

// instancesSection returns the INSTANCES section: one item for each EC2
// instance.
func instancesSection(instances []apidoc.Instance) view.Section {
	s := view.Section{Title: "INSTANCES"}
	for _, inst := range instances {
		s.Items = append(s.Items, view.Item{Name: inst.ID, Fields: []view.Field{
			{Name: "state", Value: inst.State, Status: view.StatusOf(inst.State)},
			{Name: "type", Value: inst.Type},
			{Name: "lifecycle", Value: inst.Lifecycle},
			{Name: "zone", Value: inst.AvailabilityZone},
			{Name: "ami", Value: inst.ImageID},
			{Name: "launched", Value: view.Time(inst.LaunchTime)},
		}})
	}
	return s
}

// workloadsSection returns the WORKLOADS section: the pod counts, or
// nothing when the workloads were not read.
func workloadsSection(w *apidoc.Workloads) view.Section {
	s := view.Section{Title: "WORKLOADS"}
	if w != nil {
		s.Fields = []view.Field{
			{Name: "pods", Value: strconv.Itoa(w.Pods)},
			{Name: "system pods", Value: strconv.Itoa(w.SystemPods)},
		}
	}
	return s
}
