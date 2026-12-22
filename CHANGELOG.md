# Changelog

## Unreleased

## v1.10.2 — 2026-12-22

**Upgrading.** In place from 1.10.1 or 1.10.0: `helm upgrade` to the 1.10.2
chart with `--reset-then-reuse-values` (or your values file again), then
promote the canary of every object with the command in
`status.rollout.hint`; from a 1.10.0 candidate, 1.9.3, 1.9.2, 1.9.1, 1.9.0
or 1.8.0 the same, and the notes of 1.10.0 and 1.10.1 apply as well. No CRD,
RBAC, admission policy, chart value or chart template changes and no new
configuration keys; `/status` and the status of the Egress are unchanged.
The instances are rolled out with a canary and the gate, as with any
operator update with a new image. What you may notice: after an edit of
`spec.copies.nodeSelector` or `spec.rollout`, a promotion included, the
controller changes the DaemonSet or recreates the next instance only when
both its replicas have the new configuration (up to a minute, at most
`scaling.config_wait`, 2 min), with `config_wait` in `blocked_by` meanwhile
(#126); and new fields and one new warning in the instances' log (#128).
bannin, the agent on the VPN servers, is updated whenever it suits (`sh
install.sh -S -v 1.10.2`): agents of 1.8.0 to 1.10.1 work with this
controller, and the new agent with controllers of 1.8.0 and later.

### Added

- **The log tells whether an instance with an unhealthy tunnel was sending**
  (#128). `tunnel unhealthy, removed from selection`, `tunnel unhealthy:
  closed connections without incoming data`, `tunnel failed its first probe`
  and `tunnel healthy` on a recovery carry `tx_bytes` and `rx_bytes` since
  the last healthy probe (`last_healthy_probe_age`), `failing_tx_bytes` and
  `failing_rx_bytes` since the first failed one (`failing_for`),
  `send_errors` and `handshake_age`. "Sent, nothing came back" (loss on the
  path, a server that does not answer) now differs from "sent nothing"
  without a packet capture. The messages and the fields they had are
  unchanged. `docs/reference.md`, "Traffic of an unhealthy tunnel", says
  what the counters count and how to read them.
- **Packets the node refuses to send are in the log** (#128): the warning
  `tunnel packets not sent` with the error, at most once a minute per tunnel
  (`repeated`: how many were left out). Until now only at the debug level.
- **bannin logs what a registration, a deletion and a lease expiry change on
  the server** (#128), as the periodic reconciliation does; see
  `bannin/CHANGELOG.md`.

### Fixed

- **A controller replica with the old configuration could write the old
  DaemonSet back** (#126). `scaling.config_wait` held the DaemonSet and the
  rollout's eviction only when the two replicas wanted different numbers of
  instances. In daemonset mode that number is 0 whatever `node_selector`
  says: after an edit of it, a change of leader before the configuration had
  reached both replicas made the leader with the old one restore the old
  DaemonSet, and the next one change it again; each time Kubernetes at once
  removed the pods from the nodes the selector left out. The two writes now
  also wait while the settings they are decided by differ (`mode`,
  `statefulset`, `daemonset`, `node_selector`, `manage`, `rollout.*`). The
  replicas compare a hash of them, a new field of the internal
  `/v1/replica`; a replica of an older version does not send it and counts
  as different until it is gone.

## v1.10.1 — 2026-12-21

**Upgrading.** In place from 1.10.0: `helm upgrade` to the 1.10.1 chart
with `--reset-then-reuse-values` (or your values file again), then promote
the canary of every object with the command in `status.rollout.hint`; from a
1.10.0 candidate, 1.9.3, 1.9.2, 1.9.1, 1.9.0 or 1.8.0 the same, and the
notes of 1.10.0 apply as well. No CRD, RBAC, admission policy, chart value
or chart template changes and no new configuration keys; the `/status`
contract and the status of the Egress are unchanged. The instances are
rolled out with a canary and the gate, as with any operator update with a
new image. What you may notice: a server being added reads "down (being
added)" in the controller's text view and the web UI (#122); its `state`
is still `down`. bannin, the agent on the VPN servers, is updated whenever
it suits (`sh install.sh -S -v 1.10.1`): agents of 1.8.0 to 1.10.0 work
with this controller, and the new agent with controllers of 1.8.0 and
later. With bannin 1.10.1 (#98): a request that waits more than 5 s for the
agent's lock is answered `503 busy` with `Retry-After` (the controller shows
it as a passing note and retries); the API port holds at most a quarter of
the process's open-file limit in connections at a time, within 16…256 (256
with `LimitNOFILE=1024` of the shipped unit; logged as `max_connections` at
start), and more connections wait in the kernel's listen backlog; in `ca`
and `mixed` modes the chain of a CA client certificate is checked on every
request, so a changed `tls.client_ca_file` or an expired certificate also
refuses requests on connections already open (`403 unauthenticated`), and a
connection whose certificate expires within 5 minutes is closed after each
response; a registration (`PUT`) that changes nothing no longer re-applies
the server, so a change made by hand on the server is repaired by the next
reconciliation, at most `peers.reconcile_interval` later.

### Security

- **The `bannin client add -update` hint of a refusal quotes its values
  for the shell** (#121). The clusters and sources come from the agent (a
  client file written by hand may hold anything): a value with a space, a
  quote or a shell metacharacter made the suggested command wrong, or
  unsafe to paste. A value that is not a plain word is now single-quoted;
  the common hint stays as it was.
- **An unknown `[Interface]` key of a tunnel file is refused** (#121), as
  an unknown `[Peer]` key already was: it was passed on to the device,
  which refused it only when configuring, without the line, and a peer
  key there (`PublicKey`, `Endpoint`) started or changed a peer in the
  device configuration. Every AmneziaWG device key (`Jc`…`I5`,
  `RekeyAfterTime` and the others) is still accepted, so a file the device
  accepted before is accepted now.

### Changed

- Dependencies: prometheus/common 0.74.0, golang.org/x/crypto 0.62.0,
  x/net 0.65.0, x/sys 0.51.0, x/term 0.49.0; new indirect module
  github.com/pandatix/go-abnf (MIT) via prometheus/common, listed in
  THIRD_PARTY_LICENSES.

### Fixed

- **A controller replica with the old configuration could undo a mode
  switch on the DaemonSet** (#99). `scaling.config_wait` held only the
  change of `spec.replicas`: while a new configuration was reaching the
  controller replicas, a leader that still had `mode: fixed` could exclude
  a node from, or delete, the DaemonSet the switch to `daemonset` had just
  created. The wait now holds every write of the scaling path: the
  `spec.replicas` change, the DaemonSet (create, update, exclusion,
  deletion) and the rollout's eviction; `scaling.daemonset.plan.blocked_by`
  and `rollout.blocked_by` say `config_wait` meanwhile.
- **The end-to-end script pulled images by tag** (#99). `hack/e2e-k3d.sh`
  pulls every image by digest (k3s, curl, the VPN server image instead of
  `amneziawg-go:latest`, Prometheus, the released image of
  `E2E_FROM_VERSION` 1.8.0 or `E2E_FROM_DIGEST`), routes the docker.io ones
  through `E2E_REGISTRY_MIRROR` when it is set, and builds with the pinned
  golang image of `deploy/Dockerfile` (the old rewrite of its `FROM` replaced
  the digest with a tag); an `E2E_*_IMAGE` value replaces the pinned
  reference as before.
- **A flaky netstack test** (#111). `TestPairCloseUnderLoad` failed now
  and then under a fully parallel `go test ./...`: not a race in the close
  path (the `-race` runs and the code show none), but the test. It closed
  the devices once enough data had flowed, while a connection of another
  stream could still be dialing (`operation aborted`), and it gave the
  first handshake 15 s, three attempts of WireGuard, while loopback UDP on
  a loaded host loses packets. It now waits for every connection and for
  the data (events, not time), and for the handshake as long as the
  protocol retries (90 s).
- **Probe events of a rollout are documented** (#62). `docs/operator.md`
  ("Operations", "Probe events during a rollout are expected") says that
  every new instance answers 503 on `/readyz` until its first tunnel is
  healthy (3–4 `Readiness probe failed` Warning events per new pod), that
  a startup probe timeout under node load and one refused probe of a
  stopping instance happen as well, that none of them affects traffic, and
  how to tell them from a real problem.
- **Kubernetes lists are read in pages** (#121). The controller's lists
  (StatefulSet, DaemonSet, pods, nodes, its ConfigMap) and the operator's
  list of Egress objects ask for 500 items a page (`limit`/`continue`)
  instead of one response for a whole namespace or cluster; the watch
  starts from the list's resourceVersion as before, and an expired
  continue token restarts the list once without a limit.
- **An event or status message of the operator cut in the middle of a
  character** (#121): `truncate` cuts at a character boundary.
- **No log record of a CONNECT whose client connection could not be taken
  over** (#121). A failed Hijack (or an HTTP/2 connection, or a failed
  write of the `200` answer; for SOCKS5 a failed success reply) now logs
  the `connection refused or failed` record with the error, like any
  other failed connection.
- **A Telegram message longer than the Bot API limit** (#121). A text
  over 4096 characters (UTF-16 code units, as Telegram counts them) is
  cut at a character boundary with the marker `[…]` before it is sent;
  before, the Bot API refused it, the instances dropped the notification
  and the controller retried its alert for ever.
- **Docs** (#121): `docs/reference.md` described the instances'
  NetworkPolicy as open to the whole namespace on the service port; the
  operator renders it open only to the controller pods of the same
  object (and the proxy ports to the namespace, `networkPolicy.from` and
  the controller). The web UI session key: why the operator always gives
  a random one, what a key derived from the password means without
  `session_secret_file`, and why a per-process random key is not the fix
  (two replicas, restarts). `allowedClients`: the pod networks of
  common CNIs, and that a cluster whose pods live in `100.64.0.0/10` (EKS
  custom networking, some GKE setups) must add it to
  `spec.proxy.allowedClients` (`docs/operator.md`, "Clients outside the
  default networks"); the default does not change. The notification
  queue: why Redis Cluster is not supported (the keys of a group and
  `notify:due` are in different hash slots).
- **A server being added read as an outage** (#122). Its `state` is
  `down` until its first tunnel is healthy (one to two minutes); the text
  view of the controller (`GET /`) and the web UI now show it as "down
  (being added)" (an hourglass in the text view, a neutral mark in the web
  UI; not the red mark). `state` keeps its
  values (no new one in a patch release). `docs/reference.md` says what
  the verdict counts meanwhile: not this server's own problems until
  `start_grace` has passed, but the other servers and the instances.

## v1.10.0 — 2026-12-20

**Upgrading.** In place from 1.10.0-rc.11, rc.10, rc.9, rc.8, rc.7, rc.6,
rc.5, rc.4, rc.3, rc.2 or rc.1, or from 1.9.3, 1.9.2, 1.9.1, 1.9.0 or
1.8.0: `helm upgrade` to the 1.10.0 chart with `--reset-then-reuse-values`
(or your values file again), then promote the canary of every object with
the command in `status.rollout.hint` (from 1.9.2 or older the notes of the
versions in between apply as well). The instances are rolled out with a
canary and the gate, as with any operator update with a new image. From
1.10.0-rc.11 nothing else changes. From an older candidate the chart
values, the CRD and the RBAC roles are those of 1.10.0-rc.1, and only these
change: from rc.10, nothing but what the agent's `bannin rejected` lists
after a restart (#118); from rc.9 or older, the incompatible change, the
admission rule and the release asset below (#103, #112, #105), the
node-reader binding (#103), the agent's handling of refused keys and
certificates (#104, #113, #114), the drain's handling of a request it
cannot read (#100), and the dashboard's connection statistics and instance
panels (#101: re-import `charts/watari/dashboards/watari.json` if you
imported it by hand); from rc.8 or older, the hold of the next request in
the drain (#90; the log line `shutdown: tunnels idle after a response
closed` gains `at_next_request`) and a rollout phase that only moves
forward (#95); from rc.7 or older, `status.version` (#92); from rc.6 or
older, the drain's acknowledgement sizes (#90) and `ServerIntroduced`
(#91); from rc.5 or older, the rollout phase `pending` the operator writes
while the same upgrade replaces the controllers (#85); from rc.4 or older,
the `/status` issue kind `discovery_pending` (rc.3 or older), some log
levels (#77 from rc.1; #82 from rc.3 or older; #84 from rc.4 or older), the
dashboard's two `bannin_*` counter panels (#86), the phase `pending`
written by the operator at all (#85) and the drain (#80 from rc.2 or
older). From 1.9.3 or older: **one incompatible change**: an address with
credentials in `alert.paths.proxies` (`http://user:password@host:port`) is
refused, and a controller with such a configuration does not start; the
operator never writes that key, so only a controller configuration written
by hand can have one (the address has always been documented as
`http://host:port`). An unknown `-log-level` / `WATARI_LOG_LEVEL` and a
negative `watari operator -resync` are refused as well (exit code 2)
instead of being taken as `info` or panicking. **The operator's admission
policy is stricter on `UPDATE`** (#112): `…-operator-objects` also requires
the controlling Egress owner of the object before the change. The operator
only ever changes objects it owns and every object written by 1.8.0 and
later has the owner, so nothing it does is refused; under the default
`admissionPolicy.validationActions: [Warn, Audit]` nothing is refused
anyway. An installation that set its own `validationActions` (`[Deny]` or
`[Deny, Audit]`) should look at the operator log for a `Kubernetes API
warning` naming that policy (with `[Warn, Audit]` before switching) or for
a refused write (`ApplyFailed`) after the upgrade: it would mean an object
of the operator's name without that owner (one created by hand or by a
release older than 1.8.0, or whose owner was edited away); delete it and
let the operator create it again. The node-reader ClusterRoleBinding names
only the controller ServiceAccounts that belong to their object (#103). The
CRD changes only in a description (the new phase `pending` of
`status.rollout.phase`); no new configuration keys of the controller or the
instances. New chart values for the monitoring, all off by default:
`metrics.grafanaDashboard` (`enabled: false`, `namespace`, `label:
grafana_dashboard`, `labelValue: "1"`, `labels`, `annotations`) and, in
`metrics.prometheusRule` (itself still off), `disabled`, `runbookURL` (not
set: the docs of the chart's own release tag), `for.degraded`,
`for.standsOut`, `for.slots`, `for.agentRefused`, `for.agentDown`,
`for.certificate`, the same keys under `severity`, `thresholds.slotsRatio`
(0.9) and `thresholds.certificateDays` (14). A release that already has
`metrics.prometheusRule.enabled: true` gets the six new alerts with the
upgrade; list any it does not want in `metrics.prometheusRule.disabled`.
The agent bannin gains `GET /v1/metrics` (API protocol 1.4, only an added
path) and changes what it keeps, prints and logs about refused keys and
certificates (see Security and bannin's changelog); the agents on the VPN
servers are updated whenever it suits (`sh install.sh -S -v 1.10.0`): an
agent of 1.8.0 to 1.9.3 or of any 1.10.0 candidate works with this
controller and operator, one of 1.8.0 to 1.9.3 only without the agent
metrics (it answers 404: no error, no warning). The `/status` contracts and
the CRD status only gain a field (`summary.instances_expected_pending`), an
issue kind (`discovery_pending`, verdict `unknown`) and a value: the phase
`pending` of `rollout.phase` and `status.rollout.phase` is new, so anything
that matches the phase by value should know it; an operator of 1.10.0 shows
the `blocked` of an older controller with `blocked_by: converging` as
`pending`. `status.version` is now the version the instances run, not that
of the template (#92). The controller's series with the label `instance`
gain the label `watari_instance`: Prometheus stores them as new series from
the upgrade on (a one-time series churn). Queries by metric name and the
existing labels keep working; recording rules and dashboards that match the
full label set may need a look. Some log levels change: anything that
alerts on the warnings "no instance names from SRV, discovering by
addresses", "instance discovery failed" or "instance poll failed" now sees
them only when SRV or discovery keeps failing for `poll.stale_after` or the
instance's pod runs (#77, #82, #72), and a controller's "verdict changed"
into `unknown` because it has just started is at info level (#84). Every
release now also has the asset `THIRD_PARTY_LICENSES.tar.gz` (the licenses
of the third-party modules in the binaries, with `LICENSE`), listed in
`SHA256SUMS`: a release has 13 files (#105). The end-to-end upgrade step
takes `E2E_FROM_VERSION=1.9.3` as well as 1.9.2, 1.9.1, 1.9.0 and 1.8.0.

**What the drain still cannot do** (#66; `docs/reference.md`, "Shutdown";
`docs/operator.md`, "Clients that keep their connections (keep-alive)").
A kept tunnel inside TLS 1.3 is now closed between two requests, once the
connection has shown its acknowledgements (in the measurements after its
third request), and that of a client that always has a request in flight
at its next request (see Fixed). TLS 1.2 and protocols other than TLS keep
the rule of 1.9.1 (#58): an HTTP/2 client over TLS 1.2 may still have its
tunnel cut at `shutdown.timeout`. A client that has sent a request while
another one on the same connection waited keeps its tunnel until the
deadline. What it cannot do:

- **The HTTP/1.1 keep-alive race.** A request the client sends after the
  drain has decided to close the tunnel never reaches the destination and
  fails before any response byte: the close crosses that request on the
  wire. An HTTP/1.1 keep-alive client inside TLS that neither checks a
  pooled connection before reusing it nor retries (Python `http.client`, a
  connection reused by hand) sees about one failed request per replaced
  instance that carried its connection. HTTP/2 clients and clients that
  check or retry (curl, Go `net/http` for a request it can replay, urllib3,
  `requests` with a `Retry`) see none.
- **Long polls** (#117, #94). The poll in flight gets its answer when the
  server answers within `shutdown.timeout`; a poll held longer is cut at the
  deadline. The one that fails is the client's next poll: sent as soon as
  the answer comes, it is held and its tunnel closed, so it never reaches
  the server. A client that sends it again loses nothing; one that does not
  resend a POST (aiohttp and so aiogram, Go `net/http`, httpx) gets one
  error per kept tunnel at every stopped instance, whatever the poll's
  length. Inside TLS only the next request shows that an answer was whole.
- **Streams in both directions within one request** (gRPC bidirectional
  streaming, WebSocket) are not told from requests: while draining, a
  message the client sends right after one of the server's may be held,
  and the stream cut before the deadline if the server waits for it.
- **Three HTTP/2 cases the records cannot show**, where a request in flight
  can still be cut early: requests multiplexed on one connection that were
  sent together, or while another response was arriving, when one response
  ends while another request waits; a request as small as an
  acknowledgement the connection has sent, sent within 50 ms of a
  response; and a streaming upload to a server that answers before it has
  read the body, when the client pauses its body for more than 50 ms after
  that answer (#80: the acknowledgements of the body sent before the pause
  may then be taken for a response, and the tunnel closed before the
  deadline).

Measured on a production update to 1.10.0-rc.10 that replaced three
instances one by one, a request a second per client: a new connection per
request, 511 requests and no failure; a client with retries, 988, none;
HTTP/2 GET, 1026, none; HTTP/2 POST with a 256 KiB body, 234, and with a
1 KiB body, 522, none; HTTP/2 to an endpoint slower than the client's pace,
452, none; POSTs without retries on new connections, 507, none; a raw
keep-alive client reusing one connection without retries, 4 failures in
1028. Clients should retry a request that failed on a reused connection
before any response byte, on a new connection; `docs/operator.md` has the
notes per HTTP stack and what to do about long polls.

### Security

- **The operator's admission policy checked a change against the new
  object only** (#112): with the operator's token, one patch could add the
  label `app.kubernetes.io/managed-by: watari-operator` and an Egress
  owner to an object the operator never owned (a ConfigMap, Service,
  StatefulSet, any kind the policy covers) and change the rest of it in
  the same request. The policy `…-operator-objects` now also requires the
  controlling Egress owner of the object before an `UPDATE` (not the
  label: objects written by 1.8.0 and later all have the owner, and the
  label of a proxy Service may be replaced by `spec.proxy.service.labels`).
  The operator itself only ever changes objects it owns, so nothing it
  does is refused (see Upgrading for an installation with its own
  `validationActions`); the end-to-end `security` step checks the refusal.
- **A ServiceAccount `<object>-controller` of another owner could read
  nodes** (#103): the node-reader ClusterRoleBinding now names only the
  controller ServiceAccounts that belong to their object; a new object is
  still bound within seconds of its ServiceAccount's creation.
- **The decommission configuration was written to whatever ConfigMap the
  controller Deployment mounted** (#103): it now goes only to a controller
  configuration of this object (by name and by owner); the applied servers
  are no longer read from a ConfigMap of another owner either.
- **The controller configuration could show proxy credentials** (#103):
  the web UI and `/api/config` hid values by key name only; they now show
  any URL value without its `user:password@`, whatever its key, and
  `alert.paths.proxies` refuses an address with credentials (see Changed).
- **bannin: `bannin rejected` offered a ready command that put a refused
  key into a registered client** (#104): a key refused from an address in
  client A's `allowed_sources` came with `bannin client add -update -name A
  -key <that key>` ("if its key changed, replace it"), so anyone able to
  connect from that address (any pod behind the cluster's NAT) with a
  self-signed certificate could get the operator to hand A's clusters
  over. The agent now shows the fingerprint with the warning to compare it
  with what the cluster itself reports (`status.peers.registerCommand` of
  the Egress object, or the controller's own output), and the command has
  `KEY` (`URI`, `CN` for a client known by its certificate) in its place.
  A client that is not registered at all still gets a ready command, under
  the same warning. See bannin's changelog.
- **bannin: the certificate names of a refused peer were taken as they
  came** (#104): the CN and URI SANs are now stored, logged and printed by
  `bannin rejected` with control and format characters escaped, at most
  256 characters each and 8 URIs; in `mixed` mode they count as a
  registered client's names only when the certificate chained to the
  client CA.
- **bannin: refused handshakes with fresh keys bypassed the log limit**
  (#113): the once-a-minute limit of `rejected: client not allowed` was
  per key fingerprint, which the peer chooses, so a fresh self-signed key
  on every handshake was a log record every time. The records are now also
  bounded per address (5 a minute, then one summary record), and the
  limiter's memory is a hard cap without a full scan per new key. See
  bannin's changelog.
- **bannin: `bannin check` did not report a world-readable agent key in
  `ca` mode** (#114): the permission check of `tls.key_file` ran in
  `pinned` and `mixed` modes only; it now runs in every mode.

### Changed

- **`alert.paths.proxies` refuses an address with credentials** (#103;
  incompatible, see Upgrading): the controller configuration is shown in
  the web UI and `/api/config`. The address has always been documented as
  `http://host:port`.
- **`watari operator -resync` with a negative value panicked, and an
  unknown `-log-level` / `WATARI_LOG_LEVEL` silently became `info`**
  (#103): both are refused with exit code 2 (`-resync 0` is still the
  default).
- **`status.version` is the version the instances run** (#92): the
  previous one until an instance of the new version runs (the canary has
  its pod), then the new one, once per rollout and never back, also while
  the controllers are replaced or restart. It was the version of the
  template, the new one from the moment the template was written. The
  version being rolled out is `status.rollout.target`, as before.
  `docs/operator.md` ("status") says so; the end-to-end upgrade and
  rollout steps record the version with the phase and fail on a second
  change.
- **Release assets: `THIRD_PARTY_LICENSES.tar.gz`** (the licenses of the
  third-party modules in the binaries, with `LICENSE`) is published with
  every release and listed in `SHA256SUMS`; a release has 13 files (#105).
- **The shutdown drain looks for idle tunnels every 25 ms** (was 100 ms), so
  the close reaches a client's pool sooner before its next request; the log
  line "shutdown deadline expired" gains `tunnels`, the CONNECT and SOCKS5
  tunnels still open then (#66).
- **Long polling through an instance that is replaced** (#94, #117):
  `docs/operator.md` ("Clients that keep their connections", "Long
  polling") and `docs/reference.md` ("Shutdown", `shutdown.timeout`) say
  what a long poll in flight and the next one see (see "What the drain
  still cannot do" above), name aiohttp and aiogram among the clients that
  do not resend a POST, and what to do: retry such a poll (it never
  reached the server), keep the poll below `shutdown.timeout` with a
  margin, or raise `spec.copies.terminationGracePeriodSeconds` (the
  longest hold plus 15 s) for the objects serving such clients so that no
  poll is cut in flight. A test pins the behaviour.
- **The chart's PrometheusRule moved** from `templates/monitoring.yaml`
  to `templates/prometheusrule.yaml` (same object, same name). Only
  matters for `helm template --show-only`.

### Added

- **Monitoring: a Grafana dashboard, alerts and the agents' metrics** (#47).
  `docs/operator.md`, "Metrics" and "Alerts", describes three ways to
  collect the metrics (Prometheus Operator, a plain Prometheus with
  Kubernetes service discovery, annotation discovery), each tested as
  written by the end-to-end step `metrics`.
  - **Dashboard** `charts/watari/dashboards/watari.json` (generated by
    `go generate ./internal/dashboard`; a test checks that the file is up to
    date, that it is a valid Grafana model and that every expression names
    a metric the code registers): overview, objects, servers, instances,
    rollout and scaling, agents, operator; variables for the data source,
    namespace, Egress, server and instance. The chart value
    `metrics.grafanaDashboard.enabled` (off by default) ships it as a
    ConfigMap for the Grafana sidecar (`grafana_dashboard: "1"`,
    configurable). The connection statistics
    (`watari_controller_tunnel_*`) are merged across the controller
    replicas before the sum, and the panels of the instances' own metrics
    ("Open client connections", "Retries through another tunnel") find the
    pods by the instance's `watari_build_info`, so choosing one instance
    works in the daemonset mode too (#101).
  - **Alerts.** The chart's PrometheusRule (`metrics.prometheusRule`, still
    off by default) gains `WatariEgressDegraded`, `WatariServerStandsOut`,
    `WatariAgentSlotsNearLimit`, `WatariAgentRefusesCluster`,
    `WatariAgentUnreachable` and `WatariClientCertificateExpiry` next to the
    three it had, each with a `runbook_url` to its paragraph in the docs
    (en and ru). New values: `disabled` (leave alerts out by name),
    `runbookURL` (not set: `docs/operator.md` of the chart's own release,
    `blob/<tag>` on GitHub, the tag from `appVersion`; empty: none),
    `for.*` and `severity.*` for the new alerts, and
    `thresholds.slotsRatio` (0.9) and `thresholds.certificateDays` (14).
    The three existing alerts keep their expressions and defaults.
  - **The agents' metrics through the controller.** The controller that
    leads the connection manager reads the agent's new `GET /v1/metrics`
    once a minute and serves the `bannin_*` series on its own metrics port
    with the label `upstream`: only known names and label sets, at most
    200 series per agent, only for the object's servers. No new port or
    firewall rule on the VPN server. An agent of 1.8.0 to 1.9.x answers
    404: no agent metrics, no error, no warning. Only the leading replica
    serves them, so they move to another pod when the leader changes
    (#86): every `bannin_*` expression of the dashboard merges the series
    across the pods before `rate` and aggregates by the object, never by
    `pod` (a test checks it), and no alert of the chart reads them.
    `docs/operator.md` ("Metrics", "Alerts"), `docs/reference.md` and the
    agent's suggested alerts say how to query them.
  - **New controller metrics** for the alerts:
    `watari_controller_accounts_agent_refused{upstream,reason}`,
    `watari_controller_accounts_slot_refusals{upstream,kind}`,
    `watari_controller_accounts_agent_slots{upstream,scope}`,
    `watari_controller_accounts_agent_slots_limit{upstream,scope}`,
    `watari_controller_accounts_client_certificate_not_after_timestamp_seconds`;
    `watari_controller_instances_expected_pending` (1 while
    `summary.instances_expected_pending`, so a rule on "instances below
    expected" can leave that window out);
    `op="metrics"` in `watari_controller_accounts_operations_total`.
  - **`watari_instance`** on every controller series that has the label
    `instance` (same value). A scrape renames that label to
    `exported_instance` unless `honor_labels` is set; `watari_instance`
    keeps its name whatever the scrape configuration. `instance` stays, but
    with the added label these are new series to Prometheus (see
    Upgrading).
  - **`watari_operator_build_info{version}`.**
  - **A stability promise for the metrics** from 1.10.0
    (`docs/operator.md`, "Metrics"): within 1.x names, types, units and
    label names are only added to; a rename keeps the old name for at least
    one minor version and is listed here as deprecated first. This release
    renames and deprecates nothing: every metric name and label of 1.9.3
    stays (the controller's series with `instance` gain `watari_instance`).

### Fixed

- **A starting controller's verdict said "3 of 0 instances ready"** (#70).
  The ready instances are counted from their answers, the expected number
  from the Kubernetes lists; in daemonset mode a controller that had read
  the StatefulSet (`spec.replicas: 0`) but not yet evaluated the DaemonSet
  expected none. While the lists are not read or evaluated, the summary
  says `instances_expected_pending: true` (a new field), the `ok` reason
  says "3 instances ready (how many are expected is not known yet: the
  controller is reading the Kubernetes lists), …", no "more instances than
  expected" note is made, and the operator keeps the object's last known
  number (`READY 3/3`, not `3/0`) and does not compute the PodDisruptionBudget
  from the guess.
- **A starting controller whose DNS was not reachable yet said critical**
  (#82). In the first second of a new controller pod (the CNI still
  programming its network) the discovery lookup timed out, and the
  controller logged "verdict changed from "" to critical" ("no instance
  found (lookup … i/o timeout)") with a warning "instance discovery
  failed", and was ok a few seconds later. While discovery has not found a
  single address since the start (it fails or returns none), the verdict
  is now `unknown` with the new issue `discovery_pending` ("the controller
  has just started … has not found any instance yet: instance discovery
  failed (…)") for at most `poll.stale_after` from the start, then
  `critical` `no_instances` as before. A controller that has found
  instances once keeps the usual rules (a DNS error keeps the previous
  list, "no such name" is critical at once), and a new object whose
  instances are not there yet is `tunnels_starting` as before. The operator
  takes `discovery_pending` as "the controller has just started": the
  object keeps its last known state, without events. The readiness probe
  of the controller (`/readyz`, 503 until the first poll cycle completes,
  never because of the verdict) and the alerts are unchanged: a new pod
  whose first cycle waits for DNS and the Kubernetes lists may fail one or
  two readiness probes, which keeps it out of the Service until it has a
  verdict. `docs/reference.md`, "The start of the controller", says so.
- **A controller started during a rollout warned "verdict changed"** (#84,
  #82). Before its lists from the Kubernetes API are read it says `ok`
  ("how many are expected is not known yet"); when an instance of the
  rollout began to stop in that window the verdict became `unknown`
  (`lists_pending`), logged as a warning, and `ok` again ("a planned change
  is in progress") a few seconds later. A change into `unknown` whose every
  reason is one of the controller's start (`no_poll_yet`, `no_answer_yet`,
  `lists_pending`, `discovery_pending`) is now logged at info level, as the
  first verdict already was; a problem found once the lists are read is a
  warning as before. In a DaemonSet rollout such a controller also said
  degraded for the instance being stopped: it had never had an answer from
  that instance, SRV gives a DaemonSet pod no name, and the pod list gave
  the name (the node) only to pods that are not terminating, so "10.42.…:9090
  is not answering" matched no planned change. A terminating pod now keeps
  its name (a running pod with the same address wins), so the instance is
  part of the rollout, as for a controller that had polled it; an instance
  whose pod runs and that does not answer is degraded as before, under its
  name. The end-to-end upgrade step fails on any warning "verdict changed"
  of a controller started during the rollout.
- **Every rollout of a daemonset object began with the phase `blocked`**
  (#71; seen for about 4 s on an update). Until the leader has updated the
  DaemonSet to the new StatefulSet template, the rollout waits for nothing
  but that step, which takes seconds when the same update replaces the
  controllers (the new leader acts once it has read its lists); a fixed
  object whose StatefulSet controller has not processed the new template
  yet was in the same state. Nothing blocks the rollout then, so the phase
  is now `pending` (a new value of `rollout.phase` and
  `status.rollout.phase`; `blocked_by: converging` as before): the
  `Progressing` condition says a rollout is in progress and the web UI
  shows it as starting. The operator shows `blocked` of a 1.8.0 or 1.9.x
  controller with `blocked_by: converging` as `pending` too; an older
  operator shows `pending` as it is and treats it as no rollout for a few
  seconds. `blocked` stays for a real block (a mode switch, an update
  strategy other than `OnDelete`). The operator writes
  `status.rollout.phase: pending` with the new target itself (#85) from
  the moment it has written a new pod template of the instances until the
  controller reports the rollout, following the object every 5 s, also
  while the same upgrade replaces the controllers (not reachable, just
  started, not evaluated yet) or its own status write was lost: a kept
  rollout at rest (`idle`/`done`) becomes `pending` when the template is
  not the one the controller was last at rest on (by the template hash of
  that report; an operator replica that has just taken over, or a 1.8.0
  controller that reports no hash, by the template's version against the
  kept `target`). Every controller replica now logs a change of the phase
  at info level (`rollout phase changed`). The end-to-end upgrade,
  rollout and daemonset steps record the phases every second, as a user
  reads them, and from the controllers' logs, and fail on `blocked`; the
  upgrade step also fails when an object was not `pending` before its
  rollout went on. The phase of one target only moves forward (#95:
  `pending`, `canary`, then `verify`, `waiting_promotion`, `promoting`): a
  report of an earlier phase (an operator replica or a controller behind
  the others) keeps the phase, the counters and `status.version` already
  shown, and `pending` is shown for at least 3 s before a later phase of
  the same target; the end-to-end steps fail on a phase going back.
  `docs/operator.md` ("status") and `docs/reference.md` ("Rollout") say
  when the phase appears and for how long.
- **"instance poll failed" was a warning for an instance the rollout itself
  was stopping** (#72), one line from each controller replica for every
  replaced instance. When the fresh pod list shows that the instance's pod
  is terminating, is being evicted by the rollout or is gone, or the
  instance said it was stopping, the line is at info level with
  `stopping` saying why; an instance whose pod runs is still a warning.
  The end-to-end upgrade, rollout and daemonset steps fail on a warning
  "instance poll failed" from the controllers during the rollout.
- **"no instance names from SRV, discovering by addresses" was a warning
  on every rollout** (#77). The SRV record of the headless Service lags a
  little behind its endpoints, so while an instance is replaced one lookup
  fails and the next one answers. The first failure of a run is now at info
  level (with `warn_after`); a warning only once SRV has been failing for
  `poll.stale_after` (by default three poll intervals: the time after which
  the controller also takes an instance's data for stale), with
  `failing_for` and `failed_cycles`, and again only for a new error text.
  After a warning, one info line "instance names from SRV again" (`after`,
  `failed_cycles`) says it answers again. `discovery.srv_error` in
  `/status` and the note `discovery_no_names` still show every failure from
  the first failed cycle.
- **"instance discovery failed" was a warning on the first failure** (#82).
  It now follows the rule of the SRV line (#77): the first failure of a run
  is at info level (with `warn_after`), a warning once discovery has been
  failing for `poll.stale_after` (with `failing_for` and `failed_cycles`)
  and again only for a new error text (the same error with another local
  port, as a DNS timeout has, is not a new one, #102), and one info line
  "instance discovery answers again" (`after`, `failed_cycles`) ends the
  run.
  `discovery.last_error` and the note `discovery_error` still show every
  failure.
- **A replaced instance cut the kept tunnel of an HTTP/2 client at the
  shutdown deadline** (#66), possibly in the middle of a request. Such a
  client answers every response with a few bytes of its own (a PING or
  WINDOW_UPDATE acknowledgement), so the rule of #58 — the last bytes went
  to the client — never took its tunnel for idle. For TLS 1.3 tunnels the
  drain now follows the framing of the encrypted records (their sizes stay
  visible; the ServerHello tells the version and the cipher): a record from
  the server is a response unless it can be flow-control frames only; a
  record from the client is a request unless it is an acknowledgement this
  very connection has shown — a small record right after the server's
  bytes, that the server did not answer and the client did not follow at
  once, seen twice since the client last followed a record of that size at
  once, and never answered by the server. Sizes alone cannot tell
  (measured: the HEADERS of a repeated request on a reused connection is
  15–17 bytes, the size of a PING acknowledgement). A size followed at once
  by another client record (the HEADERS of a POST before its DATA, or an
  acknowledgement right before a request that was already due) is not
  refuted for good: the record after it is the request, and the size needs
  two fresh confirmations (#90; before, one slow response could leave a
  client's tunnel to the deadline for the rest of the connection, measured
  with `curl --http2 --rate 1/s`). When the next request is itself of a
  control frames' size (curl's HEADERS of 30 bytes, 13 + 17), the server's
  answer refutes the size of the record taken for the request, not that of
  the acknowledgement before it. A tunnel waits for its next request when
  its last response came after its last request, no record is half-way and
  it has been quiet for 0.3 s. A TLS handshake that comes in the same read
  as the CONNECT or SOCKS5 request is followed too (#100). Measured through
  a test relay with curl 8.11 (HTTP/2 and HTTP/1.1), Go `net/http` and
  Python httpx (HTTP/2 and HTTP/1.1): taken for idle between every two
  requests once the connection has shown its acknowledgements (after its
  third request), never while a request waited. TLS 1.2 and protocols other
  than TLS keep the rule of #58. The end-to-end daemonset step runs an
  HTTP/1.1 keep-alive client next to the HTTP/2 one and fails if a replaced
  instance cuts tunnels at the deadline.
- **The drain could cut an HTTP/2 request with a body** (also in 1.9.1 to
  1.9.3): after the body, the server's last bytes are its WINDOW_UPDATE
  frames while the response is still to come, and the rule of #58 took them
  for a response delivered. Over TLS 1.3 they no longer count as a
  response, nor does a server's PING or SETTINGS while a request waits,
  also when a loaded server acknowledges the body in parts and piles many
  of them into one record (measured 72 to 94 after a 1 MiB body; a Go
  server acknowledges every 4 KiB it reads, up to 263 frames for the 73
  records of a 1 MiB body). The allowance is a running count (#80): every
  body record of the client adds two WINDOW_UPDATE frames for every 4 KiB
  of it, every server record taken for flow-control frames uses up as many
  as it holds, and only the client's next request after a response (more
  than 50 ms after its previous record) clears it. An HTTP/1.1 server
  inside TLS 1.3 sends no flow-control frames: right after a request with a
  body (or in requests less than 50 ms apart) a small response may be
  taken for them, which defers the close to the next response or the
  deadline and never cuts a request. The allowance of 64 more frames
  applies only after the client has sent a body, and for 1 s after the
  body's last record (#90): a short answer (a GET's 48 or 69 bytes from a
  Go HTTP/2 server, a POST's 30) is not taken for WINDOW_UPDATE frames.
  `docs/reference.md`, "Shutdown", gives the allowance.
- **The drain could cut a request waiting on an HTTP/2 connection that
  multiplexes requests** (also in 1.9.1 to 1.9.3, with a client that sends
  nothing after a response) when the response to another request on it
  ended. A client that has sent a request while another one on the same
  connection waited now keeps its tunnel until the deadline. A gap that
  flow control or a slow path makes within a request body (90–230 ms
  within a 256 KiB POST) is not taken for a second request (#90): a client
  record that comes after the server's bytes, or right after the instance
  finished passing the previous ones, does not count as one. Requests sent
  at the same moment, or while another response arrives, are still not
  told apart (see `docs/reference.md`, "Shutdown").
- **Pooled tunnels of clients that always have a request in flight were
  cut at the shutdown deadline** (#90; also in 1.9.1 to 1.9.3), possibly
  in the middle of a request, with the WARN `shutdown deadline expired,
  closing connections forcibly`: a client whose answers are slower than
  its pace (`curl --http2 --rate 1/s` to an endpoint answering in
  1.1–1.9 s), a POST loop, a long poll sent as soon as the last one
  returns. Its tunnel is never quiet between two requests. The instance
  now holds such a client's next request after a whole response (TLS 1.3;
  a connection that has shown at least three answered requests, the last
  answer 0.3 s or more after its request, none multiplexed), closes the
  tunnel once the server has been quiet for 0.3 s: the request never
  reaches the server, and a client whose stack resends it does so on a new
  connection (one that does not gets an error: see "What the drain still
  cannot do"). A held request
  is passed on if the server still sends a response, not for a PING of a
  server that pings a quiet connection (a long-poll server, Go's HTTP/2
  server with `SendPingTimeout`). Only a record that can begin a new
  request is held (#100): an answer whose first record is 32 bytes or
  less (a `100 Continue` that came 0.3 s late because of the round trip)
  counts as whole only once more of it comes; nothing is held once the
  client has sent anything after the server's last response (a request
  whose HEADERS is of an acknowledgement's size, then its DATA); a record
  of HTTP/2 control frames' size after 4 KiB or more of the server's data
  (a WINDOW_UPDATE or a PING while a large answer streams) is not held.
  When the instance cannot tell, the request goes through and the tunnel
  waits for the next response or the deadline. The shutdown log line
  `shutdown: tunnels idle after a response closed` gains `at_next_request`
  (of `tunnels`, those closed at a held request). The end-to-end daemonset
  step reproduces these clients against a local HTTPS server
  (`hack/e2e/slowserver`: answers in 1.1–1.9 s, long polls of 5 s over
  HTTP/1.1 and HTTP/2, POSTs of 256 KiB and 1 KiB) and fails on any failed
  request or tunnel cut at the deadline.
- **The drain could close a tunnel while a response was still being
  written to a slow client, or pass on a request that arrived just as it
  decided to close the tunnel** (also in 1.9.1 to 1.9.3). A tunnel's quiet
  now starts when its last write ends, and once the drain has taken a
  tunnel for idle nothing more is relayed on it: a request the client sends
  then never reaches the destination. Whether a tunnel's last bytes were a
  response is still decided by the order the relay read them in, not by
  when their writes ended, so a destination that answers at once does not
  leave a delivered response looking like a waiting request.
- **A controller that had just started reported a rollout `done` or
  `idle` in the middle of it** (#95; seen as canary → pending → canary →
  idle with every instance updated → canary in one update): with the
  StatefulSet read but the pods not listed yet, it counted every instance
  as updated. It now reports `unknown` until it has listed the pods (and
  the operator keeps the phase already shown, see the phase `pending`
  above). The end-to-end steps record the counters with the phase and fail
  on a rollout that looks finished before it goes on.
- **Rollout: an eviction by a stale StatefulSet or DaemonSet** (#102): only
  the pod list was checked for freshness, so a controller whose StatefulSet
  watch was broken could evict by an old update revision, and a new version
  then rolled out without its canary. The rollout now waits (`blocked_by:
  api`, "StatefulSet data from the API is unknown or stale") until the list
  is fresh again.
- **Rollout: a canary whose pod is never created un-stopped itself**
  (#102): when admission or a quota rejected the new pod, the stopped
  rollout went back to `verify` an hour after the eviction or after a
  controller restart. The verification time now counts from the eviction
  or from the first time the controller saw the instance without a pod.
- **Rollout: an eviction could hit the successor pod** (#102): the
  eviction now carries the pod's UID as its precondition; a pod of the same
  name created since the decision is not evicted (409, decided again).
- **Rollout: a verified canary turning unhealthy while awaiting promotion
  showed `promoting`** (#102): the phase stays `waiting_promotion`, with
  `blocked_by: not_ready` and the reason in its text.
- **The controller's rollout memory of verified pods grew for ever**
  (#102): it now forgets the pods that are gone.
- **`ServerIntroduced` was not written when the other servers went down
  while a server was being introduced** (#91). The introduction ended in the
  cycle where no tunnel was healthy (`status.servers[].introducing` went
  false while the new server was still down), so its later recovery was
  not news to the operator. An introduction now starts only while some
  tunnel is healthy, as before, and goes on through an outage of the
  others (reported as such); the server's own problems stay out of the
  report until it is healthy everywhere or its grace is over.
  `docs/reference.md` ("Planned operations") says so.
- **An outage of a working egress was reported as `unknown` while another
  server awaited its registration at an agent** (#101): with one working
  server and one just added whose agent did not know the cluster yet, the
  working server going down gave the verdict `unknown` ("waiting for this
  cluster to be registered"), and the alert never fired.
  `awaiting_registration` now makes the verdict `unknown` only at the first
  start (no tunnel of the egress has ever been healthy); once another
  server has worked, its loss is critical `no_healthy_tunnels` and the
  alert fires.
- **Notifications: an event pushed during a delivery could be lost**
  (#101): acknowledging a delivered message removed the first events of the
  group rather than the delivered ones, so with a full queue (memory or
  Redis) an event that arrived meanwhile — a "recovered" — was dropped, and
  the in-memory "N events missed" counted events that had been sent. The
  delivered events are now removed by identity (in Redis, in the same
  atomic script); the events of a message being sent are not pushed out by
  an overflow; after `max_attempts` only the rest of that message is
  dropped.
- **A destination with a trailing dot (`example.com.`) failed and was
  charged to the tunnel** (#100): the tunnel's resolver asked for
  `example.com..`, a malformed query; the failure counted as a connection
  failure of the tunnel, the request was retried through another one and
  an extra probe was asked for. The trailing dot is now dropped before
  resolving.
- **Deleting an Egress the operator refuses left its slots at the agents**
  (#103): with an `InvalidSpec` (a check beyond the schema, a refused
  security context) or a controller RoleBinding of another owner, the
  controller configuration with `decommission` was never written; the
  deletion waited `spec.deletion.timeout` and ended with
  `SlotsReleaseTimeout`. The checks of the objects to create are now
  skipped on deletion, and only the controller configuration is rendered.
- **A failed hand-over of `spec.replicas` at StatefulSet creation reset
  the instances to one on the next pass** (#103): the hand-over is repeated
  while the operator is the field's only owner.
- **The instance's service port had no read, write or idle timeout**
  (#103): it now has the limits of the metrics port (read 10 s, write
  30 s, idle 2 min, headers 16 KiB).
- **bannin: `bannin rejected` listed refusals the service had dropped at
  its restart** (#118): the service takes back only the entries of
  `rejected.json` seen in the last 24 hours, but left the file as it was
  until the next refusal, so on a quiet server the command went on listing
  addresses refused a week before while the log said `sources 0`. The
  service now rewrites the file right after a restore that left anything
  out, and `bannin rejected` and `bannin client add` without `-source`
  leave out what is older than the 7 days the list keeps (a file not
  rewritten since: a stopped agent's, an older agent's). See bannin's
  changelog.
- **Release workflow** (#105): it no longer pulls from Docker Hub (BuildKit
  from `mirror.gcr.io` pinned by digest, the golang base image through the
  same mirror, trivy from `ghcr.io`), and a re-run no longer replaces a
  published image tag or chart version: the run fails at the start when
  they exist, unless an earlier attempt of the same run pushed them, which
  are then signed and released as they are; a tag on a commit outside
  `main` fails at the start too. `hack/third-party-licenses.sh` no longer
  fails silently when `go list` fails. e2e: an error of `bannin list` at the
  agent no longer counts as zero slots, and the rollout phase and upgrade
  generation checks fail with no samples.
- Docs: what a replaced instance does to kept-alive tunnels, why a client
  without a retry on a stale pooled connection still sees an error now and
  then, and that clients should retry a request that failed on a reused
  connection before any response byte, with notes per HTTP stack (#66).
  `docs/reference.ru.md` lacked the `internal/i18n` package, the `X_code`
  and `X_params` fields of `/status` and the `lang` parameter of `/check`;
  the license link of `bannin/README.md` was broken (#105).

## v1.9.3 — 2026-12-15

**Upgrading.** In place from 1.9.2, 1.9.1, 1.9.0 or 1.8.0: `helm upgrade`
to the 1.9.3 chart with `--reset-then-reuse-values` (or your values file
again), then promote the canary of every object with the command in
`status.rollout.hint` (from 1.9.1 or older the notes of the versions in
between apply as well). No RBAC, CRD, admission policy or chart template
changes and no new configuration keys; the `/status` contracts only gain
fields (`scaling.api.pending`, the issue kinds `lists_pending` and
`scaling_lists_pending`); agents of 1.8.0 to 1.9.3 work with this
controller and operator (bannin has no changes). The instances are rolled
out with a canary and the gate, as with any operator update with a new
image. With GitOps and `image.digest` (the chart version and the digest
changed together) the controllers and the instances are now rolled out
once, also when the new digest reaches the release before the new chart.
The end-to-end upgrade step takes `E2E_FROM_VERSION=1.9.2` as well as
1.9.1, 1.9.0 and 1.8.0, and updates as Flux does by default.

**Known issue.** When an instance is replaced, a client that keeps its
tunnel and speaks HTTP/2 inside it (curl, most HTTP libraries over TLS)
still has the tunnel cut at `shutdown.timeout` rather than between two
requests, so a request in flight at that moment can fail (#66).

### Fixed

- **An operator update through GitOps rolled out the controllers and the
  instances twice** (#67; a configuration generation that lived a few
  seconds). Flux applies new values (`image.digest`) before it has fetched
  the new chart, so the new build first ran under the previous chart's tag
  (`…:v1.9.1@sha256:<1.9.2>`) and seconds later under its own. The
  configuration generation hashes the operator's image, and the operator
  writes its image into the pod templates, so the same build rendered two
  generations and two templates: two new ReplicaSets of the controller
  Deployment and two revisions of the instances within seconds (the first
  start of the new build, not the old operator, rendered the intermediate
  one; reproduced in the end-to-end upgrade). Where the image reference has
  a digest, the operator now uses the version of its own build as the tag
  (the digest is what runs, the tag is only a name), so both starts render
  the same and the second changes nothing. The end-to-end upgrade step
  records the object's ConfigMaps and pod templates every second, reports
  an intermediate generation, and fails on a template changed more than
  once.
- **A controller that had just started logged a degraded verdict with
  "Kubernetes API unavailable"** (#68), and often "<instance> is shutting
  down", "not ready" or "not answering", while the API answered: its first
  evaluation ran before its lists from the Kubernetes API had returned, and
  without the pod lists it cannot tell an instance replaced by a rollout
  from a fault. Until the lists are read (at most `poll.stale_after` after
  they were started, none of them failed), the scaling block says
  `scaling_lists_pending` (a note; `scaling.api.pending: true`) instead of
  `scaling_api_error`, such instance problems are notes and the verdict is
  `unknown` (`lists_pending`), and a first `unknown` verdict is logged at
  info level. A list that fails is reported at once, lists not read within
  the window as before. The operator keeps the object's last known state
  meanwhile, as for `no_answer_yet`. The end-to-end upgrade and managed
  steps check the logs of starting controllers.

## v1.9.2 — 2026-12-15

**Upgrading.** In place from 1.9.1, 1.9.0 or 1.8.0: `helm upgrade` to the
1.9.2 chart with `--reset-then-reuse-values` (or your values file again),
then promote the canary of every object with the command in
`status.rollout.hint` (from 1.8.0 or 1.9.0 the notes of the versions in
between apply as well). No RBAC, CRD or admission policy changes; the
`/status` contracts only gain fields; agents of 1.8.0 to 1.9.2 work with
this controller and operator (bannin has no changes). While a controller
older than 1.9.2 is still running, it logs once that its configuration has
a key it does not know (`scaling.controller_selector`) and ignores it; the
previous ConfigMaps of the upgrade are deleted once the new controller
reports that no pod mounts them. The instances' pod template gains the
annotation `<group>/version`, so the instances are rolled out with a
canary and the gate (as with any operator update with a new image). The
end-to-end upgrade step takes `E2E_FROM_VERSION=1.9.1` as well as 1.9.0
and 1.8.0.

**Known issue.** When an instance is replaced, a client that keeps its
tunnel and speaks HTTP/2 inside it (curl, most HTTP libraries over TLS)
still has the tunnel cut at `shutdown.timeout` rather than between two
requests, so a request in flight at that moment can fail (#66).

### Added

- **`/status` `scaling.config_mounts`**: the ConfigMaps that the instance
  and controller pods mount, by the controller's pod lists (any phase,
  terminating pods included), with `instances_known` / `controllers_known`
  (#63). The controller lists its own pods with the new configuration key
  `scaling.controller_selector`, which the operator sets (a controller older
  than 1.9.2 skips the key with its unknown-keys warning). No new RBAC: the
  controller's Role already lists the pods of its namespace.
- **The annotation `<group>/version` on the instances' pod template**: the
  build of the operator, written when the instances run the operator's own
  image (not with `spec.image`); the rollout target reads it (#64).

### Fixed

- **A previous configuration's ConfigMap was deleted while old pods still
  mounted it** (#63; `FailedMount` Warning events on old instance pods
  during a rollout). The operator judged by the workloads' status and the
  controller's rollout report, and both could say "done" too early: a
  controller just restarted by the upgrade has not read its pod lists yet
  and reported every instance on the current template (in daemonset mode
  the StatefulSet with 0 replicas was trivially settled too), and a
  Deployment's status does not count terminating pods. A previous
  ConfigMap is now deleted only when, in addition, the controller reports
  from its pod lists that no instance or controller pod — any phase,
  terminating included — mounts it; until it reports the lists (just
  started, or older than 1.9.2) the ConfigMaps stay. The e2e rollout,
  daemonset and upgrade steps fail on any new `FailedMount` event in the
  object's namespace.
- **At the start of a rollout the status showed the previous version as
  the target** (#64; for a few seconds after an operator update through
  Flux). With the chart from an OCI repository and `image.digest` in the
  values, the new digest was applied with the previous chart's image tag
  before the new chart arrived (`…:v1.9.0@sha256:<1.9.1>`), and the target
  version is read from the tag. The operator now writes its build into the
  instances' template (`<group>/version`, above), and the controller takes
  it as the target version when the image has a digest and the tag says
  otherwise; the promotion hint names that version and promoting it
  passes the gate.

## v1.9.1 — 2026-12-15

**Upgrading.** In place from 1.9.0 or from 1.8.0: `helm upgrade` to the
1.9.1 chart with `--reset-then-reuse-values` (or your values file again),
then promote the canary of every object with the command in
`status.rollout.hint` (from 1.8.0 the notes of v1.9.0 in CHANGELOG.md
apply as well). The CRD, the `/status` contracts and every `-json` output
only gain fields; agents of 1.8.0, 1.9.0 and 1.9.1 work with this
controller and operator, and versions may be mixed (`sh install.sh -S -v
1.9.1` on a VPN server whenever it suits). While a 1.8.0 or 1.9.0
controller is still running, it logs once that its configuration has a key
it does not know (`object_created`) and ignores it. The instances' pod
template changes (their readiness probe, see Changed), so the instances
are rolled out with a canary and the gate also where `spec.image.tag` pins
their version. The chart's admission policies are the same as in 1.9.0,
so an upgrade with `admissionPolicy.validationActions={Deny}` refuses no
write of the operator. Both upgrade paths are covered by the end-to-end
upgrade step (`E2E_FROM_VERSION=1.9.0` and `1.8.0`).

### Changed

- **The instances' readiness probe is `/readyz?stopping=ready`** (#59):
  `/readyz` with that parameter answers 200 while the instance shuts down
  (without it, 503 as before; an older instance ignores it). A pod being
  deleted is out of the Service's ready endpoints anyway; its drain no
  longer fails the probe — a `Readiness probe failed: 503` Warning event —
  every 5 s. A starting instance still fails it until its first healthy
  tunnel: that is the readiness signal itself. In normal operation `/readyz`
  is 503 only while every tunnel of the instance is unhealthy (no periodic
  cause in the code); each such episode starts with the log line "not
  ready: no healthy tunnel".

### Added

- **The operator writes `object_created`** (the Egress
  `creationTimestamp`) into the controller configuration (#54). While the
  controller has not taken the pod lists yet, it takes the answers of the
  instances started at or after that time — no pod of a previous object of
  the same name starts after that object is gone — instead of polling none
  for up to `poll.stale_after`. A controller older than 1.9.1 skips the key
  with its unknown-keys warning.
- **`bannin client list` shows when each client last reached the agent**
  (#52): the time of its last admitted request and the source address
  (`-json`: `last_seen`, `last_source`, `seen_since`), kept by the agent in
  `<state dir>/clients-seen.json` (written at most once a minute per client
  that keeps coming, no log line per request). `bannin check` warns about a
  client that holds slots and has not reached the agent for longer than a
  quarter of `peers.lease_ttl` (6 h by default).

### Fixed

- **The canary took up to a minute longer to become ready after an
  operator update** (#54; 68 s from created to ready, 25 s before). Two
  delays: a controller restarted in a running object polled no instance
  until it had the pod lists (up to `poll.stale_after`; measured: its
  instances and a canary seen 16 s after the restart with the lists late,
  now at the first poll cycle with `object_created`), and the connection
  manager reconciled at once only for an instance NAME it had not seen,
  so the canary — a pod recreated under the same name with a new address
  and key — waited for the next full reconciliation (up to
  `accounts.interval`, 30 s; measured 20 s in the simulated loop, now the
  poll cycle it answers in; of two pods answering under one name — a
  DaemonSet pod replaced on its node — the one not stopping is taken). The
  protection against a previous object's pods is kept (its pods started
  before the object was created and are not taken). The end of the wait
  for the pod lists is logged with its length.
- **A poll cycle that ended while a reconciliation ran was lost** (#56):
  the connection manager took a new poll-cycle channel at the top of every
  turn, so a new instance brought by a cycle that finished during a
  reconciliation got its slot only at the next full reconciliation
  (`accounts.interval`), and `TestNewInstanceGetsSlotAtOnce` was flaky. The
  loop now keeps its channel until it fires (the replica sync loop too);
  the test reproduces the window deterministically.
- **`bannin rejected` said an admitted address's "key is refused"** after
  that key was registered (#53): an older refused key of the same address
  (a previous object) drove the row. The row now counts only a key that is
  not registered by now, not superseded and refused at or after the
  address's last refusal; an older key of a client that has a newer one
  registered from that address is shown as superseded, without a command
  (`-json`: `superseded`).
- **A request could fail when an instance was replaced** (#58; 2 of 589
  probe requests, `UNEXPECTED_EOF` in TLS). A client that keeps its tunnel
  (an HTTP connection pool, a request a second) never let it go quiet, so
  the stopping instance waited for it until `shutdown.timeout` and then
  closed it, possibly in the middle of a request. While draining, a CONNECT
  or SOCKS5 tunnel whose last bytes went to the client and that has been
  quiet for 0.3 s is now closed at once: the client drops it and sends its
  next request through another instance. A tunnel with a request waiting
  for its response runs on as before. The e2e daemonset step rolls the
  object with such a client and fails on any failed request.
- **An object deleted and applied again at once could show and use the
  previous object's client key** (also in 1.9.0). The new object's
  ConfigMap has the same name and reached a controller pod of the deleted
  object before it was removed: the pod took the new `object_uid` (so the
  operator took its answers for the new object's: `clientKeyFingerprint`
  and `registerCommand` showed the previous key) and the lifted
  decommission, and registered a slot under the previous key. A controller
  now never takes a configuration with another `object_uid` than its own.
- Docs: `status.servers[].slotsExpireAt` is a countdown set only while the agent
  cannot be reached or refuses the controller; the current lease in normal
  operation is `/status` `upstreams[].agent.lease_expires_at` (#60; CRD
  description and docs).
- Docs (GitOps): the promote annotation stays on the object after a rollout, is
  harmless, how to keep the promotion in git instead, and what removing it
  mid-rollout does (#61).

## v1.9.0 — 2026-12-15

**Upgrading from 1.8.0.** In place: `helm upgrade` to the 1.9.0 chart with
`--reset-then-reuse-values` (or your values file again), then promote the
canary of every object with the command in `status.rollout.hint`. The CRD
is updated by the chart (with `crds.enabled: false` apply
`deploy/crd/egresses.yaml` first); its status only gains fields. Nothing is
registered again: the peers cluster, the controller's client key and the
slots at the agents stay, and a client certificate from a CA registered by
hand with `-uri` keeps that registration. Before upgrading, check:

- **Two chart defaults are now on**: the admission policies, in
  `[Warn, Audit]` (they report, never refuse), and the operator
  NetworkPolicy (ingress to port 9090 only). A release that relied on the
  old defaults gets them; to keep them off set
  `admissionPolicy.enabled=false` and `networkPolicy.enabled=false`. An
  install with namespace rights only must set
  `admissionPolicy.enabled=false` (the policies are cluster-wide objects;
  the upgrade fails with a permission error otherwise). A release that had
  `admissionPolicy.enabled: true` was in `Deny` and now gets
  `[Warn, Audit]`: set `admissionPolicy.validationActions={Deny}` to keep
  denying.
- **`scaling.mode: per-node` and the `RollingUpdate`/`partition` rollout are
  removed.** Neither is reachable under the operator; an installation
  without the operator must move first (see Removed).
- **`/check` answers 400 to a parameter it does not know**: check the URLs
  of probes and pipelines.
- **`kubectl get egress` has a REASON column**: a script that reads the
  default columns by position sees one more.
- **`accounts.retry_max` defaults to 1 min** (was 5 min); an explicit value
  in a hand-written controller configuration is kept.

The agents on the VPN servers are updated whenever it suits
(`sh install.sh -S -v 1.9.0`); agent, operator and controller versions may
be mixed. With a 1.8.0 agent everything works, but: `bannin rejected` does
not exist there, `bannin client add` is applied by its own 10 s poll, it
logs every refused handshake while a cluster waits for its registration,
every restart of it extends the startup grace of its slots (see Changed),
and the controller repeats its own identification in the `-update`
commands. During the upgrade a 1.8.0 controller does not release the slots
of a removed server (the operator stops at `spec.deletion.timeout` with a
Warning), and 1.8.0 instances show "no data" in the connection statistics.

### Security

- **Hardening on by default** (#36): the chart's admission policies, which
  limit what the operator's and the controllers' ServiceAccounts may write,
  and the operator NetworkPolicy are installed by default, the policies in
  `[Warn, Audit]`. See Changed.

### Changed

- **Chart defaults: the admission policies and the operator NetworkPolicy
  are on** (#36). `admissionPolicy.enabled` and `networkPolicy.enabled` are
  `true` by default. The new value `admissionPolicy.validationActions`,
  `[Warn, Audit]` by default: a violation is reported (a warning that the
  operator logs as `Kubernetes API warning`, an audit annotation, the API
  server's `apiserver_validating_admission_policy_check_total`) and never
  refused, so turning them on cannot stop the reconciliation of an egress;
  set `[Deny]` to enforce them once the log is clean. The operator
  NetworkPolicy admits only the service port 9090 (metrics, probes) and
  leaves egress open (`docs/operator.md`, "The operator NetworkPolicy").
  What an upgrade turns on and how to keep the old state: see Upgrading.
- The admission policies follow the operator where it is told to accept
  more: with `allowUnsafeSecurityContext` their security context rules are
  left out, as the operator's own check is; and the label
  `app.kubernetes.io/managed-by` is no longer required of Services, whose
  labels `spec.proxy.service.labels` may replace. Before, such valid
  objects were refused under the policies.
- **`/check` answers 400 to a parameter it does not know** (#29; it used to
  ignore it, so a misspelt parameter gave a false ok). The accepted
  parameters are `level`, `wait`, `instance`, `upstream`, `version`,
  `converged`, `settled`, `rollout`, `release` and `lang`; the 400 answer
  lists them.
- **A client certificate from a CA is registered by its identity, not its
  key** (#30). The controller decides by its own certificate: a
  self-signed one (the pair the operator creates, a pinned pair in
  `spec.peers.clientSecretName`) by the fingerprint, as before; one issued
  by a CA by its URI SAN (else its Common Name), which survives the daily
  reissue. `status.peers.registerCommand`, the refusal and `-update`
  commands, `status.message`, the events and the web UI print `bannin
  client add … -uri <URI SAN>` (or `-cn`) instead of `-key sha256:<today's
  key>`; the `-update` commands repeat the identification the agent tells
  (an agent of 1.9.0), else the controller's own. New status fields
  `status.peers.clientIdentityKind` (`key`, `uri`, `cn`) and
  `clientIdentity`; in `/status` `accounts.client_identity_kind` and
  `client_identity`.
- **Waiting for the registration is not a failure** (#32). An agent at
  which the cluster has never held a slot and that does not let it in yet
  (a new object, a server just added) is the issue
  `awaiting_registration`: a note while other tunnels work, `unknown`
  (not `critical`, no alert) while none does; the object shows `Ready`
  False with the reason `AwaitingRegistration`, `Degraded` False and only
  Normal events. Once the cluster has held a slot there, a refusal is
  `NotRegisteredAtAgent` / `AgentSourceNotAdmitted` as before. The operator
  now writes `servers[].held` into the controller configuration of a
  working object too (it did only on deletion).
- **A first start is not a failure.** From the agent's admission (or the
  object's start) until the tunnels and the instances are up, at most 3 min
  from the later of the controller's start and the agent's admission, the
  verdict is `unknown` with the new issue `tunnels_starting` ("the egress
  is starting: 1 of 2 instances are ready…"): `Ready` False with the reason
  `TunnelsStarting`, `Degraded` False, a Normal event, no alert. It covers a
  new object (its StatefulSet created at most 3 min before the controller
  started) whose instances are not there or not answering yet, and the
  instances not there yet, not answering, not ready or waiting for their
  slot, while the verdict has never been ok and no instance says it was
  healthy before the controller started. Before, an ordinary start went
  `critical` `NoHealthyTunnels` / `NoInstances`, then `degraded`
  `InstancesMissing` → `InstanceNeverAnswered` → `InstanceNotReady`, with a
  Warning event for each, and a configured alert could fire at the moment
  of a successful registration. A start that does not complete within the
  window, tunnels that were healthy and are lost, an egress that was ok once
  or up before the controller started, and an agent that refuses or cannot
  be reached are reported as before. An `unknown` cycle now also restarts
  the count of `alert.hold`, so a wait never counts towards an outage.
- **Adding a server to a working object raises no warnings** (#34). A
  server that has never been healthy on all its instances is being
  introduced (added while the controller runs, or a managed server at
  whose agent the cluster has never held a slot) while its agent awaits
  the registration or within `scaling.start_grace` (3 min): its
  `upstream_not_configured`, `upstream_down`, `upstream_partial` and
  `account_pending` are not raised, a `planned_change` note and the planned
  change `server_added` say what is going on, the verdict stays `ok`.
  `upstreams[].introducing` in `/status`, `status.servers[].introducing`,
  one Normal event `ServerAdded` and one `ServerIntroduced`. The instances
  report the loss of an upstream added to their configuration only after it
  has been healthy once or 3 minutes have passed.
- **`account_pending` counts from when the agent lets the controller in**
  (#35): the time before the registration and the time the agent refused a
  slot are not counted; no warning in the reconciliation in which the
  registration succeeds.
- **An agent that refuses is asked again every 10 s.** An agent that answers
  and refuses for a cause fixed on the VPN server — the cluster not
  registered (`awaiting_registration`, `not_registered_at_agent`), its
  address not admitted, or a slot refused for a slot limit, a full server, a
  cluster not allowed, exhausted addresses or read-only mode — is asked
  every 10 s (or `accounts.interval` if shorter) for as long as it refuses,
  between the regular reconciliations and only that agent: the slots follow
  `bannin client add` (or the fix) within seconds, however long the object
  has waited. Before, the controller backed off (30 s, 1 min, 2 min, … up to
  `retry_max`), so the slots came up to minutes later. The controller logs
  such a refusal as one WARN, then an INFO a minute, a refused slot as a
  WARN at most once a minute.
- **A silent agent is retried at least once a minute**:
  `accounts.retry_max` defaults to `1m` (was `5m`). An agent that does not
  answer is retried after 30 s, then every minute; the reconnection comes
  within 1.5 min of the fix. An explicit `retry_max` in a hand-written
  controller configuration is kept.
- **`kubectl get egress` shows REASON by default** (the reason of the
  `Ready` condition, between ROLLOUT and AGE; it was only in `-o wide`,
  which keeps MODE). A script that reads the default columns by position
  sees one more; `-o jsonpath` and `-o custom-columns` are not affected.
- **The agent's startup grace is granted once per confirmation** (bannin):
  a slot not confirmed by its controller is removed at its last
  confirmation + `peers.lease_ttl`, or — if the service started less than
  `peers.startup_grace` (1 h) before that or after it — at the first such
  start since the confirmation + `startup_grace`, whichever is later. The
  grace is written to the state file (`grace_until` of the slot); a later
  restart does not extend it, the next confirmation ends it. Before, it was
  counted from each start of the process: an agent restarted at least once
  an hour never expired the slots of a controller that did not come back.
  An older agent ignores the new field. See the bannin README, "Lease".
- **The agent applies `bannin client add` / `remove` at once**: the command
  tells the running service on its local port (`POST /reload` on
  `listen.local`, which only makes it check its config files), and the
  service checks the files every second instead of every 10 s (a hand
  edit). The command says what happened: told; an older service (404)
  applies it by its own poll within 10 s; nothing answering.
- **The agent logs repeated refusals once a minute**: `rejected: client not
  allowed`, `rejected: source address not allowed for this client` and the
  audit record of a refused slot are one record a minute per client (and
  address or slot), with `repeated`; the `http: TLS handshake error … client
  not allowed` duplicates are dropped, other handshake errors are logged
  once a minute per address and error. The metrics count every refusal as
  before.
- **`bannin egress` prints `agent.pins` whenever the agent certificate is
  self-signed** (#30), also in `ca` and `mixed` modes; the
  `spec.peers.caSecretRef` hint only for a CA-issued one. `bannin check`
  says how a controller verifies the agent.
- **`install.sh` says what an update replaced**: `updated bannin v1.8.0 →
  v1.9.0` and that the configuration, keys, clients and state were not
  touched; on the version already running, `already at bannin v<version>`.
  A systemd unit that differs from the one shipped is kept as
  `bannin.service.bak` before it is replaced, `systemctl daemon-reload`
  runs, and the message says so and points to a drop-in (`systemctl edit
  bannin`); an identical unit is neither touched nor mentioned.
- The agent's reload log: `config reloaded: no changes` (was `… no changes
  applicable live`), and `config reloaded: changes need a restart, nothing
  applied` when only restart-only fields changed.

### Added

- **Connection statistics per server** (#37): broken and slow connections
  behind the proxy, per server, at the cost of counters only. The
  instances count, per upstream, the connections that ended abnormally
  after being established by cause (`reset`, `timeout`, `no_data`,
  `idle_timeout`) and keep fixed-bucket histograms of the time to connect
  through the tunnel, to the first byte from the destination and of plain
  HTTP response headers: `upstreams[].conn_stats` in their `/status`,
  `watari_upstream_connections_abnormal_total{cause}`,
  `watari_upstream_connect_duration_seconds`,
  `watari_upstream_first_byte_seconds`,
  `watari_upstream_response_header_seconds`; the connection log line gets
  `connect_ms`, `first_byte_ms`, `response_header_ms` and `end`. The
  controller adds them up per server and per instance × server, since start
  and over the last 5 and 60 minutes (`upstreams[].conn_stats`,
  `tunnels[].conn_stats`, `matrix[…][…].conn`, the text view, the web UI's
  matrix and server cards, `watari_controller_tunnel_*` metrics), and adds
  the note `server_stands_out` (never a verdict change) when one server's
  share of abnormal ends or p95 of the first byte is at least three times
  the other servers' median (or its own previous hour). An instance of
  1.8.0 is "no data" (`conn_stats: null`, `instances_without_data`), not
  zeros. `status.servers[]` of the Egress gets `abnormalRatio` and
  `slowRatio` over the last hour in whole percent. How to read them:
  `docs/reference.md`, "Connection statistics per server".
- **The controller says when the slots at an agent it cannot renew
  expire.** While an agent cannot be reached, or refuses this cluster after
  it has held a slot there (`source_not_admitted`,
  `not_registered_at_agent`), the leases are not renewed, and when they run
  out (a day by default) the agent deletes the slots and the tunnels stop.
  The issue now adds "the slots of this cluster there expire in 18h (at …
  UTC)" (the agent's own expiry, rounded down), and that they expired.
  `agent_unreachable` is a note while more than a quarter of the lease or
  6 h (whichever is smaller) is left, then degraded (`Ready` reason
  `AgentUnreachable`, a Warning event). New fields: `/status`
  `upstreams[].agent.slots_expire_at`, the CRD
  `status.servers[].slotsExpireAt`, the web UI ("Slots expire") and the
  text view. The per-slot `account_lease_expiring` is not repeated for such
  an agent.
- **`bannin rejected`: what the agent refused recently** (#33). The source
  addresses it refused (closed before TLS, or a registered key from an
  address outside its client's own `allowed_sources`), and the keys (pinned)
  or certificates (ca: CN and URI SANs) it refused at an admitted address —
  a cluster not registered yet, or an object deleted and created again with
  a new key — with first and last seen, counts and, under the tables, the
  command to run: `bannin client add` with `-source`, `-update` of the
  client registered for that address (its key or address changed), or a
  new client. The last 32 of each, written within a second to
  `<state dir>/rejected.json` and restored after a restart (those of the
  last 24 h); `-json` for scripts. `bannin client add` without `-source`
  leads with the refused addresses and the command to run. Nothing is
  admitted by itself. The messages with the register command say where
  `<address>` is found.
- **The agent tells a client how it is identified** (#30): `limits` of
  `GET /v1/peers` gets `uri`, `cn`, `public_key_sha256` of the caller's own
  entry (fields only added; a controller of 1.8.0 ignores them).
- **A quick start for the recommended setup** (#31): a client certificate
  from a CA, the agent's own key pinned by the cluster — "Quick start:
  client certificate from a CA" in `bannin/README.md`, the cluster side in
  `docs/operator.md` ("Client certificate from a CA") and step by step in
  `docs/reference.md`. `bannin keygen … -client-ca FILE` installs the
  client CA with the right owner and mode and prints the config lines; the
  example config has the block ready; the `install.sh` hint uses the
  README's step numbers and names the choice of mode; `bannin check` warns
  when a client CA is installed but `tls.mode` is `pinned`.
- **The controller tells whose it is**: `/status` `controller.object_uid`
  and the `/healthz` header `X-Watari-Object-Uid`, from the controller
  configuration key `object_uid` that the operator writes (the UID of the
  Egress object). See Fixed, "An object deleted and applied again".
- **Removing a server releases its slots** (#43). A server removed from
  `spec.servers` of a working object left the instances' slots at its agent
  until their lease ran out. Now the operator keeps the removed server in
  `status.peers.leaving` (written before the new configuration is applied;
  never a secret) and lists it in the controller configuration as
  `accounts.leaving`; the controller waits until no instance reports the
  server (at most 3 minutes), then releases the cluster's slots there, as
  the deletion of the object does (`/status` `accounts.leaving`). Meanwhile
  it is a planned change (`server_removed`), the verdict stays `ok`, and the
  events `SlotsReleasing` / `SlotsReleased` name it; bounded by
  `spec.deletion.timeout`, after which the Warning `SlotsReleaseTimeout`
  names the slots that may be left and the cleanup command;
  `spec.deletion.releaseSlots: false` applies. A server added back before
  the release keeps its slots; a renamed server (the same agent URL)
  releases nothing; removing the last managed server releases its slots
  too. The web UI lists the servers being removed.
- The operator logs the warnings the Kubernetes API server returns with a
  response (`"msg":"Kubernetes API warning"`, with the method, the path and
  the text): an admission policy in `Warn` mode, a deprecated API.
- End-to-end run (`hack/e2e-k3d.sh`): the step `upgrade` (first in the
  default order) upgrades a release of the published chart
  `E2E_FROM_VERSION` (1.8.0) to the tree with `helm upgrade
  --reset-then-reuse-values`, with traffic, in CA and pinned mode, and
  checks no failed request, no new registration, the promotion and no
  unexpected Warning event (`E2E_OLD_AGENT=1` runs the released agent);
  new steps `ca`, `addserver` and `firststart` (an ordinary start and an
  object deleted and applied again at once: never critical, no Warning
  event). The e2e workflow gains the inputs `from_version`,
  `upgrade_modes`, `old_agent`, `registry_mirror` and `require_upgrade`.

### Removed

- **`scaling.mode: per-node`** (#28), deprecated in 1.8.0. It is reachable
  only through the controller configuration of an installation without the
  operator (the `Egress` API offers `fixed` and `daemonset`). A
  configuration that still says `per-node` is refused: `-check` fails, the
  controller does not start with it, and a running controller that meets
  it on reload keeps its previous configuration (`controller.config_error`
  says why). With it go the warning `scaling_mode_deprecated`, the
  `blocked_by` codes `nodes_unknown`, `nodes_stale`, `no_gain` and the
  issues `scaling_clamped`, `scaling_nodes_stale`. The `/status` fields
  `scaling.deprecated` and `scaling.clamped` stay and are always `""`.
  **How to move:** set `scaling.mode: daemonset` (one instance on every
  suitable node, a real DaemonSet derived from the StatefulSet template and
  run by the controller); `min` and `node_selector` keep their meaning,
  remove `max`. The switch happens without an interruption
  (`docs/reference.md`, "Switching modes").
- **The rollout scheme with `RollingUpdate` and `partition`** (#29), where
  Kubernetes rolled a StatefulSet out step by step while the controller
  only reported it. The controller-run rollout (`OnDelete`: canary,
  verification, promotion gate, the rest one by one) is the only scheme;
  the operator has always rendered `OnDelete`, so only a hand-written
  StatefulSet of an installation without the operator can have another
  strategy. The controller treats that as a configuration problem:
  `rollout.phase: blocked`, `rollout.blocked_by: update_strategy` and the
  warning `statefulset_update_strategy`; it does not follow `partition`,
  evicts nothing, and Kubernetes keeps updating such instances by itself.
  Gone: `rollout.mode` and `rollout.phase` `partition`;
  `scaling.actual.partition` stays in `/status` as information. `/check`
  keeps `version=` and `converged=1`. **How to move:** in the StatefulSet
  manifest set `updateStrategy: {type: OnDelete}` and remove
  `rollingUpdate`; release versions by changing the image in git and
  promoting the canary (`rollout.promote`,
  `/check?rollout=canary|done&release=…`) instead of `deploy-canary` /
  `deploy-all` with `partition`.

### Fixed

- **An object deleted and applied again at once** showed the previous
  object's state and went `critical`: for a few seconds `kubectl get
  egress` showed the deleted object's `ok 2/2` and `registerCommand` its
  key (the controller Service still reached the previous controller pods,
  which were terminating), the new controller polled the previous object's
  terminating instance pods as its own and then reported
  `NoHealthyTunnels` → `NoInstances` → `NoInstancesReachable`, and the
  operator raised a false `OwnedByOther` Warning for the deleted object's
  RoleBinding. Now the operator takes the state only from a controller that
  reports this object's UID (a controller older than 1.9.0 is taken at its
  word); the controller polls neither the instance pods of another object
  of that name nor, while it cannot tell them apart yet, any instance (for
  at most `poll.stale_after`); its replicas do not take another object's
  for peers in the leader election; and an object whose controlling owner
  is a deleted Egress of the same name is left to the garbage collector:
  `Reconciled` False with the new reason `WaitingForPrevious`, a Normal
  event, retried every 2 s (`OwnedByOther` after 2 min). The recreated
  object stays `unknown` until its own instances and the agent answer.
- **A refusing agent was read as unreachable now and then** (a Warning
  `AgentUnreachable` while an object waited for its registration): the
  agent refuses by closing the connection, and the controller recognised
  only some of the forms the client then reads. A broken pipe or a reset
  while writing, a reset during connect (Linux), and HTTP/2's "client conn
  could not be established" now count too; a connection never made (nothing
  listens), DNS, no route and timeouts stay unreachable. The reported
  cause changes only when two consecutive attempts agree.
- **A starting instance of a rollout read as broken or missing** for a few
  seconds (verdict `degraded`, a Warning `InstanceNotReady` or
  `InstancesMissing`): the report of a controller replica that had not
  evaluated since (the follower, or a controller just replaced by the
  upgrade) did not know the pod was part of a rollout. The report now
  derives it from the fresh pod lists in both modes; a pod recreated
  outside a rollout is still reported at once.
- **A new or recreated instance waited up to 30 s for its slot**: only the
  first poll cycle triggered a reconciliation of the slots. A poll cycle
  that brings an instance the last reconciliation did not see now
  reconciles at once.
- **`status.reason` (the REASON column) follows the headline in every
  state**, also when the operator keeps the last known state through a
  controller restart.
- An object waiting for its registration at an agent still got one
  instance-side `managed_waiting` notification after `managed.alert_after`.
  The leader now tells the waiting instances so (`PUT
  /v1/tunnels/{upstream}/awaiting`, additive; shown as
  `managed.awaiting_registration_until`), and they hold the notification.
  Instances of 1.8.0 notify as before.
- The controller's `/metrics` failed as a whole (a recovered panic) while a
  tunnel was absent on an instance.
- A tunnel whose slot the agent refuses because it does not know this
  cluster said "the agent does not know this cluster's key" even when the
  agents recognise the controller by its certificate's URI SAN or Common
  Name; the text now names the certificate identity.
- Operator: an Egress with the AppArmor annotation
  `container.apparmor.security.beta.kubernetes.io/*: unconfined` in
  `spec.copies.podAnnotations` was applied and then refused by the chart's
  admission policy. The operator now refuses it itself (`Reconciled=False`,
  `InvalidSpec`) unless `allowUnsafeSecurityContext` is on.
- A text relayed from another process (an instance's `/status`, the
  leader's `/v1/replica`) rendered as empty the part with a message code
  this binary does not have (a peer of another version during an upgrade);
  it now falls back to the text as received.
- **`bannin list` showed a wrong expiry**: it counted the startup grace from
  its own start, so within an hour of the end of a lease it showed "an hour
  after now". It shows the time the service removes the slot now
  (`-no-live` too), and so does the API's `expires_at`.
- **`bannin client remove -name NAME`** failed with "flag provided but not
  defined: -name"; it works now.
- **`bannin client add -update` with unchanged content** said the service
  applies the change; it now writes nothing and says nothing changed.
- **`bannin keygen` over ssh with `2>&1` could print the fingerprint before
  the explanation**; it is reliably the last line now, and stdout still
  holds it alone.
- Documentation: the quick start manifests name their namespace, next to
  the `-n` of the command, so a manifest applied without `-n` no longer
  lands in `default`; the agent is updated with `sh install.sh -S -v <new
  version>` (the signature checked) everywhere; `docs/operator.md` has a
  table of every event reason the operator writes, kept complete by a test.

## v1.8.0 — 2026-12-12

**Upgrading.** 1.8.0 is installed from scratch: there is no upgrade path
from 1.7 or from the 1.8.0 release candidates. Its API group
(`watari.ifzenelse.space`) and every name in the cluster differ from 1.7, so
it can run beside a 1.7 installation: install it under its own release name
and operator namespace, create the `Egress` objects anew, register them at
the agents, move the applications to the new proxy addresses, and only then
delete the old objects (with the old operator still running, so that their
slots are released) and the old release (`docs/operator.md`, "Upgrade"). A
release candidate of 1.8.0 has the same API group: delete its objects while
its operator runs, uninstall it and its CRD, then install 1.8.0. The agent on
the VPN servers is now `bannin` (it was `peers`) and is installed anew on
every server; it does not take over an installation of `peers` or of a
release candidate. The quick starts: `README.md`, "Quick start" (the
operator and the object), and `bannin/README.md`, "Quick start" (the agent);
the same path with the details in `docs/operator.md`, "Quick start". From
1.8.0 on a version is upgraded in place (`docs/operator.md`, "Upgrades and
version skew").

### Security

- **Parameters delivered to an instance can no longer replace the far-side
  DNS under the operator.** `PUT /v1/tunnels/{upstream}` on the instance's
  service port has no authentication (the NetworkPolicy closes it), and the
  instance used the DNS servers of the delivered parameters whenever
  `tunnels.dns` was not set — which the operator left unset unless
  `spec.tunnels.dns` was given. Now the operator always writes
  `tunnels.dns` for an object with managed servers: `spec.tunnels.dns`, or
  the built-in `1.1.1.1, 1.0.0.1` when it is empty. **Behaviour change:** an
  object with an empty `spec.tunnels.dns` used the DNS servers its agent
  reports; to keep them, write them into `spec.tunnels.dns` or set the new
  `spec.tunnels.dnsFromServer: true` (only with the NetworkPolicy in
  force). The instance's `/status` shows the DNS in use
  (`upstreams[].managed.server_dns`), and the controller delivers the
  parameters again when it differs from the agent's. Objects with key files
  only are unchanged.
- **The operator refuses unsafe security contexts of the instances.**
  `spec.copies.securityContext` and `podSecurityContext` are passed to the
  instance pods as written, so whoever could write an Egress could ask for a
  privileged pod. An object whose `spec.copies.securityContext` has
  `privileged: true`, `allowPrivilegeEscalation: true`, a non-empty
  `capabilities.add`, a `procMount` other than `Default`,
  `seccompProfile.type: Unconfined`, `appArmorProfile.type: Unconfined` or
  `windowsOptions.hostProcess: true`, or whose `podSecurityContext` has one
  of the last three, is not applied: `Reconciled=False`, reason
  `InvalidSpec`, the field named in the message, a Warning event. The
  cluster administrator can allow them with the operator option
  `-allow-unsafe-security-context` (`WATARI_ALLOW_UNSAFE_SECURITY_CONTEXT`,
  chart value `allowUnsafeSecurityContext`). The documentation says plainly
  that write access to Egress objects equals administering the namespace
  and recommends Pod Security Admission `restricted` there.
- **The admission policies constrain the controller's DaemonSet pod
  template** (`admissionPolicy.enabled`). A stolen controller token could
  create a privileged `hostNetwork` DaemonSet; its pod template is now held
  to the rules of the operator's pod templates (no host namespaces,
  `hostPath`, privileged or init containers, `automountServiceAccountToken:
  false`, no ServiceAccount of its own). Both policies also deny
  `allowPrivilegeEscalation: true`, anything in `capabilities.add`, a
  `procMount` other than `Default` and `Unconfined` seccomp/AppArmor
  profiles; with the policies on, an Egress asking for them is denied at
  apply time (`ApplyFailed`) even with `allowUnsafeSecurityContext`.
- **Web UI cookies behind a TLS gateway.** New setting
  `spec.ui.secureCookies` (`ui.secure_cookies`): `auto` (the default:
  `Secure` when a trusted proxy says the request is HTTPS), `always`,
  `never`. In `auto`, a login that arrives with `X-Forwarded-Proto: https`
  from an address outside `ui.trusted_proxies` is logged as a warning. The
  documentation requires `trustedProxies` whenever the UI is published
  through an Ingress or Gateway.
- **A web UI logout ends the session on every controller replica**, not only
  on the replica that served it (`POST /internal/revoke` on the UI port,
  signed with the session key). Not covered: a replica unreachable for three
  attempts (a warning in the log) or started after the logout.
- **Proxy limits against one client taking the whole instance**, opt-in
  (not set or `0`: as before): `spec.proxy.maxConnectionsPerClient`
  (`proxy.max_connections_per_client`; concurrent connections of one client
  address, IPv6 per /64; over it HTTP 503 or a SOCKS5 failure reply,
  `result="client_limit"` in `watari_proxy_connections_total`) and
  `spec.proxy.responseHeaderTimeout` (`proxy.response_header_timeout`; a
  plain HTTP request whose destination never answers ends with 504). SOCKS5
  clients refused over `max_connections` get a failure reply instead of a
  closed connection.
- **Build inputs pinned.** `deploy/Dockerfile` pins the Dockerfile frontend
  and the builder image by digest; `go.mod` has `toolchain go1.27.5`, so a
  build from source with an older Go 1.27.x switches to the release CI uses.
- **Threat model (documentation): the controller replicas do not
  authenticate each other.** `docs/operator.md` and `SECURITY.md` say what a
  pod with the controller's labels in the namespace of an Egress can do
  (pose as the leader, reach the service port of the instances: denial of
  service) and what it cannot.
- **Vulnerabilities are reported privately through GitHub** (the "Report a
  vulnerability" button on the repository's Security tab,
  `https://github.com/ifZenElse-team/watari/security/advisories/new`), for
  the operator, the chart and the agent alike; `SECURITY.md` says what to
  include and what to expect.

### Changed

- **The project is watari** (渡り, *crossing*), one repository with the
  agent inside, at `github.com/ifZenElse-team/watari`. The binary is
  `watari` (`/watari` in the image), the chart `charts/watari`, installed
  from `oci://ghcr.io/ifzenelse-team/charts/watari`; the image is
  `ghcr.io/ifzenelse-team/watari`; the Go module path is
  `github.com/ifZenElse-team/watari`. The chart in a checkout keeps the
  placeholder image `registry.example.com/watari` (installing from the tree
  needs `--set image.repository=…`). One version for everything: a `vX.Y.Z`
  tag publishes the image, the chart, the `watari` binary and the agent
  files, and a release build reports its tag (log, `-version`, `/status`,
  the build info metric; `deploy/Dockerfile` build argument `RELEASE`).
- **The API group is `watari.ifzenelse.space`.** The kind `Egress`, version
  `v1alpha1`, plural `egresses` and the short names are as before; the CRD
  is `egresses.watari.ifzenelse.space`, objects are written with
  `apiVersion: watari.ifzenelse.space/v1alpha1`, and everything derived
  from the group moved with it: the annotation
  `watari.ifzenelse.space/promote`, the finalizer
  `watari.ifzenelse.space/release-slots`, the labels
  `watari.ifzenelse.space/egress` and `/copies`, the DaemonSet annotations
  (`/owner`, `/source`, `/template-hash`, `/spec-hash`, `/excluded`), the
  `/key-fingerprint` annotation, the chart's RBAC rules and admission
  policies.
- **Every name in the cluster that carried the old product name is
  watari.** If you scripted against the 1.7 names:
  - labels: `app.kubernetes.io/name` `egress` → `watari`,
    `egress-controller` → `watari-controller`, `egress-operator` →
    `watari-operator`; `app.kubernetes.io/part-of: watari`;
    `app.kubernetes.io/managed-by: watari-operator`; the DaemonSet owner
    annotation `watari.ifzenelse.space/owner: watari-controller`;
  - environment variables `EGRESS_*` → `WATARI_*` (`WATARI_LANG`,
    `WATARI_INSTANCE`, `WATARI_NODE`, `WATARI_IMAGE`, `WATARI_LEASE`,
    `WATARI_CLUSTER_NAME` and the rest of the operator flags);
  - metrics `egress_*` → `watari_*` (`watari_controller_*`,
    `watari_operator_*`, `watari_upstream_*`, `watari_proxy_*`,
    `watari_config_*`, `watari_notify_*`, `watari_managed_*`, …), also in
    the chart's PrometheusRule;
  - paths `/etc/egress/…`, `/etc/egress-controller/…`, `/run/egress/…` →
    `/etc/watari/…`, `/etc/watari-controller/…`, `/run/watari/…` (default
    config files included);
  - the documented installation: release `watari` in namespace
    `watari-system`, the example object `watari` in namespace `watari`
    (proxy address `watari.watari.svc:8888`); the chart objects of the
    release `watari` are `watari-operator`, `watari-operator-controller`,
    `watari-operator-controller-nodes`, `watari-operator-lease` (another
    release: `<release>-watari-operator…`; `nameOverride` defaults to
    `watari`); the admission policy conditions `from-watari-controller`,
    `from-watari-operator`; the file-based installation (`deploy/k8s`) is
    namespace, StatefulSet and Service `watari`, `watari-headless`,
    `watari-config`, `watari-tunnels`, `watari-controller…`, and the
    controller defaults follow (`accounts.instance_prefix`,
    `scaling.statefulset`, `alert.prefix`, `alert.paths.egress_service`);
  - field managers `watari-operator`, `watari-controller`,
    `watari-replicas`; the instance container `watari`; the user agents
    `watari-controller/<version>` and `watari-probe/1`, the header
    `X-Watari-Controller`;
  - the web UI cookies `watari_ui_session`, `watari_ui_csrf`, `watari_lang`;
  - the Redis `key_prefix` default `watari:` and the alert and text header
    `watari`;
  - `watari controller keygen -name` defaults to `watari-controller`; the
    agent's entries in the Amnezia app are named `watari · {cluster} ·
    {instance}` by default (`peers.name_template`).
- **The controller's ServiceAccount and RoleBinding are `<object>-controller`**
  (were `egress-controller-<object>`), like the controller's Deployment,
  Service, PDB and NetworkPolicy. The node-reader ClusterRoleBinding lists
  `<namespace>/<object>-controller`. The chart's admission policies follow:
  the controller Deployment must run as `<Egress>-controller`, a controller
  RoleBinding is `*-controller`, and since that name alone is not
  distinctive the controller role carries a marker verb,
  `watari-controller` on `egresses`, that no API server acts on: the
  DaemonSet policy applies to a ServiceAccount named `*-controller` that
  holds the marker and may not delete namespaces. `deploy/k8s` has the
  marker too.
- **The Egress name must be a DNS-1035 label** (a new CRD rule next to the
  40-character one): lowercase letters, digits and `-`, starting with a
  letter and ending with a letter or digit. Kubernetes allows a custom
  resource named `a.b` or `1x`, but the Services and instances named after
  it cannot be created; such an object is refused when it is applied.
- **The agent is bannin** (番人, *watchman*; it was the separate project
  `peers`) and lives in `bannin/`: binary `bannin`, unit `bannin.service`,
  system user `bannin`, `/etc/bannin`, `/var/lib/bannin`, `BANNIN_LANG`,
  metric prefix `bannin_`; its `install.sh` downloads from the releases of
  the repository and verifies the release signature. Its own notes are in
  `bannin/CHANGELOG.md`.
- **Registration: the agent starts without any client, and the cluster is
  registered last.** Install the agent, print the server's entry for the
  object with `bannin egress`, create the Egress object, and only then
  register the cluster with `bannin client add` (or a join token). Until
  then the agent runs, reconciles, serves `/healthz` and refuses every API
  request, with a warning in its log and in `bannin check`. The object
  says what to run: `status.peers.registerCommand` holds the ready `bannin
  client add -name <cluster> -key <fingerprint> -cluster <cluster>
  -max-slots <n> -source <address>` (`<address>`, the address the server
  sees this cluster from, is for you to fill in), `status.peers.unregistered` lists the servers whose
  agent answers but does not let the cluster in yet, and `status.message`
  names the command while a server refuses. The `-max-slots` limit is
  `max(2 × count, count + eligible nodes)` (`2 × count` while the nodes are
  unknown), at least 4, rounded up to a multiple of 4, at most 250 — room
  for a doubling of the count and a mode switch without a trip to the
  server; it only goes up while the object lives, and a spec that shrank
  to a quarter or less brings it down.
- **The Egress object says why an agent refuses it**, instead of
  `NoHealthyTunnels`. Before the registration: `NotRegisteredAtAgent` (the
  agent does not know the controller's key), `AgentSourceNotAdmitted` (the
  cluster's address is not admitted), `AgentUnreachable`. An agent that
  lets the cluster in but refuses a slot has a cause per error code:
  `AgentSlotLimit` (`clients[].max_slots`), `AgentServerFull`
  (`peers.max_slots`), `AgentClusterNotAllowed` (the key is registered for
  other clusters), `AgentReadOnly`, `AgentAddressExhausted`,
  `AgentKeyInUse`, `AgentRequestInvalid` (versions differ),
  `AgentServerError`, `AgentBusy` (passing: a note) and `AgentRefused` (a
  code the controller does not know). Each has its text in English and
  Russian and, where one exists, the exact command for the VPN server
  (`bannin client add -update … -max-slots <n>` with the client's name,
  clusters and sources as the agent tells them). They are shown in the
  controller issues (degraded while other tunnels work, critical while
  none is healthy), the object's `status.message` and `Ready` reason, one
  Warning event per cause, the new `status.peers.refused[]`, the web UI and
  the planned changes (a scale-up instance the agent refuses is not
  "starting"). When the agent's list shows that the registration or the
  limits changed, refused slots are asked for again at once. When the
  client's limit or the room under the agent's `peers.max_slots` is lower
  than the object may need, `status.peers.limitWarnings[]`
  (`AgentSlotLimitLow`, `AgentServerSlotsLow`) says so before the limit is
  hit, with the command or the config key.
- **The default peers cluster is `<namespace>-<name>-<id>`**
  (`watari-watari-3fa9c1`), `<id>` being the first 6 hex characters of the
  UID of the `kube-system` namespace, so two Kubernetes clusters no longer
  ask one VPN server for the same cluster. With the new operator option
  `clusterName` (`-cluster-name`, `WATARI_CLUSTER_NAME`,
  `[a-z0-9-]{1,20}`) it is `<clusterName>-<namespace>-<name>`; without
  the identifier `<namespace>-<name>`; an explicit `spec.peers.cluster` is
  taken as is. A default longer than the 40 characters the agent allows is
  no longer shortened with a hash: the object is not applied
  (`Reconciled=False`, `InvalidSpec`, a message that asks for
  `spec.peers.cluster`). **A running object keeps its cluster**: any value
  in `status.peers.cluster` stays until the object is recreated, whatever
  the default gives later (the identifier becoming readable or not,
  `clusterName` set later); only an explicit `spec.peers.cluster` changes
  it (`docs/operator.md`, "Moving a running object to another cluster").
  RBAC: the operator may `get` the Namespace `kube-system` (by name only;
  with `watch.mode: own`/`list` through the ClusterRole that exists with
  `controllerNodeAccess: true`); without that permission it works without
  the identifier and says so once in its log.
- **A change of the Egress object reaches the controller within seconds**,
  not a minute or more later: the controller watches its own ConfigMap
  through the API (named by `WATARI_CONFIGMAP`) instead of waiting for the
  kubelet to refresh the mounted file; the file stays the start-up source
  and the fallback. RBAC: the chart's controller role gets `configmaps`
  list/watch in its namespace (`deploy/k8s` restricted to its ConfigMap's
  name). The instances have no API access: their settings still arrive with
  the kubelet's refresh (up to about 90 s); `docs/operator.md`, "How soon a
  change of the object applies", lists which change takes how long.
- **An edit of `spec.copies.count` (fixed mode) no longer waits for
  `copies.changeInterval`**: the interval damps changes nobody asked for
  (node count, capacity, the further steps of a scale-down), not a person's
  edit. Everything that makes a change unsafe still applies, and a
  controller that has just restarted keeps the interval.
- **The Egress status follows the controller within seconds while the
  egress is not at its target** (instances starting or not ready, a rollout
  step or planned change, a verdict other than `ok`, the controller
  restarting): the object is reconciled every 5 s instead of at the 15 s
  resync; a steady egress, or one that stays off target unchanged for 10
  minutes, keeps the 15 s resync.
- **Commands that change or delete Egress objects use the full resource
  name `egresses.watari.ifzenelse.space`**, since the short name `egress`
  may name the kind of another API group in the same cluster (another
  product, or a 1.7 installation beside 1.8.0). The promotion command the
  product prints (`status.rollout.hint`, conditions, events, the web UI) is
  `kubectl -n <ns> annotate egresses.watari.ifzenelse.space <name>
  watari.ifzenelse.space/promote=v<version> --overwrite`; the README, the
  docs, the chart README, NOTES.txt and the examples do the same.
- **Texts under the operator name the Egress object and its fields.** The
  rollout texts (awaiting promotion: "annotate the Egress object with
  watari.ifzenelse.space/promote=v… (or set spec.rollout.promote)"; who
  promoted; the gate, the canary rule, a stopped rollout; the web UI's
  "Target version") no longer speak of git, a CI job or `rollout.*` keys,
  and the capacity, scaling and mode texts name `spec.copies.count`,
  `spec.copies.min`, `spec.copies.mode` and the like. The operator tells
  the controller with the new config keys `scaling.setting_names: egress`
  and `rollout.promote_source`; a controller run from its own file keeps
  its texts. `/check?release=` says "the Egress object has version …".
- **READY in `kubectl get egress` is ready of requested** (`3/4` when four
  are requested and three nodes can take them; new
  `status.copies.requested`), and `status.message` names the requested
  number when it differs ("3 of 3 instances ready (4 requested)"). A
  control-plane node the pod template does not tolerate is "not for
  instances", never "under maintenance", and the capacity warning lists the
  nodes that do not count and why.
- **A configuration per operator version.** An upgrade no longer hands a
  new configuration to pods of the previous version (a restarted old
  container could not start on a file with keys it did not know). The
  ConfigMaps are named `<name>-config-<gen>` and
  `<name>-controller-config-<gen>` (`<gen>` from the operator's image and
  build version); pods keep the ConfigMap they were started with, the
  previous ones are listed in the annotation
  `watari.ifzenelse.space/previous-configs` and deleted once no pod reads
  them — **the chart grants the operator `delete` on `configmaps`** (own
  objects only). While instances of the previous version run (a canary
  awaiting promotion), a `spec` change of the instance configuration
  reaches only the instances already replaced; the `Reconciled` message
  says so. An operator upgrade changes the instance pod template, so
  instances pinned by `spec.image` also go through a gated rollout once.
  The running instance and controller skip configuration keys they do not
  know, with a warning (`config_unknown_keys` in `/status`); `-check`,
  `-check-config` and `controller -check` still refuse them.
  `docs/operator.md`, "Upgrades and version skew".
- **The proxy NetworkPolicy always admits the object's own namespace**:
  `spec.proxy.networkPolicy.from` adds to it instead of replacing it,
  unless the new `spec.proxy.networkPolicy.allowSameNamespace: false`.
- **The chart no longer creates an Egress object**: the `egress.*` values
  are gone (an object in the release that carries the CRD failed the first
  install and was deleted with the operator by `helm uninstall`); create
  the object with `kubectl` or GitOps.
- **`uiIngress` and `uiHTTPRoute` name the object and require TLS**: new
  required values `egressName` and `egressNamespace`; `uiIngress` also
  requires `host` and `tls`, `uiHTTPRoute` requires `parentRefs`.
- **Namespace owners can create Egress objects**: aggregated ClusterRoles
  `<base>-egress-edit` (to `admin` and `edit`) and `<base>-egress-view` (to
  `view`), behind `rbac.aggregate` (default `true`). Write access to
  `Egress` equals namespace admin, hence the roles that already have that
  power; set `rbac.aggregate: false` where namespace editors must not
  create objects.
- **RBAC of the operator**: no `update` on ConfigMaps, Services,
  StatefulSets, Deployments, PodDisruptionBudgets and NetworkPolicies
  (everything is server-side apply), `delete` on its own ConfigMaps (see
  above), `get` on the Namespace `kube-system` (the peers cluster
  identifier); the controller role gets `configmaps` list/watch and the
  marker verb `watari-controller` (above).
- **The values schema is strict where typos are likely** (`resources`,
  `tolerations`, `imagePullSecrets`, `uiIngress.tls`, `parentRefs`,
  `networkPolicy.metricsFrom`, `affinity`, `strategy`), and a value the
  chart does not know (`clusterWide`, `egress.*` included) fails the
  install. Upgrade with `--reset-then-reuse-values` (Helm ≥ 3.14) or your
  values file; `--reuse-values` is not supported.
- **Instance draining follows `spec.copies.terminationGracePeriodSeconds`**:
  `shutdown.timeout` is the grace period minus the 5 s `preStop` sleep and
  5 s to exit, at least 25 s (the default 35 s gives 25 s as before).
- **A first installation writes only the events that matter**: until an
  object has been ready once (new `status.firstReadyTime`), a `Ready`
  reason of an object coming up (`ControllerUnreachable`,
  `ControllerStarting`, `NoAnswerYet`, `AgentNotAskedYet`,
  `NoHealthyTunnels` before the first healthy tunnel, …) writes an event
  only if it lasts 3 minutes. The status and the conditions show every
  step.
- **A controller start is not a false `critical`.** A freshly started
  controller that has had no answer from any instance yet (the network has
  not admitted the new pod) says `unknown` with the issue `no_answer_yet`
  for at most `poll.stale_after` (15 s), repeating the poll after 1 s and
  2 s; a real total outage at start is reported that much later. The
  operator keeps the last known state of the object for up to a minute
  while the controller is unreachable or just started (`Progressing` is
  `Unknown` with `ControllerUnreachable` / `ControllerStarting`), and the
  rollout phase reads `unknown` rather than `off` while the controller has
  not evaluated yet.
- The controller replicas must run on different nodes (a topology spread
  constraint next to the preferred anti-affinity).
- Agent, **behaviour change:** a cluster belongs to one client; a config
  that lists the same cluster under two `clients[]` entries does not start
  (and is not applied on reload).
- Agent: `tls.mode` is required (`pinned`, `ca` or `mixed`; a config
  without it no longer means `ca`). `bannin keygen` of the agent pair, run
  as root, makes the key `root:bannin 0640`; `bannin check` names a file
  the service cannot read and the command that fixes it.

### Added

- **Several Kubernetes clusters on one VPN server, several objects in one
  cluster.** The operator option `clusterName`, a slot limit per client at
  the agent (`clients[].max_slots`), `bannin delete -cluster NAME -yes` and
  `bannin list -cluster NAME`. README ("Several exit points") and
  `docs/operator.md` describe one operator with many `Egress` objects: what
  each gets, peers cluster names, the conflict rule, the labels that select
  the pods of one or all objects, publishing the web UI of more than one.
- **`bannin client add`** registers a cluster with one command on the VPN
  server (`-name`, `-key`, `-cluster`, `-source`, `-max-slots`,
  `-update`): it validates the whole agent config and writes
  `/etc/bannin/clients.d/<name>.yaml`, which the service applies by itself
  (config key `include`). `bannin client list`, `bannin client remove NAME
  [-delete-slots -yes]`.
- **`bannin egress`** prints the server as an entry of `spec.servers`
  (`name`, `endpoint`, `serverPublicKey`, `agent.url`, `agent.pins`), ready
  to paste into the object; `-json` too.
- **A cluster can register itself with a one-time join token**, like a CI
  runner: `bannin token create -cluster C -source CIDR [-max-slots N] [-ttl
  1h]` at the agent, `spec.servers[].agent.joinTokenSecretRef` in the object
  (the Secret is mounted into the controller pod; no new permissions). The
  controller presents the token once when the agent does not know its key;
  `status.servers[].agentJoin` / `agentJoinMessage`, events `AgentJoined`
  and `AgentJoinFailed`, the issue `agent_join_failed`. See
  `bannin/README.md`, "Registering a cluster with a join token".
- **The quick starts are one numbered path each** (README,
  `docs/operator.md`, `bannin/README.md`) with their assumptions (Kubernetes
  ≥ 1.30, a CNI that enforces NetworkPolicy, one node per instance): the
  agent is installed after verifying `install.sh` against the signed
  `SHA256SUMS`, its config written with two `sed` lines, the object built
  from `bannin egress`, the cluster registered last. New sections in
  `docs/operator.md`: who may create and change Egress objects, names and
  several releases, verifying signatures and an air-gapped install,
  upgrade, uninstall (what to do when a finalizer hangs), GitOps (Flux,
  Argo CD), scrape configuration and alerts, the web UI walk-through, how
  soon a change applies, what an instance restart does to long
  connections; `bannin/README.md`, "Removing the agent".
- **Metrics on a separate read-only port**: `spec.metrics` (`enabled`,
  `from`, `podAnnotations`) — port 9091 on the instance and controller pods
  that answers only `GET /metrics`, opened in both NetworkPolicies, with the
  `prometheus.io/*` annotations. Off by default.
- **TLS to the Redis of the notification queue**:
  `spec.notifications.queue.redis.tls` (`caSecretRef`, `serverName`,
  `insecureSkipVerify`; the block present means TLS on), config
  `notify.queue.redis.tls`.
- **A change of the number of instances that waits is visible**, with the
  reason and the time: `status.copies.pending` (`from`, `to`, `blockedBy`,
  `notBefore`, `message`), `status.message`, the `Progressing` reason
  `ScalingPostponed` and one event of that name per postponed change,
  `scaling.plan.waiting` / `not_before` and `planned.waiting[]` in the
  controller's `/status`, the text view and the web UI.
- **An unreachable agent: the retries are visible**: an `INFO` line per
  further failed attempt and `bannin agent reachable again` with how long
  it was down; `upstreams[].agent.unreachable_since`, `attempts`,
  `next_try_at` in `/status`; the next attempt in the `agent_unreachable`
  text and the web UI.
- The condition `CapacityLimited` (`ScalingCapacity` / `CapacityFits`) and
  an event when more instances are requested than the nodes can take.
- **An operator replica that is not ready says why**: `/readyz` answers 503
  until every watch scope has been listed (the CRD missing included, so
  `helm install --wait` shows it), with each scope that has not and its
  last error; the log has one line per scope and change of the error.
- Chart: works as a subchart (`global.imageRegistry`,
  `global.imagePullSecrets`); new values `nameOverride`,
  `fullnameOverride`, `commonLabels`, `serviceAccount.*`, `extraArgs`,
  `extraEnv`, `topologySpreadConstraints`, `strategy`,
  `podSecurityContext`, `securityContext`, `pdb.enabled`,
  `service.annotations`, `terminationGracePeriodSeconds`,
  `metrics.serviceMonitor.*`, `metrics.podMonitor.*`,
  `metrics.prometheusRule.*` (alerts `WatariEgressVerdict`,
  `WatariRolloutWaitingPromotion`, `WatariOperatorNoLeader`); a chart
  README, icon and Artifact Hub metadata; the release workflow tests the
  archive it publishes.
- Controller `/status`: `upstreams[].agent.slot_refusals[]`,
  `upstreams[].agent.limits`, `tunnels[].account.refused`. Agent API
  (OpenAPI 1.3, fields only added): `GET /v1/peers` answers `limits` (the
  caller's client, clusters, sources and slot limits); a `slot_limit` error
  carries `error.limit`.
- `install.sh -p` (or `BANNIN_ALLOW_PRERELEASE=1`) installs a release
  candidate of the agent; without it a pre-release version is refused.
- End-to-end run (`hack/e2e-k3d.sh`): the steps `limits` (a client at its
  slot limit, the printed command fixes it), quick deletion of an object
  the agent never let in, a refused Egress name; a failed run keeps its
  evidence in `diag/` (the e2e workflow uploads it).

### Removed

- **Everything that existed only for versions before 1.8.0**, since 1.8.0
  is installed from scratch:
  - chart: the values `clusterWide` and `egress.*` (the schema rejects them
    like any unknown key) and the filling of values under `helm upgrade
    --reuse-values`;
  - operator: the adoption of a file-based installation (objects of a
    derived name without an owner are left alone with `OwnedByOther`; the
    event `AdoptedObject` is gone);
  - controller: the support of the bannin agent v0.1.0 (no
    `lease_ttl_seconds`, no `?live=0`);
  - bannin: `install.sh` no longer moves an installation of the agent's
    previous name `peers`;
  - end-to-end run: the steps `migrate` and `layout` with `E2E_OLD_REF` and
    `E2E_NETRC`;
  - documentation: moving to the operator's own namespace, migrating from a
    file-based installation, the history of earlier versions in "Upgrades
    and version skew".

  The plain manifests in `deploy/k8s` stay: they are the installation
  without the operator. Still deprecated and kept: `scaling.mode: per-node`
  and the `partition` rollout scheme of a file-based installation.
- CI: the `deploy` and `promote` jobs — no job touches a cluster.

### Fixed

- **Deleting an object that holds no slots no longer waits for
  `spec.deletion.timeout`.** An object its agent never let in took the full
  5 minutes. On deletion the controller asks every agent at once and
  registers nothing; an agent is done when its slots are released, when it
  refuses the controller's key, or when it does not answer and the cluster
  has never had a slot there (the new `status.peers.slotsHeldAt` remembers
  where slots were seen). The `SlotsReleaseTimeout` event and the
  controller's text name the servers, the slots and the command that
  removes them (`runuser -u bannin -- bannin delete -cluster <cluster>
  -yes`).
- **The operator could give a peers cluster to a second object right after
  its start** (the conflict check read the list before every watched
  namespace was listed), and that object's controller deleted the holder's
  slots as orphans. Objects with managed servers are now reconciled only
  after every watched namespace has been listed by the current leader.
- **Operator leader election**: a leader whose API requests hung kept
  leading about 16 s too long; a lease lost and acquired again could run
  two copies of the leader's work; a clock skew above 15 s took a live
  lease away; on a stop the lease was released before the work finished.
- **The controller could hang for good** (a lock order deadlock between a
  report and a scaling evaluation): the poll loop, `/status` and `/healthz`
  stopped answering until the pod was restarted.
- **The instances' PodDisruptionBudget dropped to `minAvailable: 1` in
  daemonset mode** whenever the controller was unreachable or had just
  started; the last number the controller told is kept.
- **A Kubernetes API refusal is no longer hidden by a passing error of
  another list**: a 403 on pods while the StatefulSet watch reconnected did
  not block the plan, and a scale-down could proceed on data the controller
  was no longer allowed to refresh.
- **Kubernetes API data counted as fresh for as long as a watch looked
  open**, whatever `scaling.kubernetes.stale_after` said; it is now fresh
  only if confirmed within `stale_after`, and a watch is reopened every
  `stale_after/2`. A Kubernetes API client that could not be created at
  start is retried instead of leaving scaling off.
- **Rollouts**: a recreated instance pod of the released version (deleted
  by hand, a drain) looked like a rollout; a controller restart in the
  middle of a rollout could show it as `stopped`.
- **A switch from fixed to daemonset briefly showed `degraded`.**
- **A replaced file is noticed whatever the file system clock says** (the
  agent, the agent client, the controller and the operator compared size
  and modification time only): the identity of the file and, up to 1 MiB,
  a SHA-256 of the content are compared too.
- **bannin: a controller key rotation no longer fails a request** (a
  handshake in flight while the new fingerprint was added was refused with
  `tls: bad certificate`).
- **bannin**: the summary of refused connections names its period and
  leaves out addresses admitted meanwhile; a bracketed IPv6
  `server.endpoint` without a port was handed out as `[[…]]:port`.
- **Notifications**: health changes while Telegram was switched off were
  dropped, so the state after switching on was wrong; a failed "N events
  skipped" note was retried every 2 s for ever; a changed `notify.queue`
  was ignored silently until a restart (now a warning and
  `notify.restart_needed` in `/status`).
- **Proxy**: one address that does not answer used up the whole
  `proxy.connect_timeout` of a name with several addresses (now split
  between them); `proxy.idle_timeout` of keep-alive HTTP connections did
  not follow a reload.
- **A reload that removed the `ui` block while a web UI request was being
  served crashed the handler.**
- **`watari -check` failed on every configuration with a managed
  upstream.**
- **A raw Go value in a text for people** (a nested message rebuilt from
  its code a second time, as on a follower).
- **"Planned changes → Recent" came out empty after a completed change** on
  a follower, and a new instance already ready when first seen completed
  the scale-up without its line.
- Operator: while the controller is silent `status.peers` keeps `servers`,
  `serversReachable` and `clientKeyFingerprint`; a deleted generated
  Secret (`<name>-peers-client`, the web UI session key) is created again
  within a minute; events about a status change are written after the
  status is stored (a 409 no longer repeats them).
- Chart: the node-reader ClusterRoleBinding no longer sets `subjects` (the
  list belongs to the operator), so `helm upgrade` with server-side apply
  needs no `--force-conflicts`.
- Web UI: the dashboard reconnects to the WebSocket by itself after a
  controller restart, a network change or sleep.
- Examples: `examples/full.yaml` was rejected by the CRD (a test now checks
  every example against the generated schema); `examples/minimal.yaml`
  asks for one instance and no longer sets `from`.

## v1.7.0 — 2026-12-10

The notes of v1.7.0-rc.1 and v1.7.0-rc.2 together (v1.7.0 is the commit of rc.2).

### Changed

- **Operator layout as in CloudNativePG**: the operator lives in its own
  namespace (`helm install … -n egress-system --create-namespace`) and
  manages Egress objects in any namespace; everything an object needs is
  created in the object's namespace. Chart value `watch.mode`: `all` (the
  default), `own` (only the release namespace; Roles only), `list`
  (`watch.namespaces`; a Role and RoleBinding in each). **Breaking:**
  `clusterWide` is removed — setting it fails the install with a message;
  moving an installation where the operator lives next to its object:
  `docs/operator.md`, "Moving to the operator's own namespace" (no instance
  recreation, no egress interruption; verified end to end, with rollback).
- Every Egress gets its own controller ServiceAccount and RoleBinding
  `egress-controller-<name>` (owned by it) instead of the chart's shared
  ServiceAccount; the operator may bind only the controller role (`bind` with
  `resourceNames`) and can never change or delete RoleBindings. The
  node-reader ClusterRoleBinding lists exactly the controllers of the
  existing objects: the operator adds and removes entries (no per-object
  cluster-wide objects, no clashes between same-named objects in different
  namespaces). Operator RBAC trimmed (`egresses` without `update`,
  `egresses/status` only `update`).
- Deletion: when the controller's Deployment is already gone or being deleted
  (namespace deletion, foreground cascade), the finalizer waits 30 s instead
  of `deletion.timeout` (event `SlotsReleaseAbandoned`).
- Controller NetworkPolicy: the service port admits the operator pods of the
  operator namespace (`namespaceSelector` + `podSelector`), not the whole
  namespace; view the controller page with `kubectl port-forward`.
- `admissionPolicy.enabled` also restricts the operator (ValidatingAdmissionPolicies):
  only objects with its label and an Egress owner, not in
  `admissionPolicy.deniedNamespaces`, optionally only in namespaces with
  `admissionPolicy.namespaceLabel`; no host access, privileged or init
  containers in pod templates; the controller as its own ServiceAccount;
  Secrets of the tls/Opaque types; RoleBindings to the controller role only.
- Operator flags: `-watch-namespace` takes a comma-separated list;
  `-controller-role` and `-controller-role-kind` replace
  `-controller-service-account` and `-controller-cluster-role`.
- Code comments, test names and messages are in English; the documentation
  is in English with Russian versions (`README.ru.md`, `docs/*.ru.md`).
- **Upgrade note:** the default language is now English. To keep Russian
  output, set `language: ru` in the instance and controller configs
  (file-based installation), or `spec.language: ru` in the `Egress` object /
  chart value `lang: ru` (operator).

### Added

- `spec.peers.cluster` is optional: by default `<namespace>-<name>` (within
  the agent format, shortened with a hash when too long); `spec.peers` may be
  omitted. A second Egress with the same cluster at a common agent (address
  or server key) is not applied (`Reconciled=False`, reason
  `PeersClusterConflict`, an event), the object that already holds the
  cluster is not affected; a blocked object releases nothing on deletion.
  `status.peers.cluster` is the cluster the controller was given.
- Chart: `egress.namespace` for the Egress object (and the UI Ingress/HTTPRoute)
  created from values.
- End-to-end run: the default layout, several objects in one and in different
  namespaces, a peers cluster conflict, `auth can-i` and admission checks,
  namespace deletion, `own` and `list` modes, the layout move from
  1.7.0-rc.1 and back.
- **License: MIT** (`LICENSE`; also in the image as `/licenses/LICENSE`, next to
  the third-party licenses; chart annotation `artifacthub.io/license: MIT`).
- **Two languages for everything people read**: English (the default) and
  Russian by setting. `/status`, `/check` and `/v1/*` texts, the web UI,
  Telegram notifications and the controller alert, command output and
  help, configuration errors, Kubernetes conditions, events and
  `status.message` come from a message catalog (`internal/i18n`, replaces
  `internal/msg`). Machine values (verdicts, issue `kind` codes,
  `blocked_by`, states, phases, condition and event reasons, JSON field
  names, metrics, config keys) are unchanged. Logs and metric descriptions
  are English.
- Language settings: `language` in the instance config and
  `notify.telegram.language`; `language` and `alert.language` in the
  controller config; `-lang en|ru` on every command and the `EGRESS_LANG`
  variable; one-off commands also follow the locale. `Egress` object:
  `spec.language` and `spec.notifications.language`; chart value `lang` is
  the operator's language and the default for objects without
  `spec.language`. HTTP: `?lang=` and `Accept-Language`, responses carry
  `Content-Language` and `Vary: Accept-Language`; the web UI has a language
  switch (cookie `egress_lang`).
- `/status` (additive): texts relayed between processes also come as
  `*_code` + `*_params` (for example `upstreams[].problem_code`,
  `upstreams[].problem_params`, `reload.last_error_code`), so the controller
  and the follower controller replica show them in their own language.
  Older versions without these fields keep working: the text is shown as
  received.

## v1.6.0 — 2026-12-10

### Added

- **Kubernetes operator** (`watari operator`) and the `Egress` type
  (`watari.ifzenelse.space/v1alpha1`): Helm chart `charts/watari`, CRD from Go
  types, instance and controller objects built from `spec`, `status` with
  conditions, a finalizer that releases slots on VPN servers, adoption of
  objects of a previous installation without recreation, leader election
  through a Lease.
- Controller: `accounts.decommission` (release all slots of its own
  cluster), `rollout.promote_hint`, the instance DaemonSet inherits the
  StatefulSet's owners; a message catalog for two languages (`internal/msg`).
- End-to-end run `hack/e2e-k3d.sh` with a real AmneziaWG server and a peers
  agent.

## v1.5.0

- Rollouts are run by the controller: canary, verification, manual
  promotion (`rollout.promote`), then the rest one by one; `daemonset` mode
  on a real DaemonSet; switching fixed ↔ daemonset without downtime.

## v1.4.0

- Planned operations (scaling down and up, rollout, nodes under
  maintenance) do not spoil the verdict within their time limits.

## v1.3.0

- Web UI: the "Instances and nodes" section, a consistent answer from the
  two controller replicas; communication with bannin agents without a
  certificate authority (pinned key fingerprints).

## v1.2.0

- Scaling (`scaling`: fixed and per-node); the controller web UI (read-only,
  live updates).

## v1.1.1, v1.1.2

- Fixes to managed connections and obfuscation parameters.

## v1.1.0

- Managed connections: the tunnel key is born in the instance, and the
  controller creates the slot on the VPN server through the bannin agent.

## v1.0.0

- Proxy instances (HTTP, SOCKS5) with in-process AmneziaWG tunnels, health
  probes, failover, exit detection, notifications; the status controller
  (`/status`, `/check`, alert).
