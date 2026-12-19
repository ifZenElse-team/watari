#!/usr/bin/env bash
# published.sh REF RUN_ID: whether ghcr.io/<repository>:<tag> (an image or a
# chart of a release) is already published, and by whom. Prints one line:
#
#   absent              no such tag (also when the package does not exist yet)
#   this-run <digest>   published by an earlier attempt of the run RUN_ID: its
#                       annotation space.ifzenelse.watari.release-run is RUN_ID
#
# Exit code 0 for both. A tag published by anything else (another run, a push by
# hand, a version without the annotation) is exit code 2, with an error; any
# other answer of the registry (an error, a refused token) is exit code 1:
# "absent" is never a guess. GH_TOKEN reads the packages (packages: read).
set -euo pipefail

ref=${1:?usage: published.sh REF RUN_ID}
run=${2:?usage: published.sh REF RUN_ID}
: "${GH_TOKEN:?GH_TOKEN is not set}"
# The annotation the release workflow puts on the image index and the chart.
key=space.ifzenelse.watari.release-run

case "$ref" in
  ghcr.io/*:*) ;;
  *) echo "published.sh: ${ref}: not ghcr.io/<repository>:<tag>" >&2; exit 1 ;;
esac
path=${ref#ghcr.io/}
repo=${path%:*}
tag=${path##*:}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

code=$(curl -sS -o "$tmp/token.json" -w '%{http_code}' -u "x:${GH_TOKEN}" \
  "https://ghcr.io/token?service=ghcr.io&scope=repository:${repo}:pull")
if [ "$code" != 200 ]; then
  echo "published.sh: ${ref}: the registry refused a token (HTTP ${code})" >&2
  exit 1
fi
token=$(jq -er .token "$tmp/token.json")

accept='application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json'
accept+=', application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json'
code=$(curl -sS -o "$tmp/manifest.json" -w '%{http_code}' \
  -H "Authorization: Bearer ${token}" -H "Accept: ${accept}" \
  "https://ghcr.io/v2/${repo}/manifests/${tag}")
case "$code" in
  404)
    echo absent
    exit 0
    ;;
  200) ;;
  *)
    echo "published.sh: ${ref}: unexpected answer of the registry (HTTP ${code})" >&2
    head -c 500 "$tmp/manifest.json" >&2 || true
    exit 1
    ;;
esac

# The digest of the manifest is the SHA-256 of its bytes as served.
digest="sha256:$(sha256sum "$tmp/manifest.json" | cut -d' ' -f1)"
by=$(jq -r --arg k "$key" '.annotations[$k] // ""' "$tmp/manifest.json")
if [ "$by" = "$run" ]; then
  echo "this-run ${digest}"
  exit 0
fi
echo "published.sh: ${ref} is already published (${digest}, run ${by:-unknown}); a published version is not replaced: release a new version" >&2
exit 2
