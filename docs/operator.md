# watari operator

Russian version: [operator.ru.md](operator.ru.md)

The operator is installed into any cluster with a single `helm install` and
manages objects of its own type `Egress` (group `watari.ifzenelse.space`, version
`v1alpha1`): for each object it creates the proxy instances, the controller
and everything around them, and keeps them in line with `spec`. There are no
mandatory external dependencies: no GitOps, no secret store, no cert-manager,
no Ingress, no Redis, no Telegram — all of these are optional integrations.

Contents: [Architecture](#architecture) · [Quick start](#quick-start) ·
[Layout and watch modes](#layout-and-watch-modes) ·
[Egress reference](#egress-reference) · [Web UI](#web-ui) · [Helm chart](#helm-chart)
([Signatures and mirrors](#verifying-signatures-air-gapped-install) · [Upgrade](#upgrade) ·
[Uninstall](#uninstall) · [GitOps](#gitops)) ·
[Permissions and threat model](#permissions-and-threat-model) · [Operations](#operations) ·
[Design decisions](#design-decisions) · [Languages](#languages) ·
[End-to-end run](#end-to-end-run-k3d) · [Limitations](#limitations)

## Architecture

```
 kubectl apply ── Egress (any namespace) ──► operator (own namespace watari-system:
                                             Deployment, 2 replicas, leader via Lease)
                              │ server-side apply, ownerReferences, finalizer
                              ▼ everything below is created in the namespace of the Egress
   ┌──────── ConfigMap <name>-config-<gen> ───► proxy instances: StatefulSet <name>
   │                                              (or DaemonSet <name>-node — managed by the controller)
   │                                              HTTP :8888, SOCKS5 :1080, in-process AmneziaWG tunnels
   ├──────── Service <name>, <name>-headless, PDB <name>, NetworkPolicy <name>-clients
   │
   └──────── ConfigMap <name>-controller-config-<gen> ► controller: Deployment <name>-controller
                                                  (same image, `watari controller`)
                                                  instance count, DaemonSet, rollout,
                                                  slots on VPN servers, verdict, /status, web UI
                                                          │ mTLS
                                                          ▼
                                                 bannin agent on each VPN server
 operator ◄── controller GET /status ── status of the Egress object (verdict, instances, rollout, conditions)
```

- **Operator** — thin: builds objects from `spec` and applies them
  (server-side apply, field manager `watari-operator`), writes `status`,
  releases slots on deletion. It does not read Secrets. It lives in its own
  namespace (by default `watari-system`) and manages Egress objects in any
  namespace, the way CloudNativePG does: everything an object needs is
  created next to it ([Layout and watch modes](#layout-and-watch-modes)).
- **Controller** — the same code as in a file-based installation (`watari
  controller`, `docs/reference.md`): polling instances, instance count and
  fixed/daemonset mode, rollout with a canary and gates, managed connections
  at bannin agents, verdict, `/status`, `/check`, web UI. The operator writes
  its configuration into a ConfigMap, and the controller applies a change
  within seconds (it watches that ConfigMap through the API; see "How soon
  a change of the object applies" in [Operations](#operations)). Each object gets its own controller (its own pods): objects are
  independent, and a failure of one does not affect the others.
- **Instances** — proxies with in-process AmneziaWG tunnels (no tun, no
  privileges, no root); see `docs/reference.md`.
- **bannin agent** on a VPN server creates instance slots at the controller's
  request (the tunnel key is born in the instance and never leaves it).

Object names for an `Egress` named `X`:

| Object | Name | Managed by |
|---|---|---|
| Instance StatefulSet | `X` | operator (template), controller (`spec.replicas` via `scale`) |
| Instance DaemonSet (daemonset mode) | `X-node` | controller (inherits the owner from the StatefulSet) |
| Instance / controller ConfigMap | `X-config-<gen>` / `X-controller-config-<gen>` | operator; `<gen>` is the configuration generation of the operator build ([Upgrades and version skew](#upgrades-and-version-skew)) |
| Proxy Service / headless instance Service | `X` / `X-headless` | operator |
| Controller Deployment, its Service, headless Service | `X-controller`, `X-controller`, `X-controller-headless` | operator |
| Web UI Service | `X-controller-ui` | operator (with `spec.ui.enabled`) |
| Instance / controller PDB | `X` / `X-controller` | operator |
| Instance / controller NetworkPolicy | `X-clients` / `X-controller` | operator (by default) |
| Secret with the peers client key pair | `X-peers-client` | created by the operator unless `peers.clientSecretName` is set; if it is deleted, created again within a minute (a new key pair, event `ClientKeyGenerated`) |
| Secret with the web UI session key | `X-controller-ui-session` | created by the operator unless `ui.sessionSecretRef` is set; if it is deleted, created again within a minute |
| Controller ServiceAccount and its RoleBinding to the controller role | `X-controller` | created once by the operator (never changed) |

All of them are in the namespace of the Egress and have `ownerReferences`
pointing to it: delete the object and Kubernetes removes everything. The
only cluster-wide trace of an object is its controller's entry in the
node-reader ClusterRoleBinding of the chart (a subject `<namespace>/X-controller`);
the operator adds it with the object (once that ServiceAccount exists and
belongs to the object: one of another owner gets no node read) and removes
it when the object is gone.
Objects with the same name in different namespaces do not clash. The object
name is at most 40 characters and is a DNS-1035 label: lowercase letters,
digits and `-`, starting with a letter and ending with a letter or digit
(`exit-1`, not `exit.1` or `1exit`), since the names of its Services and
instances are derived from it (CRD rules).

## Quick start

The same path as in [README.md](../README.md#quick-start), with the details.

What it assumes:

- **Kubernetes ≥ 1.30.** The instances use the `preStop` `sleep` hook (on by
  default since 1.30), and the admission policies are
  `ValidatingAdmissionPolicy` `v1`. Helm ≥ 3.8 (OCI registries).
- **A CNI that enforces NetworkPolicy.** The operator creates the policies
  either way; with a CNI that ignores them the proxy and the service ports
  are open to every pod of the cluster.
- **Nodes for the instances.** Instances run one per node (a required
  anti-affinity) and only on nodes without a `NoSchedule` taint, so a
  cluster holds as many instances as it has such nodes: on a one-node
  cluster `spec.copies.count: 2` stays one short in READY with a capacity
  warning. Control-plane nodes are left out only by their taint: where they
  carry none (k3s and k3d servers, a one-node kind or minikube) they count
  as ordinary nodes. `examples/minimal.yaml` asks for one instance.
- **Network.** The nodes reach the VPN endpoint over UDP; the controller
  pods reach the agent over TCP (`agent.url`, HTTPS); the operator pods reach
  the controller pods of every watched namespace on TCP 9090 (the status).
- **A VPN server** on which the AmneziaVPN app has set up AmneziaWG, with
  the bannin agent installed
  ([bannin/README.md](../bannin/README.md#quick-start-pinned-keys-no-ca):
  `install.sh`, `bannin keygen`, the config, `systemctl enable --now bannin`;
  the agent starts without any client, the cluster is registered in step 4).
  The agent is part of this repository (`bannin/`) and is released together
  with the operator.

```sh
# 1. On the VPN server, after the agent quick start (steps 1–6, no clients yet):
#    `bannin egress` prints the server's entry of spec.servers (the AmneziaWG
#    address host:port, its public key, the agent URL and fingerprint).

# 2. Operator in its own namespace (the CRD is installed by the same chart);
#    it watches Egress objects in all namespaces
helm install watari oci://ghcr.io/ifzenelse-team/charts/watari --version <version> -n watari-system --create-namespace
# or from a checkout, where the chart has the placeholder image repository
# registry.example.com/watari, so the image is named explicitly:
#   helm install watari charts/watari -n watari-system --create-namespace \
#     --set image.repository=ghcr.io/ifzenelse-team/watari --set image.tag=v<version>

# 3. Object in the namespace where the egress should live (here: watari):
#    a header followed by the lines of `bannin egress` (examples/minimal.yaml
#    is the same object with comments)
kubectl create namespace watari
cat > egress.yaml <<'EOF'
apiVersion: watari.ifzenelse.space/v1alpha1
kind: Egress
metadata:
  name: watari
  namespace: watari
spec:
  copies:
    count: 1
  servers:
EOF
ssh root@vpn1.example.com bannin egress >> egress.yaml   # or: cat >> egress.yaml, paste the lines, Ctrl-D
kubectl -n watari apply -f egress.yaml

# 4. Register the cluster at the agent: the status has the ready command with the
#    controller's client fingerprint (the operator created the key pair) and the slot
#    cluster (spec.peers.cluster; by default the operator makes it up)
#    (`egress` is the short name, fine for reading; commands that change or delete
#    use the full egresses.watari.ifzenelse.space, see "Operations")
kubectl -n watari get egress watari -o jsonpath='{.status.peers.registerCommand}{"\n"}'
# bannin client add -name watari-watari-3fa9c1 -key sha256:… -cluster watari-watari-3fa9c1 -max-slots 4 -source <address>
#    (the end, 3fa9c1 here, identifies your Kubernetes cluster: yours is different)
#    run it on the VPN server (as root) with <address> replaced by the address the
#    cluster connects from (the controller cannot know it), for example:
#      bannin client add -name watari-watari-3fa9c1 -key sha256:… -cluster watari-watari-3fa9c1 -max-slots 4 -source 198.51.100.7/32
#    until then the object says AwaitingRegistration (Ready False, not Degraded, a Normal
#    event), with this command; `bannin rejected` on the server lists the address it refused

# 5. Done when the verdict is ok (usually well under a minute after step 4: the controller
#    asks a refusing agent every 10 s, the instance gets its slot within seconds):
kubectl get egress -A
# NAMESPACE   NAME     VERDICT   READY   VERSION   ROLLOUT   REASON       AGE
# watari      watari   ok        1/1     v1.8.0    done      AllHealthy   2m

# 6. Use it from a pod of the same namespace (other namespaces: spec.proxy.networkPolicy.from)
#    (the retries: with some CNIs, k3s/k3d with kube-router among them, the connections
#    of a new pod in its first seconds are refused or dropped until the NetworkPolicy
#    controller has learned the pod's address)
kubectl -n watari run curl --rm -it --restart=Never --image=curlimages/curl -- \
  curl -sS --connect-timeout 3 --retry 5 --retry-delay 1 --retry-all-errors -x http://watari:8888 https://www.cloudflare.com/cdn-cgi/trace
# from a pod of your own:
#   curl -x http://watari.watari.svc:8888 https://example.com/
#   curl --socks5-hostname watari.watari.svc:1080 https://example.com/

# 7. After any upgrade of the chart the instances wait for promotion (Operations, "Instance rollout"):
kubectl -n watari annotate egresses.watari.ifzenelse.space watari watari.ifzenelse.space/promote=v<new version> --overwrite
```

The full state is available from the controller (`docs/reference.md`, "The
`GET /status` contract"): `kubectl -n watari port-forward svc/watari-controller 9090`,
then `http://127.0.0.1:9090/` (table) or `/status` (JSON). The controller's
service port is closed to everything except its replicas and the operator
pods (NetworkPolicy): use `port-forward`, not a pod.

**Step 4 with a join token.** Instead of carrying the fingerprint to the
server, the server administrator can issue a one-time join token and the
cluster registers itself (`bannin/README.md`, "Registering a cluster with a
join token"):

```sh
# on the VPN server (as root): the cluster from status.peers.cluster (step 4: yours ends differently),
# the address the cluster connects from
bannin token create -cluster watari-watari-3fa9c1 -max-slots 4 -source 198.51.100.7/32
# bnj_5d0c2a9e41b7f3a8.Qm9…          (shown once)

# in the cluster: the token as a Secret, and a reference to it in the object
kubectl -n watari create secret generic vpn-1-join --from-literal=token='bnj_5d0c2a9e41b7f3a8.Qm9…'
kubectl -n watari patch egresses.watari.ifzenelse.space watari --type=json -p \
  '[{"op":"add","path":"/spec/servers/0/agent/joinTokenSecretRef","value":{"name":"vpn-1-join"}}]'

kubectl -n watari get events --field-selector reason=AgentJoined
# … Normal  AgentJoined  watari/watari  server vpn-1: the bannin agent registered this cluster with the join token
```

The reference can be in the manifest from the start, and the Secret may
appear later. A used token does nothing: the Secret can be deleted (the
reference may stay).

## Layout and watch modes

The operator is installed once, into its own namespace (`watari-system` in
the examples), and manages `Egress` objects in other namespaces. For each
object everything is created **in the object's namespace**: instances,
controller, Services, ConfigMaps, Secrets, PDBs, NetworkPolicies, the
controller's ServiceAccount and RoleBinding. Objects in different namespaces
(and several in one namespace) are independent. This is the layout of
CloudNativePG and most operators: the operator's permissions and its
upgrade are separate from the workloads, and the teams that own the
namespaces create the objects.

Which objects the operator sees is the chart value `watch.mode`:

| `watch.mode` | Objects | Operator permissions | Needs at install |
|---|---|---|---|
| `all` (default) | in every namespace | ClusterRole + ClusterRoleBinding | cluster-admin (ClusterRoles, the CRD) |
| `own` | only in the release namespace | Role in the release namespace | rights in that namespace; with `controllerNodeAccess: false`, `crds.enabled: false` and `admissionPolicy.enabled: false` — no cluster-wide objects at all (the default peers cluster then has no cluster identifier: [The peers cluster](#multiple-objects)) |
| `list` | in `watch.namespaces` | Role + RoleBinding in each of them (the chart creates them; the namespaces must exist) | rights in those namespaces (+ cluster rights for the node-reader objects and the CRD, unless turned off) |

In `own` and `list` modes the controller role is also a Role in each
watched namespace, and the operator binds the controllers to it; objects
outside the watched namespaces are not touched (no status, no finalizer).
The operator learns its own namespace from the pod (`POD_NAMESPACE`, the
Downward API): the leader Lease lives there, and the controller
NetworkPolicy of every object admits the operator pods of that namespace
(`namespaceSelector` by `kubernetes.io/metadata.name` and `podSelector`
`app.kubernetes.io/name: watari-operator`), wherever the object is.

Run only one operator per Egress object: two releases whose watched
namespaces overlap would fight over the same objects. Several releases in
`own`/`list` modes with disjoint namespaces are fine (each needs
`crds.enabled: false` except one, and different release names).

## Egress reference

Schema with descriptions: `kubectl explain egress.spec --recursive`. A full
example with all fields: `examples/full.yaml`. Defaults are applied by the
API server (CRD schema) and by the operator, identically.

### spec

| Field | Default | Description |
|---|---|---|
| `image.repository`, `tag`, `digest`, `pullPolicy` | operator image, `IfNotPresent` | instance image; a different version means a rollout (canary, gates). The controller always runs the operator image |
| `imagePullSecrets[]` | — | Secrets for pulling the image (instances and controller) |
| `logLevel` | `info` | `debug`, `info`, `warn`, `error` |
| `language` | the operator's language (chart `lang`) | `en` or `ru`: language of the instance and controller texts (`/status`, `/check`, web UI, notifications); written to `language` in both configs. Requests may ask for another language (`?lang=`, `Accept-Language`) |
| `copies.mode` | `fixed` | `fixed` — `count` instances (StatefulSet); `daemonset` — an instance on every eligible node |
| `copies.count`, `min` | `3`, `1` | number of instances (fixed); lower bound |
| `copies.manage` | `true` | `false` — dry-run mode: the controller only shows the plan |
| `copies.respectCapacity` | `true` | fixed: no more instances than nodes can take (one instance per node) |
| `copies.nodeSelector`, `tolerations`, `priorityClassName`, `podLabels`, `podAnnotations` | — | placement and metadata of instance pods |
| `copies.resources` | 50m/64Mi, memory limit 256Mi | instance container resources |
| `copies.podSecurityContext`, `securityContext` | strict | non-root (65534), seccomp RuntimeDefault, read-only root, no capabilities. A value replaces the default as a whole. The operator does not apply an object (condition `Reconciled`, reason `InvalidSpec`, a Warning event) whose contexts ask for `privileged: true`, `allowPrivilegeEscalation: true`, anything in `capabilities.add`, a `procMount` other than `Default`, the `Unconfined` seccomp or AppArmor profile (also as the annotation `container.apparmor.security.beta.kubernetes.io/*: unconfined` in `copies.podAnnotations`), or `windowsOptions.hostProcess: true` — unless the cluster administrator set the chart value `allowUnsafeSecurityContext: true` ([Who may create and change Egress objects](#who-may-create-and-change-egress-objects)) |
| `copies.terminationGracePeriodSeconds`, `minReadySeconds` | `35`, `60` | |
| `copies.changeInterval`, `switchGrace`, `startGrace`, `maintenanceGrace` | `2m`, `20m`, `3m`, `30m` | planned change time limits (`docs/reference.md`, "Scaling") |
| `servers[]` (required, 1…16, key `name`) | | upstream servers |
| `servers[].name` | | `[a-z0-9-]`, up to 32 |
| `servers[].endpoint` | | `name:port`, `address:port` or just a name |
| `servers[].keySource` | `managed` | `managed` — the key is born in the instance, the controller creates the slot; `file` — file `<instance>.<upstream>.conf` from Secret `tunnels.keysSecretName` |
| `servers[].serverPublicKey` | | pinned server public key; required for `managed` |
| `servers[].agent.url`, `serverName`, `pins[]` | | bannin agent: `https://host:port`; fingerprints of its key (or `peers.caSecretRef`) |
| `servers[].agent.joinTokenSecretRef`: `name`, `key` | `key`: `token` | Secret with a one-time join token of the agent (`bannin token create` on the server). When the agent does not know the controller's key, the controller presents the token once and the agent registers the key by itself. The outcome: `status.servers[].agentJoin` (`joined` / `failed`, with `agentJoinMessage`), events `AgentJoined` (Normal) and `AgentJoinFailed` (Warning), the controller's issue `agent_join_failed`. A refused token is not presented again until the value in the Secret changes; an agent without join tokens (an older version, or `tls.mode: ca`) is said to be so once. The Secret is mounted into the controller pod by the kubelet (optional: it may appear later and be deleted after the registration; a new value reaches the pod within about a minute) — the controller and the operator get no access to Secrets |
| `servers[].title`, `hosting`, `city`, `country` | | human-readable description; `country` is the expected exit country |
| `tunnels.dns` | `1.1.1.1`, `1.0.0.1` | DNS servers on the far side of the tunnels. Empty with managed servers: the built-in pair, written into the instance configuration so that DNS never comes from the parameters delivered to the unauthenticated service port. Empty with key files only: the `DNS` line of the key file |
| `tunnels.dnsFromServer` | `false` | `true` with `tunnels.dns` empty: managed tunnels use the DNS servers the bannin agent reports (`server.dns` of the agent). Only with the NetworkPolicy of the object in force: whoever reaches the instances' service port can then replace the DNS ([threat model](#threat-model-what-a-stolen-token-allows)) |
| `tunnels.mtu`, `endpointResolveInterval` | `0` (from server parameters, or 1280), `5m` | |
| `tunnels.keysSecretName` | | Secret with key files; required if any `keySource: file` |
| `peers.cluster` | `<namespace>-<name>-<id>`, e.g. `watari-watari-3fa9c1` | the cluster part of slot names at the agent (`[a-z0-9-]{1,40}`). The default is made by the operator: `<namespace>-<name>` of the object and a 6-character identifier of this Kubernetes cluster; with the operator option `clusterName` it is `<clusterName>-<namespace>-<name>` instead; a default longer than 40 characters is not shortened: the object is not applied (`InvalidSpec`) until `spec.peers.cluster` is set; a running object keeps the default it holds when the permission to read the identifier changes ([The peers cluster](#multiple-objects), [Several Kubernetes clusters on one VPN server](#several-kubernetes-clusters-on-one-vpn-server)). The value in use is `status.peers.cluster`. Egress objects using the same agent need different values ([Multiple objects](#multiple-objects)). `spec.peers` itself may be omitted: every field has a default |
| `peers.clientSecretName` | — | `kubernetes.io/tls` Secret with the controller's client key pair; empty — the operator creates a self-signed one (`X-peers-client`) |
| `peers.caSecretRef` | — | CA used to verify agents (instead of or together with `pins`) |
| `peers.interval`, `renewInterval`, `orphanAfter`, `activeHandshake`, `pendingGrace`, `requestTimeout`, `label` | `30s`, `1h`, `30m`, `3m`, `2m`, `15s`, — | `interval` is also the first step of the retry backoff after an agent error; its limit (`retry_max` of the controller, 1 min) has no field here — see [Retries after an agent failure](reference.md#retries-after-an-agent-failure) |
| `health.targets[]` | `https://www.cloudflare.com/cdn-cgi/trace`, `https://www.gstatic.com/generate_204` | probe through every tunnel; neutral public addresses in two independent networks |
| `health.expectStatus[]`, `interval`, `timeout`, `fall`, `rise` | any, `15s`, `5s`, `2`, `2` | |
| `exitDetection.enabled`, `url`, `format`, `jsonFields`, `interval` | `true`, Cloudflare trace, `cloudflare-trace`, —, `5m` | exit of every tunnel |
| `proxy.httpPort`, `socks5Port` | `8888`, `1080` | `socks5Port: 0` disables SOCKS5 |
| `proxy.maxConnections`, `connectTimeout`, `idleTimeout` | `1024`, `5s`, `10m` | `idleTimeout` — a tunnelled connection without data, and a keep-alive proxy connection between requests |
| `proxy.maxConnectionsPerClient` | no limit | opt-in: concurrent connections of one client address per instance (IPv6: a /64); over it HTTP 503 / SOCKS5 failure, `result="client_limit"` in `watari_proxy_connections_total`. Recommended: about half of `maxConnections` (`512` with the default), so that one client cannot take the whole instance. Leave it unset when the clients share an address: a NodePort/LoadBalancer Service that hides the client address, or one client pod that legitimately holds most of the connections |
| `proxy.responseHeaderTimeout` | no limit | opt-in: a plain HTTP request (not CONNECT) waits this long for the destination's response headers, then 504. A non-streaming request to an LLM API can wait minutes for its headers, so set it above the slowest such request (for example `10m`), or `60s` when no client makes such requests |
| `proxy.allowedClients[]` | RFC 1918 private networks and `fc00::/7` | second line of defence after the NetworkPolicy. The default covers the pod networks that live in RFC 1918: k3s (`10.42.0.0/16`), kubeadm with Flannel or Calico (`10.244.0.0/16`, `192.168.0.0/16`), Cilium (`10.0.0.0/8`), AKS and most managed clusters. **A cluster whose pods live in the shared address space `100.64.0.0/10`** (EKS with custom networking, some GKE setups) or in another range outside these **must add it**, otherwise its pods are refused (403): see [Clients outside the default networks](#clients-outside-the-default-networks). A list replaces the default as a whole |
| `proxy.connectPorts[]`, `allowedDestinations[]` | `[443, 563]`, — | |
| `proxy.selection` | `round_robin` | or `least_latency` |
| `proxy.service.type`, `annotations`, `labels` | `ClusterIP` | |
| `proxy.networkPolicy.enabled` | `true` | NetworkPolicy for instances and the controller (see "Threat model") |
| `proxy.networkPolicy.from[]` | — | who may use the proxy besides the object's own namespace (NetworkPolicyPeer); the peers are added to the own namespace, they do not replace it |
| `proxy.networkPolicy.allowSameNamespace` | `true` | the pods of the object's own namespace may use the proxy; `false`: only the peers in `from` |
| `rollout.promote` | `manual` | `manual`, `auto` or a promoted version; the `watari.ifzenelse.space/promote` annotation takes precedence |
| `rollout.soak`, `pause`, `verifyTimeout`, `minAvailable`, `canary` | `2m`, `30s`, `10m`, `0`, — | `docs/reference.md`, "Rollout" |
| `notifications.telegram` | — | `tokenSecretRef`, `chatID`, `threadID`, `prefix`, `hold`, `minInterval`; `alert` (the controller alert, `true`), `alertHold`, `alertRepeat` |
| `notifications.language` | `spec.language` | language of the instances' Telegram notifications and the controller alert; written to `notify.telegram.language` and `alert.language` |
| `notifications.queue.store`, `redis` | `memory` | `redis`: `addr` or `sentinelAddrs`+`masterName`, `username`, `passwordSecretRef`, `db`, `keyPrefix`; `tls` — TLS to Redis and Sentinel (the block present means on): `caSecretRef` (PEM of the CA; empty — the system roots), `serverName`, `insecureSkipVerify` (`false`). Without `tls` the password and the notification texts cross the cluster network in the clear |
| `ui.enabled`, `passwordSecretRef` | `false` | the controller web UI (read-only); the password is plain text or a bcrypt hash. Walk-through: [Web UI](#web-ui) |
| `ui.sessionSecretRef`, `title`, `sessionTTL`, `service` | created, object name, `12h` | |
| `ui.trustedProxies` | — | addresses or networks of the Ingress/Gateway pods whose `X-Forwarded-For`/`-Proto`/`-Host` are trusted. **Set it whenever the UI is published through a TLS-terminating Ingress or Gateway** (chart values `uiIngress`, `uiHTTPRoute`): without it the session cookie has no `Secure` attribute and the login attempt limit counts all clients as the proxy's one address (four wrong passwords lock everyone out). The controller logs a warning naming the proxy address at the first such login |
| `ui.secureCookies` | `auto` | `Secure` on the UI cookies: `auto` — when the request is HTTPS according to a trusted proxy; `always` — on every request (a gateway whose addresses are not known in advance; a login over plain `http://localhost`, as with `kubectl port-forward`, then works in Chrome and Firefox but not in Safari); `never` |
| `metrics.enabled` | `false` | Prometheus `/metrics` of the instances and the controller on a separate read-only port 9091 (container port `metrics`); see [Metrics](#metrics). Changing it recreates the pods (the instances as a rollout) |
| `metrics.from[]` | — (everyone) | who may read the metrics port (NetworkPolicyPeer) |
| `metrics.podAnnotations` | `true` | add `prometheus.io/scrape`, `prometheus.io/port`, `prometheus.io/path` to the instance and controller pods |
| `controller.replicas` | `2` | controller replicas (one leader) |
| `controller.resources`, `nodeSelector`, `tolerations`, `priorityClassName` | 10m/32Mi, limit 128Mi | |
| `controller.pollInterval`, `degradeOn[]` | `5s`, — | |
| `deletion.releaseSlots`, `timeout` | `true`, `5m` | release slots at agents before deletion (finalizer), and at the agent of a server removed from `servers` (counted from its removal; [Operations](#operations), "Removing a server") |

CEL rules of the schema (an error is reported right at `kubectl apply`):
name ≤ 40; `managed` requires `serverPublicKey` and `agent`, and the object
requires `peers`; `file` requires `tunnels.keysSecretName`; an enabled web UI
requires `passwordSecretRef`; `count ≥ min`; a `redis` queue requires an
address. Beyond the schema, the operator checks fingerprints (`pins`) and
that the agent is verified by something; the built configurations go
through the same parsers as in the instance and the controller — an error
shows up in the `Reconciled` condition (`InvalidSpec`), and nothing is
applied.

### status

| Field | Description |
|---|---|
| `observedGeneration` | the generation the state was built from |
| `verdict`, `reason`, `message` | the controller's verdict (`ok`, `degraded`, `critical`, `unknown`); the reason is a machine CamelCase code (the controller's issue code: `NoHealthyTunnels`, `UpstreamDown`, `RolloutFailed`…), `message` is the same in words, in the operator's language |
| `changing` | a planned change is in progress (rollout, instance count, mode) |
| `copies.mode`, `desired`, `requested`, `total`, `ready`; `ready` (string "2/3") | instances. `desired` is how many the controller keeps now, `requested` how many were asked for: `spec.copies.count` in fixed mode, even when the nodes can take fewer (then `desired` is less and `CapacityLimited` is True); in daemonset mode the same as `desired`. The string `ready` is "ready/requested": "3/4" while fewer instances are ready than were asked for |
| `copies.pending`: `from`, `to`, `blockedBy`, `notBefore`, `message` | a change of the number of instances that is accepted but waits: the step (`to`; a scale-down goes one instance at a time), the controller's code of the reason (`interval`, `converging`, `rollout`, `not_ready`, `verdict`, `config_wait`, `dry_run`… — `docs/reference.md`, `plan.blocked_by`), the earliest time when it is known in advance, and in words: "instance count 2 → 3: waiting, not earlier than 14:02:10 UTC — at least 2m between changes (spec.copies.changeInterval)". Absent when nothing waits. With verdict `ok`, `message` names it too; `Progressing` is True with reason `ScalingPostponed` (not for `dry_run`: `spec.copies.manage: false` waits for nothing) |
| `version` | the version the instances run (the label of their pod template: image tag or digest prefix; `VERSION` of `kubectl get egress`). In a rollout it stays the previous version until an instance of the new one runs (the canary has its pod), then it is the new one: it changes once per rollout and never goes back, also while the controllers are replaced or restart (since 1.10.0, #92; before, it was the version of the template: the new one from the moment the template was written). The version being rolled out is `rollout.target` |
| `rollout.phase`, `target`, `canary`, `updated`, `total`, `hint`, `message` | rollout; `hint` is the promotion command. While a controller that has just started (an operator upgrade replaces it) has not read the StatefulSet yet, the last known phase stays; an object without one shows `unknown` — never `off`, which means "no rollouts". `pending` (since 1.10.0, also from the operator itself): the operator has written a new pod template of the instances and the controller still reports the previous target at rest (`idle`/`done`) — or does not report its rollout at all because the same upgrade is replacing it (not reachable, just started, phase not known yet): the kept phase is then `pending` instead of `done` when the template is not the one the controller was last at rest on (the operator compares the template hash of the last report; an operator replica that has just taken over compares the version with the kept `target`) — or the controller is bringing the set to the new template (it says `pending` itself, usually for about a second); `target` is the new version from the moment the template is written, until the controller reports `canary` or another phase of the rollout. An operator upgrade or a `spec.image` change therefore shows `done` (previous target) → `pending` (new target, at least one status refresh, about 5 s) → `canary`. Since 1.10.0 the phase of one target only moves forward — `pending`, `canary`, then `verify`, `waiting_promotion` and `promoting` — and `pending` is shown for at least 3 s before a later phase of the same target: a report of an earlier phase (an operator replica or a controller behind the others, a controller just started that has not listed the pods yet and does not know how many are updated — it says `unknown` until it has) keeps the phase, the counters and `version` already shown, instead of going `canary` → `pending` → `canary` or showing `idle` with every instance updated in the middle of the rollout |
| `servers[]`: `name`, `state`, `healthy`, `total`, `exitIP`, `exitCountry`, `agentReachable`, `agentJoin`, `agentJoinMessage`, `introducing`, `abnormalRatio`, `slowRatio`, `slotsExpireAt` | upstreams across all instances; `slotsExpireAt` (since 1.9.0) — set only while the agent cannot be reached or refuses the controller (a countdown; empty in normal operation — the current lease is `upstreams[].agent.lease_expires_at` in the controller's `/status`): when the slots of this cluster there expire unless it is reached (the leases are not renewed meanwhile; under a quarter of the lease or 6 h the `Ready` reason is `AgentUnreachable` with a Warning event); `abnormalRatio` / `slowRatio` — the share of connections through the server over the last hour that ended abnormally after being established / got their first byte later than 8 s, in whole percent (`"2%"`), only with at least 50 connections in the hour and a 1.9.0 controller (details and how to read them: `docs/reference.md`, "Connection statistics per server"; whole percent keeps the object from being rewritten on every poll); `agentJoin` — what the running controller saw of the join token (`joined`, `failed`; empty — not needed or not presented yet); `introducing` — a server added to a working object that has not been healthy on every instance yet: its problems do not count meanwhile (the verdict stays `ok`, `Progressing` `ChangeInProgress`), although its `state` reads `down` until its first tunnel is healthy, usually one to two minutes (`docs/reference.md`, `upstreams[].introducing`: what the verdict still counts), one Normal event `ServerAdded` when it appears and one `ServerIntroduced` when it is healthy everywhere |
| `peers.cluster`, `clientSecretName`, `clientKeyFingerprint`, `servers`, `serversReachable` | connection to agents: the cluster the controller was given (set once applied; unchanged while the object is blocked), the fingerprint — both go into the agent config |
| `peers.clientIdentityKind`, `peers.clientIdentity` | how the agents are to recognise the cluster, decided by the controller's certificate: `key` (by `clientKeyFingerprint`: a self-signed certificate, the pair the operator creates or a pinned pair in `spec.peers.clientSecretName`) or `uri` / `cn` (by `clientIdentity`, the URI SAN or the Common Name of a certificate issued by a CA: it survives a reissue, the fingerprint does not). Empty from a controller older than 1.9.0 |
| `peers.registerCommand` | the ready command that registers the cluster at a bannin agent, on the VPN server as root: `bannin client add -name <cluster> -key <fingerprint> -cluster <cluster> -max-slots <n> -source <address>` (with a certificate from a CA: `-uri <URI SAN>` or `-cn <CN>` instead of `-key`, as `clientIdentityKind` says; the agent trusts that CA). `-max-slots` is the slot limit this object suggests (`max(2 × count, count + eligible nodes)`, at least 4, rounded up to a multiple of 4, at most 250; it only goes up while the object lives; "The limit the status suggests" in [Several Kubernetes clusters on one VPN server](#several-kubernetes-clusters-on-one-vpn-server)). `<address>` stays a placeholder in this field: replace it with the address the cluster connects from (the controller cannot know it: the public address of the nodes or of their NAT, as the server sees it; `bannin rejected` on the server lists the addresses its agent has just refused; since 1.9.0 it also lists the keys — or the certificates' CN and URI SANs — it refused at an admitted address, with the command for each: a cluster not registered yet, or an object deleted and created again, whose new key is registered with this command and `-update`). The `bannin client add -update …` commands of a refusal (`peers.refused[]`) and of a limit warning (`peers.limitWarnings[]`) carry the client's real name, clusters and sources instead, as the agent tells them (an agent older than 1.8.0-rc.17 does not: then they have `<address>` too). It stays when every agent accepts the cluster: it is also the command for a server added later. Whether it is needed now is told by `peers.unregistered` and the `Ready` reason; `status.message` names the command only while a server refuses |
| `peers.unregistered` | the servers whose agent answers but does not let the cluster in yet (the key is not registered there or the address is not admitted): run `registerCommand` on them. Empty: nothing to register |
| `peers.refused[]` | the servers whose agent lets the cluster in but refuses slots of some instances, one entry per server and cause: `server`, `reason` (as the `Ready` reason: `AgentSlotLimit`, `AgentServerFull`, `AgentClusterNotAllowed`, `AgentReadOnly`, `AgentAddressExhausted`, `AgentKeyInUse`, `AgentRequestInvalid`, `AgentServerError`, `AgentBusy`, `AgentRefused`), `code` (the agent's error code), `instances`, `message` (what is wrong and the command for the server, e.g. `bannin client add -update … -max-slots 8`). Empty: no agent refuses a slot |
| `peers.limitWarnings[]` | before a limit is hit: the servers where the slot limit of this cluster's client is lower than the `-max-slots` of `registerCommand` (`reason` `AgentSlotLimitLow`) or the room left under the agent's limit for all clients is too small (`AgentServerSlotsLow`): `server`, `reason`, `message` (the numbers and the `-update` command or the config key; one Warning event when it appears). Nothing is refused yet. Empty: the limits are enough |
| `peers.slotsHeldAt` | the servers at whose agent the controller has reported slots of this cluster, kept for the life of the object: on deletion an agent that does not answer is waited for only if it is listed here; a removed server stays listed until the controller reports its slots released |
| `peers.leaving[]`: `server`, `agentURL`, `serverName`, `pins`, `since` | servers removed from `spec.servers` whose slots of this cluster the controller is releasing at their agent: the agent address, the name in its certificate and the fingerprints of its key (public values, never a secret; the agent is also verified with `spec.peers.caSecretRef`, if set) that are no longer in the spec, and when the server was removed. Kept until the controller reports the release or `deletion.timeout` has passed since `since`; absent when no server is leaving ([Operations](#operations), "Removing a server") |
| `firstReadyTime` | when the object was first ready (verdict ok); empty: never yet. Until then the start of the object writes no events of its own (below) |
| (an object created again) | an object deleted and created again under the same name shows only what its own controller tells (since 1.9.0): the previous object's controller, still terminating behind the same Service for a few seconds, is recognised by the object UID it reports (`controller.object_uid`) and its answer is ignored — the object shows the state of a controller that has not answered yet (`ControllerStarting`), never the previous object's verdict or key; the new controller does not poll the previous object's instance pods either. A controller older than 1.9.0 does not report the UID and is taken at its word |
| `controller.readyReplicas`, `statusURL`, `lastPollTime`, `pollError` | the controller |
| `conditions[]` | `Reconciled` (objects applied; `InvalidSpec`, `ApplyFailed`, `OwnedByOther`, `WaitingForPrevious`, `PeersClusterConflict`), `Ready` (verdict ok; before the cluster is registered at an agent — it has never held a slot there — `AwaitingRegistration` with the command in the message: Ready False, Degraded False, verdict unknown while no tunnel is healthy, a Normal event; an agent that no longer lets in a cluster that held slots there says why — `NotRegisteredAtAgent`, `AgentSourceNotAdmitted` — or `AgentUnreachable`, with the command in the message, instead of `NoHealthyTunnels`; an agent that lets the cluster in but refuses a slot gives the cause — `AgentSlotLimit`, `AgentServerFull`, `AgentClusterNotAllowed`, `AgentReadOnly` and the others of `peers.refused` — also while other instances work; for the moment between the controller's start and its first call to the agent, `AgentNotAskedYet` with Ready Unknown; from the admission at an agent — or the start — to the first healthy tunnel, at most 3 min, `TunnelsStarting`: Ready False, Degraded False, a Normal event, no alert; it also covers the rest of a first start within those 3 min — a new object's instances not there yet, then some up and others missing, not answering, not ready or waiting for their slot — until the verdict is ok once), `Progressing` (`RolloutInProgress`, `RolloutWaitingPromotion`, `ChangeInProgress`, `ScalingPostponed`, `Stable`), `Degraded`, `CapacityLimited` (`ScalingCapacity`: more instances requested than the nodes can take — the egress works with fewer; `CapacityFits`) |

`kubectl get egress` (`-A` for all namespaces): VERDICT, READY, VERSION,
ROLLOUT, REASON (the reason of the `Ready` condition: `AllHealthy`,
`AwaitingRegistration`, …), AGE; with `-o wide` also MODE. READY is ready instances
out of the requested number: with `spec.copies.count: 4` and three nodes
that can take an instance it shows `ok` and `3/4` (the egress works, one
instance has no node; the reason is in the `CapacityLimited` condition). Events (`kubectl describe
egress`): changes of the `Ready`/`Reconciled`/`CapacityLimited` reason, created Secrets,
slot release on deletion, `ScalingPostponed` (Normal, once per change of the
number of instances that waits: what, why, until when). The start of a new object is not news: until it
has been ready once (`firstReadyTime`), a `Ready` reason of an object coming
up — `ControllerUnreachable` / `ControllerStarting` (the controller Service
was created a moment ago, the controller has just started), `NoAnswerYet`,
`AgentNotAskedYet`, `NoHealthyTunnels` and the like while the instances and
their tunnels come up (also right after the registration at an agent) —
writes an event only if it lasts 3 minutes. So a first installation shows
the registration state (`AwaitingRegistration`, a Normal event, or
`AgentUnreachable`) and then `AllHealthy`; the status and the conditions
still tell every step;
`reason` is the same machine code. The ready commands in `status.rollout.hint`
and in the events carry the object's namespace (`kubectl -n <ns> …`).

Event reasons the operator writes (`kubectl get events --field-selector
reason=<reason>`):

| Reason | Type | When |
|---|---|---|
| `Reconciled` | Normal | the objects are applied again after a refusal or a failure (a change of the `Reconciled` reason) |
| `InvalidSpec` | Warning | the object is not applied: an invalid or unsafe spec (the field is named) |
| `ApplyFailed` | Warning | an object could not be applied (the API refused it) |
| `OwnedByOther` | Warning | an object of that name belongs to something else |
| `WaitingForPrevious` | Normal | (since 1.9.0) an object of that name still belongs to the deleted previous Egress of the same name (deleted and applied again at once); the operator waits for Kubernetes to remove it, then creates its own. After 2 min it is `OwnedByOther` (Warning) |
| `PeersClusterConflict` | Warning | another Egress of this cluster uses the same `peers.cluster` |
| `SecretCreated` | Normal | the operator created a Secret (the web UI session key) |
| `ClientKeyGenerated` | Normal | the operator generated the peers client key pair (a new object, or the Secret was deleted) |
| `ControllerUnreachable`, `ControllerStarting` | Warning | the `Ready` reason while the controller does not answer or has just started (held back for a new object, above) |
| `AllHealthy` | Normal | the verdict is ok again |
| `VerdictDegraded` | Warning | the verdict is not ok and the controller names no issue kind |
| any controller issue kind in CamelCase (`NoHealthyTunnels`, `UpstreamDown`, `NotRegisteredAtAgent`, `AgentSlotLimit`, …) | Warning | the `Ready` reason when the verdict is not ok ([docs/reference.md](reference.md), "Verdict") |
| `AwaitingRegistration` | Normal | the cluster awaits its registration at an agent; the message has the command |
| `TunnelsStarting` | Normal | the cluster is admitted at the agent (or the object has just started) and the tunnels are coming up — also the instances themselves, one after another, until all are ready; held back for a never-ready object like the other start reasons |
| `ScalingCapacity` | Warning | more instances requested than the nodes can take (`CapacityLimited` True) |
| `CapacityFits` | Normal | the instances fit the nodes again |
| `ScalingPostponed` | Normal | a change of the number of instances waits (what, why, until when) |
| `AgentJoined` | Normal | an agent registered this cluster with the join token |
| `AgentJoinFailed` | Warning | an agent refused the join token |
| `ServerAdded` | Normal | a server added to a working object is being introduced |
| `ServerIntroduced` | Normal | that server is healthy on every instance |
| `AgentSlotLimitLow`, `AgentServerSlotsLow` | Warning | a slot limit at an agent is lower than what the object may need (`status.peers.limitWarnings`) |
| `SlotsReleasing` | Normal | deletion: the controller releases the slots at the agents; a server removed from `servers` (named): the controller releases the slots at its agent |
| `SlotsReleased` | Normal | deletion: the slots are released; a removed server (named): its slots are released, or there is nothing this controller can release there (the message says which) |
| `SlotsReleaseSkipped` | Normal | deletion: the slots are not released (`deletion.releaseSlots: false`, no managed connections, or no peers cluster was ever applied); a removed server (named): its slots are not released (`deletion.releaseSlots: false`, with the command that removes them, or no peers cluster was ever applied) |
| `SlotsReleaseTimeout` | Warning | deletion: the slots were not released within `deletion.timeout`; the object is deleted anyway, the agent lease releases the rest. A removed server (named): its release was not reported within `deletion.timeout` of the removal (the agent does not answer, or the controller is older than 1.9.0); the message has the command that removes what is left |
| `SlotsReleaseAbandoned` | Warning | deletion: the controller Deployment is being deleted too (namespace deletion, foreground deletion), so the release was waited for only briefly; the object is deleted anyway, the agent lease releases the rest |

The `Progressing` reasons (`RolloutInProgress`, `RolloutWaitingPromotion`,
`ChangeInProgress`, `Stable`) are in the condition only and write no event.

### Clients outside the default networks

`spec.proxy.allowedClients` defaults to the RFC 1918 networks and
`fc00::/7`. Pods in the shared address space `100.64.0.0/10` (EKS with
custom networking, some GKE setups) are refused with 403 until the range is
added. The list replaces the default as a whole, so repeat the networks you
keep:

```yaml
spec:
  proxy:
    allowedClients: [10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10, fc00::/7]
```

The default does not include `100.64.0.0/10` on purpose: it is also the
carrier-grade NAT and Tailscale range, and the default of an existing object
should not widen with an upgrade. Narrower is better: the pod CIDR of the
cluster is enough (`kubectl get nodes -o jsonpath='{.items[*].spec.podCIDR}'`,
or the CNI's configuration).

### Several exit points

One operator manages any number of `Egress` objects, in one namespace or in
several (within its [watch mode](#layout-and-watch-modes)). Each object is an
exit point of its own and gets, next to itself:

| | Of the object `nl` in namespace `egress` |
|---|---|
| instances (StatefulSet or DaemonSet) and their PDB, NetworkPolicy | `nl`, `nl-node`, `nl-clients` |
| proxy Service | `nl`: `http://nl.egress.svc:8888` (HTTP CONNECT), `socks5://nl.egress.svc:1080` |
| controller (Deployment, Service, ServiceAccount, RoleBinding) | `nl-controller` |
| client key for the bannin agents | Secret `nl-peers-client`, `status.peers.clientKeyFingerprint` |
| peers cluster (slot names at the agents) | `egress-nl-<id>`, `status.peers.cluster` |
| web UI (with `spec.ui.enabled`) | Service `nl-controller-ui` |

Nothing is shared between objects but the operator: a fault, a rollout or a
change of the number of instances of one exit does not touch another.
Applications choose the exit by the proxy address. Two exits in the
namespace `egress`, each through its own VPN server (`bannin egress` on each
server prints its entry of `spec.servers`):

```sh
kubectl create namespace egress
for x in nl de; do
  printf 'apiVersion: watari.ifzenelse.space/v1alpha1\nkind: Egress\nmetadata:\n  name: %s\n  namespace: egress\nspec:\n  servers:\n' "$x" > "$x.yaml"
  ssh "root@vpn-$x.example.com" bannin egress >> "$x.yaml"
done
kubectl -n egress apply -f nl.yaml -f de.yaml
```

**Registration is per object.** Each object has its own client key and its
own peers cluster, so each is registered at each of its agents by its own
command — `status.peers.registerCommand` of that object (or by its own join
token in `servers[].agent.joinTokenSecretRef`):

```sh
kubectl -n egress get egress nl -o jsonpath='{.status.peers.registerCommand}{"\n"}'   # on vpn-nl, as root
kubectl -n egress get egress de -o jsonpath='{.status.peers.registerCommand}{"\n"}'   # on vpn-de, as root
```

Several objects may use the same VPN server (both list it in
`spec.servers`, for example as a second server for failover): each is a
client of that agent of its own and takes its own slots there — as many as
it has instances (`clients[].max_slots` limits each client separately,
`peers.max_slots` all of them together; see the slot table in [Several
Kubernetes clusters on one VPN server](#several-kubernetes-clusters-on-one-vpn-server)).
The default peers clusters (`egress-nl-3fa9c1`, `egress-de-3fa9c1`) differ
by themselves. Two objects must not share a peers cluster at one agent —
each controller would delete the other's slots — so the operator does not
apply the newer of two such objects (`Reconciled=False`, reason
`PeersClusterConflict`, see [Multiple objects](#multiple-objects)).

**Seeing them.** `kubectl get egress -A` lists every exit with its verdict.
The pods of one object (instances and controller):
`kubectl -n egress get pods -l app.kubernetes.io/instance=nl`; its
instances only: add `app.kubernetes.io/name=watari`; the pods of all
objects: `kubectl get pods -A -l app.kubernetes.io/part-of=watari`.
Notifications name the object (`notifications.telegram.prefix` defaults to
the object name).

**Clients in other namespaces.** The NetworkPolicy of each object admits
the pods of the object's own namespace; list other namespaces in
`spec.proxy.networkPolicy.from` of each object that should serve them.

**Web UI of several objects from outside.** The chart values `uiIngress`
and `uiHTTPRoute` publish the web UI of one object each (`egressName`,
`egressNamespace`), and a second release of the chart would install a
second operator. For the other objects create the Ingress (or HTTPRoute) by
hand, one per object, pointing at its Service `<object>-controller-ui`
port `ui`:

```yaml
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: de-controller-ui
  namespace: egress
spec:
  tls: [{secretName: de-ui-tls, hosts: [de.watari.example.com]}]
  rules:
    - host: de.watari.example.com
      http:
        paths:
          - path: /
            pathType: Prefix
            backend: {service: {name: de-controller-ui, port: {name: ui}}}
```

The same rules as for `uiIngress` apply: TLS at the Ingress, and
`spec.ui.trustedProxies` (or `spec.ui.secureCookies: always`) in that
object ([Web UI](#web-ui)).

### Multiple objects

Objects are independent (their own instances, controller, ServiceAccount,
names), in one namespace or in different ones; two objects with the same
name in different namespaces do not clash (the only cluster-wide entry is
the subject `<namespace>/<name>-controller` in the node-reader
binding). Restrictions: names of derived objects must not clash with
someone else's or with objects that belong to nothing, such as a
file-based installation (then `OwnedByOther`, nothing is touched).
An object deleted and applied again at once is not a clash: the derived
objects of the deleted one (owned by an Egress of the same name with
another UID, or being deleted) are left to the garbage collector, and the
operator waits for them quietly (`WaitingForPrevious`, a Normal event;
`OwnedByOther` if they are still there after 2 min) — every kind it
creates and may read. The generated Secrets (the client key pair, the UI
session key) are the exception: the operator may only create Secrets,
never read them, so it cannot tell whose an existing one is. When the
object has found another dependent of the deleted one and has not created
the Secret itself, the operator takes the Secret for the previous object's
as well and waits for it the same way, then creates a new one (a new key);
otherwise (an object of an earlier operator, an operator restart) it uses
the existing Secret, as before.

**The peers cluster.** A controller treats every slot of its cluster at an
agent as its own: it deletes slots it does not recognize (after
`peers.orphanAfter`) and, on deletion of the object, all of them. Two
objects with the same `peers.cluster` at a common agent would therefore
delete each other's slots — in daemonset mode their slot names even
coincide (`<cluster>/<node>`). Hence:

- the default `peers.cluster` is made by the operator so that it differs
  both between the objects of one Kubernetes cluster and between Kubernetes
  clusters — see "The default" below (the only coincidences inside one
  cluster, such as `a-b`/`c` and `a`/`b-c`, are caught by the check below);
- the operator checks every object with managed servers against the other
  Egress objects it sees: same cluster value **and** a common agent (the
  same agent address — host and port, case-insensitive — or the same
  pinned server key). The object that already holds the cluster (its
  controller was given it: `status.peers.cluster`) keeps it; if neither or
  both do, the older one (creation time, then namespace/name). The other
  one gets `Reconciled=False`, reason `PeersClusterConflict`, a message
  naming the other object, the cluster and the agent, and an event — and
  **nothing of it is applied**: no client key, no controller, no slots;
  the first object is not affected. If the blocked object already had a
  controller (its cluster was changed into a taken one), that controller
  keeps running with its previous cluster. Fix: another `spec.peers.cluster`
  (and allow it at the agent), or remove the common server;
- deleting a blocked object releases nothing (it never had the cluster);
  an object releases only the cluster in its `status.peers.cluster`.

The operator sees only the objects of its own Kubernetes cluster (and only
the watched namespaces); for several Kubernetes clusters on one agent see
the next section.

**The default** of an object without `spec.peers.cluster` (an explicit value
is always taken as is):

| | Default | Example: object `watari` in namespace `watari` / in `team-a` |
|---|---|---|
| no `clusterName` (the chart default) | `<base>-<id>` | `watari-watari-3fa9c1` / `team-a-watari-3fa9c1` |
| operator option `clusterName: east` | `<clusterName>-<base>` | `east-watari-watari` / `east-team-a-watari` |
| no `clusterName`, and the operator may not read the identifier | `<base>` | `watari-watari` / `team-a-watari` |

- `<base>` is always `<namespace>-<name>` (also when the namespace has the
  object's name: `watari` in `watari` gives `watari-watari`), so the value
  tells which object a slot belongs to;
- `<id>` is a short identifier of the Kubernetes cluster: the first 6 hex
  characters of the UID of its `kube-system` namespace. It never changes
  for the life of the cluster and differs between clusters, so two
  installations made with all the defaults (object `watari` in namespace
  `watari`) do not ask one VPN server for the same value. The operator reads
  it once at start (a failed read is retried; nothing is applied to objects
  with a default until it is known). You do not compute it: the value in use
  is in `status.peers.cluster`, and that is what goes to the agent;
- with `clusterName` there is no identifier: the administrator has named the
  cluster;
- the operator reads `kube-system` with a cluster-wide permission for that
  one object ([Permissions](#permissions-and-threat-model)). In `watch.mode:
  own` or `list` with `controllerNodeAccess: false` the chart creates no
  cluster-wide objects and the read is refused: the default is then `<base>`
  alone, the operator log says so once ("no cluster identifier"), and
  separating Kubernetes clusters is up to `clusterName` or
  `spec.peers.cluster`;
- the agent allows at most 40 characters. A longer default is not
  shortened (a cut name could coincide with another object's and would no
  longer say whose it is): the object is not applied, `Reconciled=False`
  with the reason `InvalidSpec` and a message that names the value and asks
  for `spec.peers.cluster`. With the identifier `<namespace>` and `<name>`
  together may have 32 characters (`team-payments-prod` + `egress-europe`
  fits); with `clusterName` 39 minus its length.

**A running object keeps its value.** `status.peers.cluster` is the
memory: once an object has a cluster, it keeps it until the object is
recreated, whatever the default would give now — the permission to read the
identifier appearing or being taken away, `clusterName` set later, an
operator upgrade with another default form. A cluster that
moved under a working controller would leave its slots at the agents under
the old name, get no new ones under the new name (the agent client is
registered for the old one) and release only the new name on deletion. The
value moves only when you ask for it with `spec.peers.cluster`, by the
procedure in "Moving a running object to another cluster" below. Removing
`spec.peers.cluster` again keeps the value it gave.

### Client certificate from a CA

The recommended setup for production ([reference](reference.md#recommended-setup)):
the controller presents a short-lived client certificate from your CA
(reissued daily, for example by cert-manager or Vault), the agent verifies it
by the CA (`tls.mode: ca`) and keeps its own self-signed key, which the object
pins by fingerprint. The agent side, step by step: bannin README, "Quick start:
client certificate from a CA" (`bannin/README.md`).

1. The client certificate, in a `kubernetes.io/tls` Secret in the namespace of
   the object, with a URI SAN (or only a CN) and `clientAuth`; for example with
   cert-manager and an issuer `bannin-client-ca` whose CA certificate is the
   agents' `client-ca.crt`:
   ```yaml
   apiVersion: cert-manager.io/v1
   kind: Certificate
   metadata: {name: watari-peers-client, namespace: watari}
   spec:
     secretName: watari-peers-client
     duration: 24h
     renewBefore: 8h
     privateKey: {algorithm: ECDSA, size: 256, rotationPolicy: Always}
     usages: [client auth, digital signature]
     uris: ["spiffe://example.com/watari/east"]
     issuerRef: {name: bannin-client-ca, kind: ClusterIssuer}
   ```
2. The object names that Secret instead of letting the operator make a pair,
   and pins every agent by the fingerprint `bannin egress` prints
   (`agent.pins`: the agent certificate is self-signed, so no
   `peers.caSecretRef` is needed):
   ```yaml
   spec:
     peers:
       clientSecretName: watari-peers-client
     servers:
       - name: vpn1
         endpoint: "vpn1.example.com:33355"
         serverPublicKey: "…"
         agent:
           url: "https://vpn1.example.com:7443"
           pins: ["sha256:…"]                  # from bannin egress on that server
   ```
3. Register the cluster at every agent by the identity of the certificate, not
   by its key: `status.peers.registerCommand` carries `-uri` (or `-cn`) when the
   controller's certificate is issued by a CA. On the VPN server, as root, with
   the address from `bannin rejected`:
   ```sh
   bannin client add -name watari-watari-3fa9c1 -uri spiffe://example.com/watari/east -cluster watari-watari-3fa9c1 -max-slots 4 -source 198.51.100.7/32
   ```
   The controller picks up every reissued certificate by itself; the agents
   accept the new key with no new registration. A registration with `-key`
   would stop working at the next reissue.

### Several Kubernetes clusters on one VPN server

Two or more Kubernetes clusters, each with its own operator, may use the
same VPN server (one bannin agent). Nothing in one Kubernetes cluster knows
about the other, so the separation is set up by hand, in three places.

**1. Different peers clusters.** The `PeersClusterConflict` check cannot see
the other Kubernetes cluster, so the values themselves must differ:

- with nothing set they already do: the default ends with the identifier of
  the Kubernetes cluster (`watari-watari-3fa9c1` here, `watari-watari-0b77e4` there; [The
  peers cluster](#multiple-objects)). Not so in two cases: an operator that
  may not read the identifier (`watch.mode: own` or `list` with
  `controllerNodeAccess: false`), and explicit `spec.peers.cluster` values
  chosen the same;
- for readable values give every operator the name of its Kubernetes
  cluster: chart value `clusterName` (flag `-cluster-name`, variable
  `WATARI_CLUSTER_NAME`; `[a-z0-9-]{1,20}`, the operator does not start with
  another value). The default becomes `<clusterName>-<namespace>-<name>` —
  `east-watari-watari` and `west-watari-watari` for the object `watari` in
  namespace `watari`; a value longer than 40 characters is not shortened
  (the object asks for `spec.peers.cluster`, see above). The names are yours
  to keep different;
- or set `spec.peers.cluster` in every object. An explicit value is taken as
  is: neither `clusterName` nor the identifier is added to it.

The value in use is always in `status.peers.cluster`. The examples below use
`clusterName`: `east` and `west`.

**2. One client per cluster at the agent.** Every controller has its own
client key (`status.peers.clientKeyFingerprint`); at the agent each gets its
own entry in `clients` with its own `clusters` — `bannin client add` writes
it as a file of its own, one per cluster. The agent does not accept a
config where one cluster value is listed under two clients — two controllers
of one cluster would delete each other's slots — so a coincidence of names
that slipped through step 1 (also `east` + `eu-a`/`b` against `east-eu` +
`a`/`b`: both `east-eu-a-b`) shows up as a config error at the agent, not as
lost tunnels.

**3. A slot limit per client.** `peers.max_slots` of the agent (32) is one
limit for everyone: without anything else one cluster can take every slot
and the other gets `slot_limit`. `clients[].max_slots` bounds each client
separately. How many slots a client needs at one server — for every Egress
object of that Kubernetes cluster that uses the server:

| | slots |
|---|---|
| mode `fixed` | `copies.count` (a rollout re-creates the pods under the same names: the slot stays, its key is replaced — no extra slots) |
| mode `daemonset` | one per eligible node; count the nodes you may add |
| switching the mode | both sets exist for a while: `count` + nodes (`docs/reference.md`, "Slots on VPN servers") |

**The limit the status suggests** (`-max-slots` of
`status.peers.registerCommand`, `accounts.register_slots` of the
controller) is meant to be registered once, not raised at every scale-up;
it is there to stop one cluster from taking a shared server. With `n`
instances (`copies.count` in fixed mode, the eligible nodes in daemonset
mode):

- `max(2 × n, n + eligible nodes)` when the controller reads the nodes,
  `2 × n` when it does not: room for a doubling of the count and for a mode
  switch (both sets exist for a while); a rollout needs no extra slot;
- never below 4, rounded up to a multiple of 4 (a node joining does not
  change the command each time), at most 250 (what the agent accepts);
- it only goes up while the object lives (`status.peers.registerCommand`
  is the memory across controller restarts): nodes leaving or a passing
  scale-down do not lower it; only a spec that shrank a lot (the new value
  a quarter of the old one or less) brings it down.

`count: 1` gives 4, `count: 2` with five eligible nodes 8, `count: 5`
with thirty nodes 36. It is computed per object; several objects of one
Kubernetes cluster at one server are several clients, each with its own
limit.

**When to raise it.** The controller reads the client's limit and its use
from the agent (`GET /v1/peers`, `limits`; agent 1.8.0-rc.17 or newer). When
the suggestion exceeds the registered limit, the object says so before the
limit is hit — `status.peers.limitWarnings` (`AgentSlotLimitLow`), one
Warning event, a note in the controller's `issues[]` and the web UI: "the
slot limit of this cluster's client at the bannin agent is 4, 3 in use,
while this egress may need up to 8 … `bannin client add -update … -max-slots 8`".
Run that command on the server (`-update` replaces the client's file; the
command repeats its name, clusters and sources as the agent tells them).
If a limit is hit anyway, the slot is refused and the object says
`AgentSlotLimit` with the same command (`status.peers.refused`); nothing
else is interrupted: the new instance does not get its tunnel to that
server, the others keep working.

**Per client and for the whole agent.** `clients[].max_slots` (the limit
above) bounds one client; `peers.max_slots` (32 by default, at most 250)
bounds all clients of the agent together and is checked too. The sum of the
client limits should fit into `peers.max_slots` and into the free addresses
of the server's subnet (every slot takes one address, next to people's
entries). When the room left under `peers.max_slots` is smaller than what
this egress may still need, the object warns as well
(`AgentServerSlotsLow`: raise `peers.max_slots` in `/etc/bannin/config.yaml`,
`systemctl reload bannin`); when it is hit, `AgentServerFull`.

On the shared VPN server, one command per cluster with the values from its
status (`bannin/README.md`, "Registering a cluster"); the agent validates the
whole config first, and the command tells the running agent, which applies
the new file at once (by itself within a second after a hand edit):

```sh
# in cluster east: kubectl -n watari get egress watari -o jsonpath='{.status.peers.clientKeyFingerprint} {.status.peers.cluster}'
bannin client add -name east -key sha256:… -cluster east-watari-watari -max-slots 12
bannin client add -name west -key sha256:… -cluster west-watari-watari -max-slots 12
bannin client list
```

Or with join tokens — nothing is copied from the clusters to the server; each
cluster gets its own token with its own cluster, limit and source address
and puts it into the Secret of `servers[].agent.joinTokenSecretRef`:

```sh
bannin token create -name east -cluster east-watari-watari -max-slots 12 -source 198.51.100.7/32
bannin token create -name west -cluster west-watari-watari -max-slots 12 -source 203.0.113.9/32
bannin token list
```

A token registers exactly the cluster written into it: a controller whose
peers cluster differs gets `forbidden_cluster` and the token stays unused.

The same as YAML — what the commands write to
`/etc/bannin/clients.d/east.yaml` and `west.yaml`, or what can be kept in the
main config instead:

```yaml
# agent config on the shared VPN server (bannin/README.md)
peers:
  max_slots: 32
clients:
  - name: east
    public_key_sha256: ["sha256:…"]      # status.peers.clientKeyFingerprint in cluster east
    clusters: [east-watari-watari]       # status.peers.cluster in cluster east
    max_slots: 12
  - name: west
    public_key_sha256: ["sha256:…"]
    clusters: [west-watari-watari]
    max_slots: 12
```

**Setting `clusterName` on a running installation** gives the named form
to new objects only: a running object keeps the cluster in its
`status.peers.cluster` (see "A running object keeps its value").

**Moving a running object to another cluster** (`watari-watari-3fa9c1` →
`east-watari-watari`) is an edit of its `spec.peers.cluster`: the conflict
check runs, the controller gets the new cluster in its config and is
rolled, `status.peers.cluster` follows; an object deleted in the meantime
still releases the cluster it holds. Order:

1. at every agent add the new value next to the old one in the `clusters`
   of the same client (`clusters: [watari-watari-3fa9c1, east-watari-watari]`, where
   the first is the current `status.peers.cluster`; for
   a client registered with the command: `bannin client add -update -name
   east -key sha256:… -cluster watari-watari-3fa9c1 -cluster east-watari-watari`) —
   before the change, otherwise the controller gets `forbidden_cluster`;
2. set `spec.peers.cluster: east-watari-watari`; check `status.peers.cluster`;
3. the slots are created anew under the new names, and the old ones have to
   go first: the instances keep their keys, and the agent refuses a key that
   still sits in another slot (`public_key_in_use` in `issues[]`). Nobody
   renews the old slots any more, so the agent deletes them when the lease
   runs out (24 h) and the controller then registers the new ones. To do it
   at a chosen time, on the VPN server:
   `bannin delete -cluster watari-watari-3fa9c1 -yes` — the controller registers
   the new slots at its next attempt. Either way the tunnels to that server
   are re-created: do it server by server;
4. remove the old value from `clusters`.

**When a Kubernetes cluster disappears.** Deleting an Egress object releases
its slots (the finalizer). A cluster that is gone without that leaves its
slots at the agent until the lease runs out (`peers.lease_ttl`, 24 h); they
count against the limits meanwhile. To free them at once, on the VPN server:
`bannin client remove <name> -delete-slots -yes` — the slots of the client's
clusters, then its file. For a client written in the main config: remove it
from `clients`, then `bannin delete -cluster <value> -yes`
(`bannin list -cluster <value>` shows what is there).

### Web UI

The controller can serve a read-only page: the verdict, instances,
tunnels, rollout, planned changes and the effective configuration without
secrets, updated live. It changes nothing (the only actions are signing in
and out). Off by default; four steps for the object `watari` in the
namespace `watari` of the quick start:

1. **A Secret with the password.** One password, no user names. Either the
   password itself (at least 12 characters):

   ```sh
   kubectl -n watari create secret generic watari-ui --from-literal=password='a long passphrase here'
   ```

   or, better, its bcrypt hash, so the Secret never holds the password.
   `watari controller ui-password` asks for it twice without echo and
   prints the hash; run it in a running controller pod (the operator's
   image has the command) or from the image:

   ```sh
   kubectl -n watari exec -it deploy/watari-controller -- /watari controller ui-password
   # or: docker run --rm -it ghcr.io/ifzenelse-team/watari:v<version> controller ui-password
   kubectl -n watari create secret generic watari-ui --from-literal=password='<the printed $2a$… hash>'
   ```

   The single quotes keep the shell away from the `$` of the hash. The
   controller reads the first line of the value: a trailing newline (a
   Secret made with `--from-file` from a file ending in one) is ignored. A
   first line that is a bcrypt hash is a hash, anything else is the
   password.

2. **Turn it on** in the object:

   ```yaml
   spec:
     ui:
       enabled: true
       passwordSecretRef: {name: watari-ui, key: password}
   ```

   The operator adds the UI port (8080) to the controller pods, creates the
   Service `watari-controller-ui` (`<name>-controller-ui`, port 8080) and
   the Secret `watari-controller-ui-session` with the session signing key
   (unless `ui.sessionSecretRef` names one of yours), and opens the port in
   the controller NetworkPolicy. A new password in the Secret reaches the
   pods within about a minute (the kubelet refreshes the mounted file) and
   signs everybody out.

3. **Open it**:

   ```sh
   kubectl -n watari port-forward svc/watari-controller-ui 8080
   ```

   and go to <http://localhost:8080>. Over plain HTTP on localhost the
   default `ui.secureCookies: auto` works in every browser.

4. **Behind an Ingress or a Gateway** (the chart values `uiIngress`,
   `uiHTTPRoute`; the UI itself speaks only HTTP, so expose it only with
   TLS): set `ui.trustedProxies` to the addresses or networks of the
   Ingress controller or Gateway pods. The UI then trusts their
   `X-Forwarded-For`/`-Proto`/`-Host`: the session cookie gets `Secure`
   (the request was HTTPS), and the login attempt limit counts every client
   by its own address instead of all of them as the proxy's one (four wrong
   passwords would lock everyone out). Where the proxy addresses are not
   known in advance, `ui.secureCookies: always` sets `Secure` regardless
   (a login over plain `http://localhost` then fails in Safari).

**Two replicas.** The controller runs two replicas behind the Service, and
a request may land on either. A session is a signed cookie both accept, so
a login holds on both; the header names the replica that answered and
whether it is the leader (the follower shows what only the leader knows, such as
recent planned changes and the alert, from the leader). **Sign out** with
the button in the header: it ends the session in the browser and on both
replicas; a cookie copied before that is still accepted by a replica that
was unreachable at the time until `ui.sessionTTL` (12 h by default), so on
suspected theft change the password or delete the session Secret (the
operator creates a new key, which ends every session).

`ui.title` (the object name by default), `ui.sessionTTL` and `ui.service`
(type, labels, annotations) are in the [spec](#spec) table; the full
description — login limits, cookies, headers, languages — is in
[reference.md](reference.md#web-ui).

## Helm chart

`charts/watari`, published as `oci://ghcr.io/ifzenelse-team/charts/watari`
(its own page: [charts/watari/README.md](../charts/watari/README.md)). It
installs: the CRD (as a template, see below), the operator Deployment
(2 replicas, soft anti-affinity, PDB, probes, strict securityContext),
ServiceAccounts and permissions for the operator and the controllers,
aggregated roles for `Egress` objects, a metrics Service; optionally a
ServiceMonitor, a PodMonitor and a PrometheusRule, a NetworkPolicy for the
operator, ValidatingAdmissionPolicies, an Ingress/HTTPRoute for the web UI
of one object. It does **not** create `Egress` objects. `values.schema.json`
validates the values: a mistyped key is an error.

| Value | Default | Description |
|---|---|---|
| `global.imageRegistry` | `""` | registry host that replaces the host of `image.repository` (`registry.example.com/watari` → `<imageRegistry>/watari`); wins over the host written in `image.repository`. For a parent chart or a mirror |
| `global.imagePullSecrets` | `[]` | put in front of `imagePullSecrets`, duplicates dropped; items are `{name: …}` or names |
| `image.repository`, `tag`, `digest`, `pullPolicy` | the image of the release, appVersion | operator image (also the default for the controller and the instances). In the source tree the repository is the placeholder `registry.example.com/watari`; the release workflow writes the image of the release into the published chart, so the published default is `ghcr.io/ifzenelse-team/watari`. Installing from a checkout names the image (`--set image.repository=…`) |
| `imagePullSecrets` | `[]` | pull secrets of the operator pods (the pods of an object use `spec.imagePullSecrets`) |
| `nameOverride`, `fullnameOverride` | `""` | base of the object names: by default the release name when it contains `watari`, otherwise `<release>-watari`; the objects are `<base>-operator…`. `nameOverride` replaces the word `watari` in that rule, `fullnameOverride` the whole base |
| `commonLabels` | `{}` | labels for every object of the chart (not for the pod selectors) |
| `replicaCount` | `2` | |
| `crds.enabled`, `crds.keep` | `true`, `true` | install the CRD with the chart; do not delete it on `helm uninstall` |
| `watch.mode` | `all` | `all` — Egress objects in every namespace; `own` — only the release namespace; `list` — the namespaces in `watch.namespaces` ([Layout and watch modes](#layout-and-watch-modes)) |
| `watch.namespaces` | `[]` | for `list`: the namespaces (they must exist; the release namespace is not added implicitly). Ignored in the other modes: the install notes warn |
| `serviceAccount.create`, `name`, `annotations` | `true`, `<base>-operator` | `create: false` uses the existing `serviceAccount.name` (required then); the chart binds its roles to it either way |
| `rbac.aggregate` | `true` | ClusterRoles `<base>-egress-edit` and `<base>-egress-view`, rendered with the CRD ([Who may create and change Egress objects](#who-may-create-and-change-egress-objects)) |
| `controllerNodeAccess` | `true` | the controllers read nodes (daemonset mode and capacity): a node-reader ClusterRole and a ClusterRoleBinding whose subjects the operator maintains |
| `allowUnsafeSecurityContext` | `false` | `true` (`WATARI_ALLOW_UNSAFE_SECURITY_CONTEXT`): an Egress whose `spec.copies.securityContext` / `podSecurityContext` asks for `privileged`, added capabilities and the like is applied as written instead of being refused; write access to Egress is then node-level access ([Who may create and change Egress objects](#who-may-create-and-change-egress-objects)) |
| `clusterName` | `""` | name of this Kubernetes cluster, `[a-z0-9-]{1,20}` (`WATARI_CLUSTER_NAME`): the default peers cluster is `<clusterName>-<namespace>-<name>` instead of `<namespace>-<name>-<id>` with the identifier the operator reads from the cluster. Not required for several Kubernetes clusters on one VPN server (the identifiers already differ), it gives readable values; on a running installation it applies to new objects only, a running object keeps its `status.peers.cluster` ([Several Kubernetes clusters on one VPN server](#several-kubernetes-clusters-on-one-vpn-server)) |
| `lang`, `logLevel` | `en`, `info` | the operator's language (conditions, events, `status.message`) and the default `spec.language` for objects that do not set it |
| `extraArgs`, `extraEnv` | `[]` | extra flags of `watari operator` (for example `-resync=30s`) and extra environment variables of its container |
| `resources` | 10m/32Mi, limit 128Mi | `requests` and `limits` with `cpu`, `memory`, `ephemeral-storage` |
| `nodeSelector`, `tolerations`, `affinity`, `topologySpreadConstraints`, `priorityClassName` | soft anti-affinity across nodes | placement of the operator pods |
| `podAnnotations`, `podLabels`, `terminationGracePeriodSeconds`, `strategy` | `{}`, `{}`, `10`, `{}` | |
| `podSecurityContext`, `securityContext` | non-root 65534, seccomp `RuntimeDefault`; no privilege escalation, read-only root, no capabilities | a key set to `null` is dropped: on OpenShift, whose restricted SCC assigns the user itself, `--set podSecurityContext.runAsUser=null,podSecurityContext.runAsGroup=null` |
| `pdb.enabled` | `true` | PodDisruptionBudget of the operator (`maxUnavailable: 1`) |
| `service.annotations` | `{}` | the metrics Service |
| `metrics.serviceMonitor.enabled`, `namespace`, `interval`, `scrapeTimeout`, `labels`, `relabelings`, `metricRelabelings` | `false`, release namespace, `30s` | the operator's metrics; requires the Prometheus Operator CRDs ([Metrics](#metrics)) |
| `metrics.podMonitor.*` (the same keys) | `false` | one PodMonitor for the controllers and instances of the objects with `spec.metrics.enabled` |
| `metrics.prometheusRule.enabled`, `namespace`, `labels`, `disabled`, `runbookURL`, `for.*`, `severity.*`, `thresholds.*` | `false` | the alerts ([Alerts](#alerts)) |
| `metrics.grafanaDashboard.enabled`, `namespace`, `label`, `labelValue`, `labels`, `annotations` | `false`, release namespace, `grafana_dashboard`, `"1"` | the Grafana dashboard as a ConfigMap for the Grafana dashboard sidecar ([Metrics](#metrics)) |
| `networkPolicy.enabled`, `metricsFrom` | `true`, `[]` | NetworkPolicy for the operator pods: ingress only to the service port 9090 (metrics, probes), from `metricsFrom` (empty: everyone); egress is not restricted ([The operator NetworkPolicy](#the-operator-networkpolicy)) |
| `admissionPolicy.enabled`, `validationActions`, `deniedNamespaces`, `namespaceLabel` | `true`, `[Warn, Audit]`, `kube-system`/`kube-public`/`kube-node-lease`, `""` | ValidatingAdmissionPolicies for the controllers and the operator; `validationActions: [Deny]` enforces them ([Admission policies](#admission-policies)) |
| `uiIngress.enabled`, `egressName`, `egressNamespace`, `host`, `tls`, `className`, `annotations` | disabled | Ingress for the web UI of one object, created next to it. `egressName`, `egressNamespace`, `host` and `tls` are required: the UI listens on plain HTTP, and the chart refuses to render an Ingress without TLS. Further objects: an Ingress by hand per object ([Several exit points](#several-exit-points)) |
| `uiHTTPRoute.enabled`, `egressName`, `egressNamespace`, `parentRefs`, `hostnames` | disabled | the same through the Gateway API; `egressName`, `egressNamespace` and `parentRefs` are required (TLS is the Gateway listener's) |

**The CRD is a template, not in `crds/`.** Helm installs the `crds/`
directory only on the first install and never upgrades it — a new schema
version would never reach the cluster with `helm upgrade`. The template is
upgraded together with the chart; the annotation `helm.sh/resource-policy:
keep` (`crds.keep`) prevents `helm uninstall` from deleting the CRD (that
would delete all Egress objects and, by cascade, their instances). If you
manage the CRD yourself (GitOps, `kubectl apply -f
deploy/crd/egresses.yaml`), set `crds.enabled: false`.

**The chart does not create Egress objects.** The CRD is a template of the
same release, so Helm would validate such an object before the CRD exists
(a first install would fail with `no matches for kind "Egress"`), and
`helm uninstall` would delete the object together with the operator, which
then could not release its slots. Apply the object separately: `kubectl
apply`, or a GitOps unit that depends on the release ([GitOps](#gitops)).

**Publishing.** On a `vX.Y.Z` tag the release workflow packages the
chart (version and appVersion from the tag, the default image and the
Artifact Hub metadata rewritten to the image of the release), checks the
resulting archive (lint, render, the default image) and pushes it as an OCI
artifact to the project registry:
`oci://ghcr.io/ifzenelse-team/charts/watari:X.Y.Z`; the image is
`ghcr.io/ifzenelse-team/watari:vX.Y.Z`. Both are signed.

### Names and several releases

The namespaced objects are named after the release (`<base>-operator`,
`<base>-operator-lease`), and so are the cluster-wide ones: the ClusterRoles
`<base>-operator`, `<base>-operator-controller`,
`<base>-operator-controller-nodes`, `<base>-egress-edit`, `<base>-egress-view`
and the admission policies. Two releases with the same name in different
namespaces would therefore want the same cluster-wide objects. Helm refuses
the second install (`invalid ownership metadata … meta.helm.sh/release-namespace`);
a GitOps tool that renders the chart itself does not check and would let
the two overwrite each other. Give the second release another name or a
`fullnameOverride`.

The names do not include the namespace, and that will stay so for existing
releases: the RoleBinding of every controller points at the controller role
by name (`roleRef` cannot be changed, and the operator may only create
these bindings), and the node-reader ClusterRoleBinding carries the
subjects the operator maintains. Renaming them on an upgrade would cut
every running controller off its permissions. For the same reason do not
change `nameOverride`, `fullnameOverride` or the release name of an
installation that has objects.

### Verifying signatures, air-gapped install

The chart and the image are signed with cosign (keyless) by the release
workflow of the tag; the image also has SBOM and provenance attestations.

```sh
identity=https://github.com/ifZenElse-team/watari/.github/workflows/release.yml@refs/tags/v<version>
issuer=https://token.actions.githubusercontent.com
cosign verify ghcr.io/ifzenelse-team/charts/watari:<version> \
  --certificate-identity "$identity" --certificate-oidc-issuer "$issuer"
cosign verify ghcr.io/ifzenelse-team/watari:v<version> \
  --certificate-identity "$identity" --certificate-oidc-issuer "$issuer"
```

Each command prints the digest it verified. To install exactly that, pin
both:

```sh
helm install watari oci://ghcr.io/ifzenelse-team/charts/watari@sha256:<chart digest> \
  -n watari-system --create-namespace --set image.digest=sha256:<image digest>
```

With `image.digest` the operator, the controllers and (unless `spec.image`
says otherwise) the instances are pulled by that digest. The tag in such a
reference is only a name: the operator writes it into the controllers' and
instances' pod templates as the version of its own build
(`…:v1.9.3@sha256:<digest>`), whatever tag it was started with (since
1.9.3). With GitOps the new digest may reach the release a few seconds
before the new chart (and its tag); the same build started under the
previous tag and then under its own renders the same templates and
configuration, so the controllers and the instances are rolled out once.

For a cluster without access to ghcr.io, copy both artifacts to your
registry and point the chart at the copy:

```sh
crane copy ghcr.io/ifzenelse-team/watari:v<version> registry.example.com/mirror/watari:v<version>
helm pull oci://ghcr.io/ifzenelse-team/charts/watari --version <version>
helm push watari-<version>.tgz oci://registry.example.com/mirror/charts

helm install watari oci://registry.example.com/mirror/charts/watari --version <version> \
  -n watari-system --create-namespace \
  --set image.repository=registry.example.com/mirror/watari \
  --set 'imagePullSecrets[0].name=registry-credentials'
```

`crane copy` copies both architectures and keeps the digest. The pull Secret
of the chart is for the operator pods; the pods of an object are in its
namespace and take theirs from `spec.imagePullSecrets`.

### Upgrade

```sh
helm upgrade watari oci://ghcr.io/ifzenelse-team/charts/watari --version <new version> -n watari-system \
  --reset-then-reuse-values
```

**Coming from an installation with another API group (earlier
versions).** Nothing is upgraded in place: the operator of this version
does not see objects of another API group, so `helm upgrade` of the old
release is not the way. Install the new version **beside** the old one:
its own release name and its own operator namespace (cluster-wide objects
are named after the release, and the API groups differ, so the CRDs and the
objects do not clash). Create the `Egress` objects anew — in other
namespaces or under other names than the old ones, whose derived objects
would otherwise have the same names — and register them at the agents (new
client keys, new peers clusters). Switch the applications to the new proxy
addresses (`http://<object>.<namespace>.svc:8888`), and only then delete
the old objects, with the old operator still running so that their slots
are released, and the old release.

**Which values.** Give your values again (`-f values.yaml`, as a GitOps
tool does) or let Helm reuse those of the release with
`--reset-then-reuse-values` (Helm ≥ 3.14): the defaults of the new chart
plus the values you set before. Do not use `--reuse-values`: Helm then
renders the new chart with the defaults of the chart the release was
installed with, so a value added in the new chart is missing and a changed
default keeps its old value. A kept value that the new chart does not know
fails the upgrade (`values.schema.json`). A changed default applies on
upgrade: since 1.9.0 the admission policies (`Warn`, `Audit`) and the
operator NetworkPolicy are on by default, so a release installed with the
old defaults gets them; to keep them off set `admissionPolicy.enabled=false`
and `networkPolicy.enabled=false`.

What happens, in order:

1. **The CRD** is upgraded with the chart. With `crds.enabled: false` apply
   `deploy/crd/egresses.yaml` of the new version *before* the upgrade: the
   schema must be at least as new as the operator.
2. **The operator** pods are replaced one at a time (a leader change), and
   the new operator updates the **controller** of every object. While a
   controller restarts the object keeps its last known state for up to a
   minute ([Operations](#operations)). Proxy traffic does not pass through
   the operator or the controller and is not interrupted.
3. **The instances** of the objects that do not set `spec.image` get the new
   version as a rollout: one canary instance is replaced and verified, and
   then the rollout **waits for promotion** (`status.rollout.phase:
   waiting_promotion`) until someone says so:

   ```sh
   kubectl get egress -A                                   # which objects wait
   kubectl -n <ns> annotate egresses.watari.ifzenelse.space <name> watari.ifzenelse.space/promote=v<new version> --overwrite
   ```

   The ready command is in `status.rollout.hint`. `spec.rollout.promote:
   auto` in the object removes the wait; a version written there promotes
   exactly that version. Until promoted, one instance runs the new version
   and the others the old one, which is a supported state.

Which versions of the operator, the controller, the instances and the agent
work together, and which configuration each of them reads meanwhile, is in
[Upgrades and version skew](#upgrades-and-version-skew).

**Rollback.** `helm rollback watari -n watari-system` returns the operator
and its image, and the instances roll back the same way (a rollout, without
gates when returning to the previous version). The CRD, being a template,
returns to the previous schema too: a field that only the newer schema
knows is dropped from an object the next time the object is written, so
stop using such fields before rolling back. With `crds.enabled: false` the
CRD is yours and is not touched.

**Another release name or namespace.** Helm installs an object only if it
carries no other release's ownership annotations, and the kept CRD does.
Before `helm install` under a new name or into another namespace, hand the
CRD over:

```sh
kubectl annotate crd egresses.watari.ifzenelse.space --overwrite \
  meta.helm.sh/release-name=<new release> meta.helm.sh/release-namespace=<new namespace>
```

Then uninstall the old release (`helm uninstall` leaves the CRD, the Egress
objects and everything the operator created for them: their owner is the
object) and install the new one with the same values. A new release name renames the cluster-wide roles
([Names and several releases](#names-and-several-releases)): the controllers
of existing objects lose their permissions until the old-named role exists
again, so keep the name (or set `fullnameOverride` to the old base) when
objects exist.

### Uninstall

The order matters: the operator has to be running while the objects are
deleted, because deleting an object releases its slots on the VPN servers.

```sh
# 1. the objects, and wait until they are gone
kubectl delete egresses.watari.ifzenelse.space --all -A --wait
# 2. the operator
helm uninstall watari -n watari-system
# 3. optional: the CRD (kept by helm.sh/resource-policy: keep while crds.keep is true)
kubectl delete crd egresses.watari.ifzenelse.space
kubectl delete namespace watari-system
```

Step 1 is bounded. For every object the finalizer
`watari.ifzenelse.space/release-slots` waits until the controller has
released the slots, at most `spec.deletion.timeout` (5 min by default); when
the controller is already gone (its namespace is being deleted), at most
30 s. After that the object is removed in any case, with a Warning event,
and whatever is left at the agent expires with the lease (24 h). The
release does not depend on the object being valid: an object the operator
refuses (`InvalidSpec`, a RoleBinding of another owner) still has its
slots released when it is deleted.

The wait is only for agents where something can be released. Each agent
is asked at once when the deletion starts; it is done when

- it answers and the cluster's slots there are released (or there were
  none);
- it refuses the controller's key (`NotRegisteredAtAgent`): the key is not
  a client there, so it owns nothing there — and could release nothing;
- it does not answer, or refuses the controller's address
  (`AgentSourceNotAdmitted`), and the cluster has never had a slot there:
  neither the controller nor `status.peers.slotsHeldAt` (the servers where
  the controller has reported slots, kept for the life of the object)
  knows of one.

So an object that was never registered at its agents is deleted in
seconds. An agent that does not answer where the cluster did have slots is
waited for up to the timeout; the `SlotsReleaseTimeout` event then names the
servers and the command that removes what is left, on each of them as root:
`runuser -u bannin -- bannin delete -cluster <status.peers.cluster> -yes`.

If something is stuck:

- **Slots need not be released** (the VPN server is gone, or you will clean
  it yourself): set `spec.deletion.releaseSlots: false` and delete the
  object; it goes at once.

  ```sh
  kubectl -n <ns> patch egresses.watari.ifzenelse.space <name> --type merge -p '{"spec":{"deletion":{"releaseSlots":false}}}'
  ```

- **The operator is not running** (it was uninstalled first), and the
  object stays in `Terminating`: nobody is left to remove the finalizer.
  Either install the operator again and let it finish, or remove the
  finalizer by hand:

  ```sh
  kubectl -n <ns> patch egresses.watari.ifzenelse.space <name> --type merge -p '{"metadata":{"finalizers":null}}'
  ```

  The same applies to `kubectl delete crd` hanging: it waits for the
  objects, and they wait for the finalizer.
- **Slots left on a VPN server** after either shortcut count against the
  agent's limits until the lease runs out. To free them at once, on the
  server as root: `bannin client remove <name> -delete-slots -yes` (the
  slots of the client's clusters, then its registration), or for one
  cluster `runuser -u bannin -- bannin delete -cluster <value> -yes`
  (`bannin list -cluster <value>` shows what is there; the value is what
  `status.peers.cluster` was).

`helm uninstall` alone, with objects left, removes the operator and the
roles of the controllers: the instances keep proxying, but nothing
reconciles them and the controllers lose their Kubernetes permissions.
Reinstalling the chart under the same name picks the objects up again.

### GitOps

Keep two units: the operator (this chart) and the `Egress` objects, with
the second depending on the first — the objects need the CRD and, on
removal, a running operator. The CRD is a template of the chart, so no
separate CRD unit is needed.

**Flux.** A HelmRelease for the chart inside one Kustomization, the objects
in another that depends on it:

```yaml
apiVersion: source.toolkit.fluxcd.io/v1
kind: OCIRepository
metadata: {name: watari, namespace: watari-system}
spec:
  interval: 1h
  url: oci://ghcr.io/ifzenelse-team/charts/watari
  ref: {tag: <version>}                   # an exact version, see below
  layerSelector:                          # a Helm chart: hand the chart archive to the HelmRelease as it is
    mediaType: application/vnd.cncf.helm.chart.content.v1.tar+gzip
    operation: copy
  verify:                                 # optional: the cosign signature of the chart
    provider: cosign
    matchOIDCIdentity:
      - issuer: ^https://token\.actions\.githubusercontent\.com$
        subject: ^https://github\.com/ifZenElse-team/watari/\.github/workflows/release\.yml@refs/tags/v.+$
---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata: {name: watari, namespace: watari-system}
spec:
  interval: 1h
  chartRef: {kind: OCIRepository, name: watari}
  values:
    image:
      digest: sha256:<image digest>       # after cosign verify of the image by hand (Verifying signatures)
---
# in the repository of the cluster: two Kustomizations
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: watari-operator, namespace: flux-system}
spec:
  interval: 1h
  path: ./watari/operator                 # the namespace, OCIRepository and HelmRelease above
  prune: true
  wait: true                              # ready only when the HelmRelease is
  sourceRef: {kind: GitRepository, name: cluster}
---
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: watari-objects, namespace: flux-system}
spec:
  dependsOn: [{name: watari-operator}]
  interval: 1h
  path: ./watari/objects                  # the Egress objects and their Secrets
  prune: true                             # removing an object from git deletes it and releases its slots
  sourceRef: {kind: GitRepository, name: cluster}
```

- **An exact version** in `ref.tag`, not a range such as `semver: "1.8.x"`:
  every new chart starts a rollout of every egress (and waits for
  promotion), so an upgrade is a change you make on purpose — edit the tag
  in git.
- **`layerSelector`** is needed for a Helm chart in an OCI repository: the
  default selector looks for a Flux artifact layer and extracts it, while
  the HelmRelease needs the chart archive (`.tgz`) as it is.
- **`verify` covers the chart only.** The image is not verified by Flux:
  verify it with `cosign verify` by hand ([Verifying signatures, air-gapped
  install](#verifying-signatures-air-gapped-install)) and pin the verified
  digest with `image.digest`; update the tag and the digest together.
- No `clusterName` here: it is not required (the default peers clusters
  already differ between Kubernetes clusters); set it only for readable
  values at a VPN server shared by several Kubernetes clusters ([Several
  Kubernetes clusters on one VPN server](#several-kubernetes-clusters-on-one-vpn-server)).

To remove the installation, delete `watari-objects` first and wait for the
objects to go, then `watari-operator`.

**Argo CD.** Two Applications (or one app-of-apps with sync waves): the
chart, and the objects with `SkipDryRunOnMissingResource=true` so that a
first sync does not fail while the CRD is not there yet. Notes:

- Argo CD renders the chart with `helm template` and applies the result; it
  does not run Helm's uninstall logic. Do not rely on `crds.keep` there:
  deleting the Application with cascade deletes the CRD and with it every
  Egress object. Delete the objects' Application first, then the chart's;
  or manage the CRD in an Application of its own (`crds.enabled: false`)
  with pruning off.
- Argo CD has no health check for the `Egress` kind built in: an object is
  "Healthy" as soon as it is applied, so a sync wave does not wait for the
  verdict.
- Two Applications of this chart with the same release name collide in the
  cluster-wide names ([Names and several releases](#names-and-several-releases)).

**Fields that belong to the controllers, not to git.** The chart and the
operator leave them out of what they apply, so a correct three-way or
server-side diff shows no drift; when a tool reports one, or replaces
objects instead of patching them, tell it to ignore:

- `subjects` of the ClusterRoleBinding `<base>-operator-controller-nodes`:
  the operator keeps the list equal to the controllers of the objects. The
  chart renders the binding without the field.
- `spec.replicas` of the instance StatefulSet `<name>`: the controller
  scales it. The StatefulSet is created by the operator and is not in git;
  this matters only if you export operator-created objects into git, which
  you should not.

```yaml
# Argo CD Application
spec:
  ignoreDifferences:
    - group: rbac.authorization.k8s.io
      kind: ClusterRoleBinding
      name: watari-operator-controller-nodes
      jsonPointers: [/subjects]
    - group: apps
      kind: StatefulSet
      jsonPointers: [/spec/replicas]
  syncPolicy:
    syncOptions: [RespectIgnoreDifferences=true]
---
# Flux HelmRelease, when drift detection is on
spec:
  driftDetection:
    mode: enabled
    ignore:
      - paths: [/subjects]
        target: {kind: ClusterRoleBinding, name: watari-operator-controller-nodes}
```

**Promotion under GitOps.** After an upgrade of the chart the instances
wait for promotion ([Upgrade](#upgrade)). Choose one way per object and keep
to it, because the annotation overrides the field:

- *in git*: `spec.rollout.promote: v1.8.1` in the manifest — the promotion
  is a reviewed commit; `spec.rollout.promote: auto` where no gate is
  wanted (a test cluster);
- *by hand*: the annotation `watari.ifzenelse.space/promote=v1.8.1` set with
  `kubectl annotate`. GitOps tools do not remove an annotation they did not
  set, so it stays and keeps overriding `spec.rollout.promote`: the next
  version needs a new value, or remove it with `kubectl -n <ns> annotate
  egresses.watari.ifzenelse.space <name> watari.ifzenelse.space/promote-`.

The annotation stays on the object after the rollout (nothing removes it,
Flux neither: it is not in git and Flux does not prune fields it does not
manage). That is harmless: it promotes only the version it names, so the
next version waits at the gate again until the annotation names it — or
the gate is passed in git. To keep the promotion in git instead, put the
annotation (or `spec.rollout.promote`) into the manifest in the same commit
as the new version (`spec.image.tag`, or the chart version for an object
without `spec.image`); the canary is still verified before the rest
follow. If a tool removes the annotation in the middle of a rollout, the
rollout pauses at the gate (`waiting_promotion`): the instances already on
the new version stay on it, nothing goes back, and setting the annotation
(or the field) again continues it.

## Permissions and threat model

The price of the default layout is that the operator has its permissions in
every namespace. They are kept to what it does, and everything that RBAC
cannot narrow is listed below together with what the admission policies
add.

### Operator

`watch.mode: all` — a ClusterRole `<release>-operator`; `own`/`list` — a Role
`<release>-operator` in each watched namespace. The same rules:

| Resource | Verbs | Why |
|---|---|---|
| `egresses` | get, list, watch, patch | objects; the finalizer (merge patch) |
| `egresses/status`, `egresses/finalizers` | update | status; the finalizer (needed for ownerReferences with blockOwnerDeletion) |
| `configmaps` | get, create, patch, delete | instance and controller configurations. delete — the configurations of an earlier operator version once no pod reads them (own objects only: the owner is checked) |
| `services`, `networkpolicies` | get, create, patch, delete | delete — the web UI Service and the NetworkPolicies when they are disabled (own objects only: the owner is checked) |
| `statefulsets`, `deployments`, `poddisruptionbudgets` | get, create, patch | instances, controller, PDB, all by server-side apply (`patch`); no `update`. No delete: the garbage collector removes them |
| `secrets` | **create** | create only: the peers client key pair and the web UI session key. The operator cannot read Secrets — the key pair fingerprint is reported by the controller |
| `events` | create | events on objects |
| `serviceaccounts` | get, create | the controller's ServiceAccount `<name>-controller` (owned by the Egress) |
| `rolebindings` | get, create | its RoleBinding to the controller role. Never update or delete: an existing binding is not changed |
| `clusterroles` (`all`) / `roles` (`own`, `list`) | **bind** by name | only the controller role `<release>-operator-controller` can be bound: the API server refuses a binding to any other role whose permissions the operator does not hold itself (RBAC escalation check) |

Plus one cluster-wide read, for the cluster identifier in the default peers
cluster ([The peers cluster](#multiple-objects)). In `all` mode it is part
of the ClusterRole; in `own`/`list` modes it is part of the small ClusterRole
`<release>-operator-nodes-binding` below, so with `controllerNodeAccess:
false` the operator does not have it and works without the identifier:

| Resource | Verbs | Why |
|---|---|---|
| `namespaces` | get **by name** (`kube-system`) | the UID of that one Namespace object identifies the Kubernetes cluster. No list, no other namespace, nothing inside the namespace |

Plus, with `controllerNodeAccess` (in `own`/`list` modes as a separate small
ClusterRole `<release>-operator-nodes-binding`):

| Resource | Verbs | Why |
|---|---|---|
| `clusterrolebindings` | get, update **by name** (`<release>-operator-controller-nodes`) | keeps the subjects of the node-reader binding equal to the controllers of the objects it sees |
| `clusterroles` | **bind** by name (`<release>-operator-controller-nodes`) | needed to change that binding's subjects; only the node-reader role |

And in the release namespace: `leases` — create; get, update by name (leader
election).

What the operator **cannot** do (checked with `kubectl auth can-i
--as=system:serviceaccount:watari-system:watari-operator` in the end-to-end
run, `all` mode): read or list Secrets (`get`/`list secrets` — no); create
pods or `pods/exec`; read pods; delete Deployments or StatefulSets; create,
change or delete Roles and ClusterRoles; change or delete RoleBindings;
create ClusterRoleBindings or change any other than its node-reader
binding; bind `admin`, `cluster-admin` or any role but the two named ones;
`escalate`; create ServiceAccount tokens (`serviceaccounts/token`);
impersonate; read nodes; create or delete namespaces.

What RBAC **cannot** narrow: object names are chosen by the users (Egress
names), so `resourceNames` is impossible for everything except the
Lease, the node-reader binding and the bindable roles (on `create` the
authorizer does not even know the name); RBAC does not look at labels,
owners or object contents. The operator needs no permissions on CRDs — the
chart installs the CRD.

### Controller (ServiceAccount `<name>-controller`, one per Egress)

The operator creates it in the object's namespace together with a
RoleBinding to the controller role `<release>-operator-controller`
(ClusterRole in `all` mode, a Role in each namespace otherwise), so a
controller acts only in its own namespace even though the role is a
ClusterRole: `statefulsets` list/watch, `statefulsets/scale` get/update,
`daemonsets` list/watch/create/update/delete, `pods` list/watch,
`pods/eviction` create, `configmaps` list/watch, and the marker verb
`watari-controller` on `egresses` (no API server acts on it; the admission
policies recognize a controller by it) — the same as in a
file-based installation (`docs/reference.md`, "Controller permissions"),
without `resourceNames` (names depend on the Egress name). The controller
uses `configmaps` only for its own configuration: it watches the ConfigMap
it mounts (named in `WATARI_CONFIGMAP`, by `fieldSelector`) so that a change
of the object applies within seconds rather than when the kubelet refreshes
the file. Without `resourceNames` the right covers every ConfigMap of the
namespace; that adds nothing a controller token could not already get, as
it may create a DaemonSet there that mounts any ConfigMap (and is narrower
than that: no Secrets, no writes). With `controllerNodeAccess`: `nodes`
list/watch through the node-reader ClusterRoleBinding. A join token
(`agent.joinTokenSecretRef`) is a file mounted by the kubelet, like the other
secrets of the controller. No Secrets, no ConfigMap writes, exec or pod
creation (checked with `kubectl auth can-i` in the end-to-end run: `update
daemonsets` in another namespace — no; `watch configmaps` in its own
namespace — yes, in another — no).

### Who may create and change Egress objects

With `rbac.aggregate` (the default) the chart adds `Egress` objects to the
built-in roles through aggregation: whoever has `admin` or `edit` in a
namespace may create, change and delete the objects there, whoever has
`view` may read them. Without it only a cluster-admin can.

**Write access to `Egress` objects** — `create`/`update` on `egresses` in a
namespace — **is equivalent to administering that namespace**. Grant it as
you would grant `admin` there, not as a harmless "may configure the proxy".
That is why the chart aggregates it to `admin` and `edit`, who can already
run pods and read Secrets there, and to nobody else; where namespace
editors must not create the objects, set `rbac.aggregate: false` and bind a
role of your own. The author of an object controls:

- `spec.image` is any image: the operator runs it as the instances (and the
  instances only; the controller always runs the operator's own image);
- `spec.tunnels.keysSecretName` (a whole Secret, with a `keySource: file`
  server), `notifications.telegram.tokenSecretRef`,
  `notifications.queue.redis.passwordSecretRef` and
  `notifications.queue.redis.tls.caSecretRef` (one key each) name any
  Secret of the namespace, and the kubelet mounts it into the instance
  pods — the pods of that image, so the author of the object can read every
  Secret of the namespace. (The other references — UI password and session
  key, peers client key pair and CA, join tokens — are mounted into the
  controller, which runs the operator's image.);
- the pods are the author's own: node placement, tolerations, labels,
  annotations and resources are passed through.

What the operator does **not** hand out by default is more than a pod of
that namespace could have anyway: the instances have no ServiceAccount
token, no host namespaces, no `hostPath`, and the passed-through
`spec.copies.securityContext` / `podSecurityContext` are refused when they
ask for `privileged`, `allowPrivilegeEscalation`, added capabilities, a
non-default `procMount`, `Unconfined` seccomp/AppArmor profiles (the AppArmor
one also as an `unconfined` pod annotation in `spec.copies.podAnnotations`)
or Windows `hostProcess` (the object gets `Reconciled=False`, reason `InvalidSpec`,
with the field named, and nothing of it is applied; objects already running
keep running as they were). The cluster administrator lifts this refusal
for the whole operator with the chart value `allowUnsafeSecurityContext:
true` (operator flag `-allow-unsafe-security-context`, environment
`WATARI_ALLOW_UNSAFE_SECURITY_CONTEXT`); then write access to Egress is
node-level access. The check does not look at `runAsUser`, `runAsNonRoot`
or a context that merely leaves `allowPrivilegeEscalation` out: enforce
those with **Pod Security Admission** — label the namespaces that hold
Egress objects `pod-security.kubernetes.io/enforce: restricted`; the
default pods of an Egress pass that level.

### Threat model: what a stolen token allows

- **Operator token, `watch.mode: all`.** Changing Egress objects in any
  namespace, and creating StatefulSets/Deployments with an arbitrary pod
  template in **any namespace** (including `kube-system`) — that is, running
  one's own pod with any ServiceAccount of that namespace and mounting any
  Secret of it as a volume, so indirectly reading Secrets and acting with
  any ServiceAccount of the cluster. Also: creating Secrets (including
  `kubernetes.io/service-account-token` ones, which a pod could mount),
  Services, ConfigMaps, NetworkPolicies anywhere; deleting Services,
  ConfigMaps and NetworkPolicies anywhere (denial of service; a ConfigMap
  it could already overwrite); creating RoleBindings that
  bind any ServiceAccount to the controller role (DaemonSets, scale,
  eviction in that namespace). This is the unavoidable price of an operator
  that creates workloads in other namespaces (CloudNativePG and others have
  the same); the measures are below.
- **Operator token, `own`/`list`.** The same, limited to the watched
  namespaces: hence `own` with a dedicated namespace is the least-privilege
  choice when one namespace is enough.
- **Controller token.** Creating a DaemonSet with an arbitrary template in
  its own namespace (a pod on every node), evicting pods, changing the
  instance count there; reading the node list and the ConfigMaps of its
  namespace.
- **Service ports without authentication.** Port 9090 of the instance
  (`/status`, `/metrics`, `PUT /v1/tunnels/{upstream}`) and of the controller
  (`/status`, `/v1/replica`) are closed by the NetworkPolicy the operator
  creates by default: instances accept only the controller of their own
  Egress; the controller accepts its replicas and the operator pods of the
  operator namespace. Spoofing tunnel parameters does not divert traffic
  (the instance checks the server key against the pinned one) and does not
  replace the far-side DNS (the operator pins `tunnels.dns` in the instance
  configuration; with `tunnels.dnsFromServer: true` it does not, and the
  DNS of that upstream can be replaced until the controller's next check,
  which compares the DNS the instance reports with the agent's and
  delivers the parameters again) — what remains is denial of service. For a CNI without NetworkPolicy, set
  `proxy.networkPolicy.enabled: false`; the ports are then open to all pods
  in the cluster: this is a conscious risk.
- **A pod with the controller's labels.** The controller replicas do not
  authenticate each other. They find one another through the headless
  Service (selected by pod labels), and the leader is the replica with the
  lowest address that answers `/healthz`; the NetworkPolicies also tell the
  controller by its labels. So whoever can create a pod in the namespace of
  an Egress can give it the controller's labels and (a) pose as the leader:
  the real replicas become followers and stop what only the leader does —
  registering and renewing slots at the VPN servers (after
  `peers.lease_ttl` without renewal the agents delete them: the tunnels to
  those servers are lost), delivering parameters, the "no healthy
  instances" alert; (b) reach the service port of the instances as "the
  controller" (see the previous item: denial of service, no diversion of
  traffic). It cannot make the instances use another server or read keys
  this way. The right to create pods in that namespace is therefore the
  right to stop this egress — it already is, such a pod can mount the key
  Secret; keep an Egress in a namespace where only its administrators
  create pods (`watch.mode: own`: the operator's namespace). A Lease in the
  Kubernetes API would close (a), at the price of the controller depending
  on the API for its main job; this is not done.
- **Metrics port.** Prometheus does not get the service port: with
  `metrics.enabled` the instances and the controller serve `GET /metrics`
  (and nothing else, read-only) on port 9091, and the NetworkPolicies open
  only that port to `metrics.from` (empty: to everyone who can reach the
  pods). Whoever reads it learns the names of instances and upstreams, their
  health, traffic and connection counters; no secrets and nothing to change.
  Off by default: nothing listens on 9091.
- **Proxy without authentication.** Whoever reaches 8888/1080 can use the
  egress. By default only pods in the namespace of this Egress can; others
  are listed in `proxy.networkPolicy.from`. `allowedClients` is a second line
  of defence by address.
- **The web UI** listens on HTTP — expose it only through an Ingress/Gateway
  with TLS (`SECURITY.md`), and list that proxy in `ui.trustedProxies`
  (cookie `Secure`, per-client login limit). A logout is shared between the
  controller replicas; a replica that was unreachable or started later still
  accepts a copied cookie until `ui.sessionTTL`.

### Admission policies

`admissionPolicy.enabled` (on by default; Kubernetes ≥ 1.30) installs
ValidatingAdmissionPolicies with their bindings; they close most of what
RBAC cannot. What a violation does is `admissionPolicy.validationActions`:

- `[Warn, Audit]` (the default): the request passes; the client gets a
  warning, and the operator logs it (`"msg":"Kubernetes API warning"` with
  the policy and the rule), the audit log gets an annotation, the API
  server counts it (`apiserver_validating_admission_policy_check_total`,
  `enforcement_action="warn"`). Nothing is refused, so no rule can stop the
  reconciliation of a running egress — not on an upgrade that turns the
  policies on, not with another admission component (a mutating webhook or
  a policy engine) that rewrites pod templates, not for an object in a
  namespace the policies exclude (`deniedNamespaces`).
- `[Deny]` (or `[Deny, Audit]`): a violation is refused; this is what stops
  a stolen token. Set it once the operator log has shown no `Kubernetes API
  warning` for a while (every object is written at least on each resync):
  `--set 'admissionPolicy.validationActions={Deny}'`. The end-to-end run
  runs every step under `Deny`.

`Deny` and `Warn` exclude each other (Kubernetes refuses the pair).
`failurePolicy` is `Fail`: an error in evaluating a rule counts as a
violation and gets the same action. Off: `admissionPolicy.enabled: false` —
for an install with namespace rights only (the policies are cluster-wide
objects) or where another policy engine enforces the same.

The rules:

- **Operator** (requests of the operator ServiceAccount only). Nothing in
  `admissionPolicy.deniedNamespaces` (`kube-system`, `kube-public`,
  `kube-node-lease`); with `admissionPolicy.namespaceLabel: key=value` only
  in namespaces with that label (label the namespaces that hold Egress
  objects — then a stolen token reaches no other namespace). Every object it
  creates, changes or deletes must have a controlling Egress owner (an
  object claiming a non-existent owner is also removed by the garbage
  collector within seconds) and, except Services, the label
  `app.kubernetes.io/managed-by: watari-operator` (`spec.proxy.service.labels`
  of an object may replace that label on its proxy Service). A change must
  find that owner already in place: a request that adds the label and an
  Egress owner to an object the operator does not own is refused (the
  label is not required of the object before the change). Pod templates:
  no `hostNetwork`/`hostPID`/`hostIPC`, no `hostPath` volumes, no init
  containers, and — unless the operator runs with
  `allowUnsafeSecurityContext`, which lifts the same check in the operator —
  no privileged containers, no `allowPrivilegeEscalation: true`, nothing in
  `capabilities.add`, no `procMount` other than `Default`, no `Unconfined`
  seccomp or AppArmor profile (also as the pod annotation); the controller
  Deployment runs as its own ServiceAccount `<name>-controller` only;
  the instance StatefulSet without a ServiceAccount token. Secrets: only
  `kubernetes.io/tls` and `Opaque` (not ServiceAccount tokens). RoleBindings:
  only `<x>-controller` binding the ServiceAccount of the same name in
  the same namespace to the controller role.
- **Controller** (a ServiceAccount named `<name>-controller` —
  `watari-controller` of a file-based installation too — that holds the
  marker verb `watari-controller` on `egresses`, which only the controller
  role grants, and may not delete namespaces: the name alone is common,
  other software has `*-controller` accounts, and the marker alone is held
  by every administrator with all verbs): only the instance
  DaemonSets (owner annotation, set label, name `*-node`), and their pod
  template is held to the same rules as the operator's pod templates above,
  without a ServiceAccount token (`automountServiceAccountToken: false`, no
  ServiceAccount of its own) — the template the controller really writes is
  a copy of the instance StatefulSet's and passes.

The policies have no parameter resources on purpose: Kubernetes resolves
the parameters of a binding before its `matchConditions`, so a binding
"the namespace must contain an Egress" (`parameterNotFoundAction: Deny`)
would deny every user's requests in all other namespaces — found and
dropped during the end-to-end run. What remains with the policies on:
in an allowed namespace (without `namespaceLabel`: any but the denied
ones), a stolen operator token can still run a non-privileged pod
(briefly, until the garbage collector removes it, if no Egress owns it)
under a ServiceAccount named `…-controller`, with any image and any
Secret of that namespace mounted, and change or delete the egress objects
there. A stolen controller token can still run a non-privileged pod
without a ServiceAccount token on every node of its namespace's reach (a
DaemonSet named `…-node`, any image, any Secret of that namespace mounted,
any node selector and tolerations). "Non-privileged" here means: no host
namespaces, no `hostPath`, no added capabilities, no explicit privilege
escalation; the policies do not require `runAsNonRoot`, dropped
capabilities or `allowPrivilegeEscalation: false` (a template may leave
them out and run as root with the runtime's default capabilities) — Pod
Security Admission `restricted` on the namespace does. Verified in the end-to-end run (server-side dry run as the
operator: a Deployment in `kube-system`, a Deployment in an unlabelled
namespace, a Deployment without the label, a `service-account-token`
Secret, a Secret without the label, a RoleBinding of `default`, a
RoleBinding to `admin`, deleting `kube-dns`, deleting a foreign Service in
an Egress namespace, a privileged `hostNetwork` Deployment with a correct
owner, a Deployment under another ServiceAccount — all denied; and every
other step of the run works with the policies in `Deny`; the `upgrade`
step checks that the objects of the released version pass them as they
are, and that the defaults never refuse or warn during the upgrade). Pod
Security Admission (`restricted`) on the Egress namespaces is a good
addition.

### The operator NetworkPolicy

`networkPolicy.enabled` (on by default) puts a NetworkPolicy on the
operator pods: **ingress only**, to the service port 9090 (metrics and the
kubelet's probes), from `networkPolicy.metricsFrom` (empty: from
everyone); every other port is closed. Without a CNI that enforces
NetworkPolicy it has no effect.

Egress is **not** restricted, on purpose. The operator talks to the API
server, to DNS and to the `/status` port of every controller; the API
server is the hard part. Whether a policy sees the `kubernetes` Service
address (port 443) or the endpoint behind it (usually a host-network
address, port 6443 on kubeadm and k3s) depends on the CNI and its mode
(kube-proxy or eBPF service handling); Cilium does not match the API server
by `ipBlock` at all (it needs its own `toEntities: kube-apiserver`), and a
managed control plane changes its addresses. A rule that is wrong in one of
these cuts the operator off the API server — every object then stops being
reconciled — so the chart leaves egress open rather than guess. Restrict it
with a policy of your own for your CNI (Calico: the endpoint address and
6443; Cilium: `toEntities: [kube-apiserver]`), keeping DNS (53) and the
controllers' port 9090 in the namespaces of the Egress objects.

Other measures: `watch.mode: own` or `list` when cluster-wide management is
not needed.

## Operations

**Instance rollout.** Change the image (`spec.image.tag`) or any pod template
setting → the controller recreates the canary, verifies it for
`rollout.soak` and waits for promotion (`status.rollout.phase:
waiting_promotion`, condition `Progressing` with reason
`RolloutWaitingPromotion`, a ready-to-run command in `status.rollout.hint`):

```sh
kubectl -n watari annotate egresses.watari.ifzenelse.space watari watari.ifzenelse.space/promote=v1.6.0 --overwrite
# or in git (GitOps): spec.rollout.promote: v1.6.0
kubectl -n watari get egress watari -w        # ROLLOUT: promoting → done
```

The annotation takes precedence over `spec.rollout.promote` (convenient when
spec is managed by GitOps). `promote: auto` means no gates.
`status.rollout.message`, the web UI and `/status` of the controller say the
same in words, in terms of the object: "…awaiting promotion: annotate the
Egress object with watari.ifzenelse.space/promote=v1.6.0 (or set
spec.rollout.promote: "v1.6.0")"; while the annotation is set to another
value, only the annotation is named, because it overrides the field. After
the promotion the rollout history says how it was promoted: "promoted on
the Egress object: annotation watari.ifzenelse.space/promote=v1.6.0" (or
"… spec.rollout.promote: v1.6.0"). Rollback: set the
previous tag back (instances return in the same order, without gates).
Upgrading the operator itself (`helm upgrade`) updates the controllers and —
if `spec.image` is not set — the instances (also as a rollout with gates);
see [Upgrade](#upgrade) for the steps and
[Upgrades and version skew](#upgrades-and-version-skew) for how the old and
new versions run side by side meanwhile.

**Probe events during a rollout are expected.** Every new instance (a
rollout, a scale-up, a node added in daemonset mode, a restart) answers
`503` on its readiness probe (`/readyz`) until its first tunnel is healthy:
it is not ready to carry traffic before that. Kubernetes records each of
these answers as a `Readiness probe failed` Warning event of the pod; the
probe runs every 5 s, so a new pod typically gets 3–4 of them (as measured
in production updates), and then becomes ready. Two other events are
expected now and then: a startup probe that times out once on `/healthz`
(`context deadline exceeded`) while the node is busy (the startup probe
allows 30 failures, one a second), and one refused readiness probe of an
instance or a controller replica that is stopping (its listener has just
closed, a moment before the pod is gone). None of them affects traffic:
the Service sends connections only to ready pods, and a stopping pod is
already out of it. They are a problem only when they do not stop: the pod
does not become ready within about a minute (`kubectl get pods`: `READY
0/1`, the readiness events keep coming), it restarts (the liveness probe or
the startup probe failed for good), or the object says so itself: the
verdict is not `ok`, `Ready` is `False`, or the rollout stops
(`status.rollout.phase: stopped`, with the instance and the reason). While
a rollout or a scale-up runs normally, the verdict stays `ok` and
`Progressing` is `True`.

**Instance count and mode.** `spec.copies.count` and `spec.copies.mode` are
changed by editing the object; switching fixed ↔ daemonset happens without
downtime (new instances come up first). The StatefulSet instance count is
managed by the controller (`scale`): the operator does not apply the
`spec.replicas` field (on creation it hands it over to a separate field
manager). The instance PDB has `minAvailable` = instances − 1 (recomputed
from the controller state; while the controller is unreachable or has just
started, the last number it told is kept).

**How soon a change of the object applies.** The operator writes a change
of `spec` (or of the promote annotation) into the ConfigMaps at once; who
reads it, and how, decides when it is acted on:

| Change | Read by | Applied |
|---|---|---|
| `copies` (count, mode, min, grace periods), `rollout` and the promote annotation, `peers` and `servers[].agent`, `controller.degradeOn`, `notifications.telegram` alert settings, `logLevel`/`language` of the controller | the controller, through the API (it watches its own ConfigMap) | read within seconds (in the end-to-end run: the new instance count within 20 s of the edit, also for 3 → 2 → 3 back to back, and a promotion acted on within 20 s); then the object status follows within 2 s. **`copies.count`** (fixed mode) is acted on at once, whatever `copies.changeInterval` says: the interval damps the changes nobody asked for one by one (the node count, the capacity of the nodes, the further steps of a scale-down), not an edit. It still waits for what makes a change unsafe: a previous change that Kubernetes is still carrying out (an instance being removed), a rollout, the readiness of the remaining instances (for a scale-down, one instance at a time; its further steps wait for `changeInterval`); and a controller that has just restarted keeps the interval. While it waits, `status.copies.pending`, the `Progressing` condition (`ScalingPostponed`), `status.message`, one `ScalingPostponed` event, `/status` (`planned.waiting`) and the web UI ("Planned changes") say what waits, why and until when |
| `tunnels`, `health`, `exitDetection`, `proxy` limits and lists (`maxConnections`, timeouts, `allowedClients`, `connectPorts`, `allowedDestinations`, `selection`), server `endpoint`/`title`/location, a new or removed server for the instances, `notifications` of the instances, `logLevel`/`language` of the instances | the instances, from the mounted file | when the kubelet refreshes the file: typically within a minute, up to about 90 s (its sync period plus jitter; 60–80 s were measured), then within the instance's 5 s re-read. No restart |
| anything in the pod template (`image`, resources, ports, placement, security context, `terminationGracePeriodSeconds`) | new pods | through a rollout (canary, promotion gate) — see above |
| `notifications.queue` (the instances' Redis) | the instances, from the mounted file | read like the row above, but used only after an instance restarts (its `/status` says `restart_needed`) |
| the content of a Secret (UI password, join token, bot token) | a file mounted by the kubelet | within about a minute (the same refresh as for a ConfigMap) |

The instances have no access to the Kubernetes API by design, so their
settings cannot take the fast path: the controller could tell them "your
configuration changed", but they would still read the same stale file, and
delivering the configuration itself over their service port would open an
unauthenticated write path. So a change for the instances takes up to
about a minute and a half. The controller keeps the mounted file as the
start-up source and as the fallback while the API is unreachable (then its
own changes take as long as the instances').

**Node maintenance** works as described in `docs/reference.md` ("Planned
operations"): cordon/drain do not make the verdict degraded within the time
limits.

**What a restart of an instance does to connections.** A pod that is being
replaced (a rollout, a node drain, a scale-down) first sleeps 5 s (`preStop`)
while it is taken out of the Service, then gets SIGTERM: it stops accepting,
and the connections it already carries run for up to 25 s more, after which
they are closed (the pod's grace period is 35 s,
`copies.terminationGracePeriodSeconds`). A tunnel that a client keeps open
between its requests (an HTTP connection pool) is closed as soon as it is
quiet after a response, so the client's next request goes through another
instance instead of being cut in the middle at the end (since 1.9.1; a
client speaking HTTP/2 inside TLS, since 1.10.0 — before, its tunnel was
cut at the end, see below). A
long-lived CONNECT stream (a
download, a WebSocket) through that instance is therefore cut about 30 s
after the pod was told to stop, and the client has to reconnect; it then
lands on another instance. A larger grace period extends the draining: the
instance waits for the connections the grace period minus 10 s (the 5 s of
`preStop` and 5 s to exit), so `terminationGracePeriodSeconds: 315` lets
them run for 5 minutes. A grace period below 35 s does not shorten the 25 s
(Kubernetes then stops the pod at the end of the grace period). A rollout touches one instance at a time, so with two or
more instances new connections always have somewhere to go.

**Clients that keep their connections (keep-alive).** An HTTP client's
pool keeps one tunnel per connection (CONNECT to an `https://` destination,
or SOCKS5) and sends request after request through it. When the instance
carrying the tunnel is replaced, it closes the tunnel at a moment the
connection waits for the client's next request, HTTP/1.1 and HTTP/2
alike, and leaves a request in flight to finish (`docs/reference.md`,
"Shutdown", has the rules and the cases they cannot tell). It does so as
soon as it gets SIGTERM, that is after the 5 s of `preStop`, by which time
the pod is out of the Service's endpoints: closing earlier would send the
client's new connection back to the same instance. From then on it relays
nothing more on such a tunnel, so a request sent into it never reaches the
destination.

What the client sees depends on its HTTP stack. Most drop a pooled
connection the server has closed before they reuse it; but the close can
cross the client's next request on the wire, and that request then fails
on the reused connection before any response byte ("connection reset",
"server closed the connection", "broken pipe", "Remote end closed
connection without response"). **A client should retry a request that
failed on a reused connection before any response byte, on a new
connection.** Outside the HTTP/2 cases named in the reference such a
request has not reached the destination; still, retry a request that is
not idempotent only where a duplicate is harmless (or send an idempotency
key). Measured on a production update that replaced three instances one
by one, a request a second per client: a client that reuses one kept
connection by hand and does not retry, 4 failed requests of 1028; with
none failed, a new connection per request (511 requests), POSTs without a
retry on new connections (507), a client that retries (988), HTTP/2 GET
(1026), HTTP/2 POST with a 256 KiB body (234) and with a 1 KiB body (522),
and HTTP/2 to an endpoint slower than the client's pace (452). By stack:

- Go `net/http`: notices the close as it arrives and drops the
  connection; retries a request that failed on a reused connection before
  any response byte when it can be replayed (GET, HEAD, OPTIONS, TRACE, or
  with an `Idempotency-Key` header; no body, or `GetBody` set, which
  `http.NewRequest` sets for an in-memory body).
- curl and libcurl: retry once on a new connection. Browsers: retry.
- Python `requests`: urllib3 checks a pooled connection before reuse and
  replaces one the server has closed, but `requests` does not retry by
  default (`max_retries` 0); mount an `HTTPAdapter(max_retries=Retry(...))`.
  urllib3 used directly (`PoolManager`) retries by default.
- Python `httpx`: replaces a pooled connection it finds closed, does not
  retry a request that fails afterwards (`RemoteProtocolError: Server
  disconnected without sending a response`); retry in the application (API
  client libraries built on it often do: check their `max_retries`).
- Python `aiohttp`, and what is built on it (aiogram and other Telegram
  bot frameworks): does not send a POST again after it failed on a reused
  connection (`ServerDisconnectedError: Server disconnected`). aiogram
  sends every Bot API call, `getUpdates` too, as a POST: it logs
  `TelegramNetworkError … Server disconnected` and polls again by itself
  after its pause (see "Long polling" below).
- Python `http.client`, or any connection reused by hand: neither checks
  nor retries; reconnect and retry.
- Java OkHttp: retries (`retryOnConnectionFailure`, on by default).

**Clients that always have a request in flight** never leave the
connection waiting: a client that asks once a second an endpoint that
answers in 1–2 s, a POST loop, a long poll sent as soon as the last one
returns. On such a tunnel (TLS 1.3) the instance waits for a whole
response, holds the client's next request instead of passing it on and
closes the tunnel: the request never reaches the destination, and the
client sends it again on a new connection if its stack retries such a
request, as above; one that does not reports one error per kept tunnel at
every stopped instance ("Long polling" below) (since 1.10.0;
before, such tunnels ran to the shutdown deadline and were cut there, a
request in the middle, with the WARN `shutdown deadline expired, closing
connections forcibly`). Only a record that can begin a new request is held,
never a part of a request the server has already begun to receive (a body
after a `100 Continue`, the DATA after its HEADERS) or bytes a streaming
answer waits for (a WINDOW_UPDATE); when the instance cannot tell, it
passes the request on and the tunnel waits for the next response or the
deadline. Streams in both directions inside one
request (gRPC bidirectional streaming, WebSocket) are not told from
requests: while draining, a message the client sends right after one of
the server's may be held, and the stream cut before the deadline if the
server waits for that message.

**Long polling.** A client that polls one long poll after another on a
kept connection sees this when the instance carrying its tunnel stops:

- The poll in flight when the instance gets SIGTERM is not closed early: it
  gets its answer if the server answers it within `shutdown.timeout` (25 s
  by default: the grace period of 35 s minus 5 s of `preStop` and 5 s to
  exit). A poll the server answers later than that is cut at the deadline
  after it has reached the server (a reset connection, a response cut in the
  middle; the instance logs the WARN `shutdown deadline expired, closing
  connections forcibly`).
- The client sends its next poll as soon as the answer comes, so its tunnel
  never waits quiet between two polls and cannot be closed in a gap. The
  instance holds that next poll and closes the tunnel without passing it
  on: the poll never reaches the server and fails on the client's side
  before any response byte. This happens once per kept tunnel at every
  stop, **whatever the length of the poll and `shutdown.timeout`**: a poll
  of 10 s under the default 25 s fails this way too. curl, browsers,
  urllib3 and Go `net/http` with a GET send it again by themselves; a POST
  is not sent again by Go `net/http`, aiohttp or httpx. aiogram, whose
  `getUpdates` is a POST, logs `TelegramNetworkError … ServerDisconnectedError:
  Server disconnected` once per stopped instance and polls again. The
  instance cannot do better: it cannot read the end of a response inside
  TLS, only the client's next request shows that the answer was whole, and
  closing earlier could cut an answer in the middle.

What to do: let the client retry a poll that failed before any response
byte, on a new connection (it never reached the server; the usual
long-poll APIs, the Telegram Bot API's `getUpdates` with its `offset`
among them, acknowledge with the next poll and lose nothing by a repeated
one), or treat that single error as expected rather than as an alarm. So
that no poll is ever cut in flight, keep the time the server holds a poll
below `shutdown.timeout` with a margin of a few seconds (a `getUpdates`
`timeout` of 20 or less under the default 25 s), or raise
`spec.copies.terminationGracePeriodSeconds` of the Egress that serves such
clients to at least the longest hold plus 15 s (45 for `getUpdates` with
`timeout=30`; `shutdown.timeout` is that minus 10 s). Neither removes the
one failed next poll; only a retry hides it. A poll that is not idempotent
on the server's side (one that consumes what it returns without an
acknowledgement in the next poll) can lose its answer when it is cut in
flight.

**Removing a server.** Delete its entry from `spec.servers` (adding one is
described in [status](#status), `introducing`). The instances drop it when
the kubelet refreshes their file (up to about 90 s) and stop using its
tunnel; the controller learns it within seconds. For a managed server the
operator then keeps what the controller needs to reach its agent — no
longer in the spec — in `status.peers.leaving` (address, name in the
certificate, fingerprints, when it was removed; taken from the controller
configuration it applied last) and writes it to the controller
configuration as `accounts.leaving`. The controller registers and renews
nothing there; once no instance reports the server any more (at most 3
minutes after the removal: an instance whose file was not refreshed, such
as one of an earlier configuration generation during an operator upgrade,
loses that tunnel then), it releases all the slots of the cluster at that
agent, as the deletion of the object does, and reports it; the operator
drops the entry. Meanwhile it is a planned change (`server_removed`:
`Progressing` `ChangeInProgress`, the controller's `/status` and the web
UI, "Servers being removed"), the verdict stays `ok`, and
`status.peers.slotsHeldAt` keeps the server until its slots are released.
Events: one Normal `SlotsReleasing` naming the server, then one Normal
`SlotsReleased`. The same shortcuts as on deletion apply: an agent that
does not know the controller's key, or that does not answer and where the
cluster never had a slot, holds nothing to release. The release is waited
for up to `spec.deletion.timeout` (5 min) from the removal — an operator or
controller restart meanwhile does not lose it, the status is its memory;
after that the entry is dropped with the Warning `SlotsReleaseTimeout`,
which names the server and the command that removes what may be left
(`runuser -u bannin -- bannin delete -cluster <cluster> -yes` on that
server); the agent lease releases the rest. With
`spec.deletion.releaseSlots: false` nothing is released (one Normal
`SlotsReleaseSkipped` with that command). A server **added back** (the same
name) before the release finished stops leaving and keeps its slots: no
delete, no new registration. A server **renamed** (its entry under another
name, the same agent URL) is not released: slots are named after the
cluster and the instance, not the server, so the slots at that agent are
the renamed server's (`slotsHeldAt` follows the new name). Changing the
agent URL of a server under the same name moves it to the new agent; the
slots at the old one are left to its lease. Removing the **last** server
with an agent releases its slots too: the controller keeps its connection
to the agents (the `accounts` block with no servers but the leaving one,
the client key pair and the CA mounted, `status.peers` with the cluster)
until the release is reported or times out; then they go away, which
restarts the controller pods once. A controller older than 1.9.0 (only
while an upgrade replaces it: it reads the configuration of its own
generation) does not release a removed server; if no new controller
reports the release within the timeout, the entry ends with its Warning.

**Deletion.** `kubectl delete egresses.watari.ifzenelse.space X`: the finalizer
`watari.ifzenelse.space/release-slots` turns on `accounts.decommission` in the
controller (release all of its cluster's slots at the agents — the cluster
in `status.peers.cluster`), waits for `accounts.decommissioned` (up to
`deletion.timeout`, 5 min; agents where nothing can be released are not
waited for, see [Uninstall](#uninstall)), then removes itself; the objects (with the
controller's ServiceAccount and RoleBinding) are removed by the Kubernetes
garbage collector, the node-reader entry by the operator. To skip releasing
slots, set `spec.deletion.releaseSlots: false`. If the controller's
Deployment is already gone or being deleted — the whole namespace is being
deleted, or `--cascade=foreground` — the controller cannot release anything,
so the operator waits only 30 s, then removes the finalizer with the
`SlotsReleaseAbandoned` event; the agent lease releases the rest. Deleting a
namespace with an Egress inside therefore never hangs on the finalizer for
longer than that (in the end-to-end run the namespace was gone in 82 s; the
slots stayed at the agent until its lease expires — delete the Egress
first, then the namespace, to release them) (as long as the operator runs; without an operator the
finalizer stays until it is back or is removed by hand). An object that never
got a cluster (blocked by a conflict from the start) is deleted at once
(`SlotsReleaseSkipped`).

**A controller restart does not flip the object.** While the controller
does not tell the state — it is not reachable (its Deployment is being
upgraded or restarted) or it has just started and says `unknown` with
`no_poll_yet` / `no_answer_yet` / `lists_pending` (since 1.9.3) / `discovery_pending` (since 1.10.0; see "The start of the controller" in
[reference.md](reference.md)) — the object keeps its last known state for up
to a minute: `status.verdict`, `reason`, `message`, READY and the `Ready` and
`Degraded` conditions stay as they were, and no event is written. What is
going on is in the `Progressing` condition (`Unknown`, reason
`ControllerUnreachable` or `ControllerStarting`, with the controller's text)
and in `status.controller.pollError`. A real outage is not hidden: when the
controller says `critical` (a controller whose instances do not answer does
so `poll.stale_after`, 15 s, after its start), it is shown at once with a
Warning event, and a controller that stays silent for more than a minute is
shown as before — `Ready` `Unknown` with reason `ControllerUnreachable` (or
the controller's own). An object that has no known state yet (a first
installation) shows `unknown` from the beginning.

**What to watch:** `kubectl get egress`, `kubectl describe egress X`
(conditions and events), `status.controller.pollError`; the operator log
(JSON); the operator metrics `watari_operator_reconciles_total{result}`,
`watari_operator_egresses`, `watari_operator_leader`, and everything the
controller and the instances export (below).
A client pod may be refused or dropped in its first seconds. Some CNIs (k3s
and k3d with kube-router, for example) admit a new pod through the
NetworkPolicy only once their policy controller has learned the pod's
address, which takes about a second. A one-shot client that connects right
after its start gets `connection refused` or a connect timeout (both forms
were seen); retrying every error with a short connect timeout (`curl
--connect-timeout 3 --retry 5 --retry-delay 1 --retry-all-errors`;
`--retry-connrefused` alone does not retry a timeout) or a readiness delay
is enough, and a long-running client never notices.
If the cluster has another CRD of kind `Egress` (plural `egresses`) in a
different API group, such as Antrea's `egresses.crd.antrea.io` or an earlier
installation with another group, `kubectl` may take `egress` for that one.
Every command in this documentation that changes or deletes objects, and
every command the product prints (`status.rollout.hint`, the promote
command in conditions, events and the web UI), therefore uses the full name
`egresses.watari.ifzenelse.space`; read-only examples keep the short
`egress` — in such a cluster use the full name there too
(`kubectl get egresses.watari.ifzenelse.space -A`).

### Metrics

The instances and the controller serve `/metrics` on their service port
(9090), which the NetworkPolicies keep closed: it also carries
`PUT /v1/tunnels/{upstream}` and `/status`. To collect the metrics, turn on
the separate read-only port:

```yaml
spec:
  metrics:
    enabled: true
    from:                         # empty: everyone who can reach the pods
      - namespaceSelector:
          matchLabels: {kubernetes.io/metadata.name: monitoring}
        podSelector:
          matchLabels: {app.kubernetes.io/name: prometheus}
```

The operator then writes the metrics address to both configs
(`listen.metrics` of the instances, `metrics_listen` of the controller),
adds the container port `metrics` (9091) to the instance and controller
pods and a rule for that port to both NetworkPolicies (`X-clients`,
`X-controller`). The port answers `GET /metrics` only; the service port
stays as closed as before. The pod template changes, so the controller
Deployment is rolled and the instances go through the usual rollout (canary,
gates).

What is collected where:

- **the instances** (`watari_upstream_*`, `watari_proxy_*`,
  `watari_config_*`, `watari_notify_*`, `watari_build_info`): their tunnels,
  connections and traffic;
- **the controller** of each object (`watari_controller_*`): the verdict,
  the instances, the servers, the per-server connection statistics, the
  rollout and scaling, the connection manager;
- **the bannin agents** (`bannin_*`), through the controller: the agent on
  the VPN server serves its metrics on the API the controller already uses
  (`GET /v1/metrics`, mTLS, agents of 1.10.0 and newer), and the controller
  that leads the connection manager reads them once a minute and serves them
  on its own metrics port with the label `upstream`; the other controller
  replicas serve none (see "Series of the leading controller" below).
  Nothing listens on
  the VPN server for this and no firewall rule changes there; an agent
  reads to a cluster only the agent's health (version, read-only mode,
  reconciliation, drift, certificate expiry, all slots and its slot limit)
  and that cluster's own figures (its slots and limit, its operations and
  refused requests), never anything about other clusters. An agent of
  1.8.0 to 1.9.x has no endpoint: it simply gives no `bannin_*` series
  (no error, no warning);
- **the operator** (`watari_operator_*`) on port 9090 of its own pods.

Each path below works as written: pick one.

**1. Prometheus Operator** (kube-prometheus-stack and the like):

```sh
helm upgrade watari oci://ghcr.io/ifzenelse-team/charts/watari -n watari-system --reuse-values \
  --set metrics.serviceMonitor.enabled=true --set metrics.podMonitor.enabled=true \
  --set metrics.prometheusRule.enabled=true --set metrics.grafanaDashboard.enabled=true
# your Prometheus selects monitors and rules by a label, often release: <its release>:
#   --set metrics.serviceMonitor.labels.release=prometheus (the same for podMonitor, prometheusRule)
kubectl patch egresses.watari.ifzenelse.space watari -n watari --type merge \
  -p '{"spec":{"metrics":{"enabled":true,"podAnnotations":false}}}'
```

`metrics.podMonitor` is one PodMonitor for the controllers and instances of
every object (pods with the labels `app.kubernetes.io/managed-by:
watari-operator`, `app.kubernetes.io/name` `watari` or `watari-controller`
and a port named `metrics`; every namespace in `watch.mode: all`,
otherwise the watched ones); the object name becomes the target label
`app_kubernetes_io_instance`. `podAnnotations: false` keeps the pods from
being scraped twice by an annotation job; admit Prometheus in
`spec.metrics.from` if you set it. `metrics.serviceMonitor` scrapes the
operator (`namespace`, `interval`, `scrapeTimeout`, `labels`,
`relabelings`, `metricRelabelings`; who may connect:
`networkPolicy.metricsFrom`).

**2. A plain Prometheus** with Kubernetes service discovery. It needs to
list and watch pods (a ClusterRole with `get`, `list`, `watch` on `pods`
for its ServiceAccount); the scrape configuration (the end-to-end run uses
exactly this block):

<!-- e2e: prometheus scrape config -->
```yaml
scrape_configs:
  - job_name: watari                    # controllers and instances of the Egress objects (and the agents, through the controllers)
    kubernetes_sd_configs: [{role: pod}]
    relabel_configs:
      - {action: keep, source_labels: [__meta_kubernetes_pod_label_app_kubernetes_io_managed_by], regex: watari-operator}
      - {action: keep, source_labels: [__meta_kubernetes_pod_container_port_name], regex: metrics}
      - {source_labels: [__meta_kubernetes_namespace], target_label: namespace}
      - {source_labels: [__meta_kubernetes_pod_name], target_label: pod}
      - {source_labels: [__meta_kubernetes_pod_label_app_kubernetes_io_instance], target_label: app_kubernetes_io_instance}
      - {source_labels: [__meta_kubernetes_pod_label_app_kubernetes_io_name], target_label: app_kubernetes_io_name}
  - job_name: watari-operator           # the operator (port 9090 of its pods); keep the job name: the operator's name, which WatariOperatorNoLeader selects
    kubernetes_sd_configs: [{role: pod, namespaces: {names: [watari-system]}}]
    relabel_configs:
      - {action: keep, source_labels: [__meta_kubernetes_pod_label_app_kubernetes_io_name], regex: watari-operator}
      - {action: keep, source_labels: [__meta_kubernetes_pod_container_port_name], regex: metrics}
      - {source_labels: [__meta_kubernetes_namespace], target_label: namespace}
      - {source_labels: [__meta_kubernetes_pod_name], target_label: pod}
```

Then `spec.metrics.enabled: true` in the objects (as in step 1, with
`podAnnotations: false` if the same Prometheus also has an annotation
job). The alerts as a rules file (`rule_files:`), from the chart:

```sh
helm template watari oci://ghcr.io/ifzenelse-team/charts/watari -n watari-system \
  --set metrics.prometheusRule.enabled=true --show-only templates/prometheusrule.yaml | yq '.spec' > watari-rules.yaml
```

The dashboard: import `charts/watari/dashboards/watari.json` into Grafana
(Dashboards → New → Import) and pick the Prometheus data source.

**3. Annotation discovery** (`metrics.podAnnotations`, on by default):
`prometheus.io/scrape: "true"`, `prometheus.io/port: "9091"`,
`prometheus.io/path: /metrics` on the instance and controller pods, for a
Prometheus that scrapes pods by these annotations (the `kubernetes-pods` job
of the prometheus community chart, which maps the pod labels with
`labelmap`, so the targets get `app_kubernetes_io_instance` as above). A key
that is also set in `copies.podAnnotations` keeps the value from there:
remove an old `prometheus.io/port: "9090"` from it. The operator is scraped
by a job of its own (path 2).

**Labels.** The dashboard and the alerts rely on these target labels:
`namespace`, `pod` and `app_kubernetes_io_instance` (the Egress object;
`app_kubernetes_io_name` tells the controller from the instances). The
metrics add their own: `upstream` (a server of `spec.servers`; on the agents'
metrics too), `watari_instance` (an instance, on the controller's
per-instance series), and small fixed sets (`state`, `kind`, `result`,
`cause`, `reason`, `direction`, `proxy`, `op`, `phase`, `scope`). The
controller's per-instance series also have the label `instance` (since 1.0);
a scrape gives every target an `instance` label of its own, so without
`honor_labels` that one arrives as `exported_instance`: use
`watari_instance` (1.10.0), which has the same value whatever the scrape
configuration.

**Series of every controller replica.** The other `watari_controller_*`
series come from every controller pod with the same values: each replica
polls the instances itself. Query them by the object, never summed over
`pod` or `instance`: with two replicas a `sum by` doubles. The counters of
the connection statistics (`watari_controller_tunnel_*`) are taken per
series and merged across the replicas before any sum:
`sum by (namespace, app_kubernetes_io_instance, upstream) (max by (namespace, app_kubernetes_io_instance, watari_instance, upstream) (rate(watari_controller_tunnel_connections_established_total[5m])))`
(the dashboard does so since 1.10.0; a test checks it).

**Choosing an instance.** The dashboard's `instance` variable is the
instance name (`watari_instance`): the pod name in the fixed mode, the node
name in the daemonset mode. The panels of the instances' own metrics, which
carry the `pod` label of their scrape, find the pods by that name in the
instance's `watari_build_info` (its `instance` label, `exported_instance`
after a scrape without `honor_labels`), so one instance can be picked in
both modes (since 1.10.0; before, those panels were empty in the
daemonset mode).

**Series of the leading controller.** The agents' `bannin_*` series come
from one controller pod only: the replica that leads the connection
manager (`watari_controller_accounts_leader` is 1 there); with two
controller replicas one pod serves them, the other none, by design. When
the leader changes (a controller restart, a rollout of the controller
Deployment, a node drain) the series move to the new leader's pod: the
old pod's series end, the new pod's begin with another `pod` label, after
a gap of up to one reading of the agents (a minute; a new leader reads an
agent at its first successful list of it, up to `accounts.interval`).
The agent's counters (`bannin_client_operations_total`,
`bannin_client_rejected_total`, `bannin_reconcile_total`) keep counting at
the agent, so the new pod's series start from the agent's value, not from
zero. Query them by the object, never by `pod` or `instance`: gauges with
`max by (namespace, app_kubernetes_io_instance, upstream, …)`, counters
merged across the pods before `rate`:
`rate((max by (namespace, app_kubernetes_io_instance, upstream, op, result) (bannin_client_operations_total))[5m:30s])`
(a `sum by` of per-pod `rate` doubles while two replicas both serve them
for a moment, a `max by` of it halves at a change). Every `bannin_*`
expression of the dashboard does so (a test checks it); none of the
chart's alerts reads them, and an alert of your own on them should
aggregate the same way, with a `for` longer than the gap, so that a leader
change neither fires nor resolves it.

**Cardinality.** Bounded by the configuration, never by the traffic: no
label carries a client, a destination or a connection. Per object: about
40 controller series, plus about 25 per server, plus 15 per instance and
server pair (with the connection histograms, 12 buckets each), plus up to
200 agent series per server (the controller passes at most that many and
only the names it knows); per instance pod: about 30 per server. The only
labels with values from outside are `exit_ip` and `country`
(`watari_upstream_exit_info`, `watari_controller_upstream_exit_info`: one
series per exit address in use, a new one when a server's exit changes) and
`node` (`watari_controller_instance_node_info`).

**Stability.** From 1.10.0 the names, types, units and label names of the
metrics listed in `docs/reference.md` (the instance's under "Service
port", the controller's under its `GET /metrics`, the connection manager's
and the agents' under "Connections in the contract"), the operator's
(`watari_operator_reconciles_total{result}`, `watari_operator_egresses`,
`watari_operator_leader`, `watari_operator_build_info{version}`) and the
agent's own (`bannin/README.md`, "Metrics") are stable, including the
`bannin_*` series served by the controller: within 1.x they are only
added to (new metrics, new label values such as a new `result` or `kind`,
new labels on a series only when its old labels keep their meaning). A
metric to be renamed or removed is kept for at least one minor version,
marked deprecated in that list and in the CHANGELOG first. Not covered:
`help` texts, the Go and process metrics (`go_*`, `process_*`), and the
values of `exit_ip`, `country`, `node`, `version`. Counters are reset by a
restart of the process that holds them (the controller's per-server
connection counters by a controller restart, the agent's by an agent
restart); `rate()` and `increase()` handle that.

**Dashboard.** `charts/watari/dashboards/watari.json` (generated from
`internal/dashboard`, `go generate ./internal/dashboard`; a test checks
that every expression names a metric the code registers, and the
end-to-end run that each returns data): an overview (verdict, instances,
servers by state, issues, traffic, requests, errors), rows per object, per
server and per instance, the rollout and scaling timeline, the agents
(answers, refusals, slots and limits, leases, operations, versions,
certificates) and the operator. Variables: data source, namespace, Egress,
server, instance; several objects in one cluster are summed or shown side
by side. `metrics.grafanaDashboard.enabled: true` ships it as a ConfigMap
for the Grafana dashboard sidecar (label `grafana_dashboard: "1"`, set by
`label` and `labelValue`; `namespace`, `labels`, `annotations`, for
example `grafana_folder`).

### Alerts

`metrics.prometheusRule.enabled: true` creates a PrometheusRule (a plain
Prometheus loads the same groups as a rules file, path 2 above). The
labels are those of the paths above. Each alert can be left out
(`disabled: [<name>]`); `for.*`, `severity.*` and `thresholds.*` set when
it fires and how loud; `runbook_url` points to the paragraphs below in
the docs of the chart's own release (`blob/<tag>/docs/operator.md` on
GitHub, the tag from the chart's `appVersion`; `main` for a chart from the
source tree); `runbookURL` sets another address (your copy of the docs),
empty: no `runbook_url`. All but the last need the controllers' metrics
(`spec.metrics.enabled`): a controller that is not scraped at all gives no
series and no alert, so also alert on `absent(watari_controller_verdict)`
if every cluster is expected to have an object. Every expression
aggregates by the object without `pod` and `instance`, and reads series
that every controller replica serves (none reads the leader's `bannin_*`):
a controller restart or a leader change neither fires nor resolves an
alert by itself.

| Alert | Fires when | For (default) | Severity |
|---|---|---|---|
| `WatariEgressVerdict` | the verdict is critical or unknown | `for.verdict`, 5m | critical |
| `WatariEgressDegraded` | the verdict is degraded | `for.degraded`, 30m | warning |
| `WatariRolloutWaitingPromotion` | a verified canary waits for promotion | `for.promotion`, 1h | warning |
| `WatariServerStandsOut` | a server stands out among the object's servers | `for.standsOut`, 30m | warning |
| `WatariAgentSlotsNearLimit` | slots at an agent reach `thresholds.slotsRatio` (0.9) of a limit | `for.slots`, 15m | warning |
| `WatariAgentRefusesCluster` | an agent answers but refuses the controller | `for.agentRefused`, 15m | warning |
| `WatariAgentUnreachable` | an agent does not answer | `for.agentDown`, 15m | warning |
| `WatariClientCertificateExpiry` | the controller's client certificate expires within `thresholds.certificateDays` (14) | `for.certificate`, 10m | warning |
| `WatariOperatorNoLeader` | no operator replica leads | `for.leader`, 5m | critical |

#### WatariEgressVerdict

The object's controller says critical (no instance can serve: no healthy
tunnel anywhere, or no instance ready) or unknown (it has had no fresh poll
cycle). Clients of the proxy are failing. `kubectl -n <ns> describe egress
<name>` and `kubectl -n <ns> get egress <name> -o jsonpath='{.status.issues}'`
name the cause; the web UI and the dashboard's Servers row show which
servers are down. Typical causes: the VPN servers are down or unreachable
from the cluster (check the server, its firewall, the cluster's egress),
the instances crash (`kubectl get pods -l app.kubernetes.io/instance=<name>`),
or the controller cannot reach them (NetworkPolicies, DNS). Unknown with
running instances: the controller itself is stuck or restarting. A
controller that has just started says unknown (`no_answer_yet`,
`lists_pending`, `discovery_pending`) for at most `poll.stale_after` (15 s),
far below `for.verdict`: a controller restart does not fire the alert.

#### WatariEgressDegraded

The proxy works, with less redundancy: some servers or instances are
down, a discrepancy named in `spec.controller.degradeOn` is present, or a
rollout or scaling step is stuck. `status.issues` lists each cause with
what to do. Nothing is urgent until it turns critical; fix it before the
next server failure.

#### WatariRolloutWaitingPromotion

A new version (an operator upgrade or a change of the image) has been
verified on the canary instance and waits for promotion, so the other
instances still run the previous one. If the canary looks good, run the
command in `status.rollout.hint` (`kubectl annotate ... promote=<version>`,
or `spec.rollout.promote` in GitOps); otherwise roll the change back.

#### WatariServerStandsOut

Over the last hour the server's connections end abnormally more often
(`kind="abnormal"`: resets, timeouts, no data) or wait longer for the first
byte (`kind="slow"`) than those of the object's other servers. It does not
change the verdict. Compare the server's row on the dashboard (abnormal
share, p95 of the first byte, probe latency) with the others; look at the
VPN server's load, its network and its provider. Take it out of
`spec.servers` (or out of service) if it stays bad.

#### WatariAgentSlotsNearLimit

The slots at an agent use most of a limit: `scope="client"` is this
cluster's `clients[].max_slots` at the agent, `scope="server"` the server's
`peers.max_slots` (all clients). The next instance (a rollout's surge, a
scale-up, a new node in daemonset mode) will be refused its slot. Raise the
limit on the VPN server (`bannin client add -update ... -max-slots N` for
the client, `peers.max_slots` in the agent config for the server), or
remove orphan slots (`status.upstreams[].agent.orphan_slots`).

#### WatariAgentRefusesCluster

The agent answers but does not let the controller in: `reason="source"`
(the address the cluster connects from is not in the client's
`allowed_sources`) or `reason="key"` (the controller's key or identity is
not registered, or was removed). Right after creating an object this is
the expected wait for its registration. The object's
`status.peers.refused` and its events carry the exact `bannin client add`
command for the server; `bannin rejected` on the server shows the refused
addresses. The tunnels keep working until the slots' leases expire.

#### WatariAgentUnreachable

The controller has not reached the agent (a timeout, a refused
connection, a TLS failure) for longer than the threshold. The tunnels keep
working, but no slot is registered, renewed or released there, and the
slots expire when their lease runs out
(`status.upstreams[].agent.slots_expire_at`). Check the agent service on
the VPN server (`systemctl status bannin`), its port (7443) from the
cluster, and the agent's certificate against the object's pins or CA.

#### WatariClientCertificateExpiry

The client certificate the controller presents to the agents
(`spec.peers.clientSecretName`, or the pair the operator generated) expires
within `thresholds.certificateDays`. In CA mode the issuer must renew it
(cert-manager: check the Certificate resource and its issuer); the
controller picks a renewed file up by itself. An expired certificate is
refused by the agents (WatariAgentRefusesCluster follows), and the
leases run out. A self-signed certificate made by the operator is long-lived
and does not fire this alert in practice.

#### WatariOperatorNoLeader

No operator replica holds the lease: the Egress objects are not reconciled
(no new objects, no changes, no promotions, no slot release on deletion),
while the running proxies and controllers keep working. Check the operator
pods in its namespace (`kubectl -n watari-system get pods,lease`), their
logs, and their access to the API server. The alert selects the operator's
metrics by `namespace` and `job` (the operator's name): with path 2 keep
the job name `watari-operator` (the release `watari`), or change the job
name to your operator's name.

## Upgrades and version skew

**From 1.8.0 on, a version is upgraded in place**: `helm upgrade` to a
newer chart ([Upgrade](#upgrade)) by the rules below, and the agent on a VPN
server by `sh install.sh -S -v <new version>` (`bannin/README.md`,
"Everyday operations": `-S` also checks the signature of the release).
**1.8.0 itself is installed from scratch.** There is no upgrade path to it
from 1.7 or earlier (another API group and other names: install 1.8.0
beside the old version, as [Upgrade](#upgrade) describes for another API
group) nor from a 1.8.0 release candidate (delete its objects while its
operator runs, uninstall it ([Uninstall](#uninstall)), remove its agents,
then install 1.8.0 and its agents anew).

One image holds three programs: the operator, the controller (`watari
controller`) and the instance. `helm upgrade` replaces the operator at once,
the controller of every Egress within a minute (a Deployment rolling
update), and the instances only as fast as the rollout allows — with the
default `rollout.promote: manual` the canary waits for a person, so for
hours or days the three run **different versions**. That is supported, by
two rules.

**1. A pod reads the configuration written for it.** The operator renders
the instance and controller configurations in the format of its own
version, and their ConfigMaps carry its *configuration generation* in the
name: `X-config-<gen>`, `X-controller-config-<gen>`, where `<gen>` is 10 hex
characters of the hash of the operator's image and build version (with a
digest, the image under the tag of its build: one build is one generation
whatever tag it was started with). The pod template names the ConfigMap, so:

- pods started from an earlier template (the previous operator version)
  keep mounting the ConfigMap of *their* generation, and nobody writes it
  any more — the new operator never puts a key or value into a file that an
  older binary reads. An old container that restarts in place (OOM, a
  failed liveness probe, a node reboot) starts from a file of its own
  version;
- pods of the current template mount the current ConfigMap, which the
  operator keeps in line with `spec`: within one operator version a change
  of `spec` is still reloaded by the running pods without a restart;
- the names change only when the operator does, and that changes the pod
  templates, so the new configuration always arrives together with an
  ordinary, gated rollout — also when `spec.image` pins the instances to
  another image (then the canary is where an image that cannot read the new
  configuration is found, and the rollout stops there).

The ConfigMaps of an earlier generation are listed in the annotation
`watari.ifzenelse.space/previous-configs` of the StatefulSet and the
Deployment and deleted when no pod can read them any more: for the
controller, when the Deployment reports every replica on its current
template; for the instances, when the StatefulSet does and the controller,
asked in the same reconciliation, reports every instance (StatefulSet and
DaemonSet pods alike) on the current pod template with no rollout or
planned change in progress. In both cases the controller must also report,
from its own pod lists, that no pod of the object still mounts the
ConfigMap — controller and instance pods in any phase, a terminating one
included (`scaling.config_mounts` of its `/status`): a Deployment's status
does not count terminating pods, and a controller that has just started
has not read its pod lists yet (until then it reports every instance on
the current template). Without that evidence they stay; while a listed pod
still mounts one, the `Reconciled` condition says that pods of the
previous generation are still running. A ConfigMap that
does not belong to the Egress is never deleted.

**2. A binary does not die of a key it does not know.** The running
instance and controller skip configuration keys their version does
not know and apply the rest, with a warning in the log and in `/status`
(the note `config_unknown_keys`; `docs/reference.md`, "Configuration").
`-check`, `-check-config` and `controller -check` stay strict. This covers
what rule 1 cannot: an image tag that is moved to another build, instances
pinned to an older image than the operator, a file-based installation
upgraded by hand.

**Supported combinations**

| Combination | How long | Notes |
|---|---|---|
| operator N, controller N−1 | the Deployment rolling update | the old replicas read the configuration of their generation |
| operator N and controller N, instances N−1 | the whole rollout, including the wait for promotion | the old instances read the configuration of their generation; the controller's contract with the instances (`/status`, `PUT /v1/tunnels/…`) only gains fields |
| operator N, instances pinned by `spec.image` to an older version (1.8.0 or later) | indefinitely | the instances skip the keys they do not know (`config_unknown_keys` names them); what those keys turn on does not work on them |
| operator N−1 (`helm rollback`), pods N | until the rollout back finishes | the same rules mirrored, see below |
| agent on a VPN server N−1 (1.8.0 or later), operator and controller N | until the agent is updated by hand (`sh install.sh -S -v <version>`) | the controller speaks the agent API of its version; what the agent does not report yet is left out (with a 1.8.0 agent the `-update` commands repeat the controller's own identification instead of the one the agent registered; `bannin rejected` needs the newer agent). `E2E_OLD_AGENT=1` of the end-to-end run tests this pair |

**What an upgrade does, step by step**

1. The new operator pod takes the lease and reconciles every Egress.
2. It writes the two ConfigMaps of its generation next to the existing
   ones, then applies the StatefulSet and the Deployment, whose templates
   now mount the new ConfigMaps and (unless `spec.image` says otherwise)
   name the new image. The previous ConfigMaps are recorded in
   `previous-configs` and left as they are.
3. Kubernetes rolls the controller Deployment: for about a minute old and
   new replicas run side by side, each with its own configuration.
4. The controller starts the instance rollout: the canary is recreated on
   the new template (new image, new ConfigMap), verified and — with
   `promote: manual` — waits. All the other instances run the old image
   with the old ConfigMap.
5. After the promotion the rest are replaced one by one.
6. When the controller reports the rollout done and its pod lists show no
   pod (old controller replicas and instances, terminating ones included)
   that still mounts a previous ConfigMap, the operator deletes the
   previous ConfigMaps and clears the annotation. A ConfigMap is never
   deleted under a running pod, so no `FailedMount` event appears.

**Changing `spec` while old pods are still running.** The change is applied
to the objects and to the current ConfigMaps at once, so the canary and
every instance already replaced reload it. The instances that are still on
the previous version **do not get it**: their configuration is frozen.
They get it when the rollout replaces them — after the promotion. The
object says so for as long as it is true: the `Reconciled` condition stays
`True` with the message "objects created and brought in line with spec
(generation N); the instances that are not on the target version yet keep
the configuration written for their version, so spec changes reach them
when the rollout replaces them (see status.rollout)" (and the same about
the controller replicas while the Deployment is rolling). What is not part of the instance
configuration file is not frozen: the controller is replaced within a
minute, so `spec.rollout`, `spec.copies`, `spec.controller`, the servers'
agents and the Services, PDBs and NetworkPolicies follow `spec` at once.
If a change must reach every instance now (a server replaced, a probe
target that died), promote the rollout or set `spec.rollout.promote: auto`
for the time being.

**Rollback.** `helm rollback` starts the previous operator. It renders the
configurations of *its* generation (under the names it used before, written
again if they were deleted) and applies its templates; the pods of the
newer version keep the ConfigMap of the newer generation until the
controller rolls them back (instances return in the same order, without
gates), and then that ConfigMap is deleted. Returning only the instances
(`spec.image.tag` set back, the operator unchanged) is an ordinary rollout
within one generation.

**What rule 1 does not cover.** Two cases rely on rule 2 alone: an image
tag that is re-pushed and pulled under the same name with the same build
version (use immutable tags or digests), and instances pinned to an older
image.

## Design decisions

**A single `Egress` type.** VPN servers are described inside the object
rather than as a separate `EgressServer`: a server is needed together with
the pinned key, the agent and the slot cluster, which belong to a specific
installation; reusing one description in multiple Egress objects is rare,
and a second type would bring references between objects, deletion order,
extra permissions and watches. It can be added later (`v1alpha2`) without
breaking `v1alpha1`.

**The CRD is generated from Go types** (`api/v1alpha1`, `hack/gen`, `go
generate ./...`): schema, descriptions (from field comments — `kubectl
explain`), defaults, limits, CEL rules. controller-gen was not used: it needs
`k8s.io/apimachinery` types (which would have to be pulled into the binary);
our own generator is ~350 lines, and a test checks that the CRD in the
repository is up to date.

**The controller is a separate Deployment per object**, not goroutines inside
the operator: all the proven code (instance count, rollout, slots at agents,
web UI, consistency of two controller replicas) works unchanged; objects are
isolated; secrets (peers client key pair, bot token, web UI password) are
mounted into the controller pods — the operator does not need permission to
read Secrets.

**Our own API client, not client-go/controller-runtime.** Measurement
(linux/amd64, `-s -w`): a minimal controller-runtime v0.22 program (manager,
leader election, one controller) is **43 MB and 583 third-party packages**;
the whole of egress without the operator is **31 MB and 169**; with the
operator, +~1 MB. Our own code: client ~400 lines, leader election ~200,
operator ~1500. The operator needs little: server-side apply, merge patch,
create, list+watch of one type, Lease — no caches or informers (there are
only a handful of objects). The price is no ready-made queues and caches; if
complexity grows (conversion webhooks, hundreds of objects), it is worth
moving to controller-runtime.

**Leader election.** The operator uses a Lease (`coordination.k8s.io`), as is
customary (15 s duration, 10 s renewal, releases the lease on shutdown). The
controller keeps its previous election (the lowest address among responding
replicas): its alert and agent communication must work when the Kubernetes
API is unavailable, and all leader actions are idempotent or protected by
`resourceVersion`.

**Readiness.** Every operator replica, the leader or not, is ready
(`/readyz` 200) after it has listed the `Egress` kind once in every watch
scope (all namespaces, or each namespace of `watch.mode: own`/`list`) on its
own; leadership does not change it, and a ready replica stays ready. A scope
that cannot be listed yet (the CRD is not installed, the Role of a watched
namespace does not exist yet) is retried with a pause of 1 s doubling up to
15 s, so a replica is ready at most about 15 s after the list becomes
possible; the scopes already listed are not listed again. While not ready,
`/readyz` answers 503 with each scope not listed yet and its last error, and
the log has one `WARN` line per scope and change of the error.

**Server-side apply with `force`**: the operator owns the fields it sets; an
object of the same name that does not belong to the Egress (created by hand,
by another tool or by a file-based installation) is never taken over
(`OwnedByOther`). It does not apply the StatefulSet's `spec.replicas` (otherwise it would reset the instance
count the controller manages).

**NetworkPolicy is enabled by default**: the service ports of instances and
the controller have no authentication, and the whole protection model of the
instance parameters endpoint relies on network restrictions. It can be
disabled for a CNI without NetworkPolicy. For the same reason the metrics
have a port of their own (`metrics.enabled`): a scraper is let in to a port
that can only be read, not to the service port.

## Languages

Two languages: English (the default) and Russian. Machine values are never
translated: verdicts, issue `kind` codes, `blocked_by`, states, phases,
Kubernetes condition and event reasons (CamelCase), JSON field names, metric
names and labels, config keys, flag names. Logs (`msg` is a stable English
string, details go into fields) and metric descriptions are English only.

**Where the language is set.**

| Where | Setting | Default |
|---|---|---|
| `Egress` object | `spec.language` | the operator's language (chart `lang`) |
| object notifications | `spec.notifications.language` | `spec.language` |
| operator (conditions, events, `status.message`) | chart `lang` → `WATARI_LANG` | `en` |
| instance config | `language`; `notify.telegram.language` | `en`; the instance language |
| controller config | `language`; `alert.language` | `en`; the controller language |

The operator writes `spec.language` into both configs (instances and
controller), and `spec.notifications.language` into the instances'
`notify.telegram.language` and the controller's `alert.language`.

**Selection order.** Services (instance `watari`, `watari controller`,
`watari operator`): flag `-lang` → variable `WATARI_LANG` → `language` in the
config → `en`; services ignore the locale. One-off commands (`-check`,
`-check-config`, `controller -check`, `keygen`, `fingerprint`,
`ui-password`, `-notify-test`, help): flag → variable → config (if the
command reads one) → locale (`LC_ALL`, `LC_MESSAGES`, `LANG`) → `en`. HTTP
(`/status`, `/check`, web UI, `/v1/*`): parameter `?lang=en|ru` → header
`Accept-Language` → the server language; responses carry `Content-Language`
and `Vary: Accept-Language`. Web UI: the language switch in the header is
remembered in the `watari_lang` cookie; without it — `Accept-Language`, then
the server language; the login page follows the same rule.

**Texts passed between processes.** An instance passes texts to the
controller (`/status`), and the leader controller replica passes them to the
follower (`/v1/replica`); the receiver shows them further. Next to such a
field `X` come `X_code` (the catalog key) and `X_params` (the parameters) —
an addition to the contract only; the receiver rebuilds the text in its own
language. Without a code (an older version) or with an unknown code, the
text is shown as received. Errors from bannin agents: a known `code` gets our
own catalog text, an unknown one keeps the agent's `message`.

**How it works.** Package `internal/i18n`. A human-readable text is a key
(dotted, lowercase: `rollout.waiting_promotion`) plus named parameters:
`i18n.M("key", "name", value, …)`, errors — `i18n.Errorf` / `i18n.Wrap`; the
text is rendered at the boundary where the language is known (`.In(lang)`,
`i18n.Text(lang, err)`); `err.Error()` is English. Catalogs are split by
area: `internal/i18n/messages_<area>_en.go` and `messages_<area>_ru.go`;
templates use `{name}`; word forms are `{n:instance|instances}` in English
and three forms (one|few|many) in Russian; the selector renders only the
word. The reason in Kubernetes conditions and events is
still a CamelCase code; the text comes from the catalog.

Tests: `TestCatalogComplete` — every key exists in every language with the
same parameters; `TestKeysUsed` — keys used in code exist in the catalog,
the catalog has no unused keys, keys are string literals (or declared with
an `// i18n:keys` directive); `TestNoCyrillicOutsideCatalog` — Cyrillic only
in the Russian catalog and `*.ru.*` files. CRD field
descriptions are English comments in `api/v1alpha1` (`go generate ./...`).

## Changing the API group and project name

The API group is the constant `internal/apigroup.Group`
(`watari.ifzenelse.space`); the CRD, labels and annotations
(`<group>/egress`, `/copies`, `/owner`, `/promote`, the finalizer) and the
chart templates (`_apigroup.tpl` is generated) derive from it. To change it:
edit the constant, run `go generate ./...`, update `examples/` (the
`apiVersion` line) and the chart golden files (`UPDATE=1
hack/chart-test.sh`). **Before the first installation** nothing else is
needed.

**After** it, the operator of the new group does not see the objects of the
old one, and there is no migration: install the new version from scratch
(delete the objects of the old group with the old operator running, so that
their slots are released).

The Go module path is `github.com/ifZenElse-team/watari` (the repository
address). Changing it means `go.mod`, the imports (`gofmt -r` or `sed`) and
the build commands that set the version (`-ldflags -X
<module>/internal/app.Version=…` for `watari` in `deploy/Dockerfile`, `-X
<module>/bannin/internal/version.Version=…` for the agent). The agent client (`bannin/client`) is part of the same
module, so the build needs no private module and no token.

## End-to-end run (k3d)

`hack/e2e-k3d.sh` runs on a clean k3d cluster without external services
(except internet access for probes; k3s enforces NetworkPolicy): it builds
the image, runs `helm install` into `watari-system` (watching all namespaces,
the admission policies in `Deny`), brings up a VPN server (an
`amneziavpn/amneziawg-go` container in the cluster network, NAT) with a real
bannin agent inside (pinned mode), creates Egress objects in other
namespaces and checks:

| Step | What is proven |
|---|---|
| `upgrade` | the upgrade in place from a released version, as production runs it (first, on the cluster without a release): the **published** chart `E2E_FROM_VERSION` (1.8.0) installed with no values (its image from ghcr.io), an Egress in `e2e-up-fixed` (fixed, 2 instances; as a production installation in CA mode: a client certificate from a throw-away CA with a URI SAN in `spec.peers.clientSecretName`, the agent in mixed mode, registered by hand with `-uri` because 1.8.0 prints `-key`; `E2E_UPGRADE_CA=0` keeps it and the agent pinned) and one in `e2e-up-ds` (daemonset, the pinned key the operator creates), registered, ok; their objects as they are pass the admission policies of this tree (a server-side dry-run update as the operator and as the controller, under copies of the policies in `Deny`); a probe through each proxy once a second; `helm upgrade --reset-then-reuse-values` to the chart and image of this tree with its default values, as Flux applies a chart version and `image.digest` changed together (`E2E_UPGRADE_DIGEST=1`, the default): first the chart of `E2E_FROM_VERSION` with this tree's image digest under its old tag, then this tree's chart `E2E_UPGRADE_CHART_LAG` (8) s later (`0`: one `helm upgrade` without a digest); from then to the end of the rollout the VPN server applies a new peer `E2E_UPGRADE_PEER_DELAY` (8) s late, so every new tunnel comes up slowly, as on a real server; the canary waits for promotion (exactly one instance on the new version), the command of `status.rollout.hint` promotes, the rollout ends `done`. No failed probe request (slower answers are counted, not failed: `--max-time 60`); `VERDICT` ok or degraded and at most one instance not ready at every sample (every 5 s); the peers cluster, the controller's client key, the agent's client configuration and the slot names unchanged (no new registration), and the object in CA mode now reports `clientIdentityKind: uri` and a `registerCommand` with `-uri`; the ConfigMaps of the old generation deleted; the object's ConfigMaps and the pod templates of the controller Deployment, the StatefulSet and the DaemonSet recorded every second: an intermediate configuration generation is reported with its lifetime, and a template changed more than once (or more than one new ReplicaSet or ControllerRevision since the upgrade began) fails the step (an extra rollout, #67); the new controllers' first logged verdict is not `degraded`, none logs "Kubernetes API unavailable" (#68), and none logs a "verdict changed" at warning level: they start during the rollout, and a change into a start reason is info (#84); the rollout phase of each object, recorded every second and as the new controllers log it, is never `blocked` (#71), the object's `status.version` (recorded with it) changes at most once and never back to a version shown before (#92), the phase of a target only moves forward (pending, canary, verify/waiting_promotion/promoting) and is not `idle` or `done` before the rollout goes on (#95), and they log no warning "instance poll failed" (#72); no Warning event but probe failures of starting or draining pods and EndpointSlice retries; the admission policies of the release never refused or warned (the API server's `apiserver_validating_admission_policy_check_total`), the operator got no API warnings; the operator reaches the controllers. The release is then removed (the CRD stays) and the agent returns to pinned mode. When the chart or the image of that version cannot be pulled (5 attempts, 15 s apart) the step is skipped with a line saying so, and the final line names it ("passed except the skipped: upgrade"); `E2E_REQUIRE_UPGRADE=1` makes that a failure. `E2E_UPGRADE_MODES` picks the objects |
| `managed` | an Egress in `e2e-a`: the operator created the objects there; the default peers cluster is `e2e-a-e2e-<id>` with the first 6 characters of the UID of `kube-system`; the controller registered slots at the agent; instances brought up tunnels with keys born inside them; verdict ok; HTTP CONNECT and SOCKS5 through the proxy Service; the controller NetworkPolicy admits the operator from `watari-system` (status comes through) and nobody else (a pod of `watari-system` without the operator label and a client pod are refused). Then both controller pods of the settled object are replaced: their logs have no `degraded` verdict and no "Kubernetes API unavailable" (#68) |
| `limits` | an Egress `lim` in `e2e-a` with one instance, registered at the agent as a person would for one instance (`bannin client add … -max-slots 1`); the count raised to 2: within 60 s the `Ready` reason is `AgentSlotLimit`, `status.peers.refused` names the server, the cause, the instance and the `bannin client add -update … -max-slots <n>` command, a Warning event; the command run at the agent → `2/2`; deleting the object releases both slots |
| `ca` | an Egress `ca` in `e2e-a` with a client certificate from a throw-away CA (openssl, a URI SAN) in `spec.peers.clientSecretName`, the agent in mixed mode with that CA: before the registration the `Ready` reason is `AwaitingRegistration` with no Warning event; `status.peers.clientIdentityKind` is `uri`, `registerCommand` identifies the client by `-uri` (not `-key`); registered first with a wrong `-source`: `bannin rejected` counts the refused connections as they come (grows within 15 s) while the object still awaits its registration; the printed command with `-update`, run after the object has waited `E2E_REGISTER_AFTER` (180 s): the slot within 12 s of it, and from the registration to ok, polled every second, never `critical` and no `outage` in the controller's log; the certificate reissued with a new key: the object stays ok, the command does not change |
| `firststart` | an ordinary first start: an Egress `fs` in `e2e-a` with 2 instances whose controller key is not registered at the agent when it is created; after `E2E_FIRSTSTART_WAIT` (60 s) the printed `registerCommand` is run; from the creation to ok 2/2, polled every second: never `critical`, no Warning event of the object, no `outage` in the controller's log, and the second slot within 15 s of the first; then the object is deleted and applied again at once (its pods still terminating): the same checks by the new object's UID, never `ok` before its own registration, never the previous object's key |
| `addserver` | a second VPN server (a second container) added to a healthy Egress `add`: while its agent awaits the registration the verdict stays ok and the server is `introducing`; registered, it comes up; one `ServerAdded` and one `ServerIntroduced` event and no Warning event. Then it is removed from the object: its slots at the second agent are gone within 4 minutes, `SlotsReleasing` and `SlotsReleased` name it, no Warning event, verdict ok throughout |
| `multi` | a second Egress with the same name in `e2e-b` (daemonset mode) and a second one in `e2e-a`: all work at once, `kubectl get egress -A`, per-object ServiceAccounts and RoleBindings, the node-reader binding lists every controller |
| `metrics` | the chart's ServiceMonitor, PodMonitor, PrometheusRule and dashboard ConfigMap render with the values on (the ConfigMap passes a server-side dry run); two Egress objects in `e2e-m` with `spec.metrics.enabled`; a plain Prometheus (`E2E_PROM_IMAGE`, `mirror.gcr.io/prom/prometheus:v3.17.0`; no Prometheus Operator) with the scrape configuration of [Metrics](#metrics) taken verbatim from this file and the chart's alerts as a rules file; traffic through both proxies; then every query of the dashboard that must have data has some (the operator, controller and instance targets up, the agents' `bannin_*` series through the controllers among them), the others (data only after an event or in a failure) and every alert expression run without error, and every rule is loaded and healthy (`hack/e2e/promcheck`); then the objects, Prometheus and its ClusterRole are removed |
| `rollout` | changing `spec.image.tag`: exactly one (canary) instance updated, `waiting_promotion`, the hint carries `-n e2e-a`; the promote annotation updates the rest; the rollout phase, recorded every second and as the controllers log it, is never `blocked` (#71), the object's `status.version` (recorded with it) changes at most once and never back to a version shown before (#92), the phase of a target only moves forward (pending, canary, verify/waiting_promotion/promoting) and is not `idle` or `done` before the rollout goes on (#95), and the controllers log no warning "instance poll failed" for the instances it replaces (#72: that is info with the reason) |
| `daemonset` | fixed → daemonset: a DaemonSet owned by the Egress, an instance on every node, StatefulSet at 0; two daemonset objects at once keep their slots (`<cluster>/<node>`, different clusters); a rollout of the daemonset object with clients that keep their tunnels (curl inside TLS: a request a second to a public endpoint, HTTP/2 and HTTP/1.1; and to `hack/e2e/slowserver` in the VPN server's container, through `spec.proxy.allowedDestinations`, clients that always have a request in flight: HTTP/2 a request a second answered in 1.1–1.9 s, long polls of 5 s one after another over HTTP/1.1 and HTTP/2, HTTP/2 POSTs of 256 KiB and 1 KiB a second apart), checked as in `rollout` and with `pending` seen first, and in addition: no request fails, and no replaced instance cuts tunnels at the shutdown deadline (#58, #66, #90, #94); back to fixed |
| `conflict` | an Egress in `e2e-c` with the peers cluster of `e2e-a/e2e` at the same agent (and the agent even allows its client for that cluster): `PeersClusterConflict`, nothing of it created, the first object keeps its slots and verdict; after another cluster is set it works; its deletion releases only its own slots |
| `security` | `kubectl auth can-i` of the operator and a controller (the table in [Permissions](#permissions-and-threat-model); of namespaces the operator may only get `kube-system`); the admission policy denials |
| `delete` | deleting an object: its slots released (0), the others intact, all its objects (with the ServiceAccount and RoleBinding) removed, its node-reader entry removed |
| `nsdelete` | deleting a namespace with a working Egress inside: the namespace goes away (the finalizer waits only the 30 s grace, `SlotsReleaseAbandoned`), the node-reader entry is removed; the slots stay at the agent until its lease expires |
| `modes` | after the all-namespaces release is removed (the CRD stays): `watch.mode: own` and `watch.mode: list` — an object in a watched namespace works, one outside is untouched; the permissions follow the mode (`auth can-i`); the default peers cluster has the cluster identifier there too (`controllerNodeAccess` is on in both) |

Requires docker, k3d, kubectl, helm, git, openssl (and go, unless a prebuilt agent
binary is given in `E2E_BANNIN_BIN`). Variables are at the top of the script;
`E2E_STEPS` selects steps. `E2E_OLD_AGENT=1` runs the **released** agent of
`E2E_FROM_VERSION` (`bannin-linux-amd64` of the GitHub release, checked
against its `SHA256SUMS`) with the operator and controller of this tree; the
steps then default to `install managed` (the mixed-version case of an agent
updated later than the cluster). The
run is not part of the checks of every change (it needs `/dev/net/tun` and
NET_ADMIN for the AmneziaWG container and takes a while): it is started by
hand, `.github/workflows/e2e.yml`. Its inputs map to the variables (`steps`,
`from_version`, `upgrade_modes`, `old_agent`, `registry_mirror` →
`E2E_REGISTRY_MIRROR`); `require_upgrade` is on by default there, so a
skipped upgrade step fails the workflow run (`E2E_REQUIRE_UPGRADE=1`).

When a step fails, the script collects the evidence before the cluster is
deleted into `diag/` of its work directory (printed at the end and kept
even without `E2E_KEEP`): nodes and pods of all namespaces, `describe` and
logs (current and previous) of the operator, controller and instance pods,
the events of all namespaces by time, `helm list -A`, the `Egress` objects as
YAML and the bannin agent log of the VPN server container; for the `upgrade`
step also its status samples, probe results, policy checks and `helm
history`. The workflow
uploads it as the artifact `e2e-diag`.

## Limitations

- `v1alpha1`: fields may change until `v1beta1` (with a lossless transition).
  The CRD has this one version, served and stored, so an upgrade converts
  nothing; the schema must be at least as new as the operator
  ([Upgrade](#upgrade)), and changes that need an action are listed in
  `CHANGELOG.md`.
- During a rollout, a change of `spec` that lands in the instance
  configuration does not reach the instances that are not replaced yet
  (their configuration is frozen, see
  [Upgrades and version skew](#upgrades-and-version-skew)); this applies to
  rollouts that follow an operator upgrade, not to a change of
  `spec.image` or of the pod template under the same operator.
- Drift of created objects (manual edits) is corrected at the next
  reconciliation (every 15 s), not instantly: the operator watches only
  Egress objects.
- The state for `status` is fetched from the controller over HTTP: the
  network between the operator namespace and the object namespace must
  allow it (the controller NetworkPolicy the operator creates admits the
  operator pods; an additional default-deny policy of the namespace must
  too). It is refreshed at every reconciliation, at least every 15 s; while
  the egress is not at its target (instances not all there and ready, a
  rollout step or a planned change in progress, a verdict other than `ok`,
  the controller restarting) every 5 s, so `kubectl get egress` lags the
  controller by a few seconds. A state that stays away from its target with
  no change of the status for 10 minutes is refreshed at the regular period
  again.
- The cluster identifier in the default peers cluster is 6 hex characters
  (24 bits) of a random UID: enough to keep the installations of one VPN
  server apart, not a guarantee of uniqueness — if two Kubernetes clusters
  ever get the same one, the agent refuses the second client (one cluster
  value — one client), and `clusterName` or `spec.peers.cluster` settles it.
  It is read once per operator start.
- The peers cluster conflict check sees only the Egress objects of this
  Kubernetes cluster in the watched namespaces (between Kubernetes clusters
  the agent keeps them apart: one cluster value — one client, see
  [Several Kubernetes clusters on one VPN server](#several-kubernetes-clusters-on-one-vpn-server));
  the claim of a cluster is
  in memory until `status.peers.cluster` is written (a leader change
  between the two, within a second, could let a second object through).
