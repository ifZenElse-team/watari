#!/usr/bin/env bash
# build-binaries.sh VERSION [OUT_DIR]: the static linux binaries of a build and
# the files published next to them.
#
#   watari-linux-<arch>   the operator/controller/instance binary (cmd/watari)
#   bannin-linux-<arch>   the agent for VPN servers (bannin/cmd/bannin)
#   bannin.service, config.example.yaml, config.example.ru.yaml, install.sh
#                         the agent's unit, example configs and installer
#   egresses.yaml         the CRD (deploy/crd/egresses.yaml)
#   THIRD_PARTY_LICENSES.tar.gz
#                         the licenses of the third-party modules in the
#                         binaries (THIRD_PARTY_LICENSES/, kept up to date by
#                         hack/third-party-licenses.sh) and the project's LICENSE
#
# <arch> is amd64 and arm64. The names of the agent files are the ones
# bannin/deploy/install.sh downloads. The module path comes from go.mod.
set -euo pipefail

version=${1:?usage: build-binaries.sh VERSION [OUT_DIR]}
cd "$(dirname "$0")/../.."
out=${2:-dist}
mkdir -p "$out"

module=$(go list -m)
export CGO_ENABLED=0 GOOS=linux

for arch in amd64 arm64; do
  GOARCH=$arch go build -trimpath \
    -ldflags "-s -w -X ${module}/internal/app.Version=${version}" \
    -o "$out/watari-linux-$arch" ./cmd/watari
  GOARCH=$arch go build -trimpath \
    -ldflags "-s -w -buildid= -X ${module}/bannin/internal/version.Version=${version}" \
    -o "$out/bannin-linux-$arch" ./bannin/cmd/bannin
done

cp bannin/deploy/bannin.service bannin/deploy/config.example.yaml \
  bannin/deploy/config.example.ru.yaml bannin/deploy/install.sh "$out/"
cp deploy/crd/egresses.yaml "$out/egresses.yaml"
# The MIT and BSD licenses of the modules ask for their text to go with the
# binaries.
[ -s THIRD_PARTY_LICENSES/MODULES.txt ] || { echo "THIRD_PARTY_LICENSES/ is empty" >&2; exit 1; }
tar -czf "$out/THIRD_PARTY_LICENSES.tar.gz" LICENSE THIRD_PARTY_LICENSES
listed=$(tar -tzf "$out/THIRD_PARTY_LICENSES.tar.gz")
grep -qx 'THIRD_PARTY_LICENSES/MODULES.txt' <<<"$listed" ||
  { echo "THIRD_PARTY_LICENSES.tar.gz has no MODULES.txt" >&2; exit 1; }

# The binaries report the version they were built with (install.sh checks the
# agent's "bannin <version> " line). Only where the build machine can run them.
if [ "$(uname -s)" = Linux ]; then
  case "$(uname -m)" in
    x86_64) host=amd64 ;;
    aarch64) host=arm64 ;;
    *) host= ;;
  esac
  if [ -n "$host" ]; then
    got=$("$out/bannin-linux-$host" version)
    echo "$got"
    case "$got" in
      "bannin ${version} "*) ;;
      *) echo "the agent binary does not report version ${version}" >&2; exit 1 ;;
    esac
    got=$("$out/watari-linux-$host" -version)
    echo "watari $got"
    [ "$got" = "$version" ] || { echo "the watari binary does not report version ${version}" >&2; exit 1; }
  fi
fi

ls -l "$out"
