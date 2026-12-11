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
[Egress reference](#egress-reference) · [Helm chart](#helm-chart)
([Signatures and mirrors](#verifying-signatures-air-gapped-install) · [Upgrade](#upgrade) ·
[Uninstall](#uninstall) · [GitOps](#gitops)) ·
[Permissions and threat model](#permissions-and-threat-model) · [Operations](#operations) ·
[Moving to the operator's own namespace](#moving-to-the-operators-own-namespace) ·
[Migrating from a file-based installation](#migrating-from-a-file-based-installation) ·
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
  (server-side apply, field manager `egress-operator`), writes `status`,
  releases slots on deletion. It does not read Secrets. It lives in its own
  namespace (by default `watari-system`) and manages Egress objects in any
  namespace, the way CloudNativePG does: everything an object needs is
  created next to it ([Layout and watch modes](#layout-and-watch-modes)).
- **Controller** — the same code as in a file-based installation (`egress
  controller`, `docs/reference.md`): polling instances, instance count and
  fixed/daemonset mode, rollout with a canary and gates, managed connections
  at bannin agents, verdict, `/status`, `/check`, web UI. The operator writes
  its configuration into a ConfigMap, and the controller reloads it on the
  fly. Each object gets its own controller (its own pods): objects are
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
| Controller ServiceAccount and its RoleBinding to the controller role | `egress-controller-X` | created once by the operator (never changed) |

All of them are in the namespace of the Egress and have `ownerReferences`
pointing to it: delete the object and Kubernetes removes everything. The
only cluster-wide trace of an object is its controller's entry in the
node-reader ClusterRoleBinding of the chart (a subject `<namespace>/egress-controller-X`);
the operator adds it with the object and removes it when the object is gone.
Objects with the same name in different namespaces do not clash. The object
name is at most 40 characters (a CRD rule).

## Quick start

The same path as in [README.md](../README.md#quick-start), with the details.

What it assumes:

- **Kubernetes ≥ 1.30.** The instances use the `preStop` `sleep` hook (on by
  default since 1.30), and the optional admission policies are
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
# 1. On the VPN server, after the agent quick start (steps 1–6, no clients yet),
#    note the address of the AmneziaWG server (host:port), its public key
#    (`awg show awg0 public-key` in the AmneziaWG container, or [Peer] PublicKey
#    of a client config) and the agent fingerprint
#    (`bannin fingerprint /etc/bannin/tls/agent.crt`).

# 2. Operator in its own namespace (the CRD is installed by the same chart);
#    it watches Egress objects in all namespaces
helm install watari oci://ghcr.io/ifzenelse-team/charts/watari --version <version> -n watari-system --create-namespace
# or from a checkout, where the chart has the placeholder image repository
# registry.example.com/watari, so the image is named explicitly:
#   helm install watari charts/watari -n watari-system --create-namespace \
#     --set image.repository=ghcr.io/ifzenelse-team/watari --set image.tag=v<version>

# 3. Object in the namespace where the egress should live (here: watari):
#    the example with the three values of step 1 filled in
kubectl create namespace watari
curl -fsSLo egress.yaml https://raw.githubusercontent.com/ifZenElse-team/watari/v<version>/examples/minimal.yaml
$EDITOR egress.yaml
kubectl -n watari apply -f egress.yaml

# 4. The controller's client fingerprint (the operator created the key pair)
#    and the slot cluster (spec.peers.cluster; by default the operator makes it up) — give both to the agent:
kubectl -n watari get egress watari -o jsonpath='{.status.peers.clientKeyFingerprint} {.status.peers.cluster}{"\n"}'
# sha256:…  watari-3fa9c1
#    (the end, 3fa9c1 here, identifies your Kubernetes cluster: yours is different — copy the value from the status)
#    on the VPN server (as root), with the two values just printed and the address the cluster connects from:
#      bannin client add -name my-cluster -key sha256:… -cluster watari-3fa9c1 -source 198.51.100.7/32
#    (or by hand in the agent config: clients: [{name: my-cluster, public_key_sha256: ["sha256:…"], clusters: [watari-3fa9c1]}])

# 5. Done when the verdict is ok (about two minutes after step 4: the controller
#    retries the agent with a backoff, then the instance gets a slot):
kubectl get egress -A
# NAMESPACE   NAME     VERDICT   READY   VERSION   ROLLOUT   AGE
# watari      watari   ok        1/1     v1.8.0    done      2m

# 6. Use it from a pod of the same namespace (other namespaces: spec.proxy.networkPolicy.from)
#    (the retries: with some CNIs, k3s/k3d with kube-router among them, a new pod's
#    first connection in its first second is refused until the NetworkPolicy
#    controller has learned the pod's address)
kubectl -n watari run curl --rm -it --restart=Never --image=curlimages/curl -- \
  curl -sS --retry 5 --retry-connrefused --retry-delay 1 -x http://watari:8888 https://www.cloudflare.com/cdn-cgi/trace
# from a pod of your own:
#   curl -x http://watari.watari.svc:8888 https://example.com/
#   curl --socks5-hostname watari.watari.svc:1080 https://example.com/

# 7. After any upgrade of the chart the instances wait for promotion (Operations, "Instance rollout"):
kubectl -n watari annotate egress watari watari.ifzenelse.space/promote=v<new version> --overwrite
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
bannin token create -cluster watari-3fa9c1 -source 198.51.100.7/32
# bnj_5d0c2a9e41b7f3a8.Qm9…          (shown once)

# in the cluster: the token as a Secret, and a reference to it in the object
kubectl -n watari create secret generic vpn-1-join --from-literal=token='bnj_5d0c2a9e41b7f3a8.Qm9…'
kubectl -n watari patch egress watari --type=json -p \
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
| `own` | only in the release namespace | Role in the release namespace | rights in that namespace; with `controllerNodeAccess: false` and `crds.enabled: false` — no cluster-wide objects at all (the default peers cluster then has no cluster identifier: [The peers cluster](#multiple-objects)) |
| `list` | in `watch.namespaces` | Role + RoleBinding in each of them (the chart creates them; the namespaces must exist) | rights in those namespaces (+ cluster rights for the node-reader objects and the CRD, unless turned off) |

In `own` and `list` modes the controller role is also a Role in each
watched namespace, and the operator binds the controllers to it; objects
outside the watched namespaces are not touched (no status, no finalizer).
The operator learns its own namespace from the pod (`POD_NAMESPACE`, the
Downward API): the leader Lease lives there, and the controller
NetworkPolicy of every object admits the operator pods of that namespace
(`namespaceSelector` by `kubernetes.io/metadata.name` and `podSelector`
`app.kubernetes.io/name: egress-operator`), wherever the object is.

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
| `copies.podSecurityContext`, `securityContext` | strict | non-root (65534), seccomp RuntimeDefault, read-only root, no capabilities. A value replaces the default as a whole. The operator does not apply an object (condition `Reconciled`, reason `InvalidSpec`, a Warning event) whose contexts ask for `privileged: true`, `allowPrivilegeEscalation: true`, anything in `capabilities.add`, a `procMount` other than `Default`, the `Unconfined` seccomp or AppArmor profile, or `windowsOptions.hostProcess: true` — unless the cluster administrator set the chart value `allowUnsafeSecurityContext: true` ([Who may create and change Egress objects](#who-may-create-and-change-egress-objects)) |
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
| `peers.cluster` | `<name>-<id>`, e.g. `watari-3fa9c1` | the cluster part of slot names at the agent (`[a-z0-9-]{1,40}`). The default is made by the operator: the object name — `<namespace>-<name>` when the namespace is not named as the object — and a 6-character identifier of this Kubernetes cluster; with the operator option `clusterName` it is `<clusterName>-<name>` instead; an object that already holds an earlier default keeps it ([The peers cluster](#multiple-objects), [Several Kubernetes clusters on one VPN server](#several-kubernetes-clusters-on-one-vpn-server)). The value in use is `status.peers.cluster`. Egress objects using the same agent need different values ([Multiple objects](#multiple-objects)). `spec.peers` itself may be omitted: every field has a default |
| `peers.clientSecretName` | — | `kubernetes.io/tls` Secret with the controller's client key pair; empty — the operator creates a self-signed one (`X-peers-client`) |
| `peers.caSecretRef` | — | CA used to verify agents (instead of or together with `pins`) |
| `peers.interval`, `renewInterval`, `orphanAfter`, `activeHandshake`, `pendingGrace`, `requestTimeout`, `label` | `30s`, `1h`, `30m`, `3m`, `2m`, `15s`, — | `interval` is also the first step of the retry backoff after an agent error; its limit (`retry_max` of the controller, 5 min) has no field here — see [Retries after an agent failure](reference.md#retries-after-an-agent-failure) |
| `health.targets[]` | `https://www.cloudflare.com/cdn-cgi/trace`, `https://www.gstatic.com/generate_204` | probe through every tunnel; neutral public addresses in two independent networks |
| `health.expectStatus[]`, `interval`, `timeout`, `fall`, `rise` | any, `15s`, `5s`, `2`, `2` | |
| `exitDetection.enabled`, `url`, `format`, `jsonFields`, `interval` | `true`, Cloudflare trace, `cloudflare-trace`, —, `5m` | exit of every tunnel |
| `proxy.httpPort`, `socks5Port` | `8888`, `1080` | `socks5Port: 0` disables SOCKS5 |
| `proxy.maxConnections`, `connectTimeout`, `idleTimeout` | `1024`, `5s`, `10m` | `idleTimeout` — a tunnelled connection without data, and a keep-alive proxy connection between requests |
| `proxy.maxConnectionsPerClient` | no limit | opt-in: concurrent connections of one client address per instance (IPv6: a /64); over it HTTP 503 / SOCKS5 failure, `result="client_limit"` in `egress_proxy_connections_total`. Recommended: about half of `maxConnections` (`512` with the default), so that one client cannot take the whole instance. Leave it unset when the clients share an address: a NodePort/LoadBalancer Service that hides the client address, or one client pod that legitimately holds most of the connections |
| `proxy.responseHeaderTimeout` | no limit | opt-in: a plain HTTP request (not CONNECT) waits this long for the destination's response headers, then 504. A non-streaming request to an LLM API can wait minutes for its headers, so set it above the slowest such request (for example `10m`), or `60s` when no client makes such requests |
| `proxy.allowedClients[]` | RFC 1918 private networks and `fc00::/7` | second line of defence after the NetworkPolicy |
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
| `ui.enabled`, `passwordSecretRef` | `false` | the controller web UI (read-only); the password is plain text or a bcrypt hash |
| `ui.sessionSecretRef`, `title`, `sessionTTL`, `service` | created, object name, `12h` | |
| `ui.trustedProxies` | — | addresses or networks of the Ingress/Gateway pods whose `X-Forwarded-For`/`-Proto`/`-Host` are trusted. **Set it whenever the UI is published through a TLS-terminating Ingress or Gateway** (chart values `uiIngress`, `uiHTTPRoute`): without it the session cookie has no `Secure` attribute and the login attempt limit counts all clients as the proxy's one address (four wrong passwords lock everyone out). The controller logs a warning naming the proxy address at the first such login |
| `ui.secureCookies` | `auto` | `Secure` on the UI cookies: `auto` — when the request is HTTPS according to a trusted proxy; `always` — on every request (a gateway whose addresses are not known in advance; a login over plain `http://localhost`, as with `kubectl port-forward`, then works in Chrome and Firefox but not in Safari); `never` |
| `metrics.enabled` | `false` | Prometheus `/metrics` of the instances and the controller on a separate read-only port 9091 (container port `metrics`); see [Metrics](#metrics). Changing it recreates the pods (the instances as a rollout) |
| `metrics.from[]` | — (everyone) | who may read the metrics port (NetworkPolicyPeer) |
| `metrics.podAnnotations` | `true` | add `prometheus.io/scrape`, `prometheus.io/port`, `prometheus.io/path` to the instance and controller pods |
| `controller.replicas` | `2` | controller replicas (one leader) |
| `controller.resources`, `nodeSelector`, `tolerations`, `priorityClassName` | 10m/32Mi, limit 128Mi | |
| `controller.pollInterval`, `degradeOn[]` | `5s`, — | |
| `deletion.releaseSlots`, `timeout` | `true`, `5m` | release slots at agents before deletion (finalizer) |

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
| `version` | instance version from the template |
| `rollout.phase`, `target`, `canary`, `updated`, `total`, `hint`, `message` | rollout; `hint` is the promotion command |
| `servers[]`: `name`, `state`, `healthy`, `total`, `exitIP`, `exitCountry`, `agentReachable`, `agentJoin`, `agentJoinMessage` | upstreams across all instances; `agentJoin` — what the running controller saw of the join token (`joined`, `failed`; empty — not needed or not presented yet) |
| `peers.cluster`, `clientSecretName`, `clientKeyFingerprint`, `servers`, `serversReachable` | connection to agents: the cluster the controller was given (set once applied; unchanged while the object is blocked), the fingerprint — both go into the agent config |
| `controller.readyReplicas`, `statusURL`, `lastPollTime`, `pollError` | the controller |
| `conditions[]` | `Reconciled` (objects applied; `InvalidSpec`, `ApplyFailed`, `OwnedByOther`, `PeersClusterConflict`), `Ready` (verdict ok), `Progressing` (`RolloutInProgress`, `RolloutWaitingPromotion`, `ChangeInProgress`, `Stable`), `Degraded`, `CapacityLimited` (`ScalingCapacity`: more instances requested than the nodes can take — the egress works with fewer; `CapacityFits`) |

`kubectl get egress` (`-A` for all namespaces): VERDICT, READY, VERSION,
ROLLOUT, AGE; with `-o wide` also MODE and REASON. READY is ready instances
out of the requested number: with `spec.copies.count: 4` and three nodes
that can take an instance it shows `ok` and `3/4` (the egress works, one
instance has no node; the reason is in the `CapacityLimited` condition). Events (`kubectl describe
egress`): changes of the `Ready`/`Reconciled`/`CapacityLimited` reason, created Secrets,
adopted objects of a previous installation, slot release on deletion;
`reason` is the same machine code. The ready commands in `status.rollout.hint`
and in the events carry the object's namespace (`kubectl -n <ns> …`).

### Multiple objects

Objects are independent (their own instances, controller, ServiceAccount,
names), in one namespace or in different ones; two objects with the same
name in different namespaces do not clash (the only cluster-wide entry is
the subject `<namespace>/egress-controller-<name>` in the node-reader
binding). Restrictions: names of derived objects must not clash with
someone else's (then `OwnedByOther`, nothing is touched); an object that
adopted a previous installation with a broad selector
(`app.kubernetes.io/name: egress`) must be the only one in its namespace.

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
| no `clusterName` (the chart default) | `<base>-<id>` | `watari-3fa9c1` / `team-a-watari-3fa9c1` |
| operator option `clusterName: east` | `<clusterName>-<base>` | `east-watari` / `east-team-a-watari` |
| no `clusterName`, and the operator may not read the identifier | `<base>` | `watari` / `team-a-watari` |

- `<base>` is the object name when its namespace has the same name
  (`watari` in `watari` gives `watari`, not `watari-watari`), otherwise
  `<namespace>-<name>`; lowercase, dots of the name become dashes;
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
- a value longer than 40 characters is shortened in the `<base>` part, which
  gets a hash at its end; `clusterName` and `<id>` always survive
  (`a-very-long-namespace-na-1b2c3d-3fa9c1`).

**An existing installation keeps its value.** Before 1.8.0 the default was
`<namespace>-<name>` (`watari-watari`, `team-a-watari`). An object whose
`status.peers.cluster` already holds that value keeps it after the upgrade
and after every operator restart — nothing changes at the agents, nothing to
do. The same goes for a default given without the identifier when the
permission to read it appears later, and for a default given with the
identifier when the permission is taken away later. Only objects that get their cluster for
the first time use the new default. The value moves when you ask for it:
`spec.peers.cluster`, or `clusterName` (then every default becomes
`<clusterName>-<base>`, which also drops the doubled name: `watari-watari`
becomes `east-watari`) — in both cases by the procedure in "Setting
`clusterName` on a running installation" below. To move an object from the
earlier default to the new one without naming the cluster, write the new
value into `spec.peers.cluster` by the same procedure.

### Several Kubernetes clusters on one VPN server

Two or more Kubernetes clusters, each with its own operator, may use the
same VPN server (one bannin agent). Nothing in one Kubernetes cluster knows
about the other, so the separation is set up by hand, in three places.

**1. Different peers clusters.** The `PeersClusterConflict` check cannot see
the other Kubernetes cluster, so the values themselves must differ:

- with nothing set they already do: the default ends with the identifier of
  the Kubernetes cluster (`watari-3fa9c1` here, `watari-0b77e4` there; [The
  peers cluster](#multiple-objects)). Not so in three cases: objects that
  keep the default of a release before 1.8.0 (`watari-watari` here and
  there), an operator that may not read the identifier (`watch.mode: own` or
  `list` with `controllerNodeAccess: false`), and explicit
  `spec.peers.cluster` values chosen the same;
- for readable values give every operator the name of its Kubernetes
  cluster: chart value `clusterName` (flag `-cluster-name`, variable
  `EGRESS_CLUSTER_NAME`; `[a-z0-9-]{1,20}`, the operator does not start with
  another value). The default becomes `<clusterName>-<name>` —
  `east-watari` and `west-watari` (`<clusterName>-<namespace>-<name>` when
  the namespace is not named as the object) — lowercase, dots to dashes, a
  value longer than 40 characters is shortened with a hash, the cluster name
  is always kept. The names are yours to keep different;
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
that slipped through step 1 (also `east` + `eu-watari` against `east-eu` +
`watari`) shows up as a config error at the agent, not as lost tunnels.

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

So a safe limit is the largest number of instances plus the other set of a
mode switch; the sum of the limits should fit into `peers.max_slots` and
into the free addresses of the server's subnet (every slot takes one
address, next to people's entries). A refused slot does not interrupt
anything: the new instance does not become healthy, the others keep working,
`issues[]` shows `account_error` with `slot_limit`.

On the shared VPN server, one command per cluster with the values from its
status (`bannin/README.md`, "Registering a cluster"); the agent validates the
whole config first and applies the new file by itself within 10 s:

```sh
# in cluster east: kubectl -n watari get egress watari -o jsonpath='{.status.peers.clientKeyFingerprint} {.status.peers.cluster}'
bannin client add -name east -key sha256:… -cluster east-watari -max-slots 12
bannin client add -name west -key sha256:… -cluster west-watari -max-slots 12
bannin client list
```

Or with join tokens — nothing is copied from the clusters to the server; each
cluster gets its own token with its own cluster, limit and source address
and puts it into the Secret of `servers[].agent.joinTokenSecretRef`:

```sh
bannin token create -name east -cluster east-watari -max-slots 12 -source 198.51.100.7/32
bannin token create -name west -cluster west-watari -max-slots 12 -source 203.0.113.9/32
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
    clusters: [east-watari]       # status.peers.cluster in cluster east
    max_slots: 12
  - name: west
    public_key_sha256: ["sha256:…"]
    clusters: [west-watari]
    max_slots: 12
```

**Setting `clusterName` on a running installation** changes the wanted
peers cluster of every object without `spec.peers.cluster`, including those
that kept the default of an earlier release (`watari-watari` becomes
`east-watari`, `watari-3fa9c1` becomes `east-watari`) — for the
operator this is the same as editing `spec.peers.cluster` of each of them
(the same conflict check, the controller gets the new cluster in its config
and is rolled, `status.peers.cluster` follows; an object deleted in the
meantime still releases the cluster it holds). Objects with an explicit
`spec.peers.cluster` are not affected. Order:

1. at every agent add the new value next to the old one in the `clusters`
   of the same client (`clusters: [watari-3fa9c1, east-watari]`, where
   the first is the current `status.peers.cluster`; for
   a client registered with the command: `bannin client add -update -name
   east -key sha256:… -cluster watari-3fa9c1 -cluster east-watari`) —
   before the change, otherwise the controller gets `forbidden_cluster`;
2. set `clusterName` (`helm upgrade`); check `status.peers.cluster`;
3. the slots are created anew under the new names, and the old ones have to
   go first: the instances keep their keys, and the agent refuses a key that
   still sits in another slot (`public_key_in_use` in `issues[]`). Nobody
   renews the old slots any more, so the agent deletes them when the lease
   runs out (24 h) and the controller then registers the new ones. To do it
   at a chosen time, on the VPN server:
   `bannin delete -cluster watari-3fa9c1 -yes` — the controller registers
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

The project was renamed to watari, and identifiers keep the word `egress` on
purpose: the kind `Egress`, the labels (`app.kubernetes.io/name:
egress-operator`, `egress`, `egress-controller`), the metrics
(`egress_operator_*`, `egress_controller_*`) and the environment variables
(`EGRESS_*`).

| Value | Default | Description |
|---|---|---|
| `global.imageRegistry` | `""` | registry host that replaces the host of `image.repository` (`registry.example.com/watari` → `<imageRegistry>/watari`); wins over the host written in `image.repository`. For a parent chart or a mirror |
| `global.imagePullSecrets` | `[]` | put in front of `imagePullSecrets`, duplicates dropped; items are `{name: …}` or names |
| `image.repository`, `tag`, `digest`, `pullPolicy` | the image of the release, appVersion | operator image (also the default for the controller and the instances). In the source tree the repository is the placeholder `registry.example.com/watari`; the release workflow writes the image of the release into the published chart, so the published default is `ghcr.io/ifzenelse-team/watari`. Installing from a checkout names the image (`--set image.repository=…`) |
| `imagePullSecrets` | `[]` | pull secrets of the operator pods (the pods of an object use `spec.imagePullSecrets`) |
| `nameOverride`, `fullnameOverride` | `""` | base of the object names: by default the release name when it contains `watari` or `egress`, otherwise `<release>-egress`; the objects are `<base>-operator…`. `nameOverride` replaces the word `egress` in that rule, `fullnameOverride` the whole base |
| `commonLabels` | `{}` | labels for every object of the chart (not for the pod selectors) |
| `replicaCount` | `2` | |
| `crds.enabled`, `crds.keep` | `true`, `true` | install the CRD with the chart; do not delete it on `helm uninstall` |
| `watch.mode` | `all` | `all` — Egress objects in every namespace; `own` — only the release namespace; `list` — the namespaces in `watch.namespaces` ([Layout and watch modes](#layout-and-watch-modes)) |
| `watch.namespaces` | `[]` | for `list`: the namespaces (they must exist; the release namespace is not added implicitly). Ignored in the other modes: the install notes warn |
| `clusterWide` | — | removed in 1.7.0: a value that disagrees with `watch.mode` fails the install with a message (`true` → `watch.mode: all`, the default; `false` → `watch.mode: own`); one that agrees is ignored |
| `serviceAccount.create`, `name`, `annotations` | `true`, `<base>-operator` | `create: false` uses the existing `serviceAccount.name` (required then); the chart binds its roles to it either way |
| `rbac.aggregate` | `true` | ClusterRoles `<base>-egress-edit` and `<base>-egress-view`, rendered with the CRD ([Who may create and change Egress objects](#who-may-create-and-change-egress-objects)) |
| `controllerNodeAccess` | `true` | the controllers read nodes (daemonset mode and capacity): a node-reader ClusterRole and a ClusterRoleBinding whose subjects the operator maintains |
| `allowUnsafeSecurityContext` | `false` | `true` (`EGRESS_ALLOW_UNSAFE_SECURITY_CONTEXT`): an Egress whose `spec.copies.securityContext` / `podSecurityContext` asks for `privileged`, added capabilities and the like is applied as written instead of being refused; write access to Egress is then node-level access ([Who may create and change Egress objects](#who-may-create-and-change-egress-objects)) |
| `clusterName` | `""` | name of this Kubernetes cluster, `[a-z0-9-]{1,20}` (`EGRESS_CLUSTER_NAME`): the default peers cluster is `<clusterName>-<name>` (`<clusterName>-<namespace>-<name>` when the namespace is not named as the object) instead of `<name>-<id>` with the identifier the operator reads from the cluster. Not required for several Kubernetes clusters on one VPN server (the identifiers already differ), it gives readable values; on a running installation it changes the peers cluster of the objects without `spec.peers.cluster` ([Several Kubernetes clusters on one VPN server](#several-kubernetes-clusters-on-one-vpn-server)) |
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
| `metrics.prometheusRule.enabled`, `namespace`, `labels`, `for.*`, `severity.*` | `false`; `5m`/`1h`/`5m`; `critical`/`warning`/`critical` | three alerts: verdict, rollout waiting for promotion, operator without a leader |
| `networkPolicy.enabled`, `metricsFrom` | `false` | NetworkPolicy for the operator pods |
| `admissionPolicy.enabled` | `false` | ValidatingAdmissionPolicies for the controllers and the operator ([Admission policies](#admission-policies-optional)) |
| `egress.*` | — | removed in 1.8.0: `egress.create: true` or a non-empty `egress.spec` fails the install with a message; the rest of the block (the earlier defaults, which `--reuse-values` carries over) is ignored. The chart no longer creates an Egress object (see below) |
| `uiIngress.enabled`, `egressName`, `egressNamespace`, `host`, `tls`, `className`, `annotations` | disabled | Ingress for the web UI of one object, created next to it. `egressName`, `egressNamespace`, `host` and `tls` are required: the UI listens on plain HTTP, and the chart refuses to render an Ingress without TLS |
| `uiHTTPRoute.enabled`, `egressName`, `egressNamespace`, `parentRefs`, `hostnames` | disabled | the same through the Gateway API; `egressName`, `egressNamespace` and `parentRefs` are required (TLS is the Gateway listener's) |

**The CRD is a template, not in `crds/`.** Helm installs the `crds/`
directory only on the first install and never upgrades it — a new schema
version would never reach the cluster with `helm upgrade`. The template is
upgraded together with the chart; the annotation `helm.sh/resource-policy:
keep` (`crds.keep`) prevents `helm uninstall` from deleting the CRD (that
would delete all Egress objects and, by cascade, their instances). If you
manage the CRD yourself (GitOps, `kubectl apply -f
deploy/crd/egresses.yaml`), set `crds.enabled: false`.

**The chart does not create Egress objects.** Before 1.8.0 `egress.create`
rendered an object from values. Because the CRD is a template of the same
release, Helm validated the object before the CRD existed, so a first
install failed with `no matches for kind "Egress"`; and `helm uninstall`
deleted the object together with the operator, which then could not release
its slots, so the finalizer hung. Apply the object separately: `kubectl
apply`, or a GitOps unit that depends on the release ([GitOps](#gitops)). If
a release of yours did create the object, keep it across the upgrade:

```sh
kubectl -n <ns> annotate egress <name> helm.sh/resource-policy=keep
# then remove egress.* from the values and upgrade: Helm leaves the object in place
```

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
says otherwise) the instances are pulled by that digest.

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

**Which values.** Give your values again (`-f values.yaml`, as a GitOps
tool does) or let Helm reuse those of the release:

- `--reset-then-reuse-values` (Helm ≥ 3.14), **recommended**: the defaults
  of the new chart plus the values you set before. A changed default
  reaches the release.
- `--reuse-values` works too: Helm then renders the new chart with the
  values of the chart the release was installed with, *its defaults
  included*. The chart fills in the values that chart did not have with
  their defaults and ignores leftovers that ask for nothing (the `egress`
  block of the defaults before 1.8.0, a `clusterWide` that agrees with
  `watch.mode`), so an upgrade from 1.7.0 or a 1.8.0 release candidate
  renders the same objects. A default that changed stays at its old value,
  though (for example `uiIngress.host`, `egress.example.com` before 1.8.0).

Either way the upgrade fails with a message when a kept value asks for
something the chart no longer does: `egress.create: true` or an
`egress.spec` (see "The chart does not create Egress objects" above), a
`clusterWide` that disagrees with `watch.mode`, a `uiIngress` or
`uiHTTPRoute` without the values 1.8.0 requires.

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
   kubectl -n <ns> annotate egress <name> watari.ifzenelse.space/promote=v<new version> --overwrite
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

The full procedure, with what stays and what is checked, is
[Moving to the operator's own namespace](#moving-to-the-operators-own-namespace).
A new release name renames the cluster-wide roles
([Names and several releases](#names-and-several-releases)): the controllers
of existing objects lose their permissions until the old-named role exists
again, so keep the name (or set `fullnameOverride` to the old base) when
objects exist.

### Uninstall

The order matters: the operator has to be running while the objects are
deleted, because deleting an object releases its slots on the VPN servers.

```sh
# 1. the objects, and wait until they are gone
kubectl delete egress --all -A --wait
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
and whatever is left at the agent expires with the lease (24 h).

If something is stuck:

- **Slots need not be released** (the VPN server is gone, or you will clean
  it yourself): set `spec.deletion.releaseSlots: false` and delete the
  object; it goes at once.

  ```sh
  kubectl -n <ns> patch egress <name> --type merge -p '{"spec":{"deletion":{"releaseSlots":false}}}'
  ```

- **The operator is not running** (it was uninstalled first), and the
  object stays in `Terminating`: nobody is left to remove the finalizer.
  Either install the operator again and let it finish, or remove the
  finalizer by hand:

  ```sh
  kubectl -n <ns> patch egress <name> --type merge -p '{"metadata":{"finalizers":null}}'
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
  ref: {semver: "1.8.x"}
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
    clusterName: prod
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
  egress <name> watari.ifzenelse.space/promote-`.

## Permissions and threat model

The price of the default layout is that the operator has its permissions in
every namespace. They are kept to what it does, and everything that RBAC
cannot narrow is listed below together with what the optional admission
policies add.

### Operator

`watch.mode: all` — a ClusterRole `<release>-operator`; `own`/`list` — a Role
`<release>-operator` in each watched namespace. The same rules:

| Resource | Verbs | Why |
|---|---|---|
| `egresses` | get, list, watch, patch | objects; the finalizer (merge patch) |
| `egresses/status`, `egresses/finalizers` | update | status; the finalizer (needed for ownerReferences with blockOwnerDeletion) |
| `configmaps` | get, create, patch, update, delete | instance and controller configurations. delete — the configurations of an earlier operator version once no pod reads them (own objects only: the owner is checked) |
| `services`, `networkpolicies` | get, create, patch, update, delete | delete — the web UI Service and the NetworkPolicies when they are disabled (own objects only: the owner is checked) |
| `statefulsets`, `deployments`, `poddisruptionbudgets` | get, create, patch, update | instances, controller, PDB. `update` (PUT) is used only when adopting an object of a previous installation (full replacement); everything else is server-side apply (`patch`). No delete: the garbage collector removes them |
| `secrets` | **create** | create only: the peers client key pair and the web UI session key. The operator cannot read Secrets — the key pair fingerprint is reported by the controller |
| `events` | create | events on objects |
| `serviceaccounts` | get, create | the controller's ServiceAccount `egress-controller-<name>` (owned by the Egress) |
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

### Controller (ServiceAccount `egress-controller-<name>`, one per Egress)

The operator creates it in the object's namespace together with a
RoleBinding to the controller role `<release>-operator-controller`
(ClusterRole in `all` mode, a Role in each namespace otherwise), so a
controller acts only in its own namespace even though the role is a
ClusterRole: `statefulsets` list/watch, `statefulsets/scale` get/update,
`daemonsets` list/watch/create/update/delete, `pods` list/watch,
`pods/eviction` create — the same as in a file-based installation
(`docs/reference.md`, "Controller permissions"), without `resourceNames`
(names depend on the Egress name). With `controllerNodeAccess`: `nodes`
list/watch through the node-reader ClusterRoleBinding. A join token
(`agent.joinTokenSecretRef`) is a file mounted by the kubelet, like the other
secrets of the controller. No Secrets,
ConfigMaps, exec or pod creation (checked with `kubectl auth can-i` in the
end-to-end run: `update daemonsets` in another namespace — no).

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
non-default `procMount`, `Unconfined` seccomp/AppArmor profiles or Windows
`hostProcess` (the object gets `Reconciled=False`, reason `InvalidSpec`,
with the field named, and nothing of it is applied; objects already running
keep running as they were). The cluster administrator lifts this refusal
for the whole operator with the chart value `allowUnsafeSecurityContext:
true` (operator flag `-allow-unsafe-security-context`, environment
`EGRESS_ALLOW_UNSAFE_SECURITY_CONTEXT`); then write access to Egress is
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
  instance count there; reading the node list.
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

### Admission policies (optional)

`admissionPolicy.enabled: true` (Kubernetes ≥ 1.30) installs two
ValidatingAdmissionPolicies with bindings in `Deny` mode; they close most of
what RBAC cannot:

- **Operator** (requests of the operator ServiceAccount only). Nothing in
  `admissionPolicy.deniedNamespaces` (`kube-system`, `kube-public`,
  `kube-node-lease`); with `admissionPolicy.namespaceLabel: key=value` only
  in namespaces with that label (label the namespaces that hold Egress
  objects — then a stolen token reaches no other namespace). Every object it
  creates, changes or deletes must carry `app.kubernetes.io/managed-by:
  egress-operator` and a controlling Egress owner (an object claiming a
  non-existent owner is also removed by the garbage collector within
  seconds). Pod templates: no `hostNetwork`/`hostPID`/`hostIPC`,
  no `hostPath` volumes, no privileged or init containers, no
  `allowPrivilegeEscalation: true`, nothing in `capabilities.add`, no
  `procMount` other than `Default`, no `Unconfined` seccomp or AppArmor
  profile (so with the policies on, such a `spec.copies.securityContext` is
  denied even when the operator runs with `allowUnsafeSecurityContext`); the controller
  Deployment runs as its own ServiceAccount `egress-controller-<name>` only;
  the instance StatefulSet without a ServiceAccount token. Secrets: only
  `kubernetes.io/tls` and `Opaque` (not ServiceAccount tokens). RoleBindings:
  only `egress-controller-<x>` binding the ServiceAccount of the same name in
  the same namespace to the controller role.
- **Controller** (ServiceAccounts named `egress-controller-*`, and
  `egress-controller` of a file-based installation): only the instance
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
under a ServiceAccount named `egress-controller-…`, with any image and any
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
other step of the run works with the policies on). The policies are off by default
because the chart then changes nothing in the cluster beyond its own
objects; Pod Security Admission (`restricted`) on the Egress namespaces is a
good addition.

Other measures: the operator NetworkPolicy (`networkPolicy.enabled`);
`watch.mode: own` or `list` when cluster-wide management is not needed.

## Operations

**Instance rollout.** Change the image (`spec.image.tag`) or any pod template
setting → the controller recreates the canary, verifies it for
`rollout.soak` and waits for promotion (`status.rollout.phase:
waiting_promotion`, condition `Progressing` with reason
`RolloutWaitingPromotion`, a ready-to-run command in `status.rollout.hint`):

```sh
kubectl -n watari annotate egress watari watari.ifzenelse.space/promote=v1.6.0 --overwrite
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

**Instance count and mode.** `spec.copies.count` and `spec.copies.mode` are
changed by editing the object; switching fixed ↔ daemonset happens without
downtime (new instances come up first). The StatefulSet instance count is
managed by the controller (`scale`): the operator does not apply the
`spec.replicas` field (on creation it hands it over to a separate field
manager). The instance PDB has `minAvailable` = instances − 1 (recomputed
from the controller state; while the controller is unreachable or has just
started, the last number it told is kept).

**Node maintenance** works as described in `docs/reference.md` ("Planned
operations"): cordon/drain do not make the verdict degraded within the time
limits.

**What a restart of an instance does to connections.** A pod that is being
replaced (a rollout, a node drain, a scale-down) first sleeps 5 s (`preStop`)
while it is taken out of the Service, then gets SIGTERM: it stops accepting,
and the connections it already carries run for up to 25 s more, after which
they are closed (the pod's grace period is 35 s,
`copies.terminationGracePeriodSeconds`). A long-lived CONNECT stream (a
download, a WebSocket) through that instance is therefore cut about 30 s
after the pod was told to stop, and the client has to reconnect; it then
lands on another instance. A larger grace period extends the draining: the
instance waits for the connections the grace period minus 10 s (the 5 s of
`preStop` and 5 s to exit), so `terminationGracePeriodSeconds: 315` lets
them run for 5 minutes. A grace period below 35 s does not shorten the 25 s
(Kubernetes then stops the pod at the end of the grace period). A rollout touches one instance at a time, so with two or
more instances new connections always have somewhere to go.

**Deletion.** `kubectl delete egress X`: the finalizer
`watari.ifzenelse.space/release-slots` turns on `accounts.decommission` in the
controller (release all of its cluster's slots at the agents — the cluster
in `status.peers.cluster`), waits for `accounts.decommissioned` (up to
`deletion.timeout`, 5 min), then removes itself; the objects (with the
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
`no_poll_yet` / `no_answer_yet` (see "The start of the controller" in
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
(JSON); the operator metrics `egress_operator_reconciles_total{result}`,
`egress_operator_egresses`, `egress_operator_leader`, and everything the
controller and the instances export (below).
A client pod may be refused in its first second. Some CNIs (k3s and k3d with
kube-router, for example) admit a new pod through the NetworkPolicy only once
their policy controller has learned the pod's address, which takes about a
second. A one-shot client that connects right after its start gets
`connection refused`; retrying (`curl --retry-connrefused`) or a readiness
delay is enough, and a long-running client never notices.
If the cluster has another CRD of kind `Egress` (plural `egresses`) in a
different API group, such as Antrea's `egresses.crd.antrea.io`, `kubectl`
may take `egress` for that one: use the full name
`egresses.watari.ifzenelse.space` in the commands of this document instead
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

How Prometheus finds the pods:

- annotations (`metrics.podAnnotations`, on by default):
  `prometheus.io/scrape: "true"`, `prometheus.io/port: "9091"`,
  `prometheus.io/path: /metrics` on the instance and controller pods, for a
  Prometheus with annotation-based pod discovery. A key that is also set in
  `copies.podAnnotations` keeps the value from there: remove an old
  `prometheus.io/port: "9090"` from it;
- Prometheus Operator: the chart value `metrics.podMonitor.enabled: true`
  creates one PodMonitor for the controllers and instances of every object
  (pods with the labels `app.kubernetes.io/managed-by: egress-operator`,
  `app.kubernetes.io/name` `egress` or `egress-controller` and a port named
  `metrics`; every namespace in `watch.mode: all`, otherwise the watched
  ones). The object name becomes the target label
  `app_kubernetes_io_instance`. Set `podAnnotations: false` in the objects
  then, so that the pods are not scraped twice, and admit Prometheus in
  `spec.metrics.from`. A PodMonitor of your own works the same way: select
  the pods by `app.kubernetes.io/instance: X` with
  `podMetricsEndpoints: [{port: metrics}]`;
- a plain Prometheus, without the operator and without annotations:

  ```yaml
  scrape_configs:
    - job_name: watari                    # controllers and instances of the Egress objects
      kubernetes_sd_configs: [{role: pod}]
      relabel_configs:
        - {action: keep, source_labels: [__meta_kubernetes_pod_label_app_kubernetes_io_managed_by], regex: egress-operator}
        - {action: keep, source_labels: [__meta_kubernetes_pod_container_port_name], regex: metrics}
        - {source_labels: [__meta_kubernetes_namespace], target_label: namespace}
        - {source_labels: [__meta_kubernetes_pod_name], target_label: pod}
        - {source_labels: [__meta_kubernetes_pod_label_app_kubernetes_io_instance], target_label: app_kubernetes_io_instance}
    - job_name: watari-operator           # the operator's own metrics (port 9090 of its pods)
      kubernetes_sd_configs: [{role: pod, namespaces: {names: [watari-system]}}]
      relabel_configs:
        - {action: keep, source_labels: [__meta_kubernetes_pod_label_app_kubernetes_io_name], regex: egress-operator}
        - {action: keep, source_labels: [__meta_kubernetes_pod_container_port_name], regex: metrics}
        - {source_labels: [__meta_kubernetes_namespace], target_label: namespace}
        - {source_labels: [__meta_kubernetes_pod_name], target_label: pod}
  ```

Metric names: `docs/reference.md` ("Service port", "Other endpoints"). The
operator's own metrics (`egress_operator_reconciles_total{result}`,
`egress_operator_egresses`, `egress_operator_leader`) are a different
endpoint, the port 9090 of the operator pods, set up by the chart:
`metrics.serviceMonitor` (a ServiceMonitor; `namespace`, `interval`,
`scrapeTimeout`, `labels`, `relabelings`, `metricRelabelings`) and
`networkPolicy.metricsFrom`. The metric names keep the word `egress` after
the rename of the project, so dashboards and rules written for them keep
working.

**Alerts.** `metrics.prometheusRule.enabled: true` creates a PrometheusRule
with a minimal set (the same expressions work in a plain rules file; the
labels are those of the PodMonitor, the ServiceMonitor and the scrape
config above):

| Alert | Expression | Fires after |
|---|---|---|
| `WatariEgressVerdict` | `max by (namespace, app_kubernetes_io_instance) (egress_controller_verdict) >= 2` (2 critical, 3 unknown) | `for.verdict`, 5 min |
| `WatariRolloutWaitingPromotion` | `max by (namespace, app_kubernetes_io_instance) (egress_controller_rollout_phase{phase="waiting_promotion"}) == 1` | `for.promotion`, 1 h |
| `WatariOperatorNoLeader` | `(sum(egress_operator_leader{namespace="watari-system", job="watari-operator"}) or vector(0)) < 1` | `for.leader`, 5 min |

The first two need the controllers' metrics (`spec.metrics.enabled` in the
object and a scrape of the pods); a controller that is not scraped at all
gives no series and no alert, so also alert on
`absent(egress_controller_verdict)` if every cluster is expected to have an
object. The third needs the operator's metrics; without a leader nothing is
reconciled, while the proxies keep working.

## Upgrades and version skew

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
characters of the hash of the operator's image and build version. The pod
template names the ConfigMap, so:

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
planned change in progress. Without that evidence they stay. The
ConfigMaps `X-config` and `X-controller-config` written by operators before
1.8.0 are treated the same way; a ConfigMap that does not belong to the
Egress is never deleted.

**2. A binary does not die of a key it does not know.** From 1.8.0 the
running instance and controller skip configuration keys their version does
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
| operator N, instances pinned by `spec.image` to N−1 ≥ 1.8.0 | indefinitely | the instances skip the keys they do not know (`config_unknown_keys` names them); what those keys turn on does not work on them |
| operator N, instances pinned by `spec.image` to a version before 1.8.0 | not supported | those binaries refuse a file with an unknown key: the canary does not start and the rollout stops at it; the other instances keep working on their previous configuration |
| operator N−1 (`helm rollback`), pods N | until the rollout back finishes | the same rules mirrored, see below |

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
6. When the controller reports the rollout done, the operator deletes the
   previous ConfigMaps and clears the annotation.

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
the controller replicas while the Deployment is rolling). Before 1.8.0 such
a change was written into the one shared ConfigMap; old instances then
refused the reload if it brought a key they did not know, and crash-looped
if their container restarted. What is not part of the instance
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
gates), and then that ConfigMap is deleted. Rolling back to an operator
older than 1.8.0 works the same way for the pods — it writes `X-config` and
`X-controller-config` and points the templates at them — but it does not
know about the generation ConfigMaps of the newer operator and leaves them
behind; they are small, owned by the Egress (deleted with it), and are
picked up again by the next upgrade. Returning only the instances
(`spec.image.tag` set back, the operator unchanged) is an ordinary rollout
within one generation.

**What is not protected.** The operators up to 1.8.0-rc.7 write one shared
ConfigMap, and the binaries up to 1.8.0-rc.7 are strict, so everything that
happens *under such an operator* is as before: upgrading 1.7.x → one of the
1.8.0 release candidates rewrites the configuration of running 1.7.x pods
with the keys `scaling.setting_names` and `rollout.promote_source` (the old
controller refuses the reload and crash-loops if it restarts before its
Deployment has rolled) and, when `spec.metrics.enabled` is turned on while
1.7.x instances await promotion, with `listen.metrics`. Upgrading from any
of them to 1.8.0 is protected, because the operator that carries out the
upgrade is the new one: it does not touch the ConfigMaps the old pods read
(for the versions with the previous API group, after the move described in
[Changing the API group and project name](#changing-the-api-group-and-project-name):
the re-pointed ConfigMaps are the "previous" ones). Two more cases rely on rule 2 alone and therefore need
binaries ≥ 1.8.0: an image tag that is re-pushed and pulled under the same
name with the same build version (use immutable tags or digests), and
instances pinned to an older image.

## Moving to the operator's own namespace

Before 1.7.0 the default was the operator in the same namespace as its
Egress object (`clusterWide: false`). Moving such an installation to the
default layout does not recreate the instances or the slots and does not
interrupt egress: the instances and the controller do not depend on the
operator (the controller keeps its slots at the agents; the operator only
applies objects and writes status). Verified by the end-to-end run
(`hack/e2e/layout.sh`: an operator of 1.7.0-rc.1 next to its object, moved
to `egress-system` and back; continuous requests through the proxy — no
failures; the same StatefulSet and instance pods; the same slots).

The procedure is for two versions with the same API group. An installation
of a version that had another group (1.7.0-rc.1 is one) needs the group
migration as well ([Changing the API group and project
name](#changing-the-api-group-and-project-name)): the new operator does not
read its objects. The end-to-end step is skipped for such a pair of
versions.

Mapping: release `R` in namespace `N` with the Egress `X` in `N`.

0. **Pin the instance image** if `spec.image` is empty and the new chart is
   a newer version: otherwise the instances follow the operator image, and
   installing the new operator starts a normal rollout (a canary, then
   waiting for promotion) — a version upgrade, not part of the move. `kubectl
   -n N patch egress X --type merge -p '{"spec":{"image":{"tag":"<current
   tag>"}}}'` (the current tag is `status.version`; the old operator renders
   the same template, nothing restarts). After the move, remove the pin
   when you want to upgrade the instances.
1. **Check what will stay.** `helm uninstall` removes only the chart's own
   objects: the operator Deployment, its ServiceAccount, Roles and bindings,
   the controller ServiceAccount `R…-controller` of the chart and the
   node-reader objects. The CRD stays (`crds.keep: true`, the annotation
   `helm.sh/resource-policy: keep` on it), the Egress objects stay
   (a release of a chart before 1.8.0 that created them with `egress.create`
   deletes them: annotate such an object with
   `helm.sh/resource-policy=keep` first), and so does everything the operator created (their
   owner is the Egress, not the release). Check:
   `kubectl get crd egresses.<group> -o jsonpath='{.metadata.annotations}'`
   (contains `"helm.sh/resource-policy":"keep"`),
   `helm -n N get manifest R | grep -c 'kind: Egress$'` (0).
2. **Uninstall the old release:** `helm -n N uninstall R`. Check: `kubectl -n
   N get egress X` (still there, verdict unchanged), `kubectl -n N get sts,deploy`
   (the instances and the controller are running). From now until step 4
   nobody reconciles the object: the controller keeps working, but loses
   its Kubernetes permissions (the chart's ServiceAccount is gone) — the
   instance count and rollouts wait; egress itself is not affected.
3. **Give the CRD to the new release.** Helm refuses to install an object
   that carries another release's annotations:
   `kubectl annotate crd egresses.<group> meta.helm.sh/release-name=R2
   meta.helm.sh/release-namespace=watari-system --overwrite` (R2 is the new
   release name, for example `watari`; it may stay `R`).
4. **Install the operator into its own namespace:** `helm install R2 … -n
   watari-system --create-namespace` with the same values as before except
   the removed `clusterWide`; the image pull Secret of the operator image
   (`imagePullSecrets`) must exist in `watari-system`. Check within a minute:
   `kubectl -n N get egress X` — `Reconciled=True`, verdict ok;
   `status.controller.pollError` empty (the operator reaches the controller
   through the updated NetworkPolicy); `kubectl -n N get deploy X-controller
   -o jsonpath='{.spec.template.spec.serviceAccountName}'` —
   `egress-controller-X` (the controller restarts once, one pod at a time);
   the StatefulSet uid and the instance pods unchanged, no rollout
   (`status.rollout.phase` stays `done`); the slots at the agents unchanged; `kubectl get clusterrolebinding R2-…-controller-nodes`
   lists `N/egress-controller-X`.
5. **Rollback** (any time): `helm -n watari-system uninstall R2`, annotate
   the CRD back (`meta.helm.sh/release-namespace=N`, the old release name),
   `helm install R` of the previous version into `N` with the previous
   values. The previous operator takes the object back (the controller
   returns to the chart's ServiceAccount); the ServiceAccount and the
   RoleBinding `egress-controller-X` stay unused until the object is deleted.
   Verified by the same end-to-end step.

## Migrating from a file-based installation

A file-based installation (instance StatefulSet, ConfigMap, controller
Deployment with a file configuration, Service, PDB) is moved to the operator
**without recreating** the StatefulSet, the DaemonSet or the slots on VPN
servers: the operator takes over objects with the same names ("adopts"
them), keeping the immutable selectors, and carries out the pod template
change as a normal rollout (canary, gates). Verified by an end-to-end run
(`hack/e2e/migrate.sh`): continuous requests through the proxy during the
migration — no failures.

Mapping for an `Egress` named `X` = the name of the instance StatefulSet
(usually `egress`): StatefulSet `X`, DaemonSet `X-node`, Deployment
`X-controller`, Services `X`, `X-headless`, `X-controller`,
`X-controller-headless`, `X-controller-ui`, PDBs `X` and `X-controller`,
NetworkPolicy `X-clients`. The ConfigMaps are **not** taken over: the
operator writes its own (`X-config-<gen>`, `X-controller-config-<gen>`,
[Upgrades and version skew](#upgrades-and-version-skew)) and points the pod
templates at them, so the pods of the previous installation keep reading
their own files until the rollout replaces them. The previous ConfigMaps
stay untouched; delete them by hand after step 5.

1. **Nobody else applies the objects of the previous installation any
   more.** If GitOps applies them, first disable pruning (Flux: the
   annotation `kustomize.toolkit.fluxcd.io/prune: disabled` on the objects,
   or suspend the Kustomization), then remove them from the repository.
   Otherwise GitOps will keep putting its values back over the operator's.
2. **Operator:** `helm install` into its own namespace (`watari-system`,
   watching all namespaces), or `watch.mode: own` into the installation's
   namespace. The chart object names (`<release>-operator…`) do not clash
   with the previous ones.
3. **Egress object** with the same meaning as the previous ConfigMaps:
   servers, mode and instance count, `peers.cluster` = the previous
   `accounts.cluster`, `peers.clientSecretName` = the previous Secret with
   the client key pair (the same fingerprint at the agents),
   `rollout.promote: manual`. Check before applying: `kubectl apply
   --dry-run=server`.
4. **Apply.** The operator adopts every object that has no owner (event
   `AdoptedObject`): it replaces it entirely with the desired object (PUT
   with `resourceVersion`) with field ownership reset — otherwise the fields
   of the previous manager that the operator does not set (extra template
   volumes, `minAvailable` next to `maxUnavailable` in a PDB) would stay
   forever. Immutable and foreign fields are kept: selectors, the
   StatefulSet's `spec.replicas`, Service addresses. After that — normal
   server-side apply. The controller restarts with the new configuration
   (Deployment, one pod at a time). The instance pod template has changed →
   rollout: one canary instance is recreated, the rest keep working.
   Check: `status.rollout.phase: waiting_promotion`, verdict `ok`, the
   StatefulSet and DaemonSet uids unchanged, the same number of slots at the
   agents.
5. **Promote** (`kubectl annotate … promote=<current tag>`) — the remaining
   instances, one by one. Check: `ROLLOUT done`, `VERDICT ok`, the objects
   have `ownerReferences` to the Egress.

**Rollback** before step 5: remove the finalizer and delete the object with
`--cascade=orphan` (`kubectl patch egress X --type merge -p
'{"metadata":{"finalizers":null}}'`, `kubectl delete egress X
--cascade=orphan`) — the objects stay; apply the previous manifests again
(the previous template comes back — the controller rolls the canary back).
After step 5 — the same; the template returns to the previous one through a
rollout.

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

**Server-side apply with `force`**: the operator owns the fields it sets and
"adopts" objects of a previous installation the same way; it does not apply
the StatefulSet's `spec.replicas` (otherwise it would reset the instance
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
| operator (conditions, events, `status.message`) | chart `lang` → `EGRESS_LANG` | `en` |
| instance config | `language`; `notify.telegram.language` | `en`; the instance language |
| controller config | `language`; `alert.language` | `en`; the controller language |

The operator writes `spec.language` into both configs (instances and
controller), and `spec.notifications.language` into the instances'
`notify.telegram.language` and the controller's `alert.language`.

**Selection order.** Services (instance `egress`, `watari controller`,
`watari operator`): flag `-lang` → variable `EGRESS_LANG` → `language` in the
config → `en`; services ignore the locale. One-off commands (`-check`,
`-check-config`, `controller -check`, `keygen`, `fingerprint`,
`ui-password`, `-notify-test`, help): flag → variable → config (if the
command reads one) → locale (`LC_ALL`, `LC_MESSAGES`, `LANG`) → `en`. HTTP
(`/status`, `/check`, web UI, `/v1/*`): parameter `?lang=en|ru` → header
`Accept-Language` → the server language; responses carry `Content-Language`
and `Vary: Accept-Language`. Web UI: the language switch in the header is
remembered in the `egress_lang` cookie; without it — `Accept-Language`, then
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

**After** it, a migration is required, and there is no automatic one: the
operator reads only objects of its own group. This concerns installations
of the pre-release versions up to 1.8.0-rc.4, which had another group. What
such a move has to deal with:

- Egress objects of the old group do not exist for the new CRD: every
  object is created again in the new group with the same name, namespace
  and spec. Set `spec.peers.cluster` explicitly to the old
  `status.peers.cluster`: a new object has no status, so without it it gets
  today's default and, with another cluster, other slots. The
  `<group>/promote` annotation moves to its new key.
- Everything the old operator created is owned by the old object
  (`ownerReferences` with its UID). The new operator leaves such objects
  alone (reason `OwnedByOther`), and the Kubernetes garbage collector
  deletes them once the old object is gone. So **before** the old object is
  deleted, the `ownerReferences` of everything it owns (the StatefulSet,
  the controller Deployment, ConfigMaps, Services, PDBs, NetworkPolicies,
  the controller ServiceAccount and RoleBinding, the Secrets the operator
  generated) are re-pointed to the new object (`apiVersion` and `uid`).
- The old object's finalizer releases the slots at the agents. It acts only
  through the old operator: stop the old operator first (and set
  `deletion.releaseSlots: false` on the old object), then remove the
  finalizer by hand and delete the object.
- The selector of the instance DaemonSet contains `<group>/copies` and is
  immutable, and the controller recognizes its DaemonSet by the
  `<group>/owner` annotation: a DaemonSet of the old group cannot be carried
  over. Switch the object to `fixed` mode with the old operator before the
  move and back to `daemonset` after it (both switches keep egress
  running).
- The instance pod template carries the `<group>/egress` label and the
  anti-affinity on `<group>/copies`: the new operator's template differs, so
  the move ends with a regular rollout (a canary, then promotion).
- While both CRDs exist, `kubectl get egress` is ambiguous (the same kind,
  plural and short names): use `egresses.<group>`.

The order: the old operator stopped → the new CRD and operator → the new
objects → `ownerReferences` re-pointed → `Reconciled=True`, the same
StatefulSet UID, the same slots → the old objects (finalizer removed) and
the old CRD deleted. The instances and the controller keep running
throughout: they do not depend on the operator. The procedure follows from
the code and has not been run end to end: try it on a test installation
first.

The Go module path is `github.com/ifZenElse-team/watari` (the repository
address). Changing it means `go.mod`, the imports (`gofmt -r` or `sed`) and
the build commands that set the version (`-ldflags -X
<module>/internal/app.Version=…` for `watari` in `deploy/Dockerfile`, `-X
<module>/bannin/internal/version.Version=…` for the agent). The agent client (`bannin/client`) is part of the same
module, so the build needs no private module and no token.

## End-to-end run (k3d)

`hack/e2e-k3d.sh` runs on a clean k3d cluster without external services
(except internet access for probes; k3s enforces NetworkPolicy): it builds
the image, runs `helm install` into `egress-system` (watching all namespaces,
the admission policies on), brings up a VPN server (an
`amneziavpn/amneziawg-go` container in the cluster network, NAT) with a real
bannin agent inside (pinned mode), creates Egress objects in other
namespaces and checks:

| Step | What is proven |
|---|---|
| `managed` | an Egress in `e2e-a`: the operator created the objects there; the default peers cluster is `e2e-a-e2e-<id>` with the first 6 characters of the UID of `kube-system`; the controller registered slots at the agent; instances brought up tunnels with keys born inside them; verdict ok; HTTP CONNECT and SOCKS5 through the proxy Service; the controller NetworkPolicy admits the operator from `egress-system` (status comes through) and nobody else (a pod of `egress-system` without the operator label and a client pod are refused) |
| `multi` | a second Egress with the same name in `e2e-b` (daemonset mode) and a second one in `e2e-a`: all work at once, `kubectl get egress -A`, per-object ServiceAccounts and RoleBindings, the node-reader binding lists every controller |
| `rollout` | changing `spec.image.tag`: exactly one (canary) instance updated, `waiting_promotion`, the hint carries `-n e2e-a`; the promote annotation updates the rest |
| `daemonset` | fixed → daemonset: a DaemonSet owned by the Egress, an instance on every node, StatefulSet at 0; two daemonset objects at once keep their slots (`<cluster>/<node>`, different clusters); back to fixed |
| `conflict` | an Egress in `e2e-c` with the peers cluster of `e2e-a/e2e` at the same agent (and the agent even allows its client for that cluster): `PeersClusterConflict`, nothing of it created, the first object keeps its slots and verdict; after another cluster is set it works; its deletion releases only its own slots |
| `security` | `kubectl auth can-i` of the operator and a controller (the table in [Permissions](#permissions-and-threat-model); of namespaces the operator may only get `kube-system`); the admission policy denials |
| `delete` | deleting an object: its slots released (0), the others intact, all its objects (with the ServiceAccount and RoleBinding) removed, its node-reader entry removed |
| `nsdelete` | deleting a namespace with a working Egress inside: the namespace goes away (the finalizer waits only the 30 s grace, `SlotsReleaseAbandoned`), the node-reader entry is removed; the slots stay at the agent until its lease expires |
| `migrate` | a file-based installation (daemonset, controller configured by a ConfigMap) in `e2e-legacy` adopted by the operator from `egress-system` without recreating the StatefulSet/DaemonSet or the slots; requests through the proxy during the migration — no failures |
| `modes` | after the all-namespaces release is removed (the CRD stays): `watch.mode: own` and `watch.mode: list` — an object in a watched namespace works, one outside is untouched; the permissions follow the mode (`auth can-i`); the default peers cluster has the cluster identifier there too (`controllerNodeAccess` is on in both) |
| `layout` | an operator of the previous version (1.7.0-rc.1) next to its object (instance image pinned, step 0) is moved to `egress-system` and back ([Moving to the operator's own namespace](#moving-to-the-operators-own-namespace)): the same StatefulSet and instance pods, the same slots, continuous requests without failures, also for 60 s without any operator. **Skipped**, with the reason printed, when `E2E_OLD_REF` has another API group than the tree (the default 1.7.0-rc.1 does): the operator does not read objects of another group, so there is nothing it could take over; set `E2E_OLD_REF` to a ref with the current group to run it |

Requires docker, k3d, kubectl, helm, git (and go, unless a prebuilt agent
binary is given in `E2E_BANNIN_BIN`). Variables are at the top of the script;
`E2E_STEPS` selects steps. The
run is not part of the checks of every change (it needs `/dev/net/tun` and
NET_ADMIN for the AmneziaWG container and takes a while): it is started by
hand, `.github/workflows/e2e.yml`.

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
  too).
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
