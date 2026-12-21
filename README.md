# watari

Russian version: [README.ru.md](README.ru.md)

watari (渡り) is Japanese for *crossing*: Kubernetes cluster egress to the internet through
[AmneziaWG](https://github.com/amnezia-vpn/amneziawg-go) VPN servers: HTTP
and SOCKS5 proxies, tunnels **inside the process** (no tun device, no
NET_ADMIN, no root), multiple servers at once with failover, and a
Kubernetes operator that installs and runs all of it from a single object.

```
 cluster pods ──HTTP CONNECT / SOCKS5──► watari instances ──AmneziaWG tunnels──► VPN servers ──► internet
                                            ▲  (each connection goes through any healthy tunnel,
                                            │   a failed one is retried through another)
 kubectl apply ── Egress ──► operator ──► controller: instance count, rollout, slots on
                                          servers (bannin agent), verdict, /status, web UI
```

- **Proxy instances** — a single static binary on a `scratch` base; health
  probes through every tunnel, exit detection, destinations in private and
  special-purpose networks denied, notifications (optional).
- **Controller** — keeps the number of instances (`fixed`) or an instance on
  every node (`daemonset`), rolls out a new version one instance at a time
  with a canary and manual promotion, creates instance slots on VPN servers
  through the bannin agent (the tunnel key is born in the instance and never
  leaves it), and combines the state of all instances into a single verdict.
- **Operator** — `helm install` into its own namespace of any cluster, then
  `kubectl apply` an `Egress` object in any namespace: it creates everything
  else next to the object (ConfigMap, StatefulSet/DaemonSet, Service, PDB,
  NetworkPolicy, controller, keys) and keeps it in line with `spec`;
  deleting the object removes everything, including the slots on the
  servers.

## Quick start

The whole path from nothing to a working proxy. What it assumes:

- **Kubernetes ≥ 1.30** (the instances use the `preStop` `sleep` hook, on
  by default since 1.30) and Helm ≥ 3.8.
- **A CNI that enforces NetworkPolicy.** Without one the steps still work,
  but the proxy is open to every pod of the cluster.
- **One schedulable node per instance.** Instances run one per node, and
  only on nodes without a `NoSchedule` taint. The example asks for one
  instance, so a one-node kind, k3d or minikube cluster is enough.
- **Network.** The nodes reach the VPN server over UDP (the AmneziaWG
  port); the controller pods reach the agent on the server over TCP (7443 in
  the examples).

1. **A VPN server with AmneziaWG and the bannin agent.** Install and start
   the agent on the server, steps 1–6 of
   [bannin/README.md, "Quick start"](bannin/README.md#quick-start-pinned-keys-no-ca).
   It starts without any client: the cluster is registered in step 4 below.
   Step 4 there, `bannin egress`, prints what this cluster needs to know of
   the server, ready to paste into the object of step 3: the address of the
   AmneziaWG server (`host:port`), its public key, the agent URL and the
   agent fingerprint.

2. **The operator**, in its own namespace (the CRD comes with the chart;
   `<version>` is a release without `v`, for example `1.10.1`):

   ```sh
   helm install watari oci://ghcr.io/ifzenelse-team/charts/watari --version <version> \
     -n watari-system --create-namespace
   ```

3. **The object**, in the namespace where the egress should live: the lines
   below, followed by the lines `bannin egress` prints on the server (the
   server's entry of `spec.servers`). Append those lines as they are and do
   not re-indent them: they already start with the four spaces the file
   needs under `servers:` (the example below looks indented further only
   because it sits inside this list):

   ```sh
   kubectl create namespace watari
   cat > egress.yaml <<'EOF'
   apiVersion: watari.ifzenelse.space/v1alpha1
   kind: Egress
   metadata:
     name: watari
     namespace: watari
   spec:
     copies:
       count: 1                  # one instance per node; raise on a multi-node cluster
     servers:
   EOF
   ssh root@vpn1.example.com bannin egress >> egress.yaml   # or: cat >> egress.yaml, paste the lines, Ctrl-D
   kubectl -n watari apply -f egress.yaml
   ```

   The file then reads:

   ```yaml
   apiVersion: watari.ifzenelse.space/v1alpha1
   kind: Egress
   metadata:
     name: watari
     namespace: watari
   spec:
     copies:
       count: 1                  # one instance per node; raise on a multi-node cluster
     servers:
       - name: vpn1
         endpoint: "vpn1.example.com:33355"
         serverPublicKey: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
         agent:
           url: "https://vpn1.example.com:7443"
           pins: ["sha256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="]
   ```

   The same object with comments: [examples/minimal.yaml](examples/minimal.yaml).
   One object is one exit point; more of them, in this namespace or others:
   [Several exit points](#several-exit-points).

4. **Register the cluster at the agent.** The operator has made a client key
   pair for the controller and a name for its slots on the server (the
   *peers cluster*). The status has the command that registers both:

   ```sh
   kubectl -n watari get egress watari -o jsonpath='{.status.peers.registerCommand}{"\n"}'
   # (egress is the short name, fine for reading; commands that change or
   #  delete use the full egresses.watari.ifzenelse.space: another API group
   #  may have a kind Egress too)
   # bannin client add -name watari-watari-3fa9c1 -key sha256:… -cluster watari-watari-3fa9c1 -max-slots 4 -source <address>
   #   (watari-watari-3fa9c1: <namespace>-<name>-<id>; the end identifies your Kubernetes cluster, yours differs)
   ```

   Run it on the VPN server as root, with `<address>` replaced by the
   address your cluster connects from as the server sees it (the public
   address of the nodes or of their NAT; the controller cannot know it):

   ```sh
   bannin client add -name watari-watari-3fa9c1 -key sha256:… -cluster watari-watari-3fa9c1 -max-slots 4 -source 198.51.100.7/32
   ```

   `-max-slots` is the slot limit of this object's client at the server,
   with room to grow so it need not be raised at every scale-up: twice the
   count, or the count plus the eligible nodes (a mode switch holds both
   sets for a while), at least 4, rounded up to a multiple of 4 (4 here, one
   instance). When the object may need more than the limit at the agent, it
   says so before the limit is hit (`status.peers.limitWarnings`) with the
   command to run, `bannin client add -update …`; a refused slot is
   `AgentSlotLimit` with the same command ([operator.md](docs/operator.md#several-kubernetes-clusters-on-one-vpn-server)).

   The agent then accepts that address for this key, and the common
   `allowed_sources` can stay empty. Until then the object says what is
   missing: the reason `AwaitingRegistration` (`VERDICT unknown`, not a
   failure: a Normal event, no alert), with this command in
   `status.message` and in `kubectl describe egress`; `bannin rejected` on
   the server lists the address it refused. An agent that no longer lets
   in a cluster that held slots there is a failure: `VERDICT critical`
   with `NotRegisteredAtAgent` (the agent does not know the key) or
   `AgentSourceNotAdmitted` (it closes connections from the cluster's
   address).

   Instead of carrying the fingerprint to the server, the server
   administrator can issue a one-time join token (`bannin token create
   -cluster watari-watari-3fa9c1 -max-slots 4 -source 198.51.100.7/32`); it goes into a Secret
   that the object names in `spec.servers[].agent.joinTokenSecretRef`, and
   the cluster registers itself:
   [docs/operator.md](docs/operator.md#quick-start).

5. **Wait for the verdict.** Usually well under a minute after step 4: while
   the agent refuses, the controller asks it every 10 s, so the instance gets
   its slot within seconds of the registration and brings the tunnel up
   (meanwhile the reason is `TunnelsStarting`, `VERDICT unknown` — not a
   failure, no alert, for at most 3 minutes):

   ```sh
   kubectl get egress -A
   # NAMESPACE   NAME     VERDICT   READY   VERSION   ROLLOUT   REASON       AGE
   # watari      watari   ok        1/1     v1.10.1   done      AllHealthy   2m
   ```

   If it stays `unknown` or `critical`, `kubectl -n watari describe egress
   watari` says what is missing (conditions and events).

6. **Use the proxy** from a pod in the same namespace:

   ```sh
   kubectl -n watari run curl --rm -it --restart=Never --image=curlimages/curl -- \
     curl -sS --connect-timeout 3 --retry 5 --retry-delay 1 --retry-all-errors \
       -x http://watari:8888 https://www.cloudflare.com/cdn-cgi/trace
   # … ip=<the address of the VPN server> …
   ```

   The retries are there for a reason: in the first seconds of a new pod the
   cluster's NetworkPolicy controller (k3s and k3d with kube-router, for
   example) may not know its address yet, and its connections are refused
   (`Could not connect to server`) or dropped (a connect timeout). A later
   attempt gets through; `--retry-all-errors` retries both forms, which
   `--retry-connrefused` alone does not.

   The proxy is `http://watari.watari.svc:8888` (HTTP CONNECT) and
   `socks5://watari.watari.svc:1080`. A NetworkPolicy admits the pods of the
   object's own namespace; to admit other namespaces, list them in
   `spec.proxy.networkPolicy.from` (they are added to the own namespace, the
   commented block in the example).

7. **After any upgrade** of the chart the instances get the new version as
   a rollout that replaces one instance and then **waits for promotion**:

   ```sh
   kubectl -n watari annotate egresses.watari.ifzenelse.space watari watari.ifzenelse.space/promote=v<new version> --overwrite
   ```

   (the ready command is in `status.rollout.hint`; `spec.rollout.promote:
   auto` removes the wait).

A read-only web page of the egress (verdict, instances, tunnels, rollout)
is one Secret and two lines of `spec.ui` away: [Web UI](docs/operator.md#web-ui).

To remove everything, delete the objects before the operator: `kubectl
delete egresses.watari.ifzenelse.space --all -A --wait`, then `helm uninstall watari -n watari-system`
([Uninstall](docs/operator.md#uninstall)).

The chart in a checkout (`charts/watari`) has the placeholder image
repository `registry.example.com/watari`, while the published chart points
at the image of its release; installing from the tree therefore names the
image:

```sh
helm install watari charts/watari -n watari-system --create-namespace \
  --set image.repository=ghcr.io/ifzenelse-team/watari --set image.tag=v<version>
```

Details: [docs/operator.md](docs/operator.md); the chart and its values:
[charts/watari/README.md](charts/watari/README.md).

## Several exit points

One operator runs any number of `Egress` objects, in one namespace or in
several. Each object is an exit point of its own: its own controller and
instances, its own proxy Service `<object>` (`http://<object>.<namespace>.svc:8888`,
SOCKS5 on port 1080), its own client key and its own registration at each
agent, its own web UI. Two exits in the namespace `egress`, each through its
own VPN server (the lines of `bannin egress` from that server, as in step 3):

```sh
kubectl create namespace egress
for x in nl de; do
  printf 'apiVersion: watari.ifzenelse.space/v1alpha1\nkind: Egress\nmetadata:\n  name: %s\n  namespace: egress\nspec:\n  servers:\n' "$x" > "$x.yaml"
  ssh "root@vpn-$x.example.com" bannin egress >> "$x.yaml"
done
kubectl -n egress apply -f nl.yaml -f de.yaml
kubectl -n egress get egress nl -o jsonpath='{.status.peers.registerCommand}{"\n"}'   # run it on vpn-nl
kubectl -n egress get egress de -o jsonpath='{.status.peers.registerCommand}{"\n"}'   # run it on vpn-de
kubectl get egress -A
```

Applications choose the exit by its address: `http://nl.egress.svc:8888`
or `http://de.egress.svc:8888`. Every object is registered separately: its
peers cluster is `<namespace>-<name>-<id>` (`egress-nl-3fa9c1`,
`egress-de-3fa9c1`). Several objects may use the same VPN server — each
takes its own slots there and is its own client with its own limit. Two
objects must not share a peers cluster at one agent (the newer one is not
applied: `PeersClusterConflict`). The pods of one object:
`-l app.kubernetes.io/instance=nl`; of all objects:
`-l app.kubernetes.io/part-of=watari`. More:
[Several exit points](docs/operator.md#several-exit-points).

## Documentation

| Document | Contents |
|---|---|
| [docs/operator.md](docs/operator.md) | the operator: architecture, quick start, layout and watch modes, `Egress` reference, web UI, Helm chart (upgrade, uninstall, GitOps, signatures), permissions and threat model, operations, upgrades and version skew, design decisions, languages |
| [docs/reference.md](docs/reference.md) | instances and the controller: configuration, managed connections, tunnel selection, `/status` and `/check`, notifications, scaling, rollout, web UI; installation without the operator (file-based) |
| [docs/glossary.md](docs/glossary.md) | glossary: one word per concept in both languages |
| [charts/watari/](charts/watari/README.md) | the operator chart: prerequisites, install, verifying signatures, air-gapped install, upgrade, uninstall, values |
| [examples/](examples/) | minimal and full `Egress` objects |
| [bannin/](bannin/README.md) | the agent for VPN servers (bannin, 番人 — *watchman*): creates and removes instance slots on an AmneziaWG server at the controller's request; installation, configuration, API |
| [SECURITY.md](SECURITY.md) | security model, reporting vulnerabilities |
| [CONTRIBUTING.md](CONTRIBUTING.md) | building, tests, end-to-end run, CRD generation, messages and translations |
| [CHANGELOG.md](CHANGELOG.md) | changes by version |

## Status

The operator API is `v1alpha1`. Human-readable texts are available in two
languages: English by default, Russian by setting (`language: ru` in the
instance and controller configs, `spec.language: ru` in the object or
`lang: ru` in the chart; per request: `?lang=` or `Accept-Language`); see
[docs/operator.md](docs/operator.md#languages).

Security: see [SECURITY.md](SECURITY.md) — vulnerabilities are reported
privately through GitHub
([Report a vulnerability](https://github.com/ifZenElse-team/watari/security/advisories/new)),
not in public issues.

## License

MIT, see [LICENSE](LICENSE). Licenses of third-party modules are in
`THIRD_PARTY_LICENSES/` (and in `/licenses` of the image); the copy in
`internal/netstack` keeps its own MIT license next to it.
