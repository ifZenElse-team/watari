#!/usr/bin/env bash
# e2e-k3d.sh: end-to-end run of the operator on a CLEAN k3d cluster, with no
# external service other than the internet for probes. The layout is the
# default one: the operator in its own namespace (watari-system), the Egress
# objects in other namespaces.
#
#   1. a k3d cluster (server + 3 agent nodes; k3s enforces NetworkPolicy); the
#      watari image is built locally;
#   2. helm install of the chart into watari-system (with the
#      ValidatingAdmissionPolicies in Deny, so every step runs under them);
#   3. the VPN server is an amneziavpn/amneziawg-go container in the cluster
#      network (awg0 interface with obfuscation, NAT) with a real bannin agent
#      inside it (pinned mode: keys pinned on both sides; mixed mode while
#      a step has given it a client CA: upgrade with E2E_UPGRADE_CA, ca);
#   steps (E2E_STEPS, all by default):
#   upgrade   - runs first, on a cluster without a watari release: the
#               PUBLISHED chart E2E_FROM_VERSION (1.8.0) with its default
#               values and image, an Egress in e2e-up-fixed (fixed, 2
#               instances; a client certificate from a CA, registered by hand
#               with -uri, the agent in mixed mode: E2E_UPGRADE_CA) and one
#               in e2e-up-ds (daemonset, the pinned key), registered and
#               ok; a 1 req/s probe through each proxy; `helm upgrade
#               --reset-then-reuse-values` to the chart and image of this
#               tree with default values, as Flux applies a new chart
#               version and image.digest (E2E_UPGRADE_DIGEST): the
#               previous chart with the new image digest first, the new
#               chart E2E_UPGRADE_CHART_LAG seconds later (the VPN server
#               applies new peers late until the rollout is done:
#               E2E_UPGRADE_PEER_DELAY); the rollout gate, promotion with
#               the command of status.rollout.hint, done. Asserted: no failed
#               probe request, the peers cluster, the client fingerprint,
#               the agent's clients and the slot names unchanged, no Warning
#               event outside an allow-list, the old ConfigMaps retired,
#               the configuration generations recorded every second
#               (an intermediate one is reported) and no pod template of
#               the controller Deployment, the StatefulSet or the DaemonSet
#               changed more than once (no extra rollout, #67), the new
#               controllers' first verdict not degraded and no
#               "Kubernetes API unavailable" in their logs (#68),
#               the rollout phases recorded every second and logged by the
#               new controllers never blocked (#71), status.rollout.phase of
#               every object seen pending before its rollout went on (#85),
#               its status.version changed at most once, never back (#92),
#               the phase of a target only forward, never idle/done before
#               the rollout goes on (#95), no WARN "instance poll
#               failed" from them (#72), VERDICT/READY sane at every sample, the admission policies
#               of the tree's defaults never refuse or warn, the registration
#               by -uri survives (registerCommand now prints -uri). Then the
#               release and its objects are removed (the CRD stays) and the
#               agent is back in pinned mode, so the other steps start as on
#               a clean cluster. Skipped (with a line saying so and on the
#               final line) when the chart or image of E2E_FROM_VERSION
#               cannot be pulled; E2E_REQUIRE_UPGRADE=1 fails instead;
#   install   - helm install of this tree's chart (the policies in Deny);
#   managed   - an Egress in e2e-a (fixed, 2 instances, keySource: managed, the
#               default peers cluster, which ends with the identifier of this
#               Kubernetes cluster): objects, slots, HTTPS through the
#               proxy, the controller NetworkPolicy (the operator from another
#               namespace gets in, other pods do not); both controller pods
#               of the settled object replaced: their logs have no degraded
#               verdict and no "Kubernetes API unavailable" (#68);
#   limits    - an Egress in e2e-a registered with `bannin client add
#               -max-slots 1` (the count), the count raised to 2: within 60 s
#               the object says AgentSlotLimit with the -update command in
#               status.peers.refused; the command run at the agent -> 2/2;
#   ca        - an Egress in e2e-a with a client certificate from a CA (a
#               throw-away CA made with openssl, URI SAN), the agent in mixed
#               mode with that CA: before the registration the object says
#               AwaitingRegistration (no Warning event), registerCommand
#               identifies it by -uri (not -key); first registered with a
#               wrong -source: `bannin rejected` counts the refused
#               connections as they come (grows within 15 s), the object
#               still awaits its registration; the printed command with
#               -update, run after the object has waited E2E_REGISTER_AFTER
#               (180) s: the slot within 12 s of it (the agent applies the
#               file at once, the controller asks every 10 s), and from the
#               registration to ok, polled every second, the verdict is
#               never critical and the controller logs no outage; the
#               certificate reissued with a new key: the object stays ok;
#   firststart - an ordinary first start: an Egress in e2e-a with 2 instances
#               whose controller key is NOT registered at the agent when it
#               is created; registered (the printed command) after
#               E2E_FIRSTSTART_WAIT (60) s; from the creation to ok 2/2,
#               polled every second: never critical, no Warning event of the
#               object, no outage in the controller's log, and the second
#               slot within 15 s of the first; then deleted and applied
#               again at once (its pods still terminating): never critical,
#               no Warning event of the new object (by UID), never ok
#               before its registration, never the previous object's key;
#   addserver - a second VPN server (a second container) added to a healthy
#               Egress: awaiting its registration, then registered; no
#               Warning event, one ServerAdded and one ServerIntroduced;
#               then removed from the object: its slots at the second agent
#               released within the bound, SlotsReleasing and SlotsReleased
#               naming it, no Warning event, verdict ok throughout;
#   multi     - a second Egress with the same name in e2e-b (daemonset mode) and
#               a second one in e2e-a: independent objects, kubectl get egress
#               -A, the node-reader binding lists every controller;
#   metrics   - the chart's ServiceMonitor, PodMonitor, PrometheusRule and
#               dashboard ConfigMap render (the ConfigMap passes a
#               server-side dry run); two Egress objects in e2e-m with
#               spec.metrics.enabled; a plain Prometheus (E2E_PROM_IMAGE,
#               no Prometheus Operator) with the scrape configuration of
#               docs/operator.md verbatim and the chart's alerts as a
#               rules file; traffic through both proxies; then every
#               dashboard query that must have data has some (the operator,
#               controller and instance targets up, the agent's metrics
#               through the controllers among them), the others (data only
#               after an event or a failure) and every alert expression run
#               without error, every rule is loaded and healthy; then the
#               objects and Prometheus are removed;
#   rollout   - canary, awaiting promotion, promote annotation, the rest;
#               the rollout phases (recorded every second and in the
#               controllers' logs) never blocked (#71), status.version
#               changed at most once, never back (#92), the phase seen
#               pending first and only moving forward (#85, #95), no WARN
#               "instance poll failed" for the instances it replaces (#72);
#   daemonset - switch to daemonset and back (two daemonset objects at once:
#               slot names differ only by the peers cluster); its rollout
#               checked as in the rollout step, with clients keeping their
#               tunnels (a public endpoint; hack/e2e/slowserver in e2e-awg:
#               slow answers, long polls, POSTs): no request fails, no
#               tunnel cut at the shutdown deadline (#58, #66, #90, #94);
#   conflict  - an Egress whose peers cluster and agent clash with e2e-a/e2e
#               (and whose client the agent even allows): not applied
#               (PeersClusterConflict), the first one keeps its slots; fixed
#               by another cluster;
#   security  - kubectl auth can-i of the operator and the controller,
#               admission policy denials, an Egress name the CRD refuses;
#   delete    - deleting an object: slots released, objects and the
#               node-reader entry removed; an object the agent never let
#               in is deleted within 30 s;
#   nsdelete  - deleting a namespace with an Egress inside: no hanging finalizer;
#   modes     - watch.mode own and list (the all-namespaces release removed
#               first): an object in a watched namespace works, one outside is
#               untouched; the permissions follow.
#
# Requires: docker, k3d, kubectl, helm, go, git, openssl. Variables:
#   E2E_CLUSTER (watari-e2e), E2E_SUBNET (172.28.0.0/16),
#   E2E_K3S_IMAGE (rancher/k3s, pinned below), E2E_CURL_IMAGE
#     (curlimages/curl, pinned below),
#   E2E_AWG_IMAGE (mirror.gcr.io/amneziavpn/amneziawg-go, pinned below),
#   E2E_GO_IMAGE (default: the digest-pinned golang image of the FROM line
#     of deploy/Dockerfile; a value replaces that FROM for the build),
#   every default image is pinned by digest (name:tag@sha256:...): it is
#     pulled by the digest and tagged name:tag on the host for the cluster;
#     an E2E_*_IMAGE value replaces the pinned reference as it is (a tag
#     alone is pulled by the tag);
#   E2E_BANNIN_BIN: a ready bannin agent binary for linux/amd64 (otherwise it is
#     built from bannin/ of this tree),
#   E2E_PROM_IMAGE (mirror.gcr.io/prom/prometheus:v3.17.0, pinned below): the
#     metrics step;
#   E2E_KEEP=1: keep the cluster at the end; E2E_STEPS: which steps;
#   E2E_FROM_VERSION (1.8.0): the released version the upgrade step starts
#     from (chart oci://ghcr.io/ifzenelse-team/charts/watari, image
#     ghcr.io/ifzenelse-team/watari:v<version>, pulled once on the host and
#     imported; pinned by digest for 1.8.0, E2E_FROM_DIGEST for another
#     version);
#   E2E_UPGRADE_MODES ("fixed daemonset"): the objects of the upgrade step;
#   E2E_UPGRADE_DIGEST (1): the upgrade step updates as Flux does with
#     image.digest in the values: the chart of E2E_FROM_VERSION with this
#     tree's image digest (under the tag v<E2E_FROM_VERSION>) first, this
#     tree's chart E2E_UPGRADE_CHART_LAG (8) seconds later; 0: one helm
#     upgrade without a digest;
#   E2E_UPGRADE_CA (1): the fixed object of the upgrade step in CA mode (0:
#     every object and the agent pinned);
#   E2E_REQUIRE_UPGRADE=1: a skipped upgrade step (the released chart or
#     image cannot be pulled) fails the run;
#   E2E_REGISTRY_MIRROR (e.g. https://mirror.gcr.io): the nodes pull docker.io
#     images (coredns, metrics-server, local-path-provisioner, pause) through
#     it (a k3s registries.yaml, k3d --registry-config), and the host pulls
#     the script's docker.io images (k3s, curl, golang) through it, by the
#     same digest;
#   every docker pull and helm pull is tried 5 times, 15 s apart;
#   E2E_UPGRADE_SLOW (3): seconds above which a probe answer counts as slow;
#   E2E_UPGRADE_PEER_DELAY (8): during the upgrade and its rollout the VPN
#     server applies a new peer this many seconds late (a new tunnel comes up
#     slowly, as on a real server; hack/e2e/docker-shim.sh); 0: at once;
#   E2E_OLD_AGENT=1: the VPN server runs the RELEASED agent of
#     E2E_FROM_VERSION (bannin-linux-amd64 of the GitHub release, checked
#     against its SHA256SUMS) with this tree's operator and controller; the
#     steps then default to "install managed" (the mixed-version basics).
set -euo pipefail
cd "$(dirname "$0")/.."
FROM_VERSION=${E2E_FROM_VERSION:-1.8.0}
# from_before_19: the upgrade starts from a release before 1.9.0 (1.8.x and
# older), whose behaviour some expectations of the upgrade step follow.
from_before_19() { [[ "$FROM_VERSION" =~ ^(0\.|1\.[0-8]\.) ]]; }
if [ "${E2E_OLD_AGENT:-}" = 1 ] && [ -z "${E2E_STEPS:-}" ]; then E2E_STEPS="install managed"; fi
CL=${E2E_CLUSTER:-watari-e2e}
SUBNET=${E2E_SUBNET:-172.28.0.0/16}
AWG_IP=${E2E_AWG_IP:-${SUBNET%.*.*}.0.200}
AWG2_IP=${SUBNET%.*.*}.0.201 # the second VPN server (addserver)
REGISTER_AFTER=${E2E_REGISTER_AFTER:-180} # the ca step: how long the object waits before its registration
FIRSTSTART_WAIT=${E2E_FIRSTSTART_WAIT:-60} # the firststart step: how long the object waits before its registration (at least 60)
# The images, pinned by digest (the index digest: every platform). To move a
# pin: docker buildx imagetools inspect <name:tag> (the Digest line).
K3S_IMAGE=${E2E_K3S_IMAGE:-rancher/k3s:v1.36.6-k3s1@sha256:88d3fac10eb4a429d3c5275f4868fe4b13620f6bbca5bdb5dca0627ac76ae2a0}
AWG_IMAGE=${E2E_AWG_IMAGE:-mirror.gcr.io/amneziavpn/amneziawg-go:3.1.20261116@sha256:e6ac67745f024e3e41a4897b8e72f090cd15c375e42c7e3e6f9c981e057edafd}
# The build image: the pinned golang reference of deploy/Dockerfile itself
# (one pin to move), unless E2E_GO_IMAGE replaces it.
GO_PIN=$(sed -n 's#^FROM \(--platform=[^ ]* \)\{0,1\}\(golang:[^ ]*\) AS build$#\2#p' deploy/Dockerfile)
[ -n "$GO_PIN" ] || { echo "deploy/Dockerfile: no FROM golang:... AS build line" >&2; exit 2; }
# shellcheck disable=SC2034 # read by name in pull_image
GO_IMAGE=${E2E_GO_IMAGE:-$GO_PIN}
CURL_IMAGE=${E2E_CURL_IMAGE:-curlimages/curl:8.11.1@sha256:c1fe1679c34d9784c1b0d1e5f62ac0a79fca01fb6377cdd33e90473c6f9f9a69}
PROM_IMAGE=${E2E_PROM_IMAGE:-mirror.gcr.io/prom/prometheus:v3.17.0@sha256:a6f2ddb4d32d78318cb4b13444db5bc15121785be19b74599ae1067a9a20761c} # the metrics step
STEPS=${E2E_STEPS:-upgrade install managed limits ca firststart addserver multi metrics rollout daemonset conflict security delete nsdelete modes}
OPNS=watari-system # the operator
NS=e2e-a           # the main Egress object (e2e)
NSB=e2e-b
WORK=$(mktemp -d)
export KUBECONFIG=$WORK/kubeconfig
K() { kubectl --context "k3d-$CL" "$@"; }
log() { printf '\n=== %s — %s\n' "$(date -u +%H:%M:%S)" "$*"; }
fail() {
  echo "ERROR: $*" >&2
  K get egress -A -o wide >&2 || true
  K get pods -A -l app.kubernetes.io/part-of=watari -o wide >&2 || true
  K -n $OPNS logs -l app.kubernetes.io/name=watari-operator --tail=30 >&2 2>/dev/null || true
  exit 1
}
# wait_for <seconds> <description> <command...>: wait until the command succeeds.
# WAIT_EXPLAIN (optional, set for the call): a command whose output is
# printed on a timeout, before the error (the state that explains it).
wait_for() {
  local t=$1 what=$2; shift 2
  local end=$((SECONDS + t))
  until "$@" >/dev/null 2>&1; do
    if [ $SECONDS -ge $end ]; then
      # shellcheck disable=SC2086 # a command with its arguments
      if [ -n "${WAIT_EXPLAIN:-}" ]; then $WAIT_EXPLAIN >&2 || true; fi
      fail "timed out after ${t}s: $what"
    fi
    sleep 3
  done
  echo "  ok: $what ($((t - end + SECONDS))s)"
}
# with_retry <log file> <command...>: a fetch from a public registry (docker
# pull, helm pull from OCI), up to RETRY_ATTEMPTS attempts RETRY_PAUSE
# seconds apart; the output of the last attempt is in the log file. On a
# failure RETRY_DONE says how many attempts were made.
RETRY_ATTEMPTS=5 RETRY_PAUSE=15
with_retry() {
  local logf=$1 i; shift
  for ((i = 1; i <= RETRY_ATTEMPTS; i++)); do
    RETRY_DONE=$i
    "$@" >"$logf" 2>&1 && return 0
    echo "  attempt $i/$RETRY_ATTEMPTS failed: $* ($(tail -1 "$logf"))" >&2
    [ "$i" -lt "$RETRY_ATTEMPTS" ] && sleep "$RETRY_PAUSE"
  done
  return 1
}
# mirrored <image>: where the host pulls it from: a docker.io image through
# E2E_REGISTRY_MIRROR when that is set (the digest stays, so the content is
# the same), any other image as it is.
mirrored() {
  local ref=$1 first=${1%%/*} host
  [ -n "${E2E_REGISTRY_MIRROR:-}" ] || { echo "$ref"; return; }
  case $ref in
    docker.io/*) ref=${ref#docker.io/} ;;
    */*) if [[ $first == *.* || $first == *:* || $first == localhost ]]; then echo "$ref"; return; fi ;;
  esac
  [[ $ref == */* ]] || ref=library/$ref
  host=${E2E_REGISTRY_MIRROR#*://}
  echo "${host%/}/$ref"
}
# image_pull <log file> <image> [platform]: the image on the host: present,
# or pulled with retries (through mirrored). A reference with a digest
# (name:tag@sha256:...) is pulled by the digest and tagged name:tag (k3d
# image import, docker run and the pods' IfNotPresent use that name, with
# the content of the digest). PULLED: the reference pulled; LOCAL: the name
# on the host. Status 1: cannot be pulled (RETRY_DONE attempts).
image_pull() {
  local logf=$1 ref=$2
  PULLED=$(mirrored "$ref") LOCAL=${ref%@*}
  if [ "$LOCAL" != "$ref" ] && [[ ${LOCAL##*/} != *:* ]]; then LOCAL=$LOCAL:pinned; fi
  if ! docker image inspect "$PULLED" >/dev/null 2>&1; then
    with_retry "$logf" docker pull -q ${3:+--platform "$3"} "$PULLED" || return 1
  fi
  if [ "$PULLED" != "$LOCAL" ]; then docker tag "$PULLED" "$LOCAL"; fi
}
# pull_image <variable> [platform]: the image the variable names on the host
# (image_pull); the variable is set to its name on the host.
pull_image() {
  image_pull "$WORK/pull.log" "${!1}" "${2:-}" ||
    fail "the image ${!1} cannot be pulled after $RETRY_DONE attempts: $(tail -1 "$WORK/pull.log")"
  printf -v "$1" '%s' "$LOCAL"
}
# SKIPPED: the steps skipped for a reason outside the tree (the final line names them).
SKIPPED=()
jp() { K -n "$1" get egress "$2" -o jsonpath="$3"; }
has() { [[ " $STEPS " == *" $1 "* ]]; }
GROUP=$(awk -F'"' '/^const Group/{print $2}' internal/apigroup/apigroup.go)
# diag: the evidence of a failed run, collected before the cluster is deleted
# into $WORK/diag (kept, also without E2E_KEEP; the workflow uploads it).
# Best effort: nothing here may stop the cleanup.
diag() {
  local d=$WORK/diag ns pod
  KD() { kubectl --context "k3d-$CL" --request-timeout=20s "$@"; }
  mkdir -p "$d/pods"
  echo "collecting diagnostics into $d" >&2
  { KD get nodes -o wide; echo; KD describe nodes; } > "$d/nodes.txt" 2>&1
  KD get pods -A -o wide > "$d/pods.txt" 2>&1
  KD get deploy,rs,sts,ds,pdb,lease -A -o wide > "$d/workloads.txt" 2>&1
  KD get events -A --sort-by=.metadata.creationTimestamp -o wide > "$d/events.txt" 2>&1
  helm --kube-context "k3d-$CL" list -A > "$d/helm.txt" 2>&1
  KD get egress -A -o yaml > "$d/egress.yaml" 2>&1
  # Every pod outside kube-system: the operator, the controllers, the
  # instances (and the test clients).
  KD get pods -A --no-headers -o custom-columns=NS:.metadata.namespace,NAME:.metadata.name 2>/dev/null |
    while read -r ns pod; do
      [ "$ns" = kube-system ] && continue
      KD -n "$ns" describe pod "$pod" > "$d/pods/$ns.$pod.describe.txt" 2>&1
      KD -n "$ns" logs "$pod" --all-containers --timestamps > "$d/pods/$ns.$pod.log" 2>&1
      KD -n "$ns" logs "$pod" --all-containers --timestamps --previous > "$d/pods/$ns.$pod.previous.log" 2>&1
    done
  docker exec e2e-awg cat /var/log/peers.log > "$d/bannin-agent.log" 2>&1
  docker exec e2e-awg awg show > "$d/awg-show.txt" 2>&1
  docker exec e2e-awg cat /etc/bannin/config.yaml > "$d/bannin-config.yaml" 2>&1
  # The second VPN server of the addserver step, while it exists.
  if docker inspect e2e-awg2 >/dev/null 2>&1; then
    docker exec e2e-awg2 cat /var/log/peers.log > "$d/bannin-agent-2.log" 2>&1
    docker exec e2e-awg2 awg show > "$d/awg-show-2.txt" 2>&1
  fi
  # The daemonset step's clients that keep their tunnels, and the instances'
  # logs of its rollout.
  cp "$WORK"/ds-*.txt "$WORK/ds-instances.log" "$d/" 2>/dev/null
  docker exec e2e-awg cat /var/log/slowserver.log > "$d/slowserver.log" 2>&1
  # The rollout phases of the rollout and daemonset steps (#71).
  cp "$WORK"/phases-*.txt "$d/" 2>/dev/null
  # The upgrade step: its samples, probe results and policy checks.
  if [ -d "$WORK/up" ]; then
    cp -R "$WORK/up" "$d/upgrade" 2>/dev/null
    helm --kube-context "k3d-$CL" history watari -n $OPNS > "$d/upgrade/helm-history.txt" 2>&1
  fi
}
cleanup() {
  local rc=$?
  set +e
  if [ "$rc" != 0 ] && [ -n "${CL_UP:-}" ]; then diag; fi
  if [ "${E2E_KEEP:-}" = 1 ]; then echo "cluster kept: KUBECONFIG=$KUBECONFIG"; fi
  if [ "${E2E_KEEP:-}" != 1 ]; then
    docker rm -f e2e-awg e2e-awg2 >/dev/null 2>&1
    k3d cluster delete "$CL" >/dev/null 2>&1
  fi
  if [ -d "$WORK/diag" ]; then
    [ "${E2E_KEEP:-}" = 1 ] || find "$WORK" -mindepth 1 -maxdepth 1 ! -name diag -exec rm -rf {} +
    echo "FAILED (exit $rc); diagnostics: $WORK/diag" >&2
  elif [ "${E2E_KEEP:-}" != 1 ]; then
    rm -rf "$WORK"
  fi
}
trap cleanup EXIT

log "watari image"
pull_image GO_IMAGE
GO_FROM=$PULLED # with the digest when pinned: the FROM keeps the pin
TAG1=e2e-$(git rev-parse --short HEAD 2>/dev/null || echo dev)
IMG=watari.local/watari
sed -e "s#^FROM \\(--platform=[^ ]* \\)\\{0,1\\}golang:[^ ]* AS build\$#FROM \\1$GO_FROM AS build#" deploy/Dockerfile > "$WORK/Dockerfile"
docker build -q --build-arg VERSION="$TAG1" -f "$WORK/Dockerfile" -t "$IMG:$TAG1" . >/dev/null
docker tag "$IMG:$TAG1" "$IMG:${TAG1}-b" # a "new version" for the rollout: same code, another tag
IMAGES=("$IMG:$TAG1" "$IMG:${TAG1}-b")

log "bannin agent"
PEERS=${E2E_BANNIN_BIN:-}
# sha256_of <file>: its SHA-256 in hex (GNU coreutils or macOS).
sha256_of() { if command -v sha256sum >/dev/null; then sha256sum "$1"; else shasum -a 256 "$1"; fi | awk '{print $1}'; }
if [ "${E2E_OLD_AGENT:-}" = 1 ]; then
  # The released agent with this tree's controller: the agent of a VPN server
  # is updated by hand, later than the cluster, so this pair is the common
  # skew. Asked for explicitly, so a download that fails stops the run
  # instead of silently testing this tree's agent.
  [ -z "$PEERS" ] || { echo "E2E_OLD_AGENT=1 and E2E_BANNIN_BIN exclude each other" >&2; exit 2; }
  rel=https://github.com/ifZenElse-team/watari/releases/download/v$FROM_VERSION
  mkdir -p "$WORK/old-agent"
  PEERS=$WORK/old-agent/bannin-linux-amd64
  curl -fsSL --retry 3 -o "$PEERS" "$rel/bannin-linux-amd64" && curl -fsSL --retry 3 -o "$WORK/old-agent/SHA256SUMS" "$rel/SHA256SUMS" ||
    { echo "E2E_OLD_AGENT=1: cannot download the agent of v$FROM_VERSION from $rel" >&2; exit 1; }
  want=$(awk '{n = $2; sub(/^\*/, "", n); sub(/.*\//, "", n); if (n == "bannin-linux-amd64") print $1}' "$WORK/old-agent/SHA256SUMS")
  got=$(sha256_of "$PEERS")
  [ -n "$want" ] && [ "$want" = "$got" ] || { echo "E2E_OLD_AGENT=1: bannin-linux-amd64 is $got, SHA256SUMS of v$FROM_VERSION says ${want:-nothing}" >&2; exit 1; }
  chmod 755 "$PEERS"
  echo "  the released agent v$FROM_VERSION (sha256 $got)"
elif [ -z "$PEERS" ]; then
  PEERS=$WORK/bannin
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$PEERS" ./bannin/cmd/bannin
fi
# The HTTPS destination of the daemonset step's clients that always have a
# request in flight (#90, #94): it runs in the VPN server's container.
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$WORK/slowserver" ./hack/e2e/slowserver

log "k3d cluster $CL"
k3d cluster delete "$CL" >/dev/null 2>&1 || true
pull_image K3S_IMAGE
pull_image CURL_IMAGE
pull_image AWG_IMAGE linux/amd64
# E2E_REGISTRY_MIRROR: the nodes pull the cluster's own images (coredns,
# metrics-server, local-path-provisioner, pause: all on docker.io) through
# this mirror (containerd falls back to docker.io when the mirror fails).
REG_ARGS=()
if [ -n "${E2E_REGISTRY_MIRROR:-}" ]; then
  cat > "$WORK/registries.yaml" <<REG
mirrors:
  docker.io:
    endpoint:
      - "$E2E_REGISTRY_MIRROR"
REG
  REG_ARGS=(--registry-config "$WORK/registries.yaml")
  echo "  docker.io mirrored by $E2E_REGISTRY_MIRROR"
fi
k3d cluster create "$CL" --image "$K3S_IMAGE" --agents 3 --no-lb --subnet "$SUBNET" "${REG_ARGS[@]}" \
  --k3s-arg '--disable=traefik@server:0' --kubeconfig-update-default=false --kubeconfig-switch-context=false --wait >/dev/null
k3d kubeconfig get "$CL" > "$KUBECONFIG"
CL_UP=1 # from here on a failure collects diagnostics (diag)
k3d image import "${IMAGES[@]}" "$CURL_IMAGE" -c "$CL" >/dev/null
# The cluster is usable only when every node is Ready and the cluster DNS
# answers: k3s brings CoreDNS up as an add-on after the API, and on a day of
# slow pulls from the public registries that takes minutes. A step that
# starts earlier fails on DNS (the operator cannot resolve the controller
# Services), not on what it tests. Strict on purpose: the Deployment's
# Available condition is no evidence (k3s's coredns has maxUnavailable 1, so
# it is True with no pod available), so the predicate wants
#   - at least one node, every node Ready;
#   - the coredns Deployment present with status.availableReplicas >= 1 (an
#     absent Deployment or one without status yet reads as "", which fails
#     the numeric test);
#   - a name resolved from inside the cluster: a pod of the curl image
#     (imported, never pulled) reaches https://kubernetes.default.svc, and
#     any HTTP status proves the lookup and the Service network (000 is
#     curl's "no answer"; exit 6 a failed lookup).
DNSPOD=e2e-dnscheck
dns_answers() {
  local code
  if ! K -n default get pod $DNSPOD >/dev/null 2>&1; then
    K -n default run $DNSPOD --image="$CURL_IMAGE" --image-pull-policy=IfNotPresent --restart=Never --command -- sleep 3600 >/dev/null 2>&1
    return 1
  fi
  [ "$(K -n default get pod $DNSPOD -o jsonpath='{.status.phase}' 2>/dev/null)" = Running ] || return 1
  code=$(K -n default exec $DNSPOD -- curl -sk -o /dev/null -m 5 -w '%{http_code}' https://kubernetes.default.svc/version 2>/dev/null) || true
  [[ "$code" =~ ^[1-5][0-9][0-9]$ ]]
}
cluster_ready() {
  local nodes avail
  nodes=$(K get nodes --no-headers 2>/dev/null) || return 1
  [ -n "$nodes" ] && [ -z "$(awk '$2 != "Ready" {print $1}' <<<"$nodes")" ] || return 1
  avail=$(K -n kube-system get deploy coredns -o jsonpath='{.status.availableReplicas}' 2>/dev/null) || return 1
  [[ "$avail" =~ ^[0-9]+$ ]] && [ "$avail" -ge 1 ] || return 1
  dns_answers
}
cluster_not_ready() {
  echo "  not ready yet:"
  K get nodes --no-headers 2>&1 | awk '$2 != "Ready" {print "    node " $1 ": " $2}'
  if K -n kube-system get deploy coredns >/dev/null 2>&1; then
    K -n kube-system get deploy coredns -o jsonpath='    coredns: {.status.availableReplicas} available of {.spec.replicas} (empty: none){"\n"}' 2>&1 || true
  else
    echo "    coredns: no Deployment yet"
  fi
  K -n kube-system get pods --no-headers 2>&1 | awk '$3 != "Running" && $3 != "Completed" {print "    kube-system pod " $1 ": " $3}'
  echo "    DNS check pod: $(K -n default get pod $DNSPOD -o jsonpath='{.status.phase} {.status.containerStatuses[0].state.waiting.reason}' 2>&1)"
  echo "    lookup from inside: $(K -n default exec $DNSPOD -- curl -sSk -o /dev/null -m 5 -w '%{http_code}' https://kubernetes.default.svc/version 2>&1 | tail -1)"
}
t0=$SECONDS
WAIT_EXPLAIN=cluster_not_ready wait_for 600 "the cluster is usable: every node Ready, coredns available, a name resolved from a pod" cluster_ready
K -n default delete pod $DNSPOD --wait=false >/dev/null 2>&1 || true
echo "  cluster usable $((SECONDS - t0))s after k3d returned"
K get nodes
NODES=$(K get nodes --no-headers | wc -l | tr -d ' ')

log "VPN server: AmneziaWG container and bannin agent"
docker rm -f e2e-awg >/dev/null 2>&1 || true
docker run -d --name e2e-awg --platform linux/amd64 --network "k3d-$CL" --ip "$AWG_IP" \
  --cap-add NET_ADMIN --device /dev/net/tun --sysctl net.ipv4.ip_forward=1 \
  --entrypoint sh "$AWG_IMAGE" -c 'tail -f /dev/null' >/dev/null
docker cp "$PEERS" e2e-awg:/usr/local/bin/bannin
docker cp hack/e2e/docker-shim.sh e2e-awg:/usr/local/bin/docker
docker cp hack/e2e/awg-server.sh e2e-awg:/usr/local/bin/awg-server
AGENT_PIN=$(docker exec e2e-awg sh -c 'mkdir -p /etc/bannin/tls && bannin keygen -cert /etc/bannin/tls/agent.crt -key /etc/bannin/tls/agent.key -name e2e-agent -host '"$AWG_IP"' 2>&1' | grep -o 'sha256:[A-Za-z0-9+/=]*' | head -1)
[ -n "$AGENT_PIN" ] || fail "agent fingerprint not received"
# The interface comes up at once; the agent clients are added as the
# controllers' fingerprints become known.
CLIENTS=("sha256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=@e2e") # agent clients: fingerprint@cluster
docker exec e2e-awg awg-server "$AWG_IP" "${CLIENTS[@]}"
SERVER_KEY=$(docker exec e2e-awg awg show awg0 public-key)
echo "  server $AWG_IP:33355, server key $SERVER_KEY, agent $AGENT_PIN"

# agent_allow <fingerprint> <cluster>: the agent accepts this client for this
# cluster (an existing entry of the fingerprint is replaced).
agent_allow() {
  local c out=()
  for c in "${CLIENTS[@]}"; do [ "${c%@*}" = "$1" ] || out+=("$c"); done
  CLIENTS=("${out[@]}" "$1@$2")
  docker exec e2e-awg awg-server "$AWG_IP" "${CLIENTS[@]}"
}
# agent_list [container]: `bannin list` at the agent (e2e-awg by default), its
# table on stdout. An error of docker exec or of bannin is an error here (exit
# code 1, the reason on stderr), never an empty table.
agent_list() {
  local out err box=${1:-e2e-awg}
  err=$(mktemp)
  if ! out=$(docker exec "$box" bannin list -config /etc/bannin/config.yaml -no-live 2>"$err"); then
    echo "bannin list at $box failed: $(cat "$err")" >&2
    rm -f "$err"; return 1
  fi
  rm -f "$err"
  printf '%s\n' "$out"
}
# slots <cluster> [container]: the number of slots of a cluster at the agent.
# When the agent cannot be asked it prints "error" (not a number: every
# comparison with a count fails) and returns 1.
slots() {
  local out
  out=$(agent_list "${2:-e2e-awg}") || { echo error; return 1; }
  awk -v c="$1/" 'NR > 1 && index($1, c) == 1 {n++} END {print n + 0}' <<<"$out"
}
# egress_yaml <ns> <name> [mode] [count] [extra peers fields]: an Egress for the e2e VPN server.
egress_yaml() {
  cat <<YAML
apiVersion: $GROUP/v1alpha1
kind: Egress
metadata: {name: $2, namespace: $1}
spec:
  copies: {mode: ${3:-fixed}, count: ${4:-2}, changeInterval: 20s}
  peers: {interval: 10s${5:+, $5}}
  rollout: {soak: 20s, pause: 5s}
  servers:
    - name: vpn-1
      endpoint: "$AWG_IP:33355"
      serverPublicKey: "$SERVER_KEY"
      agent: {url: "https://$AWG_IP:7443", pins: ["$AGENT_PIN"]}
      title: e2e
  health: {interval: 5s}
YAML
}
fingerprint_known() { [ -n "$(jp "$1" "$2" '{.status.peers.clientKeyFingerprint}')" ] && [ -n "$(jp "$1" "$2" '{.status.peers.cluster}')" ]; }
# register <ns> <name>: wait for the controller fingerprint and the cluster in
# status and allow them at the agent.
# egress_conditions <ns> <name>: the conditions and message of an Egress, for an error.
egress_conditions() {
  echo "  $1/$2 conditions:"
  K -n "$1" get egress "$2" -o jsonpath='{range .status.conditions[*]}    {.type}={.status} {.reason}: {.message}{"\n"}{end}' 2>&1 || true
  echo "  $1/$2 status.message: $(jp "$1" "$2" '{.status.message}' 2>/dev/null)"
}
register() {
  WAIT_EXPLAIN="egress_conditions $1 $2" wait_for 240 "$1/$2: controller client fingerprint and peers cluster in status" fingerprint_known "$1" "$2"
  local pin cluster
  pin=$(jp "$1" "$2" '{.status.peers.clientKeyFingerprint}')
  cluster=$(jp "$1" "$2" '{.status.peers.cluster}')
  echo "  $1/$2: client $pin, cluster $cluster; registering it with the agent"
  agent_allow "$pin" "$cluster"
}
# pc <ns> <name>: the peers cluster the object's controller was given
# (status.peers.cluster). The default ends with an identifier of the
# Kubernetes cluster, so the steps never compute it from the names: they read
# it here, each at its start (a step can be run alone, E2E_STEPS), and before
# the object is deleted. Use it in an assignment of its own (CA=$(pc ...)): a
# missing value then stops the run.
pc() {
  local c
  c=$(jp "$1" "$2" '{.status.peers.cluster}') || fail "$1/$2: the Egress object cannot be read"
  [ -n "$c" ] || fail "$1/$2: no status.peers.cluster"
  printf '%s' "$c"
}
# phase_sampler <file> <ns/name>...: every second, one line per object:
# "<time> <ns/name> <phase>|<target>|<version>|<updated>/<total>|<message>":
# phase, target, instances updated of all and message of status.rollout,
# status.version (the VERSION column). In the background until <file>.stop
# exists or the script is gone (phase_stop).
phase_sampler() {
  local f=$1 o s; shift
  rm -f "$f.stop"
  while [ ! -f "$f.stop" ] && kill -0 $$ 2>/dev/null; do
    for o in "$@"; do
      s=$(K -n "${o%%/*}" get egress "${o#*/}" -o jsonpath='{.status.rollout.phase}|{.status.rollout.target}|{.status.version}|{.status.rollout.updated}/{.status.rollout.total}|{.status.rollout.message}' 2>/dev/null) || s=read-error
      echo "$(date -u +%H:%M:%S) $o $s"
    done >> "$f"
    sleep 1
  done
}
# phase_stop <file> <pid>: stops the sampler of that file.
phase_stop() { touch "$1.stop"; wait "$2" 2>/dev/null || true; }
# phases_check <file> <step> <ns/name>...: the rollout phases recorded for
# each object named (the ones its phase_sampler was given), in order,
# repeats folded. Every object needs at least one readable sample (a phase,
# not empty, not read-error): a check of no samples passes nothing. The
# step fails on a sample with the phase blocked
# (#71: a rollout that is about to start, or a set still being updated to
# the new template, is pending, not blocked). A step that provokes a block
# on purpose does not record its phases here. With PHASES_PENDING=1 every
# object must have been seen pending before its rollout went on (canary,
# verify, waiting_promotion, promoting): the samples are what a user reads,
# status.rollout.phase of the Egress object, every second (#85). The
# status.version samples of each object, repeats and empty ones folded,
# change at most once and never go back to a version shown before (#92:
# the version the instances run, not the target; it went new → previous →
# new while the rollout was pending). The phase of a rollout (one target)
# only moves forward — pending, canary, then verify, waiting_promotion and
# promoting (which alternate) — and the rollout does not look finished
# (idle or done, "updated" every instance) before it goes on (#95: canary →
# pending → canary → idle with every instance updated → canary, written in
# turn by the operator and the old and new controllers); a sample unknown,
# empty or unreadable says nothing and is skipped.
phases_check() {
  local f=$1 step=$2 o seq vseq back n
  shift 2
  [ $# -gt 0 ] || fail "phases_check $step: no object named"
  [ -s "$f" ] || fail "$step: no rollout phase was sampled ($f)"
  for o in "$@"; do
    n=$(awk -v o="$o" '$2 == o {split($3, a, "|"); if (a[1] != "" && a[1] != "read-error") n++} END {print n + 0}' "$f")
    [ "$n" -gt 0 ] || fail "$step: no readable sample of the rollout phase of $o ($f)"
    seq=$(awk -v o="$o" '$2 == o {split($3, a, "|"); if (a[1] != last) printf "%s ", a[1]; last = a[1]}' "$f")
    echo "  $step: $o rollout phases: $seq"
    back=$(awk -v o="$o" '
      function rank(p) { if (p == "pending") return 1; if (p == "canary") return 2; if (p ~ /^(verify|waiting_promotion|promoting|stopped)$/) return 3; return 0 }
      $2 == o {
        split($3, a, "|"); p = a[1]; tg = a[2]
        if (p == "" || p == "unknown" || p == "read-error") next
        if (tg != target) { target = tg; best = 0; ended = "" }
        r = rank(p)
        if (r > 0 && ended != "" && r > 1) { print $1 " " p " (" a[4] ") after " ended; exit }
        if (r > 0 && ended != "") { best = 0; ended = "" } # pending: a new rollout of the same target
        if (r > 0 && r < best) { print $1 " " p " after a later phase (" a[4] ")"; exit }
        if (r > best) best = r
        if (r == 0 && best > 0 && (p == "idle" || p == "done")) ended = $1 " " p " (" a[4] ")"
      }' "$f")
    if [ -n "$back" ]; then
      grep " $o " "$f" | awk '{split($3, a, "|"); k = a[1] "|" a[2] "|" a[4]; if (k != last) print; last = k}' | head -20 | sed 's/^/    /'
      fail "$step: $o rollout phase went back: $back (#95; $f)"
    fi
    if [ "${PHASES_PENDING:-}" = 1 ] && ! awk '{for (i = 1; i <= NF; i++) {if ($i == "pending") exit 0; if ($i ~ /^(canary|verify|waiting_promotion|promoting)$/) exit 1}; exit 1}' <<<"$seq"; then
      grep " $o " "$f" | awk '{split($3, a, "|"); k = a[1] "|" a[2]; if (k != last) print; last = k}' | head -6 | sed 's/^/    /'
      fail "$step: $o was never seen with status.rollout.phase pending before its rollout went on (#85; $f)"
    fi
    vseq=$(awk -v o="$o" '$2 == o {split($3, a, "|"); v = a[3]; if (v != "" && v != last) printf "%s ", v; if (v != "") last = v}' "$f")
    echo "  $step: $o status.version: $vseq"
    if ! awk '{for (i = 1; i <= NF; i++) if (seen[$i]++) exit 1}' <<<"$vseq"; then
      grep " $o " "$f" | awk '{split($3, a, "|"); k = a[1] "|" a[2] "|" a[3]; if (k != last) print; last = k}' | head -20 | sed 's/^/    /'
      fail "$step: $o status.version went back to a version it had shown before (#92; $f)"
    fi
    if [ "$(wc -w <<<"$vseq")" -gt 2 ]; then
      grep " $o " "$f" | awk '{split($3, a, "|"); k = a[1] "|" a[2] "|" a[3]; if (k != last) print; last = k}' | head -20 | sed 's/^/    /'
      fail "$step: $o status.version changed more than once in one rollout (#92; $f)"
    fi
  done
  awk '{split($3, a, "|"); if (a[1] == "blocked") print}' "$f" > "$f.blocked"
  if [ -s "$f.blocked" ]; then
    head -5 "$f.blocked" | sed 's/^/    /'
    fail "$step: the rollout phase was blocked although nothing blocked it (#71; $f)"
  fi
}
# ctl_rollout_logs <ns> <name> <since> <step>: the controllers of the
# object, in their log lines from <since> (UTC, 2006-01-02T15:04:05) on: no
# rollout phase blocked (#71; a phase shorter than the operator's poll is
# only in their log) and no WARN "instance poll failed" (#72: an instance
# the rollout replaces is expected not to answer, that is info with why;
# the instances that are not replaced answer). The phases each controller
# logged and its info lines are printed.
ctl_rollout_logs() {
  local ns=$1 name=$2 since=$3 step=$4 p logs x bad=0
  for p in $(K -n "$ns" get pods -l app.kubernetes.io/name=watari-controller,app.kubernetes.io/instance="$name" -o name); do
    logs=$(K -n "$ns" logs "$p" -c controller 2>/dev/null || K -n "$ns" logs "$p" 2>/dev/null) || fail "$ns/$p: no log"
    logs=$(awk -v s="$since" 'match($0, /"time":"[^"]*"/) && substr($0, RSTART + 8, 19) >= s' <<<"$logs")
    echo "  $step: $ns/$p rollout phases $(grep '"msg":"rollout phase changed"' <<<"$logs" | sed -E 's/.*"to":"([a-z_]*)".*/\1/' | xargs); failed polls of stopping instances (info): $(grep '"msg":"instance poll failed"' <<<"$logs" | grep -c '"stopping":' || true)"
    x=$(grep '"msg":"rollout phase changed"' <<<"$logs" | grep '"to":"blocked"' || true)
    if [ -n "$x" ]; then head -3 <<<"$x" | sed 's/^/    /'; bad=1; fi
    x=$(grep '"msg":"instance poll failed"' <<<"$logs" | grep '"level":"WARN"' || true)
    if [ -n "$x" ]; then head -3 <<<"$x" | sed 's/^/    /'; bad=1; fi
  done
  [ "$bad" = 0 ] || fail "$step: a controller logged the rollout as blocked (#71) or a WARN instance poll failed during the rollout (#72)"
}
sts_replicas_are() { [ "$(K -n $NS get sts e2e -o jsonpath='{.spec.replicas}')" = "$1" ]; }
# sts_settled <n>: StatefulSet e2e has n replicas and nothing in progress:
# the StatefulSet controller has seen the last change, every instance is on
# the current template and ready and available (longer than
# minReadySeconds). The controller scales down only from such a state (the
# remaining instances ready); a bound on its reaction to an edit starts there.
sts_settled() {
  local f spec replicas ready available updated gen observed
  f=$(K -n $NS get sts e2e -o jsonpath='{.spec.replicas} {.status.replicas} {.status.readyReplicas} {.status.availableReplicas} {.status.updatedReplicas} {.metadata.generation} {.status.observedGeneration}') || return 1
  read -r spec replicas ready available updated gen observed <<<"$f"
  [ "$spec" = "$1" ] && [ "$replicas" = "$1" ] && [ "$ready" = "$1" ] && [ "$available" = "$1" ] && [ "$updated" = "$1" ] && [ "$gen" = "$observed" ]
}
verdict_is() { [ "$(jp "$1" "$2" '{.status.verdict}{.status.ready}')" = "ok$3" ]; }
wait_ok() { wait_for "${4:-360}" "$1/$2: verdict ok, instances $3" verdict_is "$1" "$2" "$3"; }
# client <ns>: a curl pod in the namespace.
client() {
  K -n "$1" get pod e2e-client >/dev/null 2>&1 || K -n "$1" run e2e-client --image="$CURL_IMAGE" --restart=Never --command -- sleep 7200 >/dev/null
  wait_for 120 "client pod in $1" K -n "$1" wait --for=condition=Ready pod/e2e-client --timeout=5s
}
# THROUGH: curl options for a request a fresh client pod makes through the
# proxy. For about the first second of a new pod the cluster's NetworkPolicy
# controller does not know its address yet, and its connections are refused
# or dropped (k3s/k3d with kube-router: either form was seen). Each attempt
# gets 3 s to connect; every error is retried (--retry-connrefused alone does
# not retry a dropped connect) up to 6 times, a second apart. -m caps one
# attempt (curl resets it on every retry), so a long wait needs a proxy that
# connects and then stalls. Negative checks (a pod that must not get in) do
# not use it: they use PROBE.
THROUGH=(--connect-timeout 3 --retry 6 --retry-delay 1 --retry-all-errors -m 20)
# PROBE: a negative NetworkPolicy check, a script for `sh -c "$PROBE" probe
# <allowed URL> <forbidden URL>` in a pod. The same first-second refusal
# would make a lone failed request pass vacuously, so the pod first proves
# its network works by reaching the allowed URL (any HTTP answer; up to 30
# attempts a second apart), then requests the forbidden URL five times over
# about ten seconds, and every attempt must fail. Exit 0: refused as
# expected; 2: the allowed URL never answered (inconclusive); 3: the
# forbidden URL answered.
PROBE='i=0; until curl -sk -m 3 -o /dev/null "$1"; do i=$((i+1)); [ $i -lt 30 ] || exit 2; sleep 1; done
i=0; while [ $i -lt 5 ]; do curl -sS -m 2 -o /dev/null "$2" 2>/dev/null && exit 3; i=$((i+1)); sleep 1; done; exit 0'
# probe_rc <what> <rc>: judge the exit code of PROBE.
probe_rc() {
  case $2 in
    0) echo "  $1: refused (after the allowed target answered; 5 attempts)" ;;
    2) fail "$1: inconclusive, the pod never reached its allowed target" ;;
    3) fail "$1: the forbidden target answered" ;;
    *) fail "$1: probe exit code $2" ;;
  esac
}
# through <ns> <egress>: HTTPS through the proxy of the Egress from its namespace.
through() {
  K -n "$1" exec e2e-client -- curl -sS "${THROUGH[@]}" -x "http://$2.$1.svc:8888" -o /dev/null -w "  $1/$2: HTTP CONNECT %{http_code}\n" https://www.gstatic.com/generate_204 || fail "HTTP CONNECT through $1/$2"
}
reason_is() { [ "$(K -n "$1" get egress "$2" -o jsonpath='{.status.conditions[?(@.type=="Reconciled")].reason}')" = "$3" ]; }
gone() { ! K "$@" >/dev/null 2>&1; }
node_readers() { K get clusterrolebinding "$1" -o jsonpath='{range .subjects[*]}{.namespace}/{.name}{" "}{end}'; }
op_sa=system:serviceaccount:$OPNS:watari-operator
ALLOW=e2e.example.com/egress=allowed
helm_new() { helm --kube-context "k3d-$CL" "$@" --set image.repository=$IMG --set image.tag="$TAG1"; }

# A throw-away client CA (openssl), as a production installation in CA mode
# has one: the controller's client certificate is issued by it with a URI
# SAN and reissued with a new key, and the agent (mixed mode) admits the
# CA's certificates by that URI (`bannin client add -uri`).
# ca_make <dir> <uri>: the CA in <dir> and the extensions of its client certificates.
ca_make() {
  mkdir -p "$1"
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout "$1/ca.key" -out "$1/ca.crt" \
    -days 2 -subj "/CN=e2e throw-away CA" -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign" 2>/dev/null ||
    fail "openssl: the CA in $1"
  printf 'subjectAltName=URI:%s\nextendedKeyUsage=clientAuth\nkeyUsage=critical,digitalSignature\n' "$2" > "$1/ext"
}
# ca_issue <dir> <n>: client certificate <dir>/c<n>.crt (key c<n>.key) of the
# CA with the URI SAN and a new key (as a daily reissue).
ca_issue() {
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout "$1/c$2.key" -out "$1/c$2.csr" -subj "/CN=watari-ca" 2>/dev/null &&
    openssl x509 -req -in "$1/c$2.csr" -CA "$1/ca.crt" -CAkey "$1/ca.key" -CAcreateserial -days 1 \
      -extfile "$1/ext" -out "$1/c$2.crt" 2>/dev/null || fail "openssl: client certificate $2 of $1"
}
# agent_client_ca <CA file | "">: the agent gets this client CA and runs in
# mixed mode (hack/e2e/awg-server.sh decides by the file), or, with "", has
# none and runs in pinned mode.
agent_client_ca() {
  if [ -n "$1" ]; then
    docker cp "$1" e2e-awg:/etc/bannin/tls/client-ca.crt
  else
    docker exec e2e-awg rm -f /etc/bannin/tls/client-ca.crt
  fi
  docker exec e2e-awg awg-server "$AWG_IP" "${CLIENTS[@]}"
}
# agent_mode: the agent's tls.mode as configured (pinned, mixed).
agent_mode() { docker exec e2e-awg awk '$1 == "mode:" {print $2; exit}' /etc/bannin/config.yaml; }

# --- upgrade: from the released version, in place --------------------------
# Self-contained: its own functions (up_*), namespaces (e2e-up-*), object
# name (up) and work directory ($WORK/up, copied into diag/ on a failure).
# It is the production case: a release installed by Helm with DEFAULT values
# into watari-system, upgraded with DEFAULT values (whatever the defaults of
# this tree are: the assertions on the admission policies and the operator
# NetworkPolicy follow `helm template` of the tree), applications using the
# proxy throughout.
UP_CHART=oci://ghcr.io/ifzenelse-team/charts/watari
UP_SLOW=${E2E_UPGRADE_SLOW:-3}
UP_PEER_DELAY=${E2E_UPGRADE_PEER_DELAY:-8}
UP_DIGEST=${E2E_UPGRADE_DIGEST:-1}
UP_CHART_LAG=${E2E_UPGRADE_CHART_LAG:-8}
UP_NEW_IMAGE=$IMG:$TAG1 # with E2E_UPGRADE_DIGEST, <image>@<digest>
UP_NS=()
for m in ${E2E_UPGRADE_MODES:-fixed daemonset}; do
  case $m in
    fixed) UP_NS+=(e2e-up-fixed) ;;
    daemonset) UP_NS+=(e2e-up-ds) ;;
    *) echo "E2E_UPGRADE_MODES: unknown mode $m (fixed, daemonset)" >&2; exit 2 ;;
  esac
done
up_mode() { if [ "$1" = e2e-up-ds ]; then echo daemonset; else echo fixed; fi; }
# E2E_UPGRADE_CA (1): the fixed object runs as a production installation in
# CA mode does: its client certificate is issued by a CA (a URI SAN) and the
# agent runs in mixed mode with that CA, the registration made by hand with
# `-uri` (a 1.8.0 controller only prints `-key`, which the person replaces;
# since 1.9.0 it prints `-uri` itself, see from_before_19); the daemonset object
# keeps the pinned key the operator created, as the installations of the
# release candidates had. 0: every object pinned, the agent in pinned mode.
UP_CA_NS=
if [ "${E2E_UPGRADE_CA:-1}" = 1 ] && [[ " ${UP_NS[*]} " == *" e2e-up-fixed "* ]]; then UP_CA_NS=e2e-up-fixed; fi
UP_CA_URI=spiffe://example.com/ns/e2e-up-fixed/watari
# up_register <ns>: as register, but the CA object by its URI.
up_register() {
  if [ "$1" != "$UP_CA_NS" ]; then register "$1" up; return; fi
  WAIT_EXPLAIN="egress_conditions $1 up" wait_for 240 "$1/up: controller client fingerprint and peers cluster in status" fingerprint_known "$1" up
  local old cmd
  old=$(jp "$1" up '{.status.peers.registerCommand}')
  echo "  $1/up: v$FROM_VERSION prints: $old"
  if from_before_19; then
    # 1.8.0 prints -key even for a certificate from a CA: the person
    # replaces it with -uri.
    [[ "$old" == *" -key sha256:"* ]] || fail "$1/up: the registerCommand of v$FROM_VERSION was expected with -key: $old"
  else
    # Since 1.9.0 the controller identifies a certificate with a URI SAN by -uri itself.
    [[ "$old" == *" -uri $UP_CA_URI "* && "$old" != *" -key "* ]] ||
      fail "$1/up: the registerCommand of v$FROM_VERSION was expected with -uri $UP_CA_URI: $old"
  fi
  # The person's registration: the printed command with -uri (for -key, in
  # 1.8.0), the source left out (the common allowed_sources admit the
  # cluster here).
  cmd=$(sed -E "s# -key [^ ]+# -uri $UP_CA_URI#; s# -source .*##" <<<"$old")
  echo "  $1/up: registered by hand: $cmd"
  docker exec e2e-awg sh -c "$cmd -config /etc/bannin/config.yaml"
}
# up_put / up_get <ns> <key> [value]: values recorded before the upgrade (files, not
# associative arrays: bash 3.2 of macOS has none).
up_put() { printf '%s\n' "$3" > "$WORK/up/$1.$2"; }
up_get() { cat "$WORK/up/$1.$2"; }
# up_expect <ns>: the READY count of the object: 2 in fixed mode, one per node in daemonset mode.
up_expect() { if [ "$(up_mode "$1")" = daemonset ]; then echo "$NODES"; else echo 2; fi; }
# up_yaml <ns>: the object, with the fields of the API of E2E_FROM_VERSION only
# (the old CRD would prune or refuse newer ones): not egress_yaml, which
# follows this tree. minReadySeconds 15 instead of 60 keeps the rollout of
# four daemonset instances short; it is not what the probe depends on (an
# instance is replaced only after the previous one is ready).
up_yaml() {
  local extra=
  if [ "$1" = "$UP_CA_NS" ]; then extra=", clientSecretName: up-client"; fi
  cat <<YAML
apiVersion: $GROUP/v1alpha1
kind: Egress
metadata: {name: up, namespace: $1}
spec:
  copies: {mode: $(up_mode "$1"), count: 2, changeInterval: 20s, minReadySeconds: 15}
  peers: {interval: 10s$extra}
  rollout: {soak: 20s, pause: 5s}
  servers:
    - name: vpn-1
      endpoint: "$AWG_IP:33355"
      serverPublicKey: "$SERVER_KEY"
      agent: {url: "https://$AWG_IP:7443", pins: ["$AGENT_PIN"]}
      title: e2e
  health: {interval: 5s}
YAML
}
up_images() { K -n "$1" get pods -l app.kubernetes.io/name=watari,app.kubernetes.io/instance=up -o jsonpath='{range .items[*]}{.spec.containers[0].image}{"\n"}{end}'; }
up_slots() {
  local out
  out=$(agent_list) || { echo "<bannin list failed>"; return 1; }
  awk -v c="$1/" 'NR > 1 && index($1, c) == 1 {print $1}' <<<"$out" | sort
}
# up_agent_clients: a digest of the agent's client configuration (the
# clients the script registered and those of `bannin client add`).
up_agent_clients() { docker exec e2e-awg sh -c 'cat /etc/bannin/config.yaml /etc/bannin/clients.d/*.yaml 2>/dev/null | sha256sum' | awk '{print $1}'; }
up_cms() { K -n "$1" get cm -l app.kubernetes.io/instance=up -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' | sort; }
up_phase_is() { [ "$(jp "$1" up '{.status.rollout.phase}')" = "$2" ]; }
# up_done <ns>: rollout done, verdict ok, every instance on this tree's image.
up_done() {
  [ "$(jp "$1" up '{.status.rollout.phase}{.status.verdict}')" = doneok ] || return 1
  local imgs
  imgs=$(up_images "$1")
  [ -n "$imgs" ] && ! grep -qvxF "$UP_NEW_IMAGE" <<<"$imgs"
}
# up_old_cms_gone <ns> <names...>: none of the ConfigMaps left, and the
# StatefulSet and the Deployment no longer list previous configurations.
up_old_cms_gone() {
  local ns=$1 cm ann; shift
  for cm in "$@"; do K -n "$ns" get cm "$cm" >/dev/null 2>&1 && return 1; done
  ann="{.metadata.annotations.${GROUP//./\\.}/previous-configs}"
  [ -z "$(K -n "$ns" get sts up -o jsonpath="$ann")" ] && [ -z "$(K -n "$ns" get deploy up-controller -o jsonpath="$ann")" ]
}
# The probe: a pod in the object's namespace (the proxy NetworkPolicy lets
# that namespace in) that asks through the proxy once a second until
# /tmp/stop exists, as the project's acceptance probe does: a generous
# --max-time (60 s), so a slow answer is not a lost one; every request that
# fails or answers anything but 204 counts as failed, an answer slower than
# $2 seconds as slow. It first waits for its first answer (the first-second
# NetworkPolicy gap of a new pod, see THROUGH), and only then reports ready.
UP_PROBE='url=https://www.gstatic.com/generate_204
i=0; until curl -s -o /dev/null -m 10 -x "$1" "$url"; do i=$((i+1)); [ $i -lt 60 ] || { echo "PROBE never-ready"; exit 2; }; sleep 1; done
echo "PROBE ready"
n=0; fail=0; slow=0
while [ ! -f /tmp/stop ]; do
  n=$((n+1))
  out=$(curl -sS -o /dev/null -m 60 -x "$1" -w "%{http_code} %{time_total}" "$url" 2>&1); rc=$?
  code=${out%% *}; t=${out##* }
  if [ $rc -ne 0 ] || [ "$code" != 204 ]; then fail=$((fail+1)); echo "PROBE fail $(date -u +%H:%M:%S) rc=$rc $out"
  elif awk -v t="$t" -v s="$2" "BEGIN { exit !(t > s) }"; then slow=$((slow+1)); echo "PROBE slow $(date -u +%H:%M:%S) ${t}s"; fi
  sleep 1
done
echo "PROBE total=$n fail=$fail slow=$slow"'
up_probe_ready() { K -n "$1" logs up-probe 2>/dev/null | grep -q '^PROBE ready'; }
up_probe_ended() { K -n "$1" logs up-probe 2>/dev/null | grep -q '^PROBE total='; }
# up_sampler: every 5 s, one line per object: time ns verdict|ready|phase|Ready reason.
# In the background until $WORK/up/stop exists or the script is gone.
up_sampler() {
  local ns s
  while [ ! -f "$WORK/up/stop" ] && kill -0 $$ 2>/dev/null; do
    for ns in "${UP_NS[@]}"; do
      s=$(K -n "$ns" get egress up -o jsonpath='{.status.verdict}|{.status.ready}|{.status.rollout.phase}|{.status.conditions[?(@.type=="Ready")].reason}' 2>/dev/null) || s=read-error
      echo "$(date -u +%H:%M:%S) $ns $s"
    done >> "$WORK/up/samples.txt"
    sleep 5
  done
}
# up_samples_sane: every sample has the verdict ok or degraded (the
# operator keeps the last known verdict while the controller restarts, so
# unknown or critical is a fault), READY n/m with m at least the expected
# count and at most one instance not ready (a rollout replaces one instance
# at a time), and the Ready reason never says that the agent refuses the
# cluster (which would need a new registration). A sample that could not be
# read (kubectl from the host) is counted, not judged.
up_samples_sane() {
  local t ns s v r p reason n m e bad=0 deg=0 errs=0 total=0
  while read -r t ns s; do
    if [ "$s" = read-error ]; then errs=$((errs + 1)); continue; fi
    total=$((total + 1))
    IFS='|' read -r v r p reason <<<"$s"
    n=${r%/*} m=${r#*/} e=$(up_expect "$ns")
    if [ "$v" = degraded ]; then deg=$((deg + 1)); fi
    if [[ ! "$v" =~ ^(ok|degraded)$ ]] || [[ ! "$n" =~ ^[0-9]+$ ]] || [[ ! "$m" =~ ^[0-9]+$ ]] ||
      [ "$m" -lt "$e" ] || [ "$n" -lt $((e - 1)) ] || [[ "$reason" =~ ^(NotRegisteredAtAgent|AgentSourceNotAdmitted)$ ]]; then
      echo "    insane sample: $t $ns verdict=$v ready=$r phase=$p reason=$reason"
      bad=$((bad + 1))
    fi
  done < "$WORK/up/samples.txt"
  echo "  samples: $total (degraded $deg, unreadable $errs), insane $bad"
  [ "$total" -gt 0 ] && [ "$bad" = 0 ]
}
# up_warnings: the Warning events of the step's namespaces, one line per
# occurrence: uid|count|time|namespace|reason|object|message (lines of a
# message with a line break are dropped: they do not start with a uid).
up_warnings() {
  local ns
  for ns in "$OPNS" "${UP_NS[@]}"; do
    K -n "$ns" get events --field-selector type=Warning -o jsonpath='{range .items[*]}{.metadata.uid}|{.count}|{.lastTimestamp}{.eventTime}|{.metadata.namespace}|{.reason}|{.involvedObject.kind}/{.involvedObject.name}|{.message}{"\n"}{end}' 2>/dev/null || true
  done | grep -E '^[0-9a-f]{8}-[0-9a-f-]{27}\|' || true
}
# failed_mounts <ns>: the FailedMount Warning events of a namespace, one line
# per event and count (uid|count|pod|message): a pod could not mount a
# volume, as when the previous configuration's ConfigMap was deleted while
# old pods still mounted it (#63).
failed_mounts() {
  K -n "$1" get events --field-selector type=Warning,reason=FailedMount \
    -o jsonpath='{range .items[*]}{.metadata.uid}|{.count}|{.involvedObject.name}|{.message}{"\n"}{end}' 2>/dev/null |
    grep -E '^[0-9a-f]{8}-' || true
}
# no_new_failed_mounts <ns> <file of failed_mounts before> <step>: none since then.
no_new_failed_mounts() {
  local new
  new=$(failed_mounts "$1" | grep -vxF -f "$2" || true)
  [ -z "$new" ] || fail "$3: FailedMount Warning events in $1 (a ConfigMap deleted while a pod still mounts it, #63):
$new"
  echo "  $3: no FailedMount event in $1"
}
# up_warning_allowed <reason> <message>: the allow-list.
#   - Unhealthy, readiness or startup probe: a pod that starts (startupProbe
#     every second until /healthz answers, readiness until /readyz does: it
#     has no healthy tunnel yet) or an instance of a version before 1.9.1
#     that is draining (its /readyz answers 503 from SIGTERM; since 1.9.1
#     the probe asks /readyz?stopping=ready, 200 while draining); expected
#     for every replaced pod.
#     A failed liveness probe is not allowed (it restarts a container).
#   - FailedToUpdateEndpointSlices / FailedToUpdateEndpoint: the
#     EndpointSlice/Endpoints controller lost an optimistic-concurrency race
#     while pods churn, and retries by itself; no traffic depends on it.
#   - ClusterIPNotAllocated: the API server's IP allocator repair loop about
#     a Service ("Cluster IP … is not allocated; repairing"), Kubernetes'
#     own bookkeeping, not the operator's doing.
up_warning_allowed() {
  case $1 in
    Unhealthy) [[ "$2" == "Readiness probe failed"* || "$2" == "Startup probe failed"* ]] ;;
    FailedToUpdateEndpointSlices | FailedToUpdateEndpoint | ClusterIPNotAllocated) return 0 ;;
    *) return 1 ;;
  esac
}
# up_vap_decisions: the decisions other than "allow" that the admission
# policies of the release (watari-operator-*) have taken so far, from the
# API server's counter apiserver_validating_admission_policy_check_total
# ("<policy> <enforcement action> <count>"; with the policies in Warn mode
# the operator's writes pass, so this, not a failed reconcile, shows a
# rule that a valid object breaks). A line "allow <total>" first.
up_vap_decisions() {
  K get --raw /metrics 2>/dev/null | awk '
    /^apiserver_validating_admission_policy_check_total\{/ {
      if (!match($0, /[{,]policy="[^"]*"/)) next
      p = substr($0, RSTART + 9, RLENGTH - 10); sub(/^"/, "", p)
      if (index(p, "watari-operator-") != 1) next
      a = "?"; if (match($0, /enforcement_action="[^"]*"/)) a = substr($0, RSTART + 20, RLENGTH - 21)
      if (a == "allow") { allow += $NF; next }
      if ($NF + 0 > 0) other[p " " a] += $NF
    }
    END { printf "allow %d\n", allow; for (k in other) printf "%s %d\n", k, other[k] }'
}
# up_vap_new <before> <after>: the decisions other than "allow" taken
# between the two snapshots of up_vap_decisions ("<policy> <action> <n>").
# The counters are cumulative: a release whose chart installs the policies
# (1.9.0 and later, in [Warn, Audit]) has already counted the script's own
# control write of up_dryrun_old (an empty patch of a foreign ConfigMap as
# the operator, refused on purpose) before the upgrade.
up_vap_new() {
  awk 'NR == FNR {if ($1 != "allow") seen[$1 " " $2] = $3; next}
    $1 != "allow" && $3 > seen[$1 " " $2] + 0 {print $1, $2, $3 - seen[$1 " " $2]}' "$1" "$2"
}
# up_operator_logs <file>: the operator's log (all its pods) into a file,
# kept for the diagnostics: its "Kubernetes API warning" lines name the
# writes an admission policy warned on.
up_operator_logs() { K -n $OPNS logs -l app.kubernetes.io/name=watari-operator --tail=-1 --timestamps --prefix > "$1" 2>&1 || true; }
# img_digest <image>: the digest under which the nodes know an imported
# image (its manifest), for a reference with a digest as GitOps writes it.
# Every node gets the reference <repository>@<digest> too (an imported image
# is known by its name only; a pod whose image has a digest is resolved by
# the digest, and with pullPolicy IfNotPresent nothing is pulled).
img_digest() {
  local node dg
  dg=$(docker exec "k3d-$CL-server-0" ctr -n k8s.io images ls "name==$1" 2>/dev/null | awk 'NR == 2 {print $3}')
  [[ "$dg" =~ ^sha256:[0-9a-f]{64}$ ]] || fail "the digest of $1 on the nodes is not known (ctr images ls: ${dg:-nothing})"
  for node in $(k3d node list --no-headers | awk -v c="$CL" '$3 == c && $2 != "loadbalancer" {print $1}'); do
    docker exec "$node" ctr -n k8s.io images tag --force "$1" "${1%:*}@$dg" >/dev/null ||
      fail "$node: the image $1 cannot be tagged by its digest"
  done
  echo "$dg"
}
# up_gen_sampler: every second, one line per object: the time, the
# namespace, the ConfigMaps of the object, and what the pod templates of the
# controller Deployment, the StatefulSet and the DaemonSet mount and run
# ("<kind>/<name>=<ConfigMap>|<image>"; a ConfigMap has neither). In the
# background until $WORK/up/stop exists or the script is gone.
# The DaemonSet is read by its name: the controller creates it with the
# labels app.kubernetes.io/name, app.kubernetes.io/managed-by and the copies
# label only (no app.kubernetes.io/instance, in every version since 1.8.0),
# so the selector of the other objects never matches it.
up_gen_sampler() {
  local ns s d
  local tpl='{.kind}/{.metadata.name}={.spec.template.spec.volumes[?(@.name=="config")].configMap.name}|{.spec.template.spec.containers[0].image}{" "}'
  while [ ! -f "$WORK/up/stop" ] && kill -0 $$ 2>/dev/null; do
    for ns in "${UP_NS[@]}"; do
      s=$(K -n "$ns" get cm,deploy,sts -l app.kubernetes.io/instance=up -o jsonpath="{range .items[*]}$tpl{end}" 2>/dev/null) || s=read-error
      if [ "$s" != read-error ] && [ "$(up_mode "$ns")" = daemonset ]; then
        d=$(K -n "$ns" get ds up-node --ignore-not-found -o jsonpath="$tpl" 2>/dev/null) || d=read-error
        if [ "$d" = read-error ]; then s=read-error; else s="$s$d"; fi
      fi
      echo "$(date -u +%H:%M:%S) $ns $s"
    done >> "$WORK/up/generations.txt"
    sleep 1
  done
}
# up_gen_states <ns> <kind/name>: the states of that pod template over the
# samples, in order, repeats folded ("<ConfigMap>|<image>" per line).
up_gen_states() {
  awk -v ns="$1" -v k="$2=" '$2 == ns {for (i = 3; i <= NF; i++) if (index($i, k) == 1) {s = substr($i, length(k) + 1); if (s != last) print s; last = s}}' "$WORK/up/generations.txt"
}
# up_new_revisions <ns> <owner kind> <owner> <since>: the ReplicaSets
# (Deployment) or ControllerRevisions (StatefulSet, DaemonSet) of a workload
# created at or after <since> (RFC 3339), one "<created> <name>" per line:
# one per pod template the workload got, so the rollouts it went through.
up_new_revisions() {
  local res=controllerrevisions
  [ "$2" = Deployment ] && res=replicasets
  K -n "$1" get "$res" -o jsonpath='{range .items[*]}{.metadata.creationTimestamp} {.metadata.ownerReferences[0].kind}/{.metadata.ownerReferences[0].name} {.metadata.name}{"\n"}{end}' 2>/dev/null |
    awk -v o="$2/$3" -v t="$4" '$2 == o && $1 >= t {print $1, $3}' | sort
}
# up_generations <ns>: the configuration generations of the upgrade. Every
# ConfigMap seen that is neither one of v$FROM_VERSION nor one of the end is
# an intermediate generation, reported with how long it lived. The upgrade
# fails when a pod template went through more than one change (an extra
# rollout of the controller Deployment or of the instances): by the samples
# (A -> B -> C) and by the ReplicaSets and ControllerRevisions created since
# the upgrade began (#67). The ConfigMaps, the controller Deployment, the
# StatefulSet (both modes) and, in daemonset mode, the DaemonSet need at
# least one sample each: a check of no samples passes nothing.
up_generations() {
  local ns=$1 seen name first last w states n bad=0
  seen=$(awk -v ns="$ns" '$2 == ns {for (i = 3; i <= NF; i++) if ($i ~ /^ConfigMap\//) {split($i, a, "="); print substr(a[1], 11)}}' "$WORK/up/generations.txt" | sort -u)
  [ -n "$seen" ] || fail "$ns/up: no ConfigMap of the object in the samples of the upgrade ($WORK/up/generations.txt)"
  for name in $seen; do
    if grep -qxF "$name" <<<"$(up_get "$ns" cms)" || grep -qxF "$name" <<<"$(up_cms "$ns")"; then continue; fi
    first=$(awk -v ns="$ns" -v c="ConfigMap/$name=" '$2 == ns && index($0, " " c) {print $1; exit}' "$WORK/up/generations.txt")
    last=$(awk -v ns="$ns" -v c="ConfigMap/$name=" '$2 == ns && index($0, " " c) {t = $1} END {print t}' "$WORK/up/generations.txt")
    echo "  $ns/up: intermediate configuration generation $name, seen $first to $last"
    echo "$ns $name $first $last" >> "$WORK/up/intermediate.txt"
  done
  for w in Deployment/up-controller StatefulSet/up DaemonSet/up-node; do
    states=$(up_gen_states "$ns" "$w")
    n=$(grep -c . <<<"$states" || true)
    if [ "$n" -eq 0 ]; then
      # A fixed object has no DaemonSet.
      if [ "$w" = DaemonSet/up-node ] && [ "$(up_mode "$ns")" != daemonset ]; then continue; fi
      fail "$ns $w: no sample of its pod template during the upgrade ($WORK/up/generations.txt)"
    fi
    echo "  $ns $w: pod template states $(xargs <<<"$states" | sed 's/ / -> /g')"
    if [ "$n" -gt 2 ]; then
      echo "    the template of $ns $w changed $((n - 1)) times during the upgrade"
      bad=$((bad + 1))
    fi
    n=$(up_new_revisions "$ns" "${w%%/*}" "${w#*/}" "$UP_T0" | grep -c . || true)
    if [ "$n" -gt 1 ]; then
      echo "    $ns $w: $n revisions since the upgrade began: $(up_new_revisions "$ns" "${w%%/*}" "${w#*/}" "$UP_T0" | awk '{print $2}' | xargs)"
      bad=$((bad + 1))
    fi
  done
  [ "$bad" = 0 ] || fail "$ns/up: an extra rollout of the controller or the instances during the upgrade (#67; $WORK/up/generations.txt)"
}
# ctl_start_quiet <ns> <pod...>: the controller pods logged no degraded or
# critical verdict as their first one, and nothing about an unavailable
# Kubernetes API (it answers here): a controller that has not read its
# lists yet does not know the state, it has not lost the API (#68). With
# CTL_START_STRICT=1 no degraded or critical verdict at all. With
# CTL_START_ROLLOUT=1 (a controller that starts during a planned rollout) no
# "verdict changed" at WARN at all: ok → unknown while the lists are read is
# a start, not a problem (#84).
ctl_start_quiet() {
  local ns=$1 p logs first; shift
  for p in "$@"; do
    logs=$(K -n "$ns" logs "$p" -c controller 2>/dev/null || K -n "$ns" logs "$p" 2>/dev/null) || fail "$ns/$p: no log"
    if grep 'Kubernetes API unavailable' <<<"$logs" | head -3 | grep .; then
      fail "$ns/$p: the controller logged an unavailable Kubernetes API while the API answers (#68)"
    fi
    first=$(grep '"msg":"verdict changed"' <<<"$logs" | head -1)
    if [[ "$first" == *'"to":"degraded"'* || "$first" == *'"to":"critical"'* ]]; then
      fail "$ns/$p: the controller's first verdict: $first (#68)"
    fi
    if [ "${CTL_START_STRICT:-}" = 1 ] && grep '"msg":"verdict changed"' <<<"$logs" | grep -E '"to":"(degraded|critical)"' | head -3 | grep .; then
      fail "$ns/$p: the controller logged a degraded or critical verdict after its start (#68)"
    fi
    if [ "${CTL_START_ROLLOUT:-}" = 1 ] && grep '"msg":"verdict changed"' <<<"$logs" | grep '"level":"WARN"' | head -3 | grep .; then
      fail "$ns/$p: the controller logged a verdict change at WARN while it started during a planned rollout (#84)"
    fi
    echo "  $ns/$p: start without a degraded verdict or an unavailable API; verdicts: $(grep '"msg":"verdict changed"' <<<"$logs" | sed -E 's/.*"from":"([a-z]*)".*"to":"([a-z]*)".*/\1>\2/' | xargs)"
  done
}
# up_policy_rendered <kind> <name>: the tree's chart with default values renders that object.
up_policy_rendered() {
  helm template watari charts/watari -n $OPNS --set image.repository=$IMG --set image.tag="$TAG1" |
    awk -v k="kind: $1" -v n="  name: $2" '$0 == k {kind = 1} /^---/ {kind = 0} kind && $0 == n {found = 1} END {exit !found}'
}
# up_dryrun_old: the objects of the released version as they are, checked
# against the admission policies of this tree before anything is upgraded:
# the policies are rendered under another name (e2e-vapcheck-*, Deny, for
# the real operator ServiceAccount), and as the operator every object it
# patches (StatefulSet, Deployment, Services, ConfigMaps, PDBs,
# NetworkPolicies) gets an empty server-side dry-run patch; as the
# controller, the DaemonSet a dry-run update (its verb). The policies are
# evaluated on every write, a no-op one included; a control first proves it
# (an empty patch of a ConfigMap the operator does not own must be refused).
# Secrets, ServiceAccounts and RoleBindings are only ever created, never
# updated, by the operator: an existing one is not written again.
up_dryrun_old() {
  local ns o out sa
  helm template watari charts/watari -n $OPNS --show-only templates/extras.yaml --set admissionPolicy.enabled=true \
    --set networkPolicy.enabled=false --set fullnameOverride=e2e-vapcheck --set serviceAccount.create=false \
    --set serviceAccount.name=watari-operator | sed -E 's/^( *validationActions:).*/\1 [Deny]/' > "$WORK/up/vapcheck.yaml"
  K apply -f "$WORK/up/vapcheck.yaml" >/dev/null
  up_control_refused() {
    ! out=$(K -n "${UP_NS[0]}" patch cm kube-root-ca.crt --as="$op_sa" --dry-run=server --type=merge -p '{}' 2>&1) &&
      grep -q "e2e-vapcheck-operator-operator-objects" <<<"$out"
  }
  wait_for 60 "the check policies are in force (an empty patch of a foreign ConfigMap is refused)" up_control_refused
  for ns in "${UP_NS[@]}"; do
    for o in $(K -n "$ns" get sts,deploy,svc,cm,pdb,netpol -l app.kubernetes.io/instance=up -o name); do
      out=$(K -n "$ns" patch "$o" --as="$op_sa" --dry-run=server --type=merge -p '{}' 2>&1) ||
        fail "the policies of this tree refuse the operator's update of $ns/$o of v$FROM_VERSION: $out"
      ! grep -qi warning <<<"$out" || fail "the policies of this tree warn on $ns/$o of v$FROM_VERSION: $out"
      echo "$ns $o: passes" >> "$WORK/up/vapcheck.txt"
    done
    if [ "$(up_mode "$ns")" = daemonset ]; then
      sa=system:serviceaccount:$ns:up-controller
      out=$(K -n "$ns" get ds up-node -o json | K replace --as="$sa" --dry-run=server -f - 2>&1) ||
        fail "the policies of this tree refuse the controller's update of DaemonSet $ns/up-node of v$FROM_VERSION: $out"
      ! grep -qi warning <<<"$out" || fail "the policies of this tree warn on DaemonSet $ns/up-node: $out"
      echo "$ns daemonset/up-node (as the controller): passes" >> "$WORK/up/vapcheck.txt"
    fi
  done
  K delete -f "$WORK/up/vapcheck.yaml" >/dev/null
  echo "  $(wc -l < "$WORK/up/vapcheck.txt" | tr -d ' ') objects of v$FROM_VERSION pass the admission policies of this tree (as their writers, dry run)"
}

if has upgrade; then
  log "upgrade: from the published chart $FROM_VERSION (default values) to this tree"
  mkdir -p "$WORK/up"
  if helm --kube-context "k3d-$CL" status watari -n $OPNS >/dev/null 2>&1; then
    fail "the upgrade step needs a cluster without the release watari in $OPNS (it runs first)"
  fi
  # The released image is pulled once on the host and imported into the
  # nodes like the tree's image (and the curl image of the probes, imported
  # with the cluster): the run does not depend on every node pulling from
  # ghcr.io. It is used as it is: the 1.8.0 chart's operator has
  # image.pullPolicy IfNotPresent, and the controllers and instances
  # spec.image.pullPolicy IfNotPresent (the CRD default), so nothing pulls an
  # image that is already on the node.
  # Pulled by its digest (the release of 1.8.0, or E2E_FROM_DIGEST), under
  # the tag the released chart names.
  UP_IMAGE=ghcr.io/ifzenelse-team/watari:v$FROM_VERSION
  up_digest=${E2E_FROM_DIGEST:-}
  if [ -z "$up_digest" ] && [ "$FROM_VERSION" = 1.8.0 ]; then
    up_digest=sha256:e9e3aa7b53cf552c33518a7e728ea0ac686720694275b744bcdbe2f0f5bcb30e
  fi
  [ -n "$up_digest" ] || echo "  note: $UP_IMAGE is pulled by its tag (no digest for v$FROM_VERSION; E2E_FROM_DIGEST pins it)"
  up_skip=
  if ! with_retry "$WORK/up/pull.txt" helm pull "$UP_CHART" --version "$FROM_VERSION" -d "$WORK/up"; then
    up_skip="the chart $UP_CHART:$FROM_VERSION cannot be pulled after $RETRY_DONE attempts ($(tail -1 "$WORK/up/pull.txt"))"
  elif ! image_pull "$WORK/up/pull-image.txt" "$UP_IMAGE${up_digest:+@$up_digest}"; then
    up_skip="the image $UP_IMAGE${up_digest:+@$up_digest} cannot be pulled after $RETRY_DONE attempts ($(tail -1 "$WORK/up/pull-image.txt"))"
  fi
  if [ -n "$up_skip" ]; then
    # The compatibility check with the released version: E2E_REQUIRE_UPGRADE=1
    # makes its absence a failure.
    if [ "${E2E_REQUIRE_UPGRADE:-}" = 1 ]; then fail "upgrade: $up_skip (E2E_REQUIRE_UPGRADE=1)"; fi
    echo "  SKIPPED: upgrade: $up_skip"
    SKIPPED+=(upgrade)
  else
    # The agent: pinned mode unless an object runs in CA mode (then mixed,
    # as the production agent with a client CA).
    if [ -n "$UP_CA_NS" ]; then
      ca_make "$WORK/up/ca" "$UP_CA_URI"
      ca_issue "$WORK/up/ca" 1
      agent_client_ca "$WORK/up/ca/ca.crt"
    else
      agent_client_ca ""
    fi
    echo "  the agent's tls.mode: $(agent_mode)${UP_CA_NS:+ ($UP_CA_NS/up has a client certificate from a CA)}"
    t0=$SECONDS
    k3d image import "$UP_IMAGE" -c "$CL" >/dev/null
    echo "  $UP_IMAGE imported into the nodes ($((SECONDS - t0))s)"
    # The release as production has it: helm install with no values at all
    # (image $UP_IMAGE; the admission policies and the operator
    # NetworkPolicy as that chart defaults them).
    helm --kube-context "k3d-$CL" install watari "$WORK/up/watari-$FROM_VERSION.tgz" -n $OPNS --create-namespace \
      --wait --timeout 6m >/dev/null
    echo "  operator image: $(K -n $OPNS get deploy watari-operator -o jsonpath='{.spec.template.spec.containers[0].image}')"
    for ns in "${UP_NS[@]}"; do
      K create namespace "$ns" >/dev/null
      if [ "$ns" = "$UP_CA_NS" ]; then
        K -n "$ns" create secret tls up-client --cert="$WORK/up/ca/c1.crt" --key="$WORK/up/ca/c1.key" >/dev/null
      fi
      up_yaml "$ns" | K apply -f -
    done
    for ns in "${UP_NS[@]}"; do up_register "$ns"; done
    for ns in "${UP_NS[@]}"; do wait_ok "$ns" up "$(up_expect "$ns")/$(up_expect "$ns")" 600; done
    for ns in "${UP_NS[@]}"; do
      c=$(pc "$ns" up)
      up_put "$ns" pc "$c"
      up_put "$ns" fp "$(jp "$ns" up '{.status.peers.clientKeyFingerprint}')"
      slots_now=$(up_slots "$c") || fail "$ns/up: the slots of $c at the agent: bannin list failed"
      up_put "$ns" slots "$slots_now"
      up_put "$ns" cms "$(up_cms "$ns")"
      [ -n "$(up_get "$ns" slots)" ] || fail "$ns/up: no slots at the agent"
      [ -n "$(up_get "$ns" cms)" ] || fail "$ns/up: no ConfigMaps of v$FROM_VERSION found by label"
      echo "  $ns/up ($(up_mode "$ns")): cluster $c, slots $(up_get "$ns" slots | xargs), ConfigMaps $(up_get "$ns" cms | xargs)"
    done
    UP_CLIENTS=$(up_agent_clients)
    [ -n "$UP_CLIENTS" ] || fail "the agent's client configuration cannot be read"
    up_dryrun_old

    log "upgrade: probes through the proxies (1 req/s), status samples every 5 s"
    for ns in "${UP_NS[@]}"; do
      K -n "$ns" run up-probe --image="$CURL_IMAGE" --restart=Never --command -- sh -c "$UP_PROBE" probe "http://up.$ns.svc:8888" "$UP_SLOW" >/dev/null
    done
    for ns in "${UP_NS[@]}"; do wait_for 120 "$ns: the probe gets its first answer" up_probe_ready "$ns"; done
    up_sampler & UP_SAMPLER=$!
    up_gen_sampler & UP_GEN_SAMPLER=$!
    # shellcheck disable=SC2046 # ns/name, no spaces
    phase_sampler "$WORK/up/phases.txt" $(printf '%s/up ' "${UP_NS[@]}") & UP_PHASE_SAMPLER=$!
    up_warnings > "$WORK/up/warnings-before.txt"
    for ns in "${UP_NS[@]}"; do failed_mounts "$ns" > "$WORK/up/failedmount-$ns.txt"; done
    up_vap_decisions > "$WORK/up/vap-before.txt"

    # A slow VPN server from here to the end of the rollout: a new slot's
    # tunnel comes up only UP_PEER_DELAY seconds after its registration
    # (hack/e2e/docker-shim.sh), so every canary and successor is seen
    # starting, not ready, by both controller replicas, including ones that
    # have just been replaced by the upgrade; none of it may be a Warning.
    docker exec e2e-awg sh -c "echo $UP_PEER_DELAY > /etc/bannin/e2e-peer-delay"
    echo "  the VPN server applies new peers ${UP_PEER_DELAY}s late until the rollout is done"
    log "upgrade: helm upgrade --reset-then-reuse-values to this tree (chart and image $IMG:$TAG1)"
    t0=$SECONDS
    up_operator_logs "$WORK/up/operator-before.log" # the old operator's log is gone with its pod
    UP_T0=$(date -u +%Y-%m-%dT%H:%M:%SZ) # the ReplicaSets and ControllerRevisions of the upgrade are created from here on
    if [ "$UP_DIGEST" = 1 ]; then
      # As Flux applies an update of the chart version and image.digest
      # made in one commit: the new values (the digest) reach the release
      # first, with the chart it has (the previous one, its image tag
      # v$FROM_VERSION), and the new chart follows seconds later. The same
      # build runs under two image references one after the other (#64, #67).
      UP_DG=$(img_digest "$IMG:$TAG1")
      UP_NEW_IMAGE=$IMG:$TAG1@$UP_DG
      echo "  the values first: the chart of v$FROM_VERSION with the image $IMG:v$FROM_VERSION@$UP_DG (the build of this tree)"
      helm --kube-context "k3d-$CL" upgrade watari "$WORK/up/watari-$FROM_VERSION.tgz" -n $OPNS --reset-then-reuse-values \
        --set image.repository=$IMG --set image.tag="v$FROM_VERSION" --set image.digest="$UP_DG" --wait --timeout 6m >/dev/null
      echo "  operator image $(K -n $OPNS get deploy watari-operator -o jsonpath='{.spec.template.spec.containers[0].image}'); the chart follows in ${UP_CHART_LAG}s"
      sleep "$UP_CHART_LAG"
      helm_new upgrade watari charts/watari -n $OPNS --reset-then-reuse-values --set image.digest="$UP_DG" --wait --timeout 6m >/dev/null
    else
      helm_new upgrade watari charts/watari -n $OPNS --reset-then-reuse-values --wait --timeout 6m >/dev/null
    fi
    echo "  helm upgrade done in $((SECONDS - t0))s; operator image $(K -n $OPNS get deploy watari-operator -o jsonpath='{.spec.template.spec.containers[0].image}')"
    # What the defaults of this tree install is asserted to be there.
    for b in watari-operator-operator-objects watari-operator-controller-daemonsets; do
      if up_policy_rendered ValidatingAdmissionPolicyBinding "$b"; then
        K get validatingadmissionpolicybinding "$b" >/dev/null || fail "the default values render the admission policy binding $b, the cluster has none"
        echo "  admission policy binding $b: $(K get validatingadmissionpolicybinding "$b" -o jsonpath='{.spec.validationActions}')"
      else
        echo "  admission policy binding $b: not part of the default values"
      fi
    done
    if up_policy_rendered NetworkPolicy watari-operator; then
      K -n $OPNS get networkpolicy watari-operator >/dev/null || fail "the default values render the operator NetworkPolicy, the cluster has none"
      echo "  operator NetworkPolicy: on"
    else
      echo "  operator NetworkPolicy: not part of the default values"
    fi

    log "upgrade: the instances wait for promotion; promoted with status.rollout.hint"
    for ns in "${UP_NS[@]}"; do
      wait_for 600 "$ns/up: canary verified, rollout awaiting promotion" up_phase_is "$ns" waiting_promotion
      n_new=$(up_images "$ns" | grep -cxF "$UP_NEW_IMAGE" || true)
      [ "$n_new" = 1 ] || fail "$ns/up: $n_new instances on the new version before promotion (expected exactly the canary)"
    done
    for ns in "${UP_NS[@]}"; do
      hint=$(jp "$ns" up '{.status.rollout.hint}')
      echo "  $ns/up hint: $hint"
      read -r -a cmd <<<"$hint"
      [ "${cmd[0]:-}" = kubectl ] && [[ " $hint " == *" -n $ns "* && "$hint" == *"/promote=$TAG1 "* ]] ||
        fail "$ns/up: status.rollout.hint is not the promote command for $TAG1: $hint"
      K "${cmd[@]:1}" >/dev/null
    done
    for ns in "${UP_NS[@]}"; do wait_for 900 "$ns/up: rollout done, every instance on $TAG1, verdict ok" up_done "$ns"; done
    docker exec e2e-awg rm -f /etc/bannin/e2e-peer-delay

    log "upgrade: the evidence"
    for ns in "${UP_NS[@]}"; do K -n "$ns" exec up-probe -- touch /tmp/stop; done
    for ns in "${UP_NS[@]}"; do wait_for 120 "$ns: the probe has stopped" up_probe_ended "$ns"; done
    touch "$WORK/up/stop"
    wait "$UP_SAMPLER" "$UP_GEN_SAMPLER" 2>/dev/null || true
    phase_stop "$WORK/up/phases.txt" "$UP_PHASE_SAMPLER"
    for ns in "${UP_NS[@]}"; do up_generations "$ns"; done
    # shellcheck disable=SC2046 # one word per object
    PHASES_PENDING=1 phases_check "$WORK/up/phases.txt" upgrade $(printf '%s/up ' "${UP_NS[@]}")
    for ns in "${UP_NS[@]}"; do ctl_rollout_logs "$ns" up "${UP_T0%Z}" upgrade; done
    [ -s "$WORK/up/intermediate.txt" ] || echo "  no intermediate configuration generation"
    for ns in "${UP_NS[@]}"; do
      # shellcheck disable=SC2046 # pod names, one per line
      CTL_START_ROLLOUT=1 ctl_start_quiet "$ns" $(K -n "$ns" get pods -l app.kubernetes.io/name=watari-controller,app.kubernetes.io/instance=up -o name)
    done
    for ns in "${UP_NS[@]}"; do
      K -n "$ns" logs up-probe > "$WORK/up/probe-$ns.txt"
      grep -E '^PROBE (fail|slow)' "$WORK/up/probe-$ns.txt" | head -20 | sed 's/^/    /' || true
      res=$(grep '^PROBE total=' "$WORK/up/probe-$ns.txt")
      echo "  $ns: $res"
      [[ "$res" =~ total=([0-9]+)\ fail=([0-9]+) ]] || fail "$ns: no probe result"
      [ "${BASH_REMATCH[2]}" = 0 ] || fail "$ns: ${BASH_REMATCH[2]} of ${BASH_REMATCH[1]} probe requests through the proxy failed during the upgrade"
      [ "${BASH_REMATCH[1]}" -ge 60 ] || fail "$ns: only ${BASH_REMATCH[1]} probe requests: the probe did not run through the upgrade"
    done
    up_samples_sane || fail "kubectl get egress: VERDICT/READY not sane during the upgrade ($WORK/up/samples.txt)"
    for ns in "${UP_NS[@]}"; do
      c=$(up_get "$ns" pc)
      [ "$(pc "$ns" up)" = "$c" ] || fail "$ns/up: the peers cluster changed: $c -> $(pc "$ns" up)"
      [ "$(jp "$ns" up '{.status.peers.clientKeyFingerprint}')" = "$(up_get "$ns" fp)" ] || fail "$ns/up: the controller's client key changed (a new registration would be needed)"
      slots_now=$(up_slots "$c") || fail "$ns/up: the slots of $c at the agent: bannin list failed"
      [ "$slots_now" = "$(up_get "$ns" slots)" ] || fail "$ns/up: slots $(up_get "$ns" slots | xargs) -> $(xargs <<<"$slots_now") (expected the same slots, reused)"
      [ -z "$(jp "$ns" up '{.status.controller.pollError}')" ] || fail "$ns/up: the operator cannot reach the controller: $(jp "$ns" up '{.status.controller.pollError}')"
      # shellcheck disable=SC2046 # the names are one per line, without spaces
      wait_for 300 "$ns/up: the ConfigMaps of v$FROM_VERSION retired" up_old_cms_gone "$ns" $(up_get "$ns" cms)
      echo "  $ns/up: cluster, client key and slots unchanged; ConfigMaps now $(up_cms "$ns" | xargs)"
      no_new_failed_mounts "$ns" "$WORK/up/failedmount-$ns.txt" "upgrade"
    done
    [ "$(up_agent_clients)" = "$UP_CLIENTS" ] || fail "the agent's client configuration changed during the upgrade"
    echo "  the agent's clients unchanged: no new registration"
    if [ -n "$UP_CA_NS" ]; then
      # The registration by -uri made under v$FROM_VERSION survived, and this
      # tree's controller now says so itself.
      [ "$(jp "$UP_CA_NS" up '{.status.peers.clientIdentityKind} {.status.peers.clientIdentity}')" = "uri $UP_CA_URI" ] ||
        fail "$UP_CA_NS/up after the upgrade: status.peers identity $(jp "$UP_CA_NS" up '{.status.peers}')"
      cmd=$(jp "$UP_CA_NS" up '{.status.peers.registerCommand}')
      [[ "$cmd" == *" -uri $UP_CA_URI -cluster "* && "$cmd" != *" -key "* ]] ||
        fail "$UP_CA_NS/up after the upgrade: registerCommand does not identify the client by -uri: $cmd"
      [ -z "$(jp "$UP_CA_NS" up '{.status.peers.unregistered}')" ] ||
        fail "$UP_CA_NS/up after the upgrade: unregistered at $(jp "$UP_CA_NS" up '{.status.peers.unregistered}')"
      echo "  $UP_CA_NS/up: the registration by -uri survived the upgrade; registerCommand now: $cmd"
    fi
    up_warnings > "$WORK/up/warnings-after.txt"
    awk -F'|' 'NR == FNR {seen[$1 "|" $2 "|" $3] = 1; next} !seen[$1 "|" $2 "|" $3]' \
      "$WORK/up/warnings-before.txt" "$WORK/up/warnings-after.txt" > "$WORK/up/warnings-new.txt"
    bad=0 allowed=0
    while IFS='|' read -r _ _ _ wns reason obj msg; do
      if up_warning_allowed "$reason" "$msg"; then allowed=$((allowed + 1)); continue; fi
      echo "    Warning event: $wns $obj $reason: $msg"
      bad=$((bad + 1))
    done < "$WORK/up/warnings-new.txt"
    echo "  Warning events during the upgrade: $allowed allowed (probe failures of starting/draining pods, endpoint retries), $bad others"
    [ "$bad" = 0 ] || fail "Warning events during the upgrade outside the allow-list"
    up_vap_decisions > "$WORK/up/vap-after.txt"
    up_vap_new "$WORK/up/vap-before.txt" "$WORK/up/vap-after.txt" > "$WORK/up/vap-new.txt"
    up_operator_logs "$WORK/up/operator-after.log"
    echo "  admission policies of the release: $(head -1 "$WORK/up/vap-after.txt") evaluations; before the upgrade: $(sed 1d "$WORK/up/vap-before.txt" | xargs) (the script's own control write)"
    if [ -s "$WORK/up/vap-new.txt" ]; then
      sed 's/^/    /' "$WORK/up/vap-new.txt"
      cat "$WORK/up/operator-before.log" "$WORK/up/operator-after.log" | grep '"msg":"Kubernetes API warning"' | head -10 | sed 's/^/    /' || true
      fail "the admission policies refused or warned on a write during the upgrade"
    fi
    if grep '"msg":"Kubernetes API warning"' "$WORK/up/operator-after.log" | head -5 | grep .; then
      fail "the operator got warnings from the API server during the upgrade"
    fi

    log "upgrade: cleanup (objects deleted while the operator runs, release removed, CRD kept)"
    for ns in "${UP_NS[@]}"; do K -n "$ns" delete egress up --wait=false >/dev/null; done
    for ns in "${UP_NS[@]}"; do
      wait_for 300 "$ns/up deleted, its slots released" gone -n "$ns" get egress up
      slots_now=$(up_slots "$(up_get "$ns" pc)") || fail "$(up_get "$ns" pc): the slots at the agent: bannin list failed"
      [ -z "$slots_now" ] || fail "$(up_get "$ns" pc): slots left after deletion"
    done
    helm --kube-context "k3d-$CL" uninstall watari -n $OPNS --wait >/dev/null
    for ns in "${UP_NS[@]}"; do K delete namespace "$ns" --wait=false >/dev/null; done
    if [ -n "$UP_CA_NS" ]; then docker exec e2e-awg rm -f "/etc/bannin/clients.d/$(up_get "$UP_CA_NS" pc).yaml"; fi
    agent_client_ca "" # the other steps start with the agent in pinned mode
    echo "  upgrade from $FROM_VERSION passed"
  fi
fi

if has install; then
  log "helm install into $OPNS (watch.mode all, the admission policies enforced)"
  # The operator may act only in namespaces labelled $ALLOW (admissionPolicy.namespaceLabel).
  # The policies deny (by default they only warn): every step runs under
  # them, and the security step proves the denials.
  helm_new install watari charts/watari -n $OPNS --create-namespace --set admissionPolicy.enabled=true \
    --set 'admissionPolicy.validationActions={Deny}' \
    --set-string admissionPolicy.namespaceLabel=$ALLOW --wait --timeout 3m >/dev/null
  K -n $OPNS get deploy,pods
  for n in $NS $NSB e2e-c; do K create namespace $n >/dev/null; K label namespace $n $ALLOW >/dev/null; done
fi

if has managed; then
  log "Egress $NS/e2e: fixed, 2 instances, keySource: managed, peers.cluster by default"
  egress_yaml $NS e2e | K apply -f -
  register $NS e2e
  CA=$(pc $NS e2e)
  # The default: <namespace>-<name>-<first 6 hex characters of the UID of the
  # kube-system namespace> (the operator of watch.mode all may read it).
  KUBE_ID=$(K get namespace kube-system -o jsonpath='{.metadata.uid}' | cut -c1-6)
  [ ${#KUBE_ID} = 6 ] || fail "UID of the kube-system namespace not read"
  [ "$CA" = "$NS-e2e-$KUBE_ID" ] || fail "default peers cluster is $CA, expected $NS-e2e-$KUBE_ID"
  wait_ok $NS e2e 2/2
  echo "  slots at the agent: $(slots "$CA") in cluster $CA"
  [ "$(slots "$CA")" -ge 2 ] || fail "fewer than two slots"
  log "HTTPS through the proxy (HTTP CONNECT and SOCKS5) from a pod in the Egress namespace"
  client $NS
  K -n $NS exec e2e-client -- curl -sS "${THROUGH[@]}" -x "http://e2e.$NS.svc:8888" https://www.cloudflare.com/cdn-cgi/trace | grep -E '^(ip|loc)=' | sed 's/^ip=.*/ip=<exit address>/' || fail "HTTP CONNECT through the proxy"
  K -n $NS exec e2e-client -- curl -sS "${THROUGH[@]}" --socks5-hostname "e2e.$NS.svc:1080" -o /dev/null -w '  SOCKS5: HTTP %{http_code}\n' https://www.gstatic.com/generate_204 || fail "SOCKS5 through the proxy"
  log "controller NetworkPolicy: the operator pods of $OPNS get in (status above), other pods do not"
  [ -z "$(jp $NS e2e '{.status.controller.pollError}')" ] || fail "the operator cannot reach the controller: $(jp $NS e2e '{.status.controller.pollError}')"
  # A new pod in $OPNS without the operator label: it reaches the API server
  # (allowed), never the controller.
  K -n $OPNS run np-probe --image="$CURL_IMAGE" --restart=Never --command -- sh -c "$PROBE" probe \
    https://kubernetes.default.svc/version "http://e2e-controller.$NS.svc:9090/healthz" >/dev/null
  wait_for 120 "probe pod in $OPNS finished" sh -c "kubectl --context k3d-$CL -n $OPNS get pod np-probe -o jsonpath='{.status.phase}' | grep -qE 'Succeeded|Failed'"
  probe_rc "a pod in $OPNS without the operator label -> controller" "$(K -n $OPNS get pod np-probe -o jsonpath='{.status.containerStatuses[0].state.terminated.exitCode}')"
  K -n $OPNS delete pod np-probe --wait=false >/dev/null
  # A client pod in $NS: it reaches the proxy (allowed), never the controller
  # (only the operator and the controller replicas).
  rc=0
  K -n $NS exec e2e-client -- sh -c "$PROBE" probe "http://e2e.$NS.svc:8888/" "http://e2e-controller.$NS.svc:9090/healthz" || rc=$?
  probe_rc "a client pod in $NS -> controller" "$rc"
  K -n $NS port-forward svc/e2e-controller 19090:9090 >/dev/null 2>&1 & PF=$!
  sleep 3
  curl -sS -m 10 "http://127.0.0.1:19090/?format=text&lang=en" | head -12 | sed -E 's/[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+/<address>/g' || true
  kill $PF 2>/dev/null || true
  msg=$(jp $NS e2e '{.status.message}')
  echo "  status.message: $msg"
  printf '%s' "$msg" | LC_ALL=C grep -q '[^ -~]' && fail "status.message is not English (operator default language)"
  log "spec.copies.count 2 -> 3 -> 2: the controller acts within seconds (it watches its ConfigMap through the API)"
  # Each bound below measures the reaction to the edit only: the edit is
  # made once the previous change has fully settled (a scale-down waits for
  # the instances that stay to be ready; that wait is not the reaction).
  wait_for 240 "StatefulSet e2e: 2 instances ready and available, nothing in progress" sts_settled 2
  K -n $NS patch egress e2e --type merge -p '{"spec":{"copies":{"count":3}}}'
  wait_for 20 "StatefulSet e2e: spec.replicas 3 within 20 s of the change" sts_replicas_are 3
  wait_ok $NS e2e 3/3
  # An edit of the count is acted on at once, whatever changeInterval says
  # (the interval damps changes nobody asked for one by one): 3 -> 2 -> 3
  # back to back with an interval of 5 minutes, each within 20 s.
  log "spec.copies.count 3 -> 2 -> 3 back to back, changeInterval 5m: each edit acted on within 20 s"
  wait_for 240 "StatefulSet e2e: 3 instances ready and available, nothing in progress" sts_settled 3
  K -n $NS patch egress e2e --type merge -p '{"spec":{"copies":{"count":2,"changeInterval":"5m"}}}'
  wait_for 20 "StatefulSet e2e: spec.replicas 2 within 20 s of the change" sts_replicas_are 2
  K -n $NS patch egress e2e --type merge -p '{"spec":{"copies":{"count":3}}}'
  wait_for 20 "StatefulSet e2e: spec.replicas 3 within 20 s of the second change" sts_replicas_are 3
  wait_ok $NS e2e 3/3
  K -n $NS patch egress e2e --type merge -p '{"spec":{"copies":{"count":2,"changeInterval":"20s"}}}'
  wait_ok $NS e2e 2/2
  # A controller that starts has not read its lists yet: it does not know
  # the state, it has not lost the API (#68). Both replicas are replaced
  # in a settled object; their logs say neither degraded nor unavailable.
  log "a controller start in a settled object: no degraded verdict, no unavailable Kubernetes API"
  wait_for 240 "StatefulSet e2e: 2 instances ready and available, nothing in progress" sts_settled 2
  ctl_pods() { K -n $NS get pods -l app.kubernetes.io/name=watari-controller,app.kubernetes.io/instance=e2e -o name; }
  old_ctl=$(ctl_pods | xargs)
  # shellcheck disable=SC2086 # pod names
  K -n $NS delete $old_ctl --wait=false >/dev/null
  ctl_replaced() {
    local p n=0
    for p in $(ctl_pods); do
      [[ " $old_ctl " == *" $p "* ]] && return 1
      [ "$(K -n $NS get "$p" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}')" = True ] || return 1
      n=$((n + 1))
    done
    [ "$n" -ge 2 ]
  }
  wait_for 180 "$NS/e2e: both controller replicas replaced and ready" ctl_replaced
  sleep 20 # a few poll cycles and evaluations after the start
  # shellcheck disable=SC2046 # pod names
  CTL_START_STRICT=1 ctl_start_quiet $NS $(ctl_pods)
  wait_ok $NS e2e 2/2
  echo "  status.rollout.hint / promote command: $(K -n $NS get cm "$(K -n $NS get deploy e2e-controller -o jsonpath='{.spec.template.spec.volumes[?(@.name=="config")].configMap.name}')" -o jsonpath='{.data.controller\.yaml}' | grep promote_hint)"
fi

if has limits; then
  log "slot limit: $NS/lim registered with -max-slots equal to its count, the count raised"
  egress_yaml $NS lim fixed 1 | K apply -f -
  wait_for 240 "$NS/lim: controller client fingerprint and peers cluster in status" fingerprint_known $NS lim
  LPIN=$(jp $NS lim '{.status.peers.clientKeyFingerprint}')
  CL_LIM=$(pc $NS lim)
  # As a person would register it for one instance: the limit equal to the
  # count (registerCommand suggests more, see docs/operator.md).
  docker exec e2e-awg bannin client add -config /etc/bannin/config.yaml -name lim -key "$LPIN" -cluster "$CL_LIM" -max-slots 1
  wait_ok $NS lim 1/1
  [ "$(slots "$CL_LIM")" = 1 ] || fail "$CL_LIM: $(slots "$CL_LIM") slots, expected 1"
  lim_reason() { [ "$(K -n $NS get egress lim -o jsonpath='{.status.conditions[?(@.type=="Ready")].reason}')" = AgentSlotLimit ]; }
  lim_command() { jp $NS lim '{.status.peers.refused[0].message}' | grep -o 'bannin client add -update .*$'; }
  K -n $NS patch egress lim --type merge -p '{"spec":{"copies":{"count":2}}}'
  wait_for 60 "$NS/lim: Ready reason AgentSlotLimit within 60 s of the change" lim_reason
  echo "  status.message: $(jp $NS lim '{.status.message}')"
  [ "$(jp $NS lim '{.status.peers.refused[0].reason} {.status.peers.refused[0].code}')" = "AgentSlotLimit slot_limit" ] ||
    fail "status.peers.refused: $(jp $NS lim '{.status.peers.refused}')"
  LCMD=$(lim_command) || fail "no -update command in status.peers.refused: $(jp $NS lim '{.status.peers.refused}')"
  echo "  the command, run at the agent: $LCMD"
  [[ "$LCMD" == *" -name lim -key $LPIN -cluster $CL_LIM -max-slots "* ]] || fail "unexpected command: $LCMD"
  K -n $NS get events --field-selector involvedObject.kind=Egress,involvedObject.name=lim,reason=AgentSlotLimit -o name | grep -q . || fail "no AgentSlotLimit event"
  docker exec e2e-awg sh -c "$LCMD -config /etc/bannin/config.yaml"
  wait_ok $NS lim 2/2
  [ -z "$(jp $NS lim '{.status.peers.refused}')" ] || fail "status.peers.refused not empty after -update"
  [ "$(slots "$CL_LIM")" = 2 ] || fail "$CL_LIM: $(slots "$CL_LIM") slots, expected 2"
  K -n $NS delete egress lim --timeout=120s
  [ "$(slots "$CL_LIM")" = 0 ] || fail "$CL_LIM: slots left after deletion"
  docker exec e2e-awg rm -f /etc/bannin/clients.d/lim.yaml
fi

# warnings <ns> <name>: the Warning events of the Egress object <name>,
# "reason count" per line. Only events about the Egress itself (kind Egress
# of this API group): Kubernetes' own events about other objects of the
# same name (the Service <name>: ClusterIPNotAllocated from the IP
# allocator's repair loop) are not the object's.
warnings() {
  K -n "$1" get events --field-selector "involvedObject.kind=Egress,involvedObject.name=$2,type=Warning" \
    -o jsonpath='{range .items[*]}{.involvedObject.apiVersion} {.reason} {.count}{"\n"}{end}' |
    awk -v g="$GROUP/" 'index($1, g) == 1 {print $2, $3}'
}
ready_reason() { K -n "$1" get egress "$2" -o jsonpath='{.status.conditions[?(@.type=="Ready")].reason}'; }
reason_now() { [ "$(ready_reason "$1" "$2")" = "$3" ]; }
# event_seen <ns> <name> <reason>: the Egress object <name> has an event <reason>.
event_seen() { K -n "$1" get events --field-selector "involvedObject.kind=Egress,involvedObject.name=$2,reason=$3" -o name | grep -q .; }

if has ca; then
  log "client certificate from a CA: $NS/ca registered by -uri, the agent pinned by fingerprint (mixed mode)"
  CADIR=$WORK/ca
  CA_URI=spiffe://example.com/ns/$NS/watari-ca
  ca_make "$CADIR" "$CA_URI"
  issue_client() { ca_issue "$CADIR" "$1"; }
  issue_client 1
  agent_client_ca "$CADIR/ca.crt" # mixed mode with the client CA
  K -n $NS create secret tls ca-client --cert="$CADIR/c1.crt" --key="$CADIR/c1.key" >/dev/null
  egress_yaml $NS ca fixed 1 "clientSecretName: ca-client" | K apply -f -
  CA_T0=$SECONDS
  wait_for 240 "$NS/ca: Ready reason AwaitingRegistration" reason_now $NS ca AwaitingRegistration
  [ "$(jp $NS ca '{.status.peers.clientIdentityKind} {.status.peers.clientIdentity}')" = "uri $CA_URI" ] ||
    fail "status.peers identity: $(jp $NS ca '{.status.peers}')"
  CCMD=$(jp $NS ca '{.status.peers.registerCommand}')
  echo "  registerCommand: $CCMD"
  [[ "$CCMD" == *" -uri $CA_URI -cluster "* && "$CCMD" != *" -key "* ]] || fail "registerCommand does not identify the client by -uri: $CCMD"
  [[ "$(jp $NS ca '{.status.message}')" == *"-uri $CA_URI"* ]] || fail "status.message: $(jp $NS ca '{.status.message}')"
  [ -z "$(warnings $NS ca)" ] || fail "Warning events before the registration: $(warnings $NS ca)"
  CL_CA=$(pc $NS ca)
  # First a registration with a wrong address (the address of another NAT):
  # the agent knows the client now but refuses its connections (403
  # forbidden_source). `bannin rejected` counts them as they come, within a
  # second (it used to lag a minute), and the object still awaits its
  # registration.
  CA_NAME=$(sed -E 's/.* -name ([^ ]+) .*/\1/' <<<"$CCMD")
  docker exec e2e-awg sh -c "${CCMD% -source *} -source 192.0.2.1/32 -config /etc/bannin/config.yaml" >/dev/null
  # rejected_conns: the refused connections of the client by `bannin rejected -json`.
  rejected_conns() {
    docker exec e2e-awg bannin rejected -config /etc/bannin/config.yaml -json |
      awk -v c="\"client\": \"$CA_NAME\"" '/"connections":/ {n = $2; sub(",", "", n)} index($0, c) {print n; exit}'
  }
  rejected_listed() { [ -n "$(rejected_conns)" ]; }
  wait_for 30 "bannin rejected lists the refused connections of $CA_NAME" rejected_listed
  REJ0=$(rejected_conns)
  rejected_grew() { [ "$(rejected_conns)" -gt "$REJ0" ]; }
  wait_for 15 "bannin rejected: the connections of $CA_NAME grow within 15 s (from $REJ0)" rejected_grew
  # The person registers late: the object has waited REGISTER_AFTER seconds
  # (a backoff would have grown to minutes by then); the controller asks a
  # refusing agent every 10 s, so the slot follows the registration within
  # 20 s.
  left=$((REGISTER_AFTER - (SECONDS - CA_T0)))
  if [ "$left" -gt 0 ]; then
    echo "  waiting ${left}s more before the registration (the object waits ${REGISTER_AFTER}s in all)"
    sleep "$left"
  fi
  [ "$(ready_reason $NS ca)" = AwaitingRegistration ] || fail "$NS/ca before the late registration: $(ready_reason $NS ca)"
  # The whole wait (an attempt every 10 s, the agent closing each one) is
  # the registration awaited, never an unreachable agent.
  [ -z "$(warnings $NS ca)" ] || fail "Warning events while waiting ${REGISTER_AFTER}s for the registration: $(warnings $NS ca)"
  # As printed, on the VPN server, with -update (the client file of the
  # wrong address is there); the common allowed_sources admit the cluster's
  # address here, so -source is left out.
  docker exec e2e-awg sh -c "${CCMD% -source *} -update -config /etc/bannin/config.yaml"
  CA_REG=$SECONDS
  slots_are() { [ "$(slots "$1")" = "$2" ]; }
  # The agent applies the file at once (the command tells it); the
  # controller asks a refusing agent every 10 s.
  wait_for 12 "$CL_CA: the slot within 12 s of a registration made after $((CA_REG - CA_T0))s of waiting" slots_are "$CL_CA" 1
  # From the registration to ok, every second: never critical (the tunnels
  # are starting), and no outage in the controller's log (the wait for the
  # registration does not count towards alert.hold).
  seen=""
  until verdict_is $NS ca 1/1; do
    v=$(jp $NS ca '{.status.verdict}/{.status.reason}')
    [[ " $seen " == *" $v "* ]] || seen="$seen $v"
    [[ "$v" != critical/* ]] || fail "$NS/ca: verdict $v between the registration and ok (seen:$seen)"
    [ $((SECONDS - CA_REG)) -lt 240 ] || fail "$NS/ca: not ok 240 s after the registration (seen:$seen)"
    sleep 1
  done
  echo "  ok: $NS/ca ok $((SECONDS - CA_REG))s after the registration, never critical (seen:${seen:- nothing else})"
  for p in $(K -n $NS get pods -o name | grep '/ca-controller-'); do
    if K -n $NS logs "$p" --all-containers 2>/dev/null | grep '"msg":"outage' | head -3 | grep .; then
      fail "$NS/ca: the controller logged an outage around the registration"
    fi
  done
  wait_ok $NS ca 1/1
  OLD_PIN=$(jp $NS ca '{.status.peers.clientKeyFingerprint}')
  log "the client certificate reissued with a new key: $NS/ca stays ok, no new registration"
  issue_client 2
  K -n $NS create secret tls ca-client --cert="$CADIR/c2.crt" --key="$CADIR/c2.key" --dry-run=client -o yaml | K apply -f - >/dev/null
  pin_changed() { local p; p=$(jp $NS ca '{.status.peers.clientKeyFingerprint}'); [ -n "$p" ] && [ "$p" != "$OLD_PIN" ]; }
  wait_for 300 "$NS/ca: the controller presents the reissued certificate" pin_changed
  sleep 30 # a few reconciliations with the new certificate (peers.interval 10s)
  verdict_is $NS ca 1/1 || fail "$NS/ca after the reissue: $(jp $NS ca '{.status.verdict} {.status.reason} {.status.message}')"
  [ -z "$(warnings $NS ca)" ] || fail "Warning events: $(warnings $NS ca)"
  [ "$(jp $NS ca '{.status.peers.registerCommand}')" = "${CCMD}" ] || fail "registerCommand changed with the key: $(jp $NS ca '{.status.peers.registerCommand}')"
  K -n $NS delete egress ca --timeout=120s
  [ "$(slots "$CL_CA")" = 0 ] || fail "$CL_CA: slots left after deletion"
  K -n $NS delete secret ca-client >/dev/null
  docker exec e2e-awg rm -f "/etc/bannin/clients.d/$CL_CA.yaml"
  agent_client_ca "" # back to pinned
fi

if has firststart; then
  # Round 3 of 1.9.0-rc.4: an ordinary first start of an object with two
  # instances whose controller key is not registered when it is created
  # (pinned). From the creation on, polled every second: the verdict is
  # never critical, the object gets no Warning event, and the controller
  # logs no outage; after the registration (made after FIRSTSTART_WAIT s)
  # the object becomes ok 2/2 and the second slot comes within 15 s of the
  # first (a new instance gets its slot in the next poll cycle, not at the
  # next full reconciliation 30 s later).
  log "an ordinary first start: $NS/fs (2 instances), its key registered only after ${FIRSTSTART_WAIT}s"
  egress_yaml $NS fs fixed 2 | K apply -f -
  FS_T0=$SECONDS
  FS_SEEN=""
  # fs_check: one look at the object: the verdict and reason recorded, a
  # critical verdict or a Warning event fails the run.
  fs_check() {
    local v
    v=$(jp $NS fs '{.status.verdict}/{.status.reason}' 2>/dev/null || true)
    [[ " $FS_SEEN " == *" $v "* ]] || FS_SEEN="$FS_SEEN $v"
    [[ "$v" != critical/* ]] || fail "$NS/fs: verdict $v $((SECONDS - FS_T0))s after the creation (seen:$FS_SEEN)"
    [ -z "$(warnings $NS fs)" ] || fail "$NS/fs: Warning events $((SECONDS - FS_T0))s after the creation: $(warnings $NS fs) (seen:$FS_SEEN)"
  }
  until reason_now $NS fs AwaitingRegistration; do
    fs_check
    [ $((SECONDS - FS_T0)) -lt 240 ] || fail "$NS/fs: not AwaitingRegistration 240 s after the creation (seen:$FS_SEEN)"
    sleep 1
  done
  while [ $((SECONDS - FS_T0)) -lt "$FIRSTSTART_WAIT" ]; do
    fs_check
    sleep 1
  done
  fs_check
  FCMD=$(jp $NS fs '{.status.peers.registerCommand}')
  [[ "$FCMD" == "bannin client add "*" -key "* ]] || fail "$NS/fs: registerCommand $FCMD"
  FS_PIN_OLD=$(jp $NS fs '{.status.peers.clientKeyFingerprint}')
  CL_FS=$(pc $NS fs)
  FS_NAME=$(sed -E 's/.* -name ([^ ]+) .*/\1/' <<<"$FCMD")
  # As printed, on the VPN server; the common allowed_sources admit the
  # cluster's address here, so -source is left out.
  docker exec e2e-awg sh -c "${FCMD% -source *} -config /etc/bannin/config.yaml" >/dev/null
  FS_REG=$SECONDS
  FS_FIRST="" FS_SECOND=""
  until verdict_is $NS fs 2/2; do
    fs_check
    n=$(slots "$CL_FS")
    if [ -z "$FS_FIRST" ] && [ "$n" -ge 1 ]; then FS_FIRST=$SECONDS; fi
    if [ -z "$FS_SECOND" ] && [ "$n" -ge 2 ]; then FS_SECOND=$SECONDS; fi
    [ $((SECONDS - FS_REG)) -lt 240 ] || fail "$NS/fs: not ok 240 s after the registration (seen:$FS_SEEN)"
    sleep 1
  done
  fs_check
  n=$(slots "$CL_FS")
  [ "$n" = 2 ] || fail "$CL_FS: $n slots at ok, expected 2"
  FS_FIRST=${FS_FIRST:-$SECONDS} FS_SECOND=${FS_SECOND:-$SECONDS}
  echo "  ok: $NS/fs ok 2/2 $((SECONDS - FS_REG))s after the registration; slots at +$((FS_FIRST - FS_REG))s and +$((FS_SECOND - FS_REG))s; never critical, no Warning (seen:$FS_SEEN)"
  [ $((FS_SECOND - FS_FIRST)) -le 15 ] || fail "$NS/fs: the second slot $((FS_SECOND - FS_FIRST))s after the first (at most 15 s)"
  for p in $(K -n $NS get pods -o name | grep '/fs-controller-'); do
    if K -n $NS logs "$p" --all-containers 2>/dev/null | grep '"msg":"outage' | head -3 | grep .; then
      fail "$NS/fs: the controller logged an outage during the first start"
    fi
  done
  K -n $NS delete egress fs --timeout=120s
  [ "$(slots "$CL_FS")" = 0 ] || fail "$CL_FS: slots left after deletion"
  docker exec e2e-awg rm -f "/etc/bannin/clients.d/$FS_NAME.yaml"

  # Round 4 of 1.9.0-rc.5: the same object deleted and applied again at
  # once, while the previous object's pods are still terminating and its
  # RoleBinding and Secrets are not collected yet. The new object showed
  # critical NoHealthyTunnels -> NoInstances -> NoInstancesReachable for
  # ~14 s and a Warning OwnedByOther for the previous object's RoleBinding.
  # Polled every second from the creation to ok 2/2: never critical, never
  # ok before its own registration (the previous object's state), never the
  # previous object's key, no Warning event of the new object (by its UID).
  log "the same object re-created at once: $NS/fs deleted and applied again while its pods terminate"
  egress_yaml $NS fs fixed 2 | K apply -f -
  FS_T0=$SECONDS
  FS_SEEN=""
  FS_REG2=""
  FS_UID=$(K -n $NS get egress fs -o jsonpath='{.metadata.uid}')
  echo "  pods of the previous object still there: $(K -n $NS get pods -o name | grep -c '/fs-' || true)"
  fs_recheck() {
    local v pin cmd w
    v=$(jp $NS fs '{.status.verdict}/{.status.reason}' 2>/dev/null || true)
    [[ " $FS_SEEN " == *" $v "* ]] || FS_SEEN="$FS_SEEN $v"
    [[ "$v" != critical/* ]] || fail "$NS/fs re-created: verdict $v $((SECONDS - FS_T0))s after the creation (seen:$FS_SEEN)"
    [ -n "$FS_REG2" ] || [[ "$v" != ok/* ]] || fail "$NS/fs re-created: ok before its registration, the previous object's state (seen:$FS_SEEN)"
    pin=$(jp $NS fs '{.status.peers.clientKeyFingerprint}' 2>/dev/null || true)
    cmd=$(jp $NS fs '{.status.peers.registerCommand}' 2>/dev/null || true)
    [ "$pin" != "$FS_PIN_OLD" ] || fail "$NS/fs re-created: the previous object's key $pin in status"
    [[ "$cmd" != *"$FS_PIN_OLD"* ]] || fail "$NS/fs re-created: the previous object's key in registerCommand: $cmd"
    w=$(K -n $NS get events --field-selector "involvedObject.uid=$FS_UID,type=Warning" -o jsonpath='{range .items[*]}{.reason}: {.message}{"\n"}{end}')
    [ -z "$w" ] || fail "$NS/fs re-created: Warning events $((SECONDS - FS_T0))s after the creation: $w (seen:$FS_SEEN)"
  }
  until reason_now $NS fs AwaitingRegistration; do
    fs_recheck
    [ $((SECONDS - FS_T0)) -lt 240 ] || fail "$NS/fs re-created: not AwaitingRegistration 240 s after the creation (seen:$FS_SEEN)"
    sleep 1
  done
  fs_recheck
  FCMD=$(jp $NS fs '{.status.peers.registerCommand}')
  CL_FS=$(pc $NS fs)
  FS_NAME=$(sed -E 's/.* -name ([^ ]+) .*/\1/' <<<"$FCMD")
  docker exec e2e-awg sh -c "${FCMD% -source *} -config /etc/bannin/config.yaml" >/dev/null
  FS_REG2=$SECONDS
  until verdict_is $NS fs 2/2; do
    fs_recheck
    [ $((SECONDS - FS_REG2)) -lt 240 ] || fail "$NS/fs re-created: not ok 240 s after the registration (seen:$FS_SEEN)"
    sleep 1
  done
  fs_recheck
  echo "  ok: $NS/fs re-created, ok 2/2 $((SECONDS - FS_REG2))s after its registration; never critical, no Warning, never the previous key (seen:$FS_SEEN)"
  K -n $NS delete egress fs --timeout=120s
  [ "$(slots "$CL_FS")" = 0 ] || fail "$CL_FS: slots left after deletion"
  docker exec e2e-awg rm -f "/etc/bannin/clients.d/$FS_NAME.yaml"
fi

if has addserver; then
  log "a second VPN server added to a healthy object $NS/add"
  docker rm -f e2e-awg2 >/dev/null 2>&1 || true
  docker run -d --name e2e-awg2 --platform linux/amd64 --network "k3d-$CL" --ip "$AWG2_IP" \
    --cap-add NET_ADMIN --device /dev/net/tun --sysctl net.ipv4.ip_forward=1 \
    --entrypoint sh "$AWG_IMAGE" -c 'tail -f /dev/null' >/dev/null
  docker cp "$PEERS" e2e-awg2:/usr/local/bin/bannin
  docker cp hack/e2e/docker-shim.sh e2e-awg2:/usr/local/bin/docker
  docker cp hack/e2e/awg-server.sh e2e-awg2:/usr/local/bin/awg-server
  AGENT2_PIN=$(docker exec e2e-awg2 sh -c 'mkdir -p /etc/bannin/tls && bannin keygen -cert /etc/bannin/tls/agent.crt -key /etc/bannin/tls/agent.key -name e2e-agent-2 -host '"$AWG2_IP"' 2>&1' | grep -o 'sha256:[A-Za-z0-9+/=]*' | head -1)
  [ -n "$AGENT2_PIN" ] || fail "second agent fingerprint not received"
  docker exec e2e-awg2 awg-server "$AWG2_IP" "sha256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=@e2e"
  SERVER2_KEY=$(docker exec e2e-awg2 awg show awg0 public-key)
  egress_yaml $NS add fixed 2 | K apply -f -
  register $NS add
  wait_ok $NS add 2/2
  CL_ADD=$(pc $NS add)
  BEFORE=$(warnings $NS add)
  K -n $NS patch egress add --type json -p '[{"op":"add","path":"/spec/servers/-","value":{"name":"vpn-2","endpoint":"'"$AWG2_IP"':33355","serverPublicKey":"'"$SERVER2_KEY"'","agent":{"url":"https://'"$AWG2_IP"':7443","pins":["'"$AGENT2_PIN"'"]},"title":"e2e-2"}}]'
  wait_for 60 "$NS/add: ServerAdded event" event_seen $NS add ServerAdded
  sleep 30 # vpn-2 awaits its registration at the new agent meanwhile
  verdict_is $NS add 2/2 || fail "$NS/add while vpn-2 awaits its registration: $(jp $NS add '{.status.verdict} {.status.reason} {.status.message}')"
  [ "$(jp $NS add '{.status.servers[?(@.name=="vpn-2")].introducing}')" = true ] || fail "vpn-2 not introducing: $(jp $NS add '{.status.servers}')"
  echo "  vpn-2 awaiting the registration: $(jp $NS add '{.status.peers.unregistered}')"
  docker exec e2e-awg2 awg-server "$AWG2_IP" "$(jp $NS add '{.status.peers.clientKeyFingerprint}')@$CL_ADD"
  vpn2_healthy() { [ "$(jp $NS add '{.status.servers[?(@.name=="vpn-2")].state}')" = healthy ]; }
  wait_for 300 "$NS/add: vpn-2 healthy on every instance" vpn2_healthy
  wait_for 60 "$NS/add: ServerIntroduced event" event_seen $NS add ServerIntroduced
  verdict_is $NS add 2/2 || fail "$NS/add after vpn-2 came up: $(jp $NS add '{.status.verdict} {.status.reason}')"
  [ "$(warnings $NS add)" = "$BEFORE" ] || fail "Warning events while vpn-2 was added: $(warnings $NS add)"
  # Removing the server releases the cluster's slots at its agent (#43):
  # the instances drop vpn-2 when the kubelet refreshes their file (up to
  # ~90 s), the controller then releases the slots; the object stays ok.
  slots2() { slots "$CL_ADD" e2e-awg2; }
  [ "$(slots2)" = 2 ] || fail "$CL_ADD: $(slots2) slots at the second agent before the removal, expected 2"
  log "vpn-2 removed from $NS/add: its slots at the second agent are released"
  K -n $NS patch egress add --type json -p '[{"op":"test","path":"/spec/servers/1/name","value":"vpn-2"},{"op":"remove","path":"/spec/servers/1"}]'
  wait_for 60 "$NS/add: SlotsReleasing event" event_seen $NS add SlotsReleasing
  [ "$(jp $NS add '{.status.peers.leaving[0].server}')" = vpn-2 ] || fail "vpn-2 not in status.peers.leaving: $(jp $NS add '{.status.peers}')"
  # Every check of the wait also looks at the verdict: ok throughout (the
  # wait stops at the first other one, which then fails the step).
  NOT_OK=""
  released2() {
    if ! verdict_is $NS add 2/2; then
      NOT_OK=$(jp $NS add '{.status.verdict} {.status.ready} {.status.reason} {.status.message}')
      return 0
    fi
    [ "$(slots2)" = 0 ] && event_seen $NS add SlotsReleased
  }
  wait_for 240 "$NS/add: the slots of $CL_ADD at the second agent released, SlotsReleased" released2
  [ -z "$NOT_OK" ] || fail "$NS/add not ok while vpn-2 was being removed: $NOT_OK"
  for r in SlotsReleasing SlotsReleased; do
    msg=$(K -n $NS get events --field-selector "involvedObject.kind=Egress,involvedObject.name=add,reason=$r" -o jsonpath='{.items[0].message}')
    [[ "$msg" == *vpn-2* ]] || fail "$r event does not name vpn-2: $msg"
    echo "  $r: $msg"
  done
  [ -z "$(jp $NS add '{.status.peers.leaving}')" ] || fail "vpn-2 still in status.peers.leaving: $(jp $NS add '{.status.peers.leaving}')"
  verdict_is $NS add 2/2 || fail "$NS/add after vpn-2 was removed: $(jp $NS add '{.status.verdict} {.status.reason}')"
  [ "$(warnings $NS add)" = "$BEFORE" ] || fail "Warning events while vpn-2 was removed: $(warnings $NS add)"
  K -n $NS delete egress add --timeout=120s
  docker rm -f e2e-awg2 >/dev/null
fi

if has multi; then
  log "more objects: $NSB/e2e (the same name, daemonset mode) and $NS/e2e2 (the same namespace)"
  egress_yaml $NSB e2e daemonset | K apply -f -
  egress_yaml $NS e2e2 fixed 1 | K apply -f -
  register $NSB e2e
  register $NS e2e2
  CA=$(pc $NS e2e)
  CB=$(pc $NSB e2e)
  CA2=$(pc $NS e2e2)
  [ "$CA" != "$CB" ] && [ "$CA" != "$CA2" ] && [ "$CB" != "$CA2" ] || fail "default peers clusters coincide: $CA $CB $CA2"
  wait_ok $NSB e2e "$NODES/$NODES" 600
  wait_ok $NS e2e2 1/1
  client $NSB
  through $NS e2e2
  through $NSB e2e
  K get egress -A
  echo "  slots: $CA $(slots "$CA"), $CB $(slots "$CB"), $CA2 $(slots "$CA2")"
  [ "$(slots "$CB")" = "$NODES" ] || fail "$CB: $(slots "$CB") slots, expected $NODES (named after the nodes)"
  readers=$(node_readers watari-operator-controller-nodes)
  echo "  node-reader binding: $readers"
  for s in $NS/e2e-controller $NSB/e2e-controller $NS/e2e2-controller; do
    [[ " $readers " == *" $s "* ]] || fail "node-reader binding lacks $s"
  done
  echo "  per-object ServiceAccounts and RoleBindings (owner: their Egress):"
  K get sa,rolebinding -A -l app.kubernetes.io/managed-by=watari-operator -o custom-columns='NS:.metadata.namespace,KIND:.kind,NAME:.metadata.name,OWNER:.metadata.ownerReferences[0].name'
fi

# --- metrics: a plain Prometheus, the dashboard and the alerts ---------------
if has metrics; then
  log "metrics: the chart's ServiceMonitor, PodMonitor, PrometheusRule and dashboard ConfigMap render"
  mon=$(helm template watari charts/watari -n $OPNS --set metrics.serviceMonitor.enabled=true --set metrics.podMonitor.enabled=true \
    --set metrics.prometheusRule.enabled=true --set metrics.grafanaDashboard.enabled=true \
    --show-only templates/monitoring.yaml --show-only templates/prometheusrule.yaml --show-only templates/dashboard.yaml) ||
    fail "helm template of the monitoring objects"
  for kind in ServiceMonitor PodMonitor PrometheusRule ConfigMap; do
    grep -qx "kind: $kind" <<<"$mon" || fail "monitoring: no $kind rendered"
  done
  helm template watari charts/watari -n $OPNS --set metrics.grafanaDashboard.enabled=true --show-only templates/dashboard.yaml |
    K apply --dry-run=server -f - >/dev/null || fail "the dashboard ConfigMap is refused by the API server"
  echo "  ok: ServiceMonitor, PodMonitor, PrometheusRule, the dashboard ConfigMap (accepted by the API server)"
  helm template watari charts/watari -n $OPNS --set metrics.prometheusRule.enabled=true \
    --show-only templates/prometheusrule.yaml > "$WORK/prometheusrule.yaml" || fail "helm template of the PrometheusRule"

  log "metrics: two objects with spec.metrics.enabled in e2e-m"
  MNS=e2e-m
  K create namespace $MNS >/dev/null
  K label namespace $MNS $ALLOW >/dev/null
  { egress_yaml $MNS m1 fixed 2; echo "  metrics: {enabled: true}"; } | K apply -f -
  { egress_yaml $MNS m2 fixed 1; echo "  metrics: {enabled: true}"; } | K apply -f -
  register $MNS m1
  register $MNS m2
  wait_ok $MNS m1 2/2
  wait_ok $MNS m2 1/1

  log "metrics: a plain Prometheus ($PROM_IMAGE) with the scrape configuration of docs/operator.md"
  pull_image PROM_IMAGE
  k3d image import "$PROM_IMAGE" -c "$CL" >/dev/null
  # The documented block, verbatim (promcheck config takes it from the
  # docs), plus a short interval and the chart's alerts as a rules file.
  go run ./hack/e2e/promcheck config -doc docs/operator.md -rules /etc/prometheus/rules/watari-rules.yaml > "$WORK/prometheus.yml" ||
    fail "the scrape configuration of docs/operator.md"
  go run ./hack/e2e/promcheck rules < "$WORK/prometheusrule.yaml" > "$WORK/watari-rules.yaml" || fail "the rules file"
  K create namespace monitoring >/dev/null
  K -n monitoring create configmap prometheus --from-file=prometheus.yml="$WORK/prometheus.yml" >/dev/null
  K -n monitoring create configmap prometheus-rules --from-file=watari-rules.yaml="$WORK/watari-rules.yaml" >/dev/null
  K apply -f - >/dev/null <<YAML
apiVersion: v1
kind: ServiceAccount
metadata: {name: prometheus, namespace: monitoring}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: e2e-prometheus}
rules:
  - {apiGroups: [""], resources: [pods], verbs: [get, list, watch]}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: e2e-prometheus}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: e2e-prometheus}
subjects: [{kind: ServiceAccount, name: prometheus, namespace: monitoring}]
---
apiVersion: v1
kind: Pod
metadata: {name: prometheus, namespace: monitoring, labels: {app.kubernetes.io/name: prometheus}}
spec:
  serviceAccountName: prometheus
  containers:
    - name: prometheus
      image: $PROM_IMAGE
      imagePullPolicy: IfNotPresent
      args: [--config.file=/etc/prometheus/prometheus.yml, --storage.tsdb.path=/prometheus, --storage.tsdb.retention.time=1h]
      ports: [{name: web, containerPort: 9090}]
      volumeMounts:
        - {name: config, mountPath: /etc/prometheus/prometheus.yml, subPath: prometheus.yml}
        - {name: rules, mountPath: /etc/prometheus/rules}
        - {name: data, mountPath: /prometheus}
  volumes:
    - {name: config, configMap: {name: prometheus}}
    - {name: rules, configMap: {name: prometheus-rules}}
    - {name: data, emptyDir: {}}
YAML
  wait_for 180 "Prometheus ready" K -n monitoring wait --for=condition=Ready pod/prometheus --timeout=5s

  log "metrics: traffic through both objects while Prometheus scrapes"
  client $MNS
  # A request every 2 s through each proxy for about 4 minutes (the rates,
  # the connection statistics and the histograms need traffic); the
  # requests run inside the client pod, in the background.
  traffic=()
  for o in m1 m2; do
    K -n $MNS exec e2e-client -- sh -c "i=0; while [ \$i -lt 120 ]; do curl -s -m 10 -o /dev/null -x http://$o.$MNS.svc:8888 https://www.gstatic.com/generate_204; i=\$((i+1)); sleep 2; done" >/dev/null 2>&1 &
    traffic+=($!)
  done
  sleep 60
  K -n monitoring port-forward pod/prometheus 19190:9090 >/dev/null 2>&1 & PF=$!
  sleep 3
  # Every dashboard query that must have data has it (the targets of both
  # jobs up, the agent's metrics through the controllers among them); the
  # others and every alert expression run without error; the rules are
  # loaded and healthy.
  go run ./hack/e2e/promcheck check -url http://127.0.0.1:19190 -rules "$WORK/prometheusrule.yaml" -wait 5m ||
    { kill $PF "${traffic[@]}" 2>/dev/null; fail "metrics: the dashboard or the alerts"; }
  kill $PF "${traffic[@]}" 2>/dev/null || true

  log "metrics: cleanup"
  K delete namespace monitoring --wait=false >/dev/null
  K delete clusterrolebinding,clusterrole e2e-prometheus >/dev/null
  K -n $MNS delete egress m1 m2 --wait=false >/dev/null
  wait_for 300 "$MNS objects deleted" gone -n $MNS get egress m1
  wait_for 120 "$MNS/m2 deleted" gone -n $MNS get egress m2
  K delete namespace $MNS --wait=false >/dev/null
fi

# copies_images: the images of the e2e instances (one line per pod).
copies_images() { K -n $NS get pods -l app.kubernetes.io/name=watari,app.kubernetes.io/instance=e2e -o jsonpath='{range .items[*]}{.spec.containers[0].image}{"\n"}{end}'; }
phase_is() { [ "$(jp $NS e2e '{.status.rollout.phase}')" = "$1" ]; }
phase_not() { ! phase_is "$1"; }
rollout_done() { [ "$(jp $NS e2e '{.status.rollout.phase}{.status.verdict}')" = doneok ] && ! copies_images | grep -qv -- "${TAG1}-b"; }

if has rollout; then
  log "rollout: spec.image.tag ${TAG1}-b; canary, promotion gate"
  failed_mounts $NS > "$WORK/failedmount-rollout.txt"
  ro_since=$(date -u +%Y-%m-%dT%H:%M:%S)
  phase_sampler "$WORK/phases-rollout.txt" $NS/e2e & ro_phases=$!
  K -n $NS patch egress e2e --type merge -p "{\"spec\":{\"image\":{\"tag\":\"${TAG1}-b\"}}}"
  wait_for 300 "canary verified, rollout awaiting promotion" phase_is waiting_promotion
  n_new=$(copies_images | grep -c -- "${TAG1}-b" || true)
  [ "$n_new" = 1 ] || fail "$n_new instances on the new version before promotion (expected exactly the canary)"
  echo "  on the new version: 1 of $(copies_images | wc -l | tr -d ' '); hint: $(jp $NS e2e '{.status.rollout.hint}')"
  jp $NS e2e '{.status.rollout.hint}' | grep -q -- "-n $NS " || fail "status.rollout.hint without the object namespace"
  log "promotion: kubectl annotate egress e2e $GROUP/promote=${TAG1}-b"
  K -n $NS annotate egress e2e "$GROUP/promote=${TAG1}-b" --overwrite
  # The controller watches its ConfigMap through the API: the promotion is
  # acted on within seconds, not when the kubelet refreshes the mounted file.
  wait_for 20 "promotion acted on within 20 s (phase no longer waiting_promotion)" phase_not waiting_promotion
  wait_for 300 "rollout done, all instances on ${TAG1}-b" rollout_done
  phase_stop "$WORK/phases-rollout.txt" "$ro_phases"
  copies_images
  PHASES_PENDING=1 phases_check "$WORK/phases-rollout.txt" rollout $NS/e2e
  ctl_rollout_logs $NS e2e "$ro_since" rollout
  no_new_failed_mounts $NS "$WORK/failedmount-rollout.txt" rollout
fi

ds_ready() { [ "$(K -n $NS get ds e2e-node -o jsonpath='{.status.numberReady}' 2>/dev/null)" = "$NODES" ] && [ "$(K -n $NS get sts e2e -o jsonpath='{.spec.replicas}')" = 0 ] && verdict_is $NS e2e "$NODES/$NODES"; }
fixed_again() { gone -n $NS get ds e2e-node && verdict_is $NS e2e 2/2; }
slots_are() { [ "$(slots "$1")" = "$2" ]; }

if has daemonset; then
  log "daemonset mode: one instance per node (the controller runs the DaemonSet), then back to fixed"
  failed_mounts $NS > "$WORK/failedmount-daemonset.txt"
  CA=$(pc $NS e2e)
  K -n $NS patch egress e2e --type merge -p '{"spec":{"copies":{"mode":"daemonset"}}}'
  wait_for 600 "DaemonSet e2e-node: $NODES instances, StatefulSet 0, verdict ok" ds_ready
  K -n $NS get ds e2e-node -o jsonpath='  DaemonSet owner: {.metadata.ownerReferences[0].kind}/{.metadata.ownerReferences[0].name}{"\n"}'
  wait_for 120 "slots of $CA named after the nodes ($NODES)" slots_are "$CA" "$NODES"
  if has multi; then
    CB=$(pc $NSB e2e)
    [ "$(slots "$CB")" = "$NODES" ] || fail "$CB lost slots while $NS/e2e ran a DaemonSet on the same nodes"
    echo "  two daemonset objects at once: $CA/<node> and $CB/<node>, $NODES each"
    verdict_is $NSB e2e "$NODES/$NODES" || fail "$NSB/e2e not ok"
  fi

  # #58, #66, #90, #94: a rollout of the daemonset object loses no request
  # of a client that keeps its tunnel (curl reuses one connection through
  # the proxy, as an HTTP client's pool does), and no replaced instance cuts
  # such a tunnel at the shutdown deadline: it closes it between two
  # requests, or holds the client's next request after a whole response and
  # closes the tunnel without passing it on (curl sends it again on a new
  # connection). The clients:
  #   - a request a second to a public endpoint that answers at once,
  #     HTTP/2 inside TLS (answers every response with a PING
  #     acknowledgement, #66) and HTTP/1.1 keep-alive (#58);
  #   - a request a second to an endpoint that answers in 1.1–1.9 s, HTTP/2:
  #     the next request is due when the answer comes, so a request is in
  #     flight all the time (#90, as measured in production);
  #   - long polls, one after another (held 5 s by the server, which pings
  #     the HTTP/2 connection meanwhile), HTTP/1.1 and HTTP/2 (#94), and
  #     held 8 s over HTTP/1.1, a third of the instances' 25 s (#117: the
  #     poll in flight gets its answer, the next one is held and sent again);
  #   - POSTs of 256 KiB and 1 KiB in turn, a second apart, HTTP/2 (#90).
  # The endpoints are hack/e2e/slowserver in the VPN server's container,
  # reached through the tunnels at $AWG_IP:443 (spec.proxy.allowedDestinations).
  cur=$(jp $NS e2e '{.spec.image.tag}')
  if [ "$cur" = "${TAG1}-b" ]; then ds_to=$TAG1; else ds_to=${TAG1}-b; fi
  log "daemonset rollout to $ds_to with clients that keep their tunnels (#58, #66, #90, #94)"
  client $NS
  docker cp "$WORK/slowserver" e2e-awg:/usr/local/bin/slowserver
  docker exec e2e-awg sh -c 'pkill -x slowserver; true'
  docker exec -d e2e-awg slowserver -addr :443 -log /var/log/slowserver.log
  K -n $NS patch egress e2e --type merge -p "{\"spec\":{\"proxy\":{\"allowedDestinations\":[\"$AWG_IP/32\"]}}}"
  # Through every instance (its pod address: through the Service a request
  # may reach one that has not reloaded the destination yet, 403).
  slow_reached() {
    local ip
    for ip in $(K -n $NS get pods -l app.kubernetes.io/name=watari,app.kubernetes.io/instance=e2e -o jsonpath='{.items[*].status.podIP}'); do
      [ "$(K -n $NS exec e2e-client -- curl -sk -m 10 -o /dev/null -w '%{http_code}' -x "http://$ip:8888" "https://$AWG_IP/poll?hold=0.01" 2>/dev/null)" = 200 ] || return 1
    done
  }
  wait_for 120 "the slow endpoint answers through every instance (they reloaded allowedDestinations)" slow_reached
  # Every request is capped (--max-time): a request that hangs is a failure
  # line (000 … Operation timed out), not a silent stop of the client. Each
  # line: code, new connections, time, the request number (about the second
  # since the start), the error. The lines go to stderr (%{stderr}), which is
  # not buffered: curl's stdout into a pipe is (1 KiB in the curl image), and
  # the lines still in the buffer were lost when the client was stopped at
  # the end, so a short rollout looked like a client that had stopped after
  # its first request. The instances' logs of the whole rollout
  # (the replaced pods' logs are gone with them) and the clients' lines are
  # kept for diag (ds-*.txt, ds-instances.log).
  K -n $NS logs -f -l app.kubernetes.io/name=watari,app.kubernetes.io/instance=e2e --prefix --timestamps \
    --max-log-requests 20 > "$WORK/ds-instances.log" 2>&1 &
  ds_logs_pid=$!
  # pooled <name> <curl options and URL>...: a client keeping its tunnel in
  # e2e-client, its lines in $WORK/ds-<name>.txt, its pid in /tmp/<name>.pid.
  DS_CLIENTS=()
  DS_PIDS=()
  pooled() {
    local name=$1; shift
    K -n $NS exec e2e-client -- sh -c 'pid=$1 proxy=$2; shift 2; curl -sS -x "$proxy" --max-time 30 -o /dev/null \
      -w "%{stderr}%{http_code} %{num_connects} %{time_total}s %{url.query} %{errormsg}\n" "$@" 2>&1 & echo $! > "$pid"; wait' \
      pool "/tmp/$name.pid" "http://e2e.$NS.svc:8888" "$@" > "$WORK/ds-$name.txt" 2>&1 &
    DS_CLIENTS+=("$name")
    DS_PIDS+=($!)
  }
  # The POSTs: a curl config of 256 KiB and 1 KiB bodies in turn (one
  # connection, a second apart).
  K -n $NS exec e2e-client -- sh -c 'head -c 262144 /dev/zero > /tmp/big; head -c 1024 /dev/zero > /tmp/small; : > /tmp/upload.cfg
    i=1; while [ $i -le 600 ]; do
      [ $i -gt 1 ] && echo next >> /tmp/upload.cfg
      f=big; [ $((i % 2)) = 0 ] && f=small
      printf "url = \"https://%s/upload?n=%d\"\ndata-binary = \"@/tmp/%s\"\nhttp2\ninsecure\nproxy = \"%s\"\nmax-time = 30\noutput = /dev/null\nwrite-out = \"%%{stderr}%%{http_code} %%{num_connects} %%{time_total}s %%{url.query} %%{errormsg}\\\\n\"\n" "$1" $i $f "$2" >> /tmp/upload.cfg
      i=$((i + 1))
    done' cfg "$AWG_IP" "http://e2e.$NS.svc:8888"
  pooled pool --http2 --rate 1/s "https://www.gstatic.com/generate_204?n=[1-1800]"
  pooled pool-h1 --http1.1 --rate 1/s "https://www.gstatic.com/generate_204?n=[1-1800]"
  pooled slow --http2 -k --rate 1/s "https://$AWG_IP/slow?n=[1-1800]"
  pooled poll-h1 --http1.1 -k "https://$AWG_IP/poll?hold=5&n=[1-400]"
  pooled poll-h2 --http2 -k "https://$AWG_IP/poll?hold=5&n=[1-400]"
  pooled poll8-h1 --http1.1 -k "https://$AWG_IP/poll?hold=8&n=[1-300]"
  pooled upload --rate 1/s -K /tmp/upload.cfg
  pooled_answered() {
    local c
    for c in "${DS_CLIENTS[@]}"; do grep -q '^20[04] ' "$WORK/ds-$c.txt" || return 1; done
  }
  wait_for 60 "the pooled clients answered" pooled_answered
  ds_rolled() { [ "$(jp $NS e2e '{.status.rollout.phase}{.status.verdict}')" = doneok ] && ! copies_images | grep -qvx -- "$IMG:$1" && ds_ready; }
  ds_since=$(date -u +%Y-%m-%dT%H:%M:%S)
  phase_sampler "$WORK/phases-daemonset.txt" $NS/e2e & ds_phases=$!
  K -n $NS patch egress e2e --type merge -p "{\"spec\":{\"image\":{\"tag\":\"$ds_to\"}}}"
  wait_for 600 "daemonset canary verified, rollout awaiting promotion" phase_is waiting_promotion
  K -n $NS annotate egress e2e "$GROUP/promote=$ds_to" --overwrite
  wait_for 900 "daemonset rollout done, every instance on $ds_to" ds_rolled "$ds_to"
  phase_stop "$WORK/phases-daemonset.txt" "$ds_phases"
  K -n $NS exec e2e-client -- sh -c 'for c in "$@"; do kill "$(cat /tmp/$c.pid)"; done' kill "${DS_CLIENTS[@]}" >/dev/null 2>&1 || true
  wait "${DS_PIDS[@]}" 2>/dev/null || true
  kill "$ds_logs_pid" 2>/dev/null || true
  wait "$ds_logs_pid" 2>/dev/null || true
  # Every request of every client must succeed. curl, like most HTTP stacks,
  # sends again a request that finds its reused connection closed before any
  # response byte; a client without that retry gets an error there (docs).
  for c in "${DS_CLIENTS[@]}"; do
    f=$WORK/ds-$c.txt
    n=$(grep -c '^[0-9][0-9][0-9] ' "$f" || true)
    conns=$(awk '$1 ~ /^[0-9][0-9][0-9]$/ {c += $2} END {print c + 0}' "$f")
    bad=$(grep -v '^20[04] ' "$f" | head -20 || true)
    echo "  pooled client $c: $n requests over $conns connections during the rollout"
    [ -z "$bad" ] || fail "requests of the client $c keeping its tunnel failed during the daemonset rollout:
$bad"
    # The least a client that ran through the whole rollout makes: 20, but
    # poll8-h1 asks once per 8 s hold, so about 17 in the rollout's
    # 135-145 s (144 s / 8 s = 18, less the reconnects): 12 leaves a margin
    # and still fails a client that stopped half-way.
    min=20
    [ "$c" = poll8-h1 ] && min=12
    [ "$n" -ge "$min" ] || fail "only $n requests of the pooled client $c (at least $min): it did not run through the rollout"
  done
  # How the replaced instances let the clients' tunnels go: between two
  # requests (idle after a response, or at the client's next request), or
  # cut at the shutdown deadline, possibly in the middle of a request.
  # Before #66 the HTTP/2 client's tunnel was always cut there, before #90 and
  # #94 the tunnels of the clients that always have a request in flight; now
  # no tunnel of these clients may be.
  idle=$(grep 'tunnels idle after a response closed' "$WORK/ds-instances.log" | sed -nE 's/.*"tunnels":([0-9]+).*/\1/p' | awk '{s += $1} END {print s + 0}')
  atnext=$(grep 'tunnels idle after a response closed' "$WORK/ds-instances.log" | sed -nE 's/.*"at_next_request":([0-9]+).*/\1/p' | awk '{s += $1} END {print s + 0}')
  cut=$(grep 'shutdown deadline expired' "$WORK/ds-instances.log" || true)
  echo "  replaced instances: $idle clients' tunnels closed between two requests, $atnext of them at the client's next request"
  [ -z "$cut" ] || fail "replaced instances cut tunnels at the shutdown deadline (#66, #90, #94):
$cut"
  PHASES_PENDING=1 phases_check "$WORK/phases-daemonset.txt" "daemonset rollout" $NS/e2e
  ctl_rollout_logs $NS e2e "$ds_since" "daemonset rollout"

  K -n $NS patch egress e2e --type merge -p '{"spec":{"copies":{"mode":"fixed"}}}'
  wait_for 600 "back to fixed: StatefulSet 2, DaemonSet deleted, verdict ok" fixed_again
  no_new_failed_mounts $NS "$WORK/failedmount-daemonset.txt" daemonset
fi

if has conflict; then
  # The agent refuses a config with one cluster under two clients, so the
  # second client is allowed only once the object asks for its own cluster.
  # The clashing object asks for the cluster $NS/e2e really holds (its
  # status), whatever the default formula gives.
  CA=$(pc $NS e2e)
  log "peers cluster conflict: e2e-c/clash asks for $CA (the cluster of $NS/e2e) at the same agent"
  mkdir -p "$WORK/clash" && chmod 777 "$WORK/clash"
  docker run --rm -v "$WORK/clash:/out" "$IMG:$TAG1" controller keygen -cert /out/tls.crt -key /out/tls.key -name clash >"$WORK/clash/keygen.txt"
  CLASH_PIN=$(grep -o 'sha256:[A-Za-z0-9+/=]*' "$WORK/clash/keygen.txt" | head -1)
  K -n e2e-c create secret tls clash-client --cert="$WORK/clash/tls.crt" --key="$WORK/clash/tls.key" >/dev/null
  before=$(slots "$CA")
  [ "$before" -gt 0 ] || fail "$CA: no slots before the conflict"
  egress_yaml e2e-c clash fixed 2 "cluster: $CA, clientSecretName: clash-client" | K apply -f -
  wait_for 60 "e2e-c/clash: Reconciled=False PeersClusterConflict" reason_is e2e-c clash PeersClusterConflict
  clash_msg=$(K -n e2e-c get egress clash -o jsonpath='{.status.conditions[?(@.type=="Reconciled")].message}')
  echo "  message: $clash_msg"
  [[ "$clash_msg" == *"$CA"* && "$clash_msg" == *"$NS/e2e"* ]] || fail "the conflict message names neither the cluster $CA nor $NS/e2e"
  [ "$(pc $NS e2e)" = "$CA" ] || fail "$NS/e2e lost its cluster $CA"
  K -n e2e-c get events --field-selector reason=PeersClusterConflict -o custom-columns=REASON:.reason,OBJECT:.involvedObject.name --no-headers | head -2
  sleep 40 # several slot reconciliations of the first object
  for o in deploy/clash-controller sts/clash sa/clash-controller; do
    gone -n e2e-c get $o || fail "e2e-c: $o created despite the conflict"
  done
  # The ConfigMap names carry the operator's configuration generation: by label.
  [ -z "$(K -n e2e-c get cm -l app.kubernetes.io/instance=clash -o name)" ] || fail "e2e-c: a ConfigMap created despite the conflict"
  after=$(slots "$CA")
  [ "$after" = "$before" ] && verdict_is $NS e2e 2/2 || fail "$NS/e2e affected by the conflicting object: slots $before -> $after"
  echo "  nothing of e2e-c/clash applied; $NS/e2e keeps its $after slots, verdict ok"
  log "conflict fixed: e2e-c/clash gets its own cluster"
  agent_allow "$CLASH_PIN" e2e-c-clash
  K -n e2e-c patch egress clash --type merge -p '{"spec":{"peers":{"cluster":"e2e-c-clash"}}}'
  wait_ok e2e-c clash 2/2
  [ "$(slots "$CA")" = "$before" ] || fail "$NS/e2e slots changed"
  K -n e2e-c delete egress clash --wait=false
  wait_for 300 "e2e-c/clash deleted, its slots released" sh -c "! kubectl --context k3d-$CL -n e2e-c get egress clash >/dev/null 2>&1"
  [ "$(slots e2e-c-clash)" = 0 ] || fail "e2e-c-clash: slots left"
  [ "$(slots "$CA")" = "$before" ] || fail "$NS/e2e lost slots when e2e-c/clash was deleted"
  K delete namespace e2e-c --wait=false >/dev/null
fi

# can <expected yes|no> <verb> <resource>[/<name>] [args...] as the subject in
# $AS (a subresource is --subresource=..., "resource/x" is a resource name).
can() {
  local want=$1; shift
  local got
  got=$(K auth can-i --as="$AS" "$@" 2>/dev/null || true)
  printf '    %-3s %s\n' "$got" "$*"
  [ "$got" = "$want" ] || fail "can-i $* as $AS: $got, expected $want"
}
# denied <description> <kubectl args...>: the request (server dry run) is rejected.
denied() {
  local what=$1; shift
  local out
  if out=$(K "$@" --as="$op_sa" --dry-run=server -o name 2>&1); then fail "accepted: $what"; fi
  local by
  by=$(grep -oE "ValidatingAdmissionPolicy '[^']*'" <<<"$out" | head -1 || true)
  [ -n "$by" ] || by=$(grep -oE "attempting to grant RBAC permissions not currently held|forbidden" <<<"$out" | head -1 || true)
  printf '    denied: %s (%s)\n' "$what" "$by"
}

if has security; then
  log "permissions of the operator ($op_sa), watch.mode all"
  AS=$op_sa
  can yes create deployments -n $NS
  can yes create deployments -n kube-system
  can yes create secrets -n kube-system
  can no get secrets -n $NS
  can no list secrets -A
  can no create pods -n $NS
  can no create pods --subresource=exec -n $NS
  can no get pods -n $NS
  can no delete deployments -n $NS
  can no delete statefulsets -n $NS
  can no update statefulsets -n $NS # server-side apply (patch) only
  can no update roles -n $NS
  can no create roles -n $NS
  can no update rolebindings -n $NS
  can no delete rolebindings -n $NS
  can no create clusterrolebindings
  can no create clusterroles
  can yes update clusterrolebindings/watari-operator-controller-nodes
  can no update clusterrolebindings/cluster-admin
  can yes bind clusterroles/watari-operator-controller
  can no bind clusterroles/admin
  can no bind clusterroles/cluster-admin
  can no escalate clusterroles
  can no create serviceaccounts --subresource=token -n $NS
  can no impersonate serviceaccounts
  can no get nodes
  can yes get namespaces/kube-system # the cluster identifier of the default peers cluster
  can no get namespaces/$NS
  can no list namespaces
  can no update namespaces/kube-system
  can no create namespaces
  can no delete namespaces
  log "permissions of a controller (e2e-controller in $NS)"
  AS=system:serviceaccount:$NS:e2e-controller
  can yes update daemonsets -n $NS
  can yes update statefulsets --subresource=scale -n $NS
  can no update daemonsets -n $NSB
  can no update statefulsets --subresource=scale -n kube-system
  can yes list nodes
  can no get secrets -n $NS
  can no get configmaps -n $NS
  can yes watch configmaps -n $NS # its own configuration, watched by name
  can no watch configmaps -n $NSB
  can no update configmaps -n $NS
  can no create pods -n $NS
  can yes watari-controller egresses.$GROUP -n $NS # the marker the admission policies recognize a controller by
  can no delete namespaces
  # The DaemonSet policy applies to the controller (recognized by its name
  # <object>-controller and the marker): a DaemonSet that is not a watari
  # instance set is refused.
  cat > "$WORK/ds.yaml" <<YAML
apiVersion: apps/v1
kind: DaemonSet
metadata: {name: foreign, namespace: $NS}
spec:
  selector: {matchLabels: {app: foreign}}
  template:
    metadata: {labels: {app: foreign}}
    spec: {containers: [{name: c, image: busybox}]}
YAML
  if out=$(K create -f "$WORK/ds.yaml" --as="$AS" --dry-run=server -o name 2>&1); then fail "the controller may create a foreign DaemonSet"; fi
  grep -q "ValidatingAdmissionPolicy" <<<"$out" || fail "a foreign DaemonSet of the controller refused, but not by the policy: $out"
  echo "    denied: a foreign DaemonSet created by the controller (ValidatingAdmissionPolicy)"
  log "admission policies: what the operator's RBAC allows but the policy does not"
  denied "Deployment without the operator label and Egress owner" -n $NS create deployment x --image=busybox
  denied "Secret without the operator label and owner" -n $NS create secret generic x --from-literal=a=b
  denied "RoleBinding of the default ServiceAccount to the controller role" -n $NS create rolebinding x-controller --clusterrole=watari-operator-controller --serviceaccount=$NS:default
  denied "RoleBinding to admin (RBAC escalation check)" -n $NS create rolebinding x --clusterrole=admin --serviceaccount=$NS:default
  denied "deleting kube-dns" -n kube-system delete service kube-dns
  K -n $NS create service clusterip foreign --tcp=80 >/dev/null
  denied "deleting a Service of $NS not owned by the operator" -n $NS delete service foreign
  uid=$(K -n $NS get egress e2e -o jsonpath='{.metadata.uid}')
  # A change is checked against the object before it too: one patch that
  # adds the label and an Egress owner to a foreign object (and changes the
  # rest of it) is refused, and the object stays as it was. Not a dry run:
  # the object itself is checked afterwards.
  K -n $NS create configmap foreign --from-literal=a=b >/dev/null
  takeover=$(printf '{"metadata":{"labels":{"app.kubernetes.io/managed-by":"watari-operator"},"ownerReferences":[{"apiVersion":"%s/v1alpha1","kind":"Egress","name":"e2e","uid":"%s","controller":true}]},"data":{"a":"taken"}}' "$GROUP" "$uid")
  if out=$(K -n $NS patch configmap foreign --as="$op_sa" --type=merge -p "$takeover" 2>&1); then fail "the operator took over a foreign ConfigMap with one patch (label and Egress owner added)"; fi
  grep -q "ValidatingAdmissionPolicy 'watari-operator-operator-objects'" <<<"$out" || fail "the takeover of a foreign ConfigMap refused, but not by the operator-objects policy: $out"
  grep -q "already have its Egress owner" <<<"$out" || fail "the takeover of a foreign ConfigMap refused, but not by the rule on the object before the change: $out"
  got=$(K -n $NS get configmap foreign -o jsonpath='{.data.a}|{.metadata.labels}|{.metadata.ownerReferences}')
  [ "$got" = "b||" ] || fail "the foreign ConfigMap changed although the patch was refused: $got"
  echo "    denied: a patch adding the label and an Egress owner to a foreign ConfigMap (ValidatingAdmissionPolicy 'watari-operator-operator-objects'); the ConfigMap is unchanged"
  K -n $NS delete configmap foreign >/dev/null
  cat > "$WORK/priv.yaml" <<YAML
apiVersion: apps/v1
kind: Deployment
metadata:
  name: priv
  namespace: $NS
  labels: {app.kubernetes.io/managed-by: watari-operator, $GROUP/egress: e2e}
  ownerReferences: [{apiVersion: $GROUP/v1alpha1, kind: Egress, name: e2e, uid: "$uid", controller: true}]
spec:
  selector: {matchLabels: {app: priv}}
  template:
    metadata: {labels: {app: priv}}
    spec:
      serviceAccountName: e2e-controller
      hostNetwork: true
      containers: [{name: c, image: busybox, securityContext: {privileged: true}}]
YAML
  denied "Deployment with the label and owner but hostNetwork and a privileged container" create -f "$WORK/priv.yaml"
  sed -e 's/      hostNetwork: true//' -e 's/, securityContext: {privileged: true}//' -e 's/e2e-controller/default/' "$WORK/priv.yaml" > "$WORK/priv2.yaml"
  denied "Deployment under a ServiceAccount other than its controller's" create -f "$WORK/priv2.yaml"
  # The same Deployment, valid in every other respect: only the namespace rules can refuse it.
  svc_in() { sed -e "s/      serviceAccountName: default/      serviceAccountName: e2e-controller/" -e "s/  namespace: $NS/  namespace: $1/" "$WORK/priv2.yaml"; }
  svc_in kube-system > "$WORK/ks.yaml"; svc_in default > "$WORK/def.yaml"
  denied "otherwise valid Deployment in kube-system (admissionPolicy.deniedNamespaces)" create -f "$WORK/ks.yaml"
  denied "otherwise valid Deployment in an unlabelled namespace (admissionPolicy.namespaceLabel)" create -f "$WORK/def.yaml"
  svc_in $NS > "$WORK/ok.yaml"
  K create -f "$WORK/ok.yaml" --as="$op_sa" --dry-run=server -o name >/dev/null || fail "the same Deployment in $NS is refused (the policies are too strict)"
  echo "    accepted: the same Deployment in $NS (labelled namespace with an Egress owner)"
  cat > "$WORK/token.yaml" <<YAML
apiVersion: v1
kind: Secret
type: kubernetes.io/service-account-token
metadata:
  name: token
  namespace: $NS
  labels: {app.kubernetes.io/managed-by: watari-operator}
  annotations: {kubernetes.io/service-account.name: default}
  ownerReferences: [{apiVersion: $GROUP/v1alpha1, kind: Egress, name: e2e, uid: "$uid", controller: true}]
YAML
  denied "Secret of type service-account-token with the label and owner" create -f "$WORK/token.yaml"
  # The CRD rule on the name: a Service named after the object must be valid.
  if out=$(egress_yaml $NS a.b fixed 1 | K apply --dry-run=server -f - 2>&1); then fail "an Egress named a.b accepted"; fi
  grep -q "DNS-1035" <<<"$out" || fail "an Egress named a.b refused, but not by the name rule: $out"
  echo "    denied: an Egress named a.b (CRD rule: DNS-1035 label)"
fi

if has delete; then
  log "deleting $NS/e2e2: the finalizer releases the slots, the garbage collector removes the objects, the node-reader entry goes"
  CA=$(pc $NS e2e)
  CB=$(pc $NSB e2e)
  CA2=$(pc $NS e2e2) # read before the object goes
  before=$(slots "$CA2") || fail "the slots of $CA2 at the agent: bannin list failed"
  echo "  slots of $CA2 before deletion: $before"
  # Released slots are checked only where there were some.
  [ "$before" -ge 1 ] || fail "$CA2 holds no slot at the agent before deletion: nothing to release"
  K -n $NS delete egress e2e2 --wait=false
  wait_for 300 "Egress object deleted (finalizer removed)" gone -n $NS get egress e2e2
  [ "$(slots "$CA2")" = 0 ] || fail "slots left at the agent"
  echo "  slots of $CA2 after deletion: 0; other clusters: $CA $(slots "$CA"), $CB $(slots "$CB")"
  wait_for 180 "all e2e2 objects removed (with its ServiceAccount and RoleBinding)" sh -c "[ -z \"\$(kubectl --context k3d-$CL -n $NS get sts,ds,deploy,svc,cm,pdb,netpol,secret,sa,rolebinding -l app.kubernetes.io/instance=e2e2 -o name)\" ]"
  wait_for 30 "node-reader binding without $NS/e2e2-controller" sh -c "! kubectl --context k3d-$CL get clusterrolebinding watari-operator-controller-nodes -o jsonpath='{.subjects[*].name}' | grep -qw e2e2-controller"
  K -n $NS get events --field-selector involvedObject.kind=Egress,involvedObject.name=e2e2 -o custom-columns=REASON:.reason,MESSAGE:.message | tail -4

  # An object the agent never let in (its key is not registered there): it
  # holds no slots, so its deletion does not wait for spec.deletion.timeout.
  log "deleting $NS/unreg, never registered at the agent: gone within 30 s"
  egress_yaml $NS unreg fixed 1 | K apply -f -
  unregistered() { [ "$(jp $NS unreg '{.status.peers.unregistered[0]}')" = vpn-1 ]; }
  wait_for 240 "$NS/unreg: the agent refuses it (status.peers.unregistered)" unregistered
  K -n $NS delete egress unreg --wait=false
  wait_for 30 "$NS/unreg deleted within 30 s" gone -n $NS get egress unreg
  K -n $NS get events --field-selector involvedObject.kind=Egress,involvedObject.name=unreg,reason=SlotsReleased -o custom-columns=MESSAGE:.message --no-headers | tail -1
fi

if has nsdelete; then
  log "deleting namespace $NSB with an Egress inside: the namespace goes away, no finalizer hangs"
  CB=$(pc $NSB e2e) # read before the namespace goes
  t0=$SECONDS
  K delete namespace $NSB --wait=false >/dev/null
  wait_for 240 "namespace $NSB deleted" gone get namespace $NSB
  echo "  namespace gone after $((SECONDS - t0))s; slots of $CB at the agent: $(slots "$CB") (released, or left to the agent lease)"
  K -n $OPNS logs -l app.kubernetes.io/name=watari-operator --tail=400 2>/dev/null | grep "\"egress\":\"$NSB/e2e\"" | grep '"msg":"event"' | sed -E 's/.*"reason":"([A-Za-z]+)".*/    event: \1/' | sort -u
  wait_for 30 "node-reader binding without $NSB" sh -c "! kubectl --context k3d-$CL get clusterrolebinding watari-operator-controller-nodes -o jsonpath='{.subjects[*].namespace}' | grep -qw $NSB"
fi

if has modes; then
  log "watch modes: remove the all-namespaces release (the CRD and the objects stay)"
  for o in $(K get egress -A -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}{" "}{end}'); do
    K -n "${o%/*}" delete egress "${o#*/}" --wait=false
  done
  wait_for 300 "no Egress objects left" sh -c "[ -z \"\$(kubectl --context k3d-$CL get egress -A -o name)\" ]"
  helm --kube-context "k3d-$CL" uninstall watari -n $OPNS --wait >/dev/null
  K get crd "egresses.$GROUP" >/dev/null || fail "the CRD was deleted with the release"
  echo "  release removed, CRD kept (crds.keep)"
  K create namespace e2e-x >/dev/null
  untouched() { [ -z "$(K -n e2e-x get egress e2e -o jsonpath='{.status.verdict}{.metadata.finalizers}')" ]; }

  log "watch.mode own: release eown in e2e-own"
  K create namespace e2e-own >/dev/null
  helm_new install eown charts/watari -n e2e-own --set watch.mode=own --set crds.enabled=false --wait --timeout 3m >/dev/null
  egress_yaml e2e-own e2e fixed 1 | K apply -f -
  egress_yaml e2e-x e2e fixed 1 | K apply -f -
  register e2e-own e2e
  wait_ok e2e-own e2e 1/1
  client e2e-own
  through e2e-own e2e
  untouched || fail "e2e-x/e2e handled by an operator that watches only e2e-own"
  echo "  e2e-x/e2e (not watched): no status, no finalizer"
  AS=system:serviceaccount:e2e-own:eown-watari-operator
  can yes create deployments -n e2e-own
  can no create deployments -n e2e-x
  can no list egresses.$GROUP -A
  can no bind clusterroles/eown-watari-operator-controller
  can yes update clusterrolebindings/eown-watari-operator-controller-nodes
  # own mode with controllerNodeAccess (the default): the small ClusterRole
  # also lets the operator read the cluster identifier, so the default is
  # the same kind of value as in watch.mode all
  can yes get namespaces/kube-system
  can no get namespaces/e2e-x
  can no list namespaces
  KUBE_ID=$(K get namespace kube-system -o jsonpath='{.metadata.uid}' | cut -c1-6)
  [ "$(pc e2e-own e2e)" = "e2e-own-e2e-$KUBE_ID" ] || fail "watch.mode own: default peers cluster $(pc e2e-own e2e), expected e2e-own-e2e-$KUBE_ID"
  K -n e2e-own delete egress e2e --wait=false
  wait_for 300 "e2e-own/e2e deleted" gone -n e2e-own get egress e2e
  helm --kube-context "k3d-$CL" uninstall eown -n e2e-own --wait >/dev/null

  log "watch.mode list: release elist in $OPNS watching e2e-l1, e2e-l2"
  K create namespace e2e-l1 >/dev/null
  K create namespace e2e-l2 >/dev/null
  helm_new install elist charts/watari -n $OPNS --set watch.mode=list --set 'watch.namespaces={e2e-l1,e2e-l2}' --set crds.enabled=false --wait --timeout 3m >/dev/null
  egress_yaml e2e-l2 e2e fixed 1 | K apply -f -
  register e2e-l2 e2e
  wait_ok e2e-l2 e2e 1/1
  client e2e-l2
  through e2e-l2 e2e
  untouched || fail "e2e-x/e2e handled by an operator that watches e2e-l1,e2e-l2"
  echo "  e2e-x/e2e (not in the list): no status, no finalizer"
  K -n e2e-l2 get rolebinding e2e-controller -o jsonpath='  controller RoleBinding: {.roleRef.kind}/{.roleRef.name}{"\n"}'
  AS=system:serviceaccount:$OPNS:elist-watari-operator
  can yes create deployments -n e2e-l1
  can yes create deployments -n e2e-l2
  can no create deployments -n e2e-x
  can no create deployments -n $OPNS
  can yes bind roles/elist-watari-operator-controller -n e2e-l2
  can no bind clusterroles/elist-watari-operator-controller
  can yes get namespaces/kube-system
  can no list namespaces
  K -n e2e-l2 delete egress e2e --wait=false
  wait_for 300 "e2e-l2/e2e deleted" gone -n e2e-l2 get egress e2e
  helm --kube-context "k3d-$CL" uninstall elist -n $OPNS --wait >/dev/null
  K -n e2e-x delete egress e2e --wait=false
  wait_for 60 "e2e-x/e2e (never handled) deleted at once" gone -n e2e-x get egress e2e
fi

if [ "${#SKIPPED[@]}" -gt 0 ]; then
  # A skipped step is not a pass: said last, where a reader of the run looks.
  echo
  echo "!!! SKIPPED: ${SKIPPED[*]} (see the SKIPPED line above; E2E_REQUIRE_UPGRADE=1 makes a skipped upgrade a failure)"
  log "done: all steps ($STEPS) passed except the skipped: ${SKIPPED[*]}"
else
  log "done: all steps ($STEPS) passed"
fi
