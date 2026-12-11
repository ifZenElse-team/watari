# watari

Russian version: [README.ru.md](README.ru.md)

watari (渡り) is Japanese for *crossing*: Kubernetes cluster egress to the internet through
[AmneziaWG](https://github.com/amnezia-vpn/amneziawg-go) VPN servers: HTTP
and SOCKS5 proxies, tunnels **inside the process** (no tun device, no
NET_ADMIN, no root), multiple servers at once with failover, and a
Kubernetes operator that installs and runs all of it from a single object.

```
 cluster pods ──HTTP CONNECT / SOCKS5──► egress instances ──AmneziaWG tunnels──► VPN servers ──► internet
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

```sh
# the operator (watches all namespaces); <version> is a release without "v", for example 1.8.0
helm install watari oci://ghcr.io/ifzenelse-team/charts/watari --version <version> -n watari-system --create-namespace
kubectl create namespace watari
kubectl -n watari apply -f examples/minimal.yaml     # your server, the server key and the agent fingerprint
kubectl -n watari get egress watari -o jsonpath='{.status.peers.clientKeyFingerprint} {.status.peers.cluster}'   # → to the bannin agent
# sha256:…  watari-3fa9c1                            # the end of the second value identifies your cluster: yours differs
kubectl get egress -A                                # VERDICT ok, READY 2/2
curl -x http://watari.watari.svc:8888 https://example.com/   # from a pod in the watari namespace
```

The examples (`examples/minimal.yaml`) are in the repository
(`git clone https://github.com/ifZenElse-team/watari`). The chart in a
checkout (`charts/watari`) has the placeholder image repository
`registry.example.com/watari`, while the published chart points at the
project image; installing from the tree therefore names the image:

```sh
helm install watari charts/watari -n watari-system --create-namespace \
  --set image.repository=ghcr.io/ifzenelse-team/watari --set image.tag=v<version>
```

Details: [docs/operator.md](docs/operator.md).

## Documentation

| Document | Contents |
|---|---|
| [docs/operator.md](docs/operator.md) | the operator: architecture, quick start, layout and watch modes, `Egress` reference, Helm chart, permissions and threat model, operations, moving to the operator's own namespace, migrating from a file-based installation, design decisions, languages |
| [docs/reference.md](docs/reference.md) | instances and the controller: configuration, managed connections, tunnel selection, `/status` and `/check`, notifications, scaling, rollout, web UI; installation without the operator (file-based) |
| [docs/glossary.md](docs/glossary.md) | glossary: one word per concept in both languages |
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

## License

MIT, see [LICENSE](LICENSE). Licenses of third-party modules are in
`THIRD_PARTY_LICENSES/` (and in `/licenses` of the image); the copy in
`internal/netstack` keeps its own MIT license next to it.
