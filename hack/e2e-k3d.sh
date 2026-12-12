#!/usr/bin/env bash
# e2e-k3d.sh: end-to-end run of the operator on a CLEAN k3d cluster, with no
# external service other than the internet for probes. The layout is the
# default one: the operator in its own namespace (watari-system), the Egress
# objects in other namespaces.
#
#   1. a k3d cluster (server + 3 agent nodes; k3s enforces NetworkPolicy); the
#      watari image is built locally;
#   2. helm install of the chart into watari-system (with the optional
#      ValidatingAdmissionPolicies, so every step runs under them);
#   3. the VPN server is an amneziavpn/amneziawg-go container in the cluster
#      network (awg0 interface with obfuscation, NAT) with a real bannin agent
#      inside it (pinned mode: keys pinned on both sides);
#   steps (E2E_STEPS, all by default):
#   managed   - an Egress in e2e-a (fixed, 2 instances, keySource: managed, the
#               default peers cluster, which ends with the identifier of this
#               Kubernetes cluster): objects, slots, HTTPS through the
#               proxy, the controller NetworkPolicy (the operator from another
#               namespace gets in, other pods do not);
#   limits    - an Egress in e2e-a registered with `bannin client add
#               -max-slots 1` (the count), the count raised to 2: within 60 s
#               the object says AgentSlotLimit with the -update command in
#               status.peers.refused; the command run at the agent -> 2/2;
#   ca        - an Egress in e2e-a with a client certificate from a CA (a
#               throw-away CA made with openssl, URI SAN), the agent in mixed
#               mode with that CA: before the registration the object says
#               AwaitingRegistration (no Warning event), registerCommand
#               identifies it by -uri (not -key) and works as printed; the
#               certificate reissued with a new key: the object stays ok;
#   addserver - a second VPN server (a second container) added to a healthy
#               Egress: awaiting its registration, then registered; no
#               Warning event, one ServerAdded and one ServerIntroduced;
#   multi     - a second Egress with the same name in e2e-b (daemonset mode) and
#               a second one in e2e-a: independent objects, kubectl get egress
#               -A, the node-reader binding lists every controller;
#   rollout   - canary, awaiting promotion, promote annotation, the rest;
#   daemonset - switch to daemonset and back (two daemonset objects at once:
#               slot names differ only by the peers cluster);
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
#   E2E_CLUSTER (watari-e2e), E2E_SUBNET (172.28.0.0/16), E2E_K3S_IMAGE,
#   E2E_AWG_IMAGE (mirror.gcr.io/amneziavpn/amneziawg-go:latest),
#   E2E_GO_IMAGE (golang:1.27.5-alpine for building the image),
#   E2E_BANNIN_BIN: a ready bannin agent binary for linux/amd64 (otherwise it is
#     built from bannin/ of this tree),
#   E2E_KEEP=1: keep the cluster at the end; E2E_STEPS: which steps.
set -euo pipefail
cd "$(dirname "$0")/.."
CL=${E2E_CLUSTER:-watari-e2e}
SUBNET=${E2E_SUBNET:-172.28.0.0/16}
AWG_IP=${E2E_AWG_IP:-${SUBNET%.*.*}.0.200}
AWG2_IP=${SUBNET%.*.*}.0.201 # the second VPN server (addserver)
K3S_IMAGE=${E2E_K3S_IMAGE:-rancher/k3s:v1.36.6-k3s1}
AWG_IMAGE=${E2E_AWG_IMAGE:-mirror.gcr.io/amneziavpn/amneziawg-go:latest}
GO_IMAGE=${E2E_GO_IMAGE:-golang:1.27.5-alpine}
CURL_IMAGE=${E2E_CURL_IMAGE:-curlimages/curl:8.11.1}
STEPS=${E2E_STEPS:-install managed limits ca addserver multi rollout daemonset conflict security delete nsdelete modes}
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
wait_for() {
  local t=$1 what=$2; shift 2
  local end=$((SECONDS + t))
  until "$@" >/dev/null 2>&1; do
    [ $SECONDS -lt $end ] || fail "timed out after ${t}s: $what"
    sleep 3
  done
  echo "  ok: $what ($((t - end + SECONDS))s)"
}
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
TAG1=e2e-$(git rev-parse --short HEAD 2>/dev/null || echo dev)
IMG=watari.local/watari
sed -e '/^# syntax=/d' -e "s#^FROM \\(--platform=[^ ]* \\)\\{0,1\\}golang:[^ ]* AS build#FROM \\1$GO_IMAGE AS build#" deploy/Dockerfile > "$WORK/Dockerfile"
docker build -q --build-arg VERSION="$TAG1" -f "$WORK/Dockerfile" -t "$IMG:$TAG1" . >/dev/null
docker tag "$IMG:$TAG1" "$IMG:${TAG1}-b" # a "new version" for the rollout: same code, another tag
IMAGES=("$IMG:$TAG1" "$IMG:${TAG1}-b")

log "bannin agent"
PEERS=${E2E_BANNIN_BIN:-}
if [ -z "$PEERS" ]; then
  PEERS=$WORK/bannin
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$PEERS" ./bannin/cmd/bannin
fi

log "k3d cluster $CL"
k3d cluster delete "$CL" >/dev/null 2>&1 || true
k3d cluster create "$CL" --image "$K3S_IMAGE" --agents 3 --no-lb --subnet "$SUBNET" \
  --k3s-arg '--disable=traefik@server:0' --kubeconfig-update-default=false --kubeconfig-switch-context=false --wait >/dev/null
k3d kubeconfig get "$CL" > "$KUBECONFIG"
CL_UP=1 # from here on a failure collects diagnostics (diag)
docker image inspect "$CURL_IMAGE" >/dev/null 2>&1 || docker pull -q "$CURL_IMAGE" >/dev/null
k3d image import "${IMAGES[@]}" "$CURL_IMAGE" -c "$CL" >/dev/null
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
# slots <cluster>: slots of a cluster at the agent.
slots() { docker exec e2e-awg bannin list -config /etc/bannin/config.yaml -no-live 2>/dev/null | awk 'NR>1{print $1}' | grep -c "^$1/" || true; }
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
register() {
  wait_for 240 "$1/$2: controller client fingerprint and peers cluster in status" fingerprint_known "$1" "$2"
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

if has install; then
  log "helm install into $OPNS (watch.mode all, the admission policies on)"
  # The operator may act only in namespaces labelled $ALLOW (admissionPolicy.namespaceLabel).
  helm_new install watari charts/watari -n $OPNS --create-namespace --set admissionPolicy.enabled=true \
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
  K -n $NS get events --field-selector involvedObject.name=lim,reason=AgentSlotLimit -o name | grep -q . || fail "no AgentSlotLimit event"
  docker exec e2e-awg sh -c "$LCMD -config /etc/bannin/config.yaml"
  wait_ok $NS lim 2/2
  [ -z "$(jp $NS lim '{.status.peers.refused}')" ] || fail "status.peers.refused not empty after -update"
  [ "$(slots "$CL_LIM")" = 2 ] || fail "$CL_LIM: $(slots "$CL_LIM") slots, expected 2"
  K -n $NS delete egress lim --timeout=120s
  [ "$(slots "$CL_LIM")" = 0 ] || fail "$CL_LIM: slots left after deletion"
  docker exec e2e-awg rm -f /etc/bannin/clients.d/lim.yaml
fi

# warnings <ns> <name>: the Warning events of an object, "reason count" per line.
warnings() { K -n "$1" get events --field-selector "involvedObject.name=$2,type=Warning" -o jsonpath='{range .items[*]}{.reason} {.count}{"\n"}{end}'; }
ready_reason() { K -n "$1" get egress "$2" -o jsonpath='{.status.conditions[?(@.type=="Ready")].reason}'; }
reason_now() { [ "$(ready_reason "$1" "$2")" = "$3" ]; }
event_seen() { K -n "$1" get events --field-selector "involvedObject.name=$2,reason=$3" -o name | grep -q .; }

if has ca; then
  log "client certificate from a CA: $NS/ca registered by -uri, the agent pinned by fingerprint (mixed mode)"
  CADIR=$WORK/ca
  CA_URI=spiffe://example.com/ns/$NS/watari-ca
  mkdir -p "$CADIR"
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout "$CADIR/ca.key" -out "$CADIR/ca.crt" \
    -days 2 -subj "/CN=e2e throw-away CA" -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign" 2>/dev/null ||
    fail "openssl: the CA"
  printf 'subjectAltName=URI:%s\nextendedKeyUsage=clientAuth\nkeyUsage=critical,digitalSignature\n' "$CA_URI" > "$CADIR/ext"
  # issue_client <n>: a client certificate of the CA with the URI SAN and a new key (as a daily reissue).
  issue_client() {
    openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout "$CADIR/c$1.key" -out "$CADIR/c$1.csr" -subj "/CN=watari-ca" 2>/dev/null &&
      openssl x509 -req -in "$CADIR/c$1.csr" -CA "$CADIR/ca.crt" -CAkey "$CADIR/ca.key" -CAcreateserial -days 1 \
        -extfile "$CADIR/ext" -out "$CADIR/c$1.crt" 2>/dev/null || fail "openssl: client certificate $1"
  }
  issue_client 1
  docker cp "$CADIR/ca.crt" e2e-awg:/etc/bannin/tls/client-ca.crt
  docker exec e2e-awg awg-server "$AWG_IP" "${CLIENTS[@]}" # mixed mode with the client CA
  K -n $NS create secret tls ca-client --cert="$CADIR/c1.crt" --key="$CADIR/c1.key" >/dev/null
  egress_yaml $NS ca fixed 1 "clientSecretName: ca-client" | K apply -f -
  wait_for 240 "$NS/ca: Ready reason AwaitingRegistration" reason_now $NS ca AwaitingRegistration
  [ "$(jp $NS ca '{.status.peers.clientIdentityKind} {.status.peers.clientIdentity}')" = "uri $CA_URI" ] ||
    fail "status.peers identity: $(jp $NS ca '{.status.peers}')"
  CCMD=$(jp $NS ca '{.status.peers.registerCommand}')
  echo "  registerCommand: $CCMD"
  [[ "$CCMD" == *" -uri $CA_URI -cluster "* && "$CCMD" != *" -key "* ]] || fail "registerCommand does not identify the client by -uri: $CCMD"
  [[ "$(jp $NS ca '{.status.message}')" == *"-uri $CA_URI"* ]] || fail "status.message: $(jp $NS ca '{.status.message}')"
  [ -z "$(warnings $NS ca)" ] || fail "Warning events before the registration: $(warnings $NS ca)"
  # As printed, on the VPN server; the common allowed_sources admit the
  # cluster's address here, so -source is left out.
  docker exec e2e-awg sh -c "${CCMD% -source *} -config /etc/bannin/config.yaml"
  wait_ok $NS ca 1/1
  CL_CA=$(pc $NS ca)
  [ "$(slots "$CL_CA")" = 1 ] || fail "$CL_CA: $(slots "$CL_CA") slots, expected 1"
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
  docker exec e2e-awg rm -f "/etc/bannin/clients.d/$CL_CA.yaml" /etc/bannin/tls/client-ca.crt
  docker exec e2e-awg awg-server "$AWG_IP" "${CLIENTS[@]}" # back to pinned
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

# copies_images: the images of the e2e instances (one line per pod).
copies_images() { K -n $NS get pods -l app.kubernetes.io/name=watari,app.kubernetes.io/instance=e2e -o jsonpath='{range .items[*]}{.spec.containers[0].image}{"\n"}{end}'; }
phase_is() { [ "$(jp $NS e2e '{.status.rollout.phase}')" = "$1" ]; }
phase_not() { ! phase_is "$1"; }
rollout_done() { [ "$(jp $NS e2e '{.status.rollout.phase}{.status.verdict}')" = doneok ] && ! copies_images | grep -qv -- "${TAG1}-b"; }

if has rollout; then
  log "rollout: spec.image.tag ${TAG1}-b; canary, promotion gate"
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
  copies_images
fi

ds_ready() { [ "$(K -n $NS get ds e2e-node -o jsonpath='{.status.numberReady}' 2>/dev/null)" = "$NODES" ] && [ "$(K -n $NS get sts e2e -o jsonpath='{.spec.replicas}')" = 0 ] && verdict_is $NS e2e "$NODES/$NODES"; }
fixed_again() { gone -n $NS get ds e2e-node && verdict_is $NS e2e 2/2; }
slots_are() { [ "$(slots "$1")" = "$2" ]; }

if has daemonset; then
  log "daemonset mode: one instance per node (the controller runs the DaemonSet), then back to fixed"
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
  K -n $NS patch egress e2e --type merge -p '{"spec":{"copies":{"mode":"fixed"}}}'
  wait_for 600 "back to fixed: StatefulSet 2, DaemonSet deleted, verdict ok" fixed_again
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
  before=$(slots "$CA2")
  echo "  slots of $CA2 before deletion: $before"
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

log "done: all steps ($STEPS) passed"
