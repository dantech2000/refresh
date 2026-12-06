// Package kwok holds the checks that run refresh against a real Kubernetes
// API server. AWS is the fake of awsxtest. Kubernetes is a KWOK cluster
// (https://kwok.sigs.k8s.io): a real etcd, kube-apiserver,
// kube-controller-manager, and kube-scheduler, with nodes and kubelets that
// KWOK fakes. So the scheduler places the pods, the disruption controller
// computes the status of each PodDisruptionBudget, and the eviction API
// answers as it does on EKS.
//
// The checks are behind the build tag kwokcheck, and each is a
// TestKwok<Name> function. Run them with:
//
//	task test:kwok
//
// The task starts a cluster of its own with tools/kwok/run.sh, gives the
// tests its kubeconfig in REFRESH_KWOK_KUBECONFIG, and deletes the cluster
// at the end. It needs no container engine and no AWS account.
//
// A check does things that the hand-written API of kubetest cannot:
//
//   - It asks the real eviction API, with a dry run, whether it evicts each
//     pod on the nodes of the target, and compares the answer with what the
//     DrainBlockers check said.
//   - It copies what the real API holds into a world, serves it with
//     kubetest, runs the same command again, and compares the Kubernetes
//     checks. A difference means kubetest renders an object in a way that a
//     real server does not.
//   - It runs the node informers of a roll against a real watch.
//   - It breaks the connection to the API server with a proxy that refuses,
//     stalls, slows, or cuts it (the TestKwokChaos tests), and pauses the
//     controller manager so that a budget has no status or an old one.
//   - It answers single requests with an HTTP fault through a proxy that
//     ends TLS (TestKwokHTTPFaults), and runs refresh as users that real
//     RBAC rules limit (TestKwokRBAC).
//   - It plays the Kubernetes side of a roll while the fake EKS plays the
//     update (the TestKwokMidRoll tests): nodes join, pods are evicted, a
//     budget appears after the gate, the network fails in the middle.
//   - It builds clusters from a seed (TestKwokRandom) and compares
//     refresh, the eviction API, and kubetest on each. A failure prints
//     the seed. REFRESH_KWOK_SEED replays one case, and
//     REFRESH_KWOK_RANDOM_CASES sets how many a run builds. With no seed
//     the first one comes from the clock.
//   - It measures the gate and the node observer on 200 nodes and 5,000
//     pods (TestKwokScale). REFRESH_KWOK_SCALE is a share of that size.
//
// KWOK_KUBE_VERSION selects the Kubernetes version of the cluster. The
// nightly workflow runs the newest and the oldest version that EKS
// supports.
//
// A subtest that reproduces a problem that is known and not fixed is
// skipped. REFRESH_KWOK_KNOWN=1 runs it.
//
// One rule holds in every chaos test: while a budget blocks the drain, the
// gate does not say Go and the roll does not start, whatever the network
// does.
//
// The tests of one run share the cluster, and the checks of refresh read
// the whole cluster. So each test first deletes what the test before it
// made, and no test runs in parallel.
package kwok
