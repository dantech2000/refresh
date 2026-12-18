#!/bin/sh
# run.sh starts AWS Emulator, runs a command with the AWS SDK pointed at
# it, and stops the emulator when the command exits.
#
#   tools/emulator/run.sh <emulator version> <tool directory> <command> [args...]
#
# AWS Emulator (https://github.com/aws/aws-emulator) answers the AWS APIs on
# a local HTTPS endpoint, with one account, 000000000000, and no Kubernetes
# behind an EKS cluster. fetch.sh downloads and verifies its Debian package
# the first time. On Linux the binary of the package runs as a process; on
# another system it runs in a Docker image built from Dockerfile, next to
# this script, and EMULATOR_PORT (default 19297) is its port.
#
# The emulator writes its credentials, its configuration, and its CA
# certificate under the HOME of this run: ~/.aws is not read or touched.
# The command gets the AWS variables that point at the emulator, no
# variable of a real account, and REFRESH_EMULATOR_ENDPOINT, the endpoint
# that the checks of test/emulator compare with AWS_ENDPOINT_URL before
# they change anything.
set -eu

version=$1
mkdir -p "$2"
tools=$(cd "$2" && pwd)
shift 2
here=$(dirname "$0")

deb=$(sh "$here/fetch.sh" "$version" "$tools")
bin="$tools/aws-emulator-$version"
if [ ! -x "$bin" ]; then
  unpack=$(mktemp -d)
  # dpkg-deb on Debian and Ubuntu; elsewhere ar and a tar that reads xz,
  # such as the bsdtar of macOS.
  if command -v dpkg-deb >/dev/null; then
    dpkg-deb -x "$deb" "$unpack"
  else
    (cd "$unpack" && ar x "$deb" && tar -xf data.tar.*)
  fi
  mv "$unpack/opt/aws-emulator/bin/aws-emulator" "$bin"
  rm -rf "$unpack"
fi

dir=$(mktemp -d)
home="$dir/home"
mkdir -p "$home"
pid=
container=
cleanup() {
  if [ -n "$pid" ]; then
    kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
  fi
  if [ -n "$container" ]; then
    docker stop "$container" >/dev/null 2>&1 || true
  fi
  rm -rf "$dir"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# The emulator stops by itself after an hour with no request, should this
# script die before its trap runs.
idle=3600
log="$dir/emulator.log"

if [ "$(uname -s)" = Linux ]; then
  HOME="$home" "$bin" -p 0 --telemetry off --idle-timeout "$idle" >"$log" 2>&1 &
  pid=$!
else
  image="refresh-aws-emulator:$version"
  if ! docker image inspect "$image" >/dev/null 2>&1; then
    context="$dir/image"
    mkdir -p "$context"
    cp "$bin" "$context/aws-emulator"
    docker build -q -t "$image" -f "$here/Dockerfile" "$context" >/dev/null
    rm -rf "$context"
  fi
  port=${EMULATOR_PORT:-19297}
  container="refresh-emulator-$$"
  docker run -d --rm --name "$container" --memory=2g --memory-swap=2g \
    -p "127.0.0.1:$port:$port" "$image" -p "$port" --idle-timeout "$idle" >/dev/null
fi

# The emulator prints one JSON line with its endpoint when it serves.
endpoint=
tries=0
while [ -z "$endpoint" ]; do
  if [ -n "$container" ]; then
    docker logs "$container" >"$log" 2>&1 || true
  elif ! kill -0 "$pid" 2>/dev/null; then
    cat "$log" >&2
    echo "run.sh: the emulator exited before it served" >&2
    exit 1
  fi
  endpoint=$(sed -n 's/.*"endpoint_url":"\([^"]*\)".*/\1/p' "$log" | head -n 1)
  tries=$((tries + 1))
  if [ -z "$endpoint" ] && [ "$tries" -ge 300 ]; then
    cat "$log" >&2
    echo "run.sh: the emulator did not serve within 30s" >&2
    exit 1
  fi
  [ -n "$endpoint" ] || sleep 0.1
done
port=${endpoint##*:}
files="$home/.aws/emulator/$port"
if [ -n "$container" ]; then
  mkdir -p "$files"
  docker cp -q "$container:/home/emulator/.aws/emulator/$port/." "$files"
  # Inside the container the emulator listens on all addresses; the host
  # reaches it on the loopback address that docker run published.
  endpoint="https://127.0.0.1:$port"
fi

if ! curl -fsS --cacert "$files/ca.pem" "$endpoint/__admin/health" >/dev/null; then
  cat "$log" >&2
  echo "run.sh: the emulator does not answer its health check" >&2
  exit 1
fi

printf '[default]\nregion = us-east-1\n' >"$dir/config"
unset AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN AWS_PROFILE AWS_DEFAULT_PROFILE AWS_ROLE_ARN AWS_WEB_IDENTITY_TOKEN_FILE
export AWS_ENDPOINT_URL="$endpoint"
export REFRESH_EMULATOR_ENDPOINT="$endpoint"
export AWS_SHARED_CREDENTIALS_FILE="$files/emulator_credentials"
export AWS_CONFIG_FILE="$dir/config"
export AWS_CA_BUNDLE="$files/ca.pem"
export AWS_EC2_METADATA_DISABLED=true
export AWS_DISABLE_HOST_PREFIX_INJECTION=true
export AWS_REGION=us-east-1
export AWS_DEFAULT_REGION=us-east-1
echo "run.sh: AWS Emulator $version at $endpoint" >&2

"$@"
