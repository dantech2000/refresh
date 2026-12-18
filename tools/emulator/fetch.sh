#!/bin/sh
# fetch.sh downloads the Debian package of AWS Emulator at a version,
# verifies its signature, and prints the path of the package.
#
#   tools/emulator/fetch.sh <version> <tool directory>
#
# The version is the one of versions.json without its build suffix, such as
# 1.0.1312 for 1.0.1312.1:
# https://downloads.aws.com/aws-emulator/packages/aws-emulator/LTS/versions.json
#
# The package is for the architecture of this machine (amd64 or arm64),
# also on macOS, where the Docker image of run.sh installs it. A package
# that is already in the tool directory is verified again and not
# downloaded again.
#
# The signature check follows the user guide
# (https://docs.aws.amazon.com/emulator/latest/userguide/getting-started-linux.html):
# the key is the AWS publishing key, and its fingerprint must be the one
# the guide prints. The key goes into a keyring of this run, never into
# the keyring of the user.
set -eu

version=$1
tools=$2

for tool in curl gpg; do
  if ! command -v "$tool" >/dev/null; then
    echo "fetch.sh: $tool is not installed" >&2
    exit 1
  fi
done

fingerprint=98BCF336A3BE53B734E967C52E5BF49BD940F624
base=https://downloads.aws.com/aws-emulator/packages/aws-emulator/LTS

case $(uname -m) in
  x86_64 | amd64) arch=amd64 ;;
  aarch64 | arm64) arch=arm64 ;;
  *)
    echo "fetch.sh: no package of AWS Emulator for $(uname -m)" >&2
    exit 1
    ;;
esac

name="aws-emulator_${version}-1_${arch}.deb"
deb="$tools/$name"
mkdir -p "$tools"

if [ ! -f "$deb" ] || [ ! -f "$deb.sig" ]; then
  curl -fsSL -o "$deb.part" "$base/$name"
  curl -fsSL -o "$deb.sig" "$base/$name.sig"
  mv "$deb.part" "$deb"
fi

gnupg=$(mktemp -d)
trap 'rm -rf "$gnupg"' EXIT
curl -fsSL -o "$gnupg/key.asc" https://downloads.aws.com/keys/gpg/current.asc
GNUPGHOME="$gnupg" gpg --batch --quiet --import "$gnupg/key.asc" 2>/dev/null
# VALIDSIG names the key that made a good signature; its last field is the
# fingerprint of the primary key.
if ! GNUPGHOME="$gnupg" gpg --batch --status-fd 1 --verify "$deb.sig" "$deb" 2>/dev/null |
  grep -q "^\[GNUPG:\] VALIDSIG .* $fingerprint\$"; then
  rm -f "$deb" "$deb.sig"
  echo "fetch.sh: $name has no good signature of the key $fingerprint; deleted it" >&2
  exit 1
fi

echo "$deb"
