# watari

The operator of `Egress` objects: Kubernetes cluster egress to the internet
through [AmneziaWG](https://github.com/amnezia-vpn/amneziawg-go) VPN servers.
For every `Egress` object the operator runs HTTP CONNECT and SOCKS5 proxy
instances with the tunnels inside the process (no tun device, no `NET_ADMIN`,
no root), a controller that rolls them out and registers their slots on the
VPN servers, and everything around them (Services, PDBs, NetworkPolicies).

The chart installs the operator and the CRD. It does **not** create `Egress`
objects: you apply them yourself, in any namespace.

Full documentation: [docs/operator.md](https://github.com/ifZenElse-team/watari/blob/main/docs/operator.md).

## Prerequisites

- Kubernetes ≥ 1.30 (the instances use the `preStop` `sleep` hook, on by
  default since 1.30; the admission policies are
  `ValidatingAdmissionPolicy` `v1`).
- A CNI that enforces NetworkPolicy. Without one everything still works, but
  the proxy and the service ports are open to every pod of the cluster.
- Helm ≥ 3.8 (OCI registries).
- At least one AmneziaWG VPN server with the
  [bannin agent](https://github.com/ifZenElse-team/watari/blob/main/bannin/README.md#quick-start-pinned-keys-no-ca).
- Network: the nodes that run instances reach the VPN endpoint over UDP;
  the controller pods reach the agent over TCP (HTTPS, 7443 by default).
- Instances are one per node, on nodes without a `NoSchedule` taint: a
  cluster needs as many such nodes as `spec.copies.count`.

## Install

```sh
helm install watari oci://ghcr.io/ifzenelse-team/charts/watari --version <version> \
  -n watari-system --create-namespace
```

`<version>` is a release without `v` (the image tag is `v<version>`). Then
apply an `Egress` object
([examples/minimal.yaml](https://github.com/ifZenElse-team/watari/blob/main/examples/minimal.yaml))
and register the cluster at the agent: the
[quick start](https://github.com/ifZenElse-team/watari/blob/main/README.md#quick-start)
is the whole path.

Installing needs cluster-admin by default (the CRD, ClusterRoles, the
admission policies). For an install with namespace rights only see
`watch.mode: own` (with `crds.enabled: false`, `controllerNodeAccess: false`
and `admissionPolicy.enabled: false`) in
[Layout and watch modes](https://github.com/ifZenElse-team/watari/blob/main/docs/operator.md#layout-and-watch-modes).

## Verifying the signatures

The chart and the image are signed with [cosign](https://docs.sigstore.dev/)
(keyless) by the release workflow of the tag:

```sh
identity=https://github.com/ifZenElse-team/watari/.github/workflows/release.yml@refs/tags/v<version>
issuer=https://token.actions.githubusercontent.com
cosign verify ghcr.io/ifzenelse-team/charts/watari:<version> \
  --certificate-identity "$identity" --certificate-oidc-issuer "$issuer"
cosign verify ghcr.io/ifzenelse-team/watari:v<version> \
  --certificate-identity "$identity" --certificate-oidc-issuer "$issuer"
```

Each command prints the digest it verified. Install exactly what was
verified by pinning both digests:

```sh
helm install watari oci://ghcr.io/ifzenelse-team/charts/watari@sha256:<chart digest> \
  -n watari-system --create-namespace --set image.digest=sha256:<image digest>
```

The image also carries SBOM and build provenance attestations
(`gh attestation verify oci://ghcr.io/ifzenelse-team/watari:v<version> --repo ifZenElse-team/watari`).

## Air-gapped install and mirrors

Copy the image (both architectures) and the chart to your registry, then
point the chart at the copy:

```sh
crane copy ghcr.io/ifzenelse-team/watari:v<version> registry.example.com/mirror/watari:v<version>
helm pull oci://ghcr.io/ifzenelse-team/charts/watari --version <version>
helm push watari-<version>.tgz oci://registry.example.com/mirror/charts

helm install watari oci://registry.example.com/mirror/charts/watari --version <version> \
  -n watari-system --create-namespace \
  --set image.repository=registry.example.com/mirror/watari \
  --set 'imagePullSecrets[0].name=registry-credentials'
```

`crane copy` keeps the digest, so `image.digest` from the verification above
still applies. `global.imageRegistry` replaces only the registry host of
`image.repository` (`registry.example.com/watari` becomes
`<imageRegistry>/watari`); it wins over the host written in
`image.repository`.

The operator image is also the image of the controller and the instances of
every `Egress` (unless `spec.image` names another). Their pods are created
in the namespace of the object and take pull secrets from
`spec.imagePullSecrets` of the object, not from the chart: create the Secret
in that namespace too.

## Upgrade

```sh
helm upgrade watari oci://ghcr.io/ifzenelse-team/charts/watari --version <new version> -n watari-system \
  --reset-then-reuse-values
```

Upgrades in place work from 1.8.0 on. **Coming from 1.7 or earlier** (an
installation with another API group) nothing is upgraded in place: the new
operator does not see the old objects. Install the new version **beside**
the old one (its own release name and operator namespace), create the
`Egress` objects anew and register them at the agents, switch the
applications to the new proxy addresses, and only then delete the old
objects (with the old operator still running, so that their slots are
released) and the old release. A 1.8.0 release candidate is removed (its
objects first, with its operator running) and 1.8.0 installed anew. Details:
[Upgrade](https://github.com/ifZenElse-team/watari/blob/main/docs/operator.md#upgrade).

- Values: give yours again (`-f values.yaml`) or reuse those of the release
  with `--reset-then-reuse-values` (Helm ≥ 3.14): the new defaults plus the
  values you set. Do not use `--reuse-values`: it renders the new chart with
  the *defaults* of the chart the release was installed with, so a value
  added in the new chart is missing and a changed default keeps its old
  value.
- The CRD is a template of the chart and is upgraded with it (with
  `crds.enabled: false` apply `deploy/crd/egresses.yaml` of the new version
  first).
- The operator and then the controllers of every object restart; an object
  keeps its last known state for up to a minute meanwhile. Proxy traffic is
  not interrupted by this.
- The instances of the objects without `spec.image` get the new version as
  a **rollout with a canary that waits for promotion**: one instance is
  replaced and verified, the rest wait for

  ```sh
  kubectl -n <ns> annotate egresses.watari.ifzenelse.space <name> watari.ifzenelse.space/promote=v<new version> --overwrite
  ```

  (the ready command is in `status.rollout.hint`), unless the object has
  `spec.rollout.promote: auto`.
- A changed default applies on upgrade with `--reset-then-reuse-values`.
  Since 1.9.0 the admission policies (in `Warn`, `Audit` mode) and the
  operator NetworkPolicy are on by default: a release installed with the
  old defaults gets them; to keep them off set
  `admissionPolicy.enabled=false` and `networkPolicy.enabled=false`.
- `helm rollback` returns the operator, the image and, the CRD being a
  template, the schema of the previous version. A field that only the newer
  schema knows is dropped from an object the next time the object is
  written: stop using such fields before rolling back. With
  `crds.enabled: false` the CRD is not touched by a rollback.
- Changing `nameOverride`, `fullnameOverride` or the release name renames
  the operator objects, including the cluster-wide ones: do it on a new
  installation, not on an upgrade (see
  [Upgrade](https://github.com/ifZenElse-team/watari/blob/main/docs/operator.md#upgrade)).

## Uninstall

Order matters: the operator must be running while the objects are deleted,
because it releases their slots on the VPN servers.

```sh
kubectl delete egresses.watari.ifzenelse.space --all -A --wait        # slots are released; at most spec.deletion.timeout (5 min) per object
helm uninstall watari -n watari-system
kubectl delete crd egresses.watari.ifzenelse.space   # optional: the CRD is kept (crds.keep)
```

What to do when the operator is already gone and an object hangs on its
finalizer:
[Uninstall](https://github.com/ifZenElse-team/watari/blob/main/docs/operator.md#uninstall).

## Values

| Value | Default | Description |
|---|---|---|
| `global.imageRegistry` | `""` | registry host that replaces the host of `image.repository` (for a parent chart or a mirror) |
| `global.imagePullSecrets` | `[]` | added in front of `imagePullSecrets`; items are `{name: …}` or names |
| `image.repository` | the image of the release (`registry.example.com/watari` in the source tree) | operator image; also the controller's and, by default, the instances' |
| `image.tag` | chart `appVersion` | |
| `image.digest` | `""` | `sha256:…`; the image is pulled by digest |
| `image.pullPolicy` | `IfNotPresent` | |
| `imagePullSecrets` | `[]` | pull secrets of the operator pods |
| `nameOverride` | `""` | replaces the word `watari` in the base of the object names |
| `fullnameOverride` | `""` | replaces the base of the object names (`<base>-operator…`) |
| `commonLabels` | `{}` | labels added to every object of the chart |
| `replicaCount` | `2` | operator replicas (one leader) |
| `crds.enabled` | `true` | install and upgrade the CRD with the chart |
| `crds.keep` | `true` | `helm uninstall` leaves the CRD (and so the `Egress` objects) in place |
| `watch.mode` | `all` | `all`: every namespace; `own`: the release namespace; `list`: `watch.namespaces` |
| `watch.namespaces` | `[]` | for `list` (ignored otherwise; NOTES warn) |
| `serviceAccount.create` | `true` | `false`: use the existing `serviceAccount.name` |
| `serviceAccount.name` | `""` | empty: `<base>-operator` |
| `serviceAccount.annotations` | `{}` | |
| `rbac.aggregate` | `true` | ClusterRoles `<base>-egress-edit` (aggregated to `admin` and `edit`) and `<base>-egress-view` (to `view`), rendered with the CRD. **Write access to `Egress` equals namespace admin** (the object chooses the image and mounts Secrets of its namespace; [Who may create and change Egress objects](https://github.com/ifZenElse-team/watari/blob/main/docs/operator.md#who-may-create-and-change-egress-objects)) |
| `controllerNodeAccess` | `true` | the controllers read nodes (daemonset mode, capacity) |
| `allowUnsafeSecurityContext` | `false` | `true`: the operator applies `spec.copies.securityContext` / `podSecurityContext` with `privileged`, added capabilities and the like as written instead of refusing the object. **Write access to `Egress` becomes node-level access** ([Who may create and change Egress objects](https://github.com/ifZenElse-team/watari/blob/main/docs/operator.md#who-may-create-and-change-egress-objects)) |
| `clusterName` | `""` | readable name of this cluster in the default peers cluster |
| `lang` | `en` | operator language (`en`, `ru`) and the default `spec.language` |
| `logLevel` | `info` | `debug`, `info`, `warn`, `error` |
| `extraArgs` | `[]` | extra flags of `watari operator` (for example `-resync=30s`) |
| `extraEnv` | `[]` | extra environment variables of the operator container |
| `resources` | requests 10m / 32Mi, limit 128Mi | |
| `nodeSelector`, `tolerations`, `affinity`, `topologySpreadConstraints`, `priorityClassName` | empty (soft anti-affinity across nodes) | placement of the operator pods |
| `podAnnotations`, `podLabels` | `{}` | |
| `terminationGracePeriodSeconds` | `10` | |
| `strategy` | `{}` | Deployment strategy |
| `podSecurityContext` | non-root, uid/gid 65534, `RuntimeDefault` seccomp | set a key to `null` to drop it (OpenShift: `runAsUser`, `runAsGroup`) |
| `securityContext` | no privilege escalation, read-only root, no capabilities | container securityContext |
| `pdb.enabled` | `true` | PodDisruptionBudget (`maxUnavailable: 1`) |
| `service.annotations` | `{}` | the metrics Service |
| `metrics.serviceMonitor.enabled` | `false` | ServiceMonitor for the operator metrics |
| `metrics.serviceMonitor.namespace`, `interval`, `scrapeTimeout`, `labels`, `relabelings`, `metricRelabelings` | release namespace, `30s` | |
| `metrics.podMonitor.enabled` | `false` | one PodMonitor for the controllers and instances of the objects with `spec.metrics.enabled` |
| `metrics.podMonitor.namespace`, `interval`, `scrapeTimeout`, `labels`, `relabelings`, `metricRelabelings` | release namespace, `30s` | |
| `metrics.prometheusRule.enabled` | `false` | the alerts (`docs/operator.md`, "Alerts", has a runbook for each): `WatariEgressVerdict`, `WatariEgressDegraded`, `WatariRolloutWaitingPromotion`, `WatariServerStandsOut`, `WatariAgentSlotsNearLimit`, `WatariAgentRefusesCluster`, `WatariAgentUnreachable`, `WatariClientCertificateExpiry`, `WatariOperatorNoLeader` |
| `metrics.prometheusRule.namespace`, `labels` | release namespace | |
| `metrics.prometheusRule.disabled` | `[]` | alerts left out, by name |
| `metrics.prometheusRule.runbookURL` | not set: `docs/operator.md` of this chart's release (`https://github.com/ifZenElse-team/watari/blob/<appVersion>/docs/operator.md`) | the `runbook_url` of each alert is this address with the alert's anchor; empty: none |
| `metrics.prometheusRule.for.*` | `verdict` `5m`, `degraded` `30m`, `promotion` `1h`, `leader` `5m`, `standsOut` `30m`, `slots` `15m`, `agentRefused` `15m`, `agentDown` `15m`, `certificate` `10m` | how long before each alert fires |
| `metrics.prometheusRule.severity.*` | `critical` for `verdict` and `leader`, `warning` for the rest | the `severity` label |
| `metrics.prometheusRule.thresholds.slotsRatio`, `certificateDays` | `0.9`, `14` | the share of a slot limit at an agent, the days before the client certificate expires |
| `metrics.grafanaDashboard.enabled` | `false` | the Grafana dashboard (`dashboards/watari.json`) as a ConfigMap for the Grafana dashboard sidecar |
| `metrics.grafanaDashboard.label`, `labelValue` | `grafana_dashboard`, `"1"` | the label the sidecar looks for |
| `metrics.grafanaDashboard.namespace`, `labels`, `annotations` | release namespace, `{}`, `{}` | for example `grafana_folder: watari` in `annotations` |
| `networkPolicy.enabled` | `true` | NetworkPolicy of the operator pods: ingress only to the service port (metrics, probes); egress is not restricted. No effect without a CNI that enforces NetworkPolicy |
| `networkPolicy.metricsFrom` | `[]` | who may read the operator metrics (NetworkPolicyPeer) |
| `admissionPolicy.enabled` | `true` | ValidatingAdmissionPolicies for the controllers and the operator (cluster-wide objects: `false` for an install with namespace rights only, or where another policy engine does the same) |
| `admissionPolicy.validationActions` | `[Warn, Audit]` | what a violation does: `Warn` (the request passes, the operator logs `Kubernetes API warning`), `Audit` (audit log annotation), `Deny` (refused). `[Deny]` enforces the policies; `Deny` and `Warn` exclude each other |
| `admissionPolicy.deniedNamespaces` | `kube-system`, `kube-public`, `kube-node-lease` | |
| `admissionPolicy.namespaceLabel` | `""` | `key=value`: the operator acts only in namespaces with this label |
| `uiIngress.enabled` | `false` | Ingress for the web UI of one object; requires `egressName`, `egressNamespace`, `host` and `tls`. One object per release (a second release would be a second operator): for the web UI of further objects create an Ingress by hand per object, pointing at its Service `<object>-controller-ui` port `ui` (`docs/operator.md`, "Several exit points"). In the Egress object set `spec.ui.trustedProxies` to the networks of the Ingress controller pods (or `spec.ui.secureCookies: always`): otherwise the session cookie has no `Secure` attribute and the login attempt limit counts every client as the proxy's address |
| `uiIngress.className`, `annotations` | | |
| `uiHTTPRoute.enabled` | `false` | HTTPRoute for the web UI; requires `egressName`, `egressNamespace` and `parentRefs`. As with `uiIngress`, set `spec.ui.trustedProxies` (the Gateway pods) or `spec.ui.secureCookies: always` in the object |
| `uiHTTPRoute.hostnames` | `[]` | |

`values.schema.json` validates the values; a mistyped key is an error, not
a silently ignored setting.
