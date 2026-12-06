#!/bin/sh
# run.sh starts a KWOK cluster, runs a command with REFRESH_KWOK_KUBECONFIG
# set to the kubeconfig of the cluster, and deletes the cluster when the
# command exits.
#
#   tools/kwok/run.sh <kwok version> <tool directory> <command> [args...]
#
# KWOK (https://kwok.sigs.k8s.io) runs a real etcd, kube-apiserver,
# kube-controller-manager, and kube-scheduler, and fakes the nodes and the
# kubelets. kwokctl is built from source at the version given, into the
# tool directory, the first time. The control-plane binaries are downloaded
# by kwokctl into its own cache (~/.kwok) the first time.
#
# The kubeconfig is a file of this run: ~/.kube/config is not touched.
# kwok.yaml, next to this script, is the configuration of the cluster.
#
# KWOK_RUNTIME is the runtime of the cluster. The default, binary, runs the
# control plane as processes and needs no container engine.
#
# KWOK_KUBE_VERSION is the Kubernetes version of the control plane, such as
# v1.32.0. kwokctl reads it. The default is the one of the kwokctl version.
set -eu

version=$1
tools=$2
shift 2

kwokctl="$tools/kwokctl-$version"
if [ ! -x "$kwokctl" ]; then
  mkdir -p "$tools"
  bin=$(mktemp -d)
  GOBIN="$bin" go install "sigs.k8s.io/kwok/cmd/kwokctl@$version"
  mv "$bin/kwokctl" "$kwokctl"
  rmdir "$bin"
fi

dir=$(mktemp -d)
name="refresh-$$"
kubeconfig="$dir/kubeconfig"
cleanup() {
  "$kwokctl" delete cluster --name "$name" --kubeconfig "$kubeconfig" >"$dir/delete.log" 2>&1 || cat "$dir/delete.log" >&2
  rm -rf "$dir"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

if ! "$kwokctl" --config "$(dirname "$0")/kwok.yaml" create cluster --name "$name" --runtime "${KWOK_RUNTIME:-binary}" \
  --kubeconfig "$kubeconfig" --wait 2m >"$dir/create.log" 2>&1; then
  cat "$dir/create.log" >&2
  echo "run.sh: kwokctl could not create the cluster" >&2
  exit 1
fi

# The directory of the cluster holds the process IDs of the control plane
# of the binary runtime. A test pauses the controller manager through it.
REFRESH_KWOK_KUBECONFIG="$kubeconfig" REFRESH_KWOK_CLUSTER_DIR="${KWOK_WORKDIR:-$HOME/.kwok}/clusters/$name" "$@"
