// Package emulator holds the checks that run the refresh binary against
// AWS Emulator (https://github.com/aws/aws-emulator), a local server of the
// AWS APIs that AWS builds from its own API models. The fake of awsxtest is
// written from what refresh expects of AWS. The emulator is not, so a check
// here finds a request that AWS would refuse, or a response that refresh
// cannot read, which the fake answers the way refresh expects.
//
// The checks are behind the build tag emulatorcheck, and each is a
// TestEmulator<Name> function. Run them with:
//
//	task test:emulator
//
// The task starts an emulator with tools/emulator/run.sh, at the version
// that EMULATOR_VERSION pins in Taskfile.yml, and stops it at the end. It
// needs no AWS account. On Linux it needs no container engine; on macOS
// it needs Docker.
//
// Before it changes anything, TestMain checks that the AWS SDK points at
// the emulator that run.sh started: AWS_ENDPOINT_URL is
// REFRESH_EMULATOR_ENDPOINT, on 127.0.0.1, and the account is the
// emulator's 000000000000. The checks then create their own VPC, subnets,
// clusters, nodegroups, and add-ons with the SDK, and run the binary on
// them.
//
// The emulator has no Kubernetes behind a cluster, so the Kubernetes
// checks of the gate are skipped, and test/kwok covers them. Its data is
// not the data of AWS: it invents add-on compatibilities and AMI releases,
// and its EC2 vCPU quota is 5. So a check holds refresh to what it seeded
// and to what the binary reports about its own run: the exit code, an
// empty failures list, the names of the resources, and the state that
// the emulator holds after a change. Never to a value that only the
// emulator decides.
//
// A gap of the emulator that a check meets is skipped with the version
// where it was seen. REFRESH_EMULATOR_KNOWN=1 runs those checks, to see
// whether a newer emulator closed the gap.
package emulator
