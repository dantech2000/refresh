package health

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"

	"github.com/dantech2000/refresh/internal/apidoc"
	"github.com/dantech2000/refresh/internal/awsx"
	"github.com/dantech2000/refresh/internal/fleet"
)

// The control-plane thresholds. etcd is the blocking signal: at its limit
// the database goes read-only, which AWS documents (see etcdLimit). The API
// server rates only warn, and only above a request floor so an idle
// cluster does not trip on a handful of errors.
const (
	etcdFailPercent     = 95.0
	etcdWarnPercent     = 80.0
	apiServer5xxPercent = 2.0
	apiServer429Percent = 1.0
	apiServerMinReqs    = 1000.0
	controlPlaneWindow  = 15 * time.Minute
)

// etcdLimit returns the size of the etcd database of a cluster, in GB, by
// the scaling tier of its control plane, and whether the tier is known.
//
// The EKS User Guide, "Amazon EKS Provisioned Control Plane"
// (https://docs.aws.amazon.com/eks/latest/userguide/eks-provisioned-control-plane.html),
// gives a cluster database size of 16 GB for the tiers XL, 2XL, 4XL, and
// 8XL, and says that "Standard control plane mode supports up to 8 GB of
// cluster database (etcd) size". DescribeCluster reports the tier in
// controlPlaneScalingConfig.tier: standard, tier-xl, tier-2xl, tier-4xl, or
// tier-8xl (EKS API Reference, ControlPlaneScalingConfig). The guide says
// that every cluster is in Standard mode until it opts in, so a cluster
// with no scaling config is in Standard mode.
//
// The guide does not say whether a GB is 10^9 or 2^30 bytes, and the unit
// is not confirmed. The check reads it as decimal (8e9 and 16e9 bytes) on
// purpose: that is the smaller limit, so the check blocks earlier rather
// than later. Read as GiB, the Fail threshold of 95 percent of 8 GiB
// (8.16e9 bytes) would be above a real limit of 8e9 bytes.
//
// A tier that refresh does not know, or a cluster that was not read, gets
// the limit of Standard mode, which is the smaller one: the check then
// fails early rather than late.
func etcdLimit(c fleet.Cluster, have fleet.State) (gb float64, known bool) {
	const standard, provisioned = 8, 16
	if have != fleet.Collected {
		return standard, false
	}
	switch ekstypes.ProvisionedControlPlaneTier(c.ControlPlaneTier) {
	case "", ekstypes.ProvisionedControlPlaneTierStandard:
		return standard, true
	case ekstypes.ProvisionedControlPlaneTierTierXl, ekstypes.ProvisionedControlPlaneTierTier2xl,
		ekstypes.ProvisionedControlPlaneTierTier4xl, ekstypes.ProvisionedControlPlaneTierTier8xl:
		return provisioned, true
	}
	return standard, false
}

// controlPlaneQueries are the AWS/EKS metrics the check reads, with the
// statistic for each: the maximum of a gauge, the sum of a counter.
var controlPlaneQueries = []struct{ id, metric, stat string }{
	{"etcd", "etcd_mvcc_db_total_size_in_use_in_bytes", "Maximum"},
	{"req_total", "apiserver_request_total", "Sum"},
	{"req_5xx", "apiserver_request_total_5XX", "Sum"},
	{"req_429", "apiserver_request_total_429", "Sum"},
	{"pending", "scheduler_pending_pods", "Maximum"},
}

// ControlPlane checks the EKS control plane from its free CloudWatch
// metrics: the etcd database against its limit, and the API server
// error and throttle rates over the last 15 minutes. A control plane that
// emits no metrics, which is one below 1.28, is skipped.
func ControlPlane() Check {
	return Check{Name: "ControlPlane", Blocking: true, Run: runControlPlane}
}

// controlPlaneMetrics are the metrics of the window. A Known flag tells a
// measured zero from a metric that was not emitted.
type controlPlaneMetrics struct {
	etcdBytes, reqTotal, req5xx, req429, pending float64
	etcdKnown, pendingKnown, any                 bool
}

func runControlPlane(ctx context.Context, in *Input) Result {
	m, err := fetchControlPlaneMetrics(ctx, in, in.Snapshot.Cluster.Name)
	return controlPlaneResult(in.Snapshot, m, err)
}

// controlPlaneResult judges the metrics of the control plane of snap, or
// the error of their read.
func controlPlaneResult(snap *fleet.Snapshot, m controlPlaneMetrics, err error) Result {
	cluster := snap.Cluster.Name
	if err != nil {
		f := fleet.FailureFromError(apidoc.FailureCluster, cluster, err)
		return Result{Outcome: Unreadable, Message: "could not read the control-plane metrics: " + f.Error + failureAction(f), Failures: []apidoc.Failure{f}}
	}
	limit, known := etcdLimit(snap.Cluster, snap.Have.Cluster)
	r := evaluateControlPlane(m, limit)
	if !known && m.etcdKnown {
		tier := "the control-plane tier was not read"
		if snap.Have.Cluster == fleet.Collected {
			tier = fmt.Sprintf("the control-plane tier %q is not known", snap.Cluster.ControlPlaneTier)
		}
		r.Details = append(r.Details, tier+fmt.Sprintf("; the check uses the %.0f GB limit of Standard mode", limit))
	}
	return r
}

// failureAction names the IAM action of a failed AWS read, for a message.
func failureAction(f apidoc.Failure) string {
	if f.Operation == "" {
		return ""
	}
	return " (" + f.Operation + ")"
}

func fetchControlPlaneMetrics(ctx context.Context, in *Input, cluster string) (controlPlaneMetrics, error) {
	end := in.Now
	start := end.Add(-controlPlaneWindow)
	queries := make([]cwtypes.MetricDataQuery, 0, len(controlPlaneQueries))
	for _, q := range controlPlaneQueries {
		queries = append(queries, cwtypes.MetricDataQuery{
			Id: aws.String(q.id),
			MetricStat: &cwtypes.MetricStat{
				Metric: &cwtypes.Metric{
					Namespace:  aws.String("AWS/EKS"),
					MetricName: aws.String(q.metric),
					Dimensions: []cwtypes.Dimension{{Name: aws.String("ClusterName"), Value: aws.String(cluster)}},
				},
				Period: aws.Int32(int32(controlPlaneWindow.Seconds())),
				Stat:   aws.String(q.stat),
			},
		})
	}
	results, err := metricData(ctx, in.Clients.CloudWatch, &cloudwatch.GetMetricDataInput{
		StartTime: aws.Time(start), EndTime: aws.Time(end), MetricDataQueries: queries,
	})
	if err != nil {
		return controlPlaneMetrics{}, err
	}
	var m controlPlaneMetrics
	for _, r := range results {
		if len(r.Values) == 0 {
			continue
		}
		m.any = true
		switch aws.ToString(r.Id) {
		case "etcd":
			m.etcdBytes, m.etcdKnown = slices.Max(r.Values), true
		case "req_total":
			m.reqTotal = sumOf(r.Values)
		case "req_5xx":
			m.req5xx = sumOf(r.Values)
		case "req_429":
			m.req429 = sumOf(r.Values)
		case "pending":
			m.pending, m.pendingKnown = slices.Max(r.Values), true
		}
	}
	return m, nil
}

// evaluateControlPlane is the rule, apart from the read. limitGB is the
// size of the etcd database at which it goes read-only.
func evaluateControlPlane(m controlPlaneMetrics, limitGB float64) Result {
	if !m.any {
		return Result{Outcome: Skipped, Message: "control-plane metrics not emitted (EKS 1.28+ on a supported platform version)"}
	}
	r := Result{Outcome: Pass, Message: "control plane healthy"}
	if m.etcdKnown {
		pct := m.etcdBytes / (limitGB * 1e9) * 100
		r.Details = append(r.Details, fmt.Sprintf("etcd database %.1f%% of the %.0f GB limit (%.2f GB in use)", pct, limitGB, m.etcdBytes/1e9))
		switch {
		case pct >= etcdFailPercent:
			r.Outcome, r.Message = Fail, fmt.Sprintf("etcd database near the %.0f GB read-only limit (%.1f%%); compact it before a change", limitGB, pct)
		case pct >= etcdWarnPercent:
			r.Outcome, r.Message = Warn, fmt.Sprintf("etcd database growing toward the %.0f GB limit (%.1f%%)", limitGB, pct)
		default:
			r.Message = fmt.Sprintf("etcd %.0f%% of %.0f GB", pct, limitGB)
		}
	} else {
		r.Details = append(r.Details, "etcd size metric not reported")
	}
	if m.reqTotal >= apiServerMinReqs {
		errPct := m.req5xx / m.reqTotal * 100
		r.Details = append(r.Details, fmt.Sprintf("API server 5xx rate %.2f%% (%.0f of %.0f requests)", errPct, m.req5xx, m.reqTotal))
		if errPct >= apiServer5xxPercent && r.Outcome == Pass {
			r.Outcome, r.Message = Warn, fmt.Sprintf("elevated API server error rate (%.2f%% 5xx)", errPct)
		}
		if throttled := m.req429 / m.reqTotal * 100; throttled >= apiServer429Percent && r.Outcome == Pass {
			r.Outcome, r.Message = Warn, fmt.Sprintf("API server is throttling requests (%.1f%% 429)", throttled)
		}
	}
	if m.req429 > 0 {
		r.Details = append(r.Details, fmt.Sprintf("API server throttled %.0f requests (429) in the window", m.req429))
	}
	if m.pendingKnown && m.pending > 0 {
		r.Details = append(r.Details, fmt.Sprintf("scheduler pending pods: %.0f", m.pending))
	}
	return r
}

// metricData reads every page of one GetMetricData call.
func metricData(ctx context.Context, cw *cloudwatch.Client, in *cloudwatch.GetMetricDataInput) ([]cwtypes.MetricDataResult, error) {
	pages, err := awsx.ListAll(ctx,
		func(ctx context.Context, token *string) (*cloudwatch.GetMetricDataOutput, error) {
			page := *in
			page.NextToken = token
			return cw.GetMetricData(ctx, &page)
		},
		func(out *cloudwatch.GetMetricDataOutput) ([]cwtypes.MetricDataResult, *string) {
			return out.MetricDataResults, out.NextToken
		},
	)
	if err != nil {
		return nil, err
	}
	return checkedMetrics(pages)
}

func checkedMetrics(pages []cwtypes.MetricDataResult) ([]cwtypes.MetricDataResult, error) {
	for _, p := range pages {
		switch p.StatusCode {
		case "", cwtypes.StatusCodeComplete, cwtypes.StatusCodePartialData:
		default:
			return nil, fmt.Errorf("CloudWatch query %s failed (%s)", aws.ToString(p.Id), p.StatusCode)
		}
	}
	series := mergeMetricPages(pages)
	for _, r := range series {
		if r.StatusCode == cwtypes.StatusCodePartialData {
			return nil, fmt.Errorf("CloudWatch query %s returned incomplete data", aws.ToString(r.Id))
		}
	}
	return series, nil
}

// A query may span pages. Preserve page order for newest-first reads
// and collect all samples before computing maxima, sums and averages.
func mergeMetricPages(pages []cwtypes.MetricDataResult) []cwtypes.MetricDataResult {
	byID := make(map[string]int, len(pages))
	var series []cwtypes.MetricDataResult
	for _, part := range pages {
		id := aws.ToString(part.Id)
		i, ok := byID[id]
		if !ok {
			byID[id] = len(series)
			series = append(series, part)
			continue
		}
		r := &series[i]
		r.Values = append(r.Values, part.Values...)
		r.Timestamps = append(r.Timestamps, part.Timestamps...)
		r.Messages = append(r.Messages, part.Messages...)
		r.StatusCode = part.StatusCode
	}
	return series
}

func sumOf(values []float64) float64 {
	total := 0.0
	for _, v := range values {
		total += v
	}
	return total
}
