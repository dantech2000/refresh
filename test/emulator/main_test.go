//go:build emulatorcheck

package emulator_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/aws-sdk-go-v2/service/servicequotas"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// emulatorAccount is the one account of AWS Emulator.
const emulatorAccount = "000000000000"

// region is the region of every check. The emulator keeps no region apart
// from another, so one is enough.
const region = "us-east-1"

// roleARN is the role of the clusters and nodegroups. The emulator does not
// require that it exists.
const roleARN = "arn:aws:iam::" + emulatorAccount + ":role/refresh-emulator"

// vcpuQuota is the EC2 On-Demand Standard vCPU quota (L-1216C47A) that
// TestMain asks for. The emulator starts at 5, which every roll of a
// nodegroup in two zones would pass, and the checks run in parallel in one
// account. The emulator approves the request within seconds.
const vcpuQuota = 64

// binary is the refresh binary of the checks, and cfg the AWS configuration
// of the seeding. TestMain sets both before any test runs.
var (
	binary string
	cfg    aws.Config
)

// TestMain refuses to run anywhere but against the emulator of run.sh,
// then builds the binary once. REFRESH_EMULATOR_BINARY names a binary to
// test in place of a build.
func TestMain(m *testing.M) {
	ctx := context.Background()
	if err := checkEmulator(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "emulator checks:", err)
		fmt.Fprintln(os.Stderr, "run them with: task test:emulator")
		os.Exit(1)
	}
	if err := raiseQuota(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "emulator checks:", err)
		os.Exit(1)
	}
	dir, err := os.MkdirTemp("", "refresh-emulator")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	binary = os.Getenv("REFRESH_EMULATOR_BINARY")
	if binary == "" {
		binary = filepath.Join(dir, "refresh")
		build := exec.Command("go", "build", "-o", binary, "../../cmd/refresh") //nolint:gosec,noctx // fixed arguments; nothing to cancel it
		build.Stderr = os.Stderr
		if err := build.Run(); err != nil {
			fmt.Fprintln(os.Stderr, "building the binary:", err)
			_ = os.RemoveAll(dir)
			os.Exit(1)
		}
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// checkEmulator returns an error unless the AWS SDK of this process
// reaches the emulator that run.sh started. The checks create resources,
// and they must never create them in a real account.
func checkEmulator(ctx context.Context) error {
	endpoint := os.Getenv("REFRESH_EMULATOR_ENDPOINT")
	if endpoint == "" {
		return errors.New("REFRESH_EMULATOR_ENDPOINT is not set")
	}
	if got := os.Getenv("AWS_ENDPOINT_URL"); got != endpoint {
		return fmt.Errorf("AWS_ENDPOINT_URL is %q, not the emulator endpoint %q", got, endpoint)
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() != "127.0.0.1" {
		return fmt.Errorf("the emulator endpoint %q is not on 127.0.0.1", endpoint)
	}
	cfg, err = config.LoadDefaultConfig(ctx, config.WithRegion(region))
	if err != nil {
		return fmt.Errorf("loading the AWS configuration: %w", err)
	}
	id, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return fmt.Errorf("asking the emulator who we are: %w", err)
	}
	if got := aws.ToString(id.Account); got != emulatorAccount {
		return fmt.Errorf("the account is %s, not the emulator account %s", got, emulatorAccount)
	}
	return nil
}

// raiseQuota raises the vCPU quota of the emulator to vcpuQuota, and waits
// until the emulator reports it.
func raiseQuota(ctx context.Context) error {
	sq := servicequotas.NewFromConfig(cfg)
	in := &servicequotas.GetServiceQuotaInput{ServiceCode: aws.String("ec2"), QuotaCode: aws.String("L-1216C47A")}
	if _, err := sq.RequestServiceQuotaIncrease(ctx, &servicequotas.RequestServiceQuotaIncreaseInput{
		ServiceCode: in.ServiceCode, QuotaCode: in.QuotaCode, DesiredValue: aws.Float64(vcpuQuota),
	}); err != nil {
		return fmt.Errorf("asking for %d vCPUs: %w", vcpuQuota, err)
	}
	for range 60 {
		out, err := sq.GetServiceQuota(ctx, in)
		if err != nil {
			return fmt.Errorf("reading the vCPU quota: %w", err)
		}
		if aws.ToFloat64(out.Quota.Value) >= vcpuQuota {
			return nil
		}
		time.Sleep(time.Second)
	}
	return fmt.Errorf("the emulator did not raise the vCPU quota to %d within a minute", vcpuQuota)
}

// skipKnown skips a check that meets a gap of the emulator, unless
// REFRESH_EMULATOR_KNOWN is 1.
func skipKnown(t *testing.T, gap string) {
	t.Helper()
	if os.Getenv("REFRESH_EMULATOR_KNOWN") != "1" {
		t.Skipf("a gap of the emulator: %s (REFRESH_EMULATOR_KNOWN=1 runs it)", gap)
	}
}

// cluster is what a check seeded: a cluster with one nodegroup and add-ons.
type cluster struct {
	name      string
	version   string
	nodegroup string
	// addons maps each add-on to the version it was created at.
	addons map[string]string
}

// seed creates a cluster at version with one nodegroup of one node, and
// each add-on at the oldest version that the emulator offers for version,
// so that refresh has an update to make. The emulator reports coredns as
// DEGRADED on a cluster with no node, as EKS does, and one t4g.small keeps
// a roll inside its vCPU quota of 5.
func seed(t *testing.T, name, version string, addons ...string) cluster {
	t.Helper()
	ctx := t.Context()
	ec2c := ec2.NewFromConfig(cfg)
	eksc := eks.NewFromConfig(cfg)

	vpc, err := ec2c.CreateVpc(ctx, &ec2.CreateVpcInput{CidrBlock: aws.String("10.0.0.0/16")})
	if err != nil {
		t.Fatalf("creating the VPC: %v", err)
	}
	var subnets []string
	for i, zone := range []string{"a", "b"} {
		out, err := ec2c.CreateSubnet(ctx, &ec2.CreateSubnetInput{
			VpcId:            vpc.Vpc.VpcId,
			CidrBlock:        aws.String(fmt.Sprintf("10.0.%d.0/24", i+1)),
			AvailabilityZone: aws.String(region + zone),
		})
		if err != nil {
			t.Fatalf("creating a subnet: %v", err)
		}
		subnets = append(subnets, aws.ToString(out.Subnet.SubnetId))
	}

	if _, err := eksc.CreateCluster(ctx, &eks.CreateClusterInput{
		Name:               aws.String(name),
		Version:            aws.String(version),
		RoleArn:            aws.String(roleARN),
		ResourcesVpcConfig: &ekstypes.VpcConfigRequest{SubnetIds: subnets},
	}); err != nil {
		t.Fatalf("creating cluster %s: %v", name, err)
	}
	fast := func(minDelay, maxDelay *time.Duration) { *minDelay, *maxDelay = 500*time.Millisecond, 2*time.Second }
	if err := eks.NewClusterActiveWaiter(eksc, func(o *eks.ClusterActiveWaiterOptions) { fast(&o.MinDelay, &o.MaxDelay) }).
		Wait(ctx, &eks.DescribeClusterInput{Name: aws.String(name)}, 2*time.Minute); err != nil {
		t.Fatalf("waiting for cluster %s: %v", name, err)
	}

	c := cluster{name: name, version: version, nodegroup: "ng", addons: map[string]string{}}
	if _, err := eksc.CreateNodegroup(ctx, &eks.CreateNodegroupInput{
		ClusterName:   aws.String(name),
		NodegroupName: aws.String(c.nodegroup),
		NodeRole:      aws.String(roleARN),
		Subnets:       subnets,
		AmiType:       ekstypes.AMITypesAl2023Arm64Standard,
		InstanceTypes: []string{"t4g.small"},
		ScalingConfig: &ekstypes.NodegroupScalingConfig{MinSize: aws.Int32(1), DesiredSize: aws.Int32(1), MaxSize: aws.Int32(1)},
	}); err != nil {
		t.Fatalf("creating the nodegroup of %s: %v", name, err)
	}
	if err := eks.NewNodegroupActiveWaiter(eksc, func(o *eks.NodegroupActiveWaiterOptions) { fast(&o.MinDelay, &o.MaxDelay) }).
		Wait(ctx, &eks.DescribeNodegroupInput{ClusterName: aws.String(name), NodegroupName: aws.String(c.nodegroup)}, 2*time.Minute); err != nil {
		t.Fatalf("waiting for the nodegroup of %s: %v", name, err)
	}

	for _, addon := range addons {
		out, err := eksc.DescribeAddonVersions(ctx, &eks.DescribeAddonVersionsInput{
			AddonName:         aws.String(addon),
			KubernetesVersion: aws.String(version),
		})
		if err != nil || len(out.Addons) == 0 || len(out.Addons[0].AddonVersions) < 2 {
			t.Fatalf("the emulator offers no two versions of %s for %s: %v", addon, version, err)
		}
		// The versions come newest first.
		versions := out.Addons[0].AddonVersions
		oldest := aws.ToString(versions[len(versions)-1].AddonVersion)
		if _, err := eksc.CreateAddon(ctx, &eks.CreateAddonInput{
			ClusterName:  aws.String(name),
			AddonName:    aws.String(addon),
			AddonVersion: aws.String(oldest),
		}); err != nil {
			t.Fatalf("creating %s on %s: %v", addon, name, err)
		}
		if err := eks.NewAddonActiveWaiter(eksc, func(o *eks.AddonActiveWaiterOptions) { fast(&o.MinDelay, &o.MaxDelay) }).
			Wait(ctx, &eks.DescribeAddonInput{ClusterName: aws.String(name), AddonName: aws.String(addon)}, 2*time.Minute); err != nil {
			t.Fatalf("waiting for %s on %s: %v", addon, name, err)
		}
		c.addons[addon] = oldest
	}
	return c
}

// result is one run of the binary.
type result struct {
	args     []string
	code     int
	out, err []byte
}

func (r result) String() string {
	return fmt.Sprintf("refresh %s: exit %d\nstdout:\n%s\nstderr:\n%s", strings.Join(r.args, " "), r.code, r.out, r.err)
}

// run runs the binary with args against the emulator. It gives the binary
// no kubeconfig, no context, and no setting of the developer.
func run(t *testing.T, args ...string) result {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...) //nolint:gosec // the binary of this test
	env := []string{
		"KUBECONFIG=" + filepath.Join(t.TempDir(), "no-kubeconfig"),
		"REFRESH_CONFIG_HOME=" + t.TempDir(),
		"REFRESH_NO_UPDATE_CHECK=1",
		"NO_COLOR=1",
	}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "REFRESH_") && !strings.HasPrefix(kv, "KUBECONFIG=") {
			env = append(env, kv)
		}
	}
	cmd.Env = env
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	r := result{args: args}
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exit):
		r.code = exit.ExitCode()
	default:
		t.Fatalf("running refresh %s: %v", strings.Join(args, " "), err)
	}
	r.out, r.err = out.Bytes(), errOut.Bytes()
	return r
}

// document decodes the JSON document of r into v, and fails the test when
// the document lists a failure: a read that the emulator answered and
// refresh could not use.
func document(t *testing.T, r result, v any) {
	t.Helper()
	var head struct {
		Kind     string            `json:"kind"`
		Failures []json.RawMessage `json:"failures"`
	}
	if err := json.Unmarshal(r.out, &head); err != nil {
		t.Fatalf("decoding the document: %v\n%s", err, r)
	}
	if len(head.Failures) > 0 {
		t.Errorf("the %s document lists failures:\n%s", head.Kind, r)
	}
	if v != nil {
		if err := json.Unmarshal(r.out, v); err != nil {
			t.Fatalf("decoding the %s document: %v\n%s", head.Kind, err, r)
		}
	}
}

// wantCode fails the test unless r exited with one of codes.
func wantCode(t *testing.T, r result, codes ...int) {
	t.Helper()
	for _, c := range codes {
		if r.code == c {
			return
		}
	}
	t.Errorf("want an exit code in %v\n%s", codes, r)
}
