#!/usr/bin/env bash
# Keep PR and nightly stress jobs disjoint as packages are added.
set -euo pipefail
shard=${1:?missing shard}
count=${2:?missing count}
timeout=${3:?missing timeout}
case "$shard" in
  parity)
    # Repeated parity runs launch hundreds of instrumented subprocesses.
    export REFRESH_PARITY_FAST_EXIT=1
    packages=(./test/parity)
    ;;
  change) packages=(./internal/change ./internal/cmd/cluster ./internal/cmd/nodegroup) ;;
  rest)
    exclude='/test/parity$|/internal/change$|/internal/cmd/cluster$|/internal/cmd/nodegroup$'
    if [[ ${4:-} != --include-conventions ]]; then
      exclude+='|/test/conventions$'
    fi
    remaining=$(go list ./... | grep -Ev "$exclude")
    mapfile -t packages <<<"$remaining"
    ;;
  *) echo "Unknown shard: $shard" >&2; exit 1 ;;
esac
go test -race -count="$count" -shuffle=on -timeout="$timeout" "${packages[@]}"
