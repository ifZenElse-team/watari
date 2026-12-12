# Changelog

## Unreleased

### Changed

- **The Egress name must be a DNS-1035 label** (a new CRD rule next to the
  40-character one): lowercase letters, digits and `-`, starting with a
  letter and ending with a letter or digit. Kubernetes allows a custom
  resource named `a.b` or `1x`, but the Services and instances named after
  it cannot be created; such an object is now refused when it is applied.

## v1.8.0-rc.17 — 2026-12-12

### Changed

- **A running object keeps its peers cluster, whatever the default formula
  gives now.** The operator held a default once given only in the forms
  the current formula produces (`<base>`, `<base>-<id>`): an object upgraded
  in place from a release candidate with another form (`watari-3fa9c1` →
  `watari-watari-3fa9c1`) had its cluster moved under a working controller.
  Its slots stayed at the agent under the old name, no new slot could be had
  under the new one (the agent client was registered for the old name), and
  deletion released only the new name, leaving the old slots behind. Now any
  value in `status.peers.cluster` stays until the object is recreated; only
  an explicit `spec.peers.cluster` changes it (removing it again keeps the
  value it gave). Setting the operator's `clusterName` on a running
  installation therefore applies to new objects only; to move a running
  object, set its `spec.peers.cluster` (docs/operator.md, "Moving a running
  object to another cluster").
- **An agent that refuses a slot is no longer invisible.** The controller
  knew three connection-level causes (`NotRegisteredAtAgent`,
  `AgentSourceNotAdmitted`, `AgentUnreachable`); an agent that let the
  cluster in but refused a slot was a note (`account_error`) only, and the
  object said `VERDICT ok`, `Ready=AllHealthy`, "1 of 2 instances ready".
  Now every error code the agent may answer to a slot request has a cause of
  its own: `agent_slot_limit` (the slot limit of this cluster's client,
  `clients[].max_slots`), `agent_server_full` (the agent's limit for all
  clients, `peers.max_slots`), `agent_cluster_not_allowed`
  (`forbidden_cluster`: the key is registered for other clusters),
  `agent_read_only`, `agent_address_exhausted`, `agent_key_in_use`,
  `agent_request_invalid` (the agent rejects the request itself: versions
  differ), `agent_server_error`, `agent_busy` (passing: a note) and
  `agent_refused` (a code this controller does not know). Each has its own
  text in English and Russian saying what is wrong and, where one exists,
  the exact command for the VPN server — `bannin client add -update -name
  <client> -key … -cluster … -max-slots <n> [-source …]` with the client's
  name, clusters and sources as the agent tells them, for the first and the
  third; the config key for the agent's limit; step 6 of the agent's quick
  start for read-only. It is shown where the connection-level causes are:
  the controller issue (degraded while other tunnels work, critical and the
  verdict's reason while none is healthy), the object's `status.message`
  and `Ready` reason (`AgentSlotLimit`, `AgentClusterNotAllowed`, …), one
  Warning event per reason, the web UI (the agent card) and the planned
  change: a scale-up instance the agent refuses is not "starting" — its
  phase says the agent refuses its slot and why, and the start grace no
  longer covers it. A follower controller replica shows the leader's
  refusals. When the agent's list shows that the registration or the limits
  changed (`-update`, `peers.max_slots`, `read_only`, a freed slot), the
  refused slots are asked for again at once instead of after their backoff.
- **The slot limit in `registerCommand` is practical.** `-max-slots` was the
  instance count (1 for `count: 1`): the eligible nodes were counted only in
  per-node and daemonset modes, never in fixed mode, so every scale-up hit
  the limit. It is now `max(2 × count, count + eligible nodes)` (`2 × count`
  while the nodes are unknown), at least 4, rounded up to a multiple of 4,
  at most 250 — room for a doubling of the count and for a mode switch
  without a trip to the server, while still stopping one cluster from
  taking a shared server. The value only goes up while the object lives
  (the controller holds it, the operator keeps it in the status across
  controller restarts): nodes leaving or a passing scale-down do not change
  the command; a spec that shrank to a quarter or less brings it down.
  When the controller sees at the agent (its new `limits`) that the
  client's limit is lower than that, or that the room under the agent's
  `peers.max_slots` is too small, the object says so before the limit is
  hit: `status.peers.limitWarnings[]` (`AgentSlotLimitLow`,
  `AgentServerSlotsLow`) with the numbers and the `-update` command or the
  config key, one Warning event, a note in the controller's `issues[]`
  (`agent_slot_limit_low`, `agent_server_slots_low`) and the web UI. The
  operator documentation explains how the number is derived, when to raise
  it and the per-client against the agent-wide limit.

### Added

- `status.peers.refused[]` of the Egress object (`server`, `reason`, `code`,
  `instances`, `message`): the servers whose agent lets the cluster in but
  refuses slots, next to `status.peers.unregistered`.
- Controller `/status`: `upstreams[].agent.slot_refusals[]` (`kind`, `code`,
  `instances`, `text`), `upstreams[].agent.limits` (the registration and the
  slot limits with their use, as the agent tells them),
  `tunnels[].account.refused`; `/v1/replica` relays the agent's code of a
  slot error (`agent_code`, `agent_limit`).
- Agent API (OpenAPI 1.3, fields only added): `GET /v1/peers` answers
  `limits` — the caller's client name, clusters, own sources,
  `max_slots`/`slots` and `server_max_slots`/`server_slots`; a `slot_limit`
  error carries `error.limit` (`scope` client or server, `max`, `used`).
- e2e step `limits`: a client registered with `-max-slots` equal to the
  count, the count raised: `AgentSlotLimit` within 60 s with the command;
  the command run at the agent: ready.

### Fixed

- **Agent quick start, step 1** (`bannin/README.md`): the `-p` a release
  candidate needs is a comment line in the command block, not only a remark
  in brackets next to it, and the block removes the three downloaded files
  (`install.sh`, `SHA256SUMS`, `SHA256SUMS.sigstore.json`) after the
  installation.

## v1.8.0-rc.16 — 2026-12-12

### Changed

- **The default peers cluster is always `<namespace>-<name>-<id>`.** An
  object whose namespace had its own name got the name alone (`watari/watari`
  → `watari-3fa9c1`, while `watari/second` → `watari-second-3fa9c1`): one
  form for some objects, another for the rest, and a cluster that did not
  say which object it belonged to. Now every object gets
  `<namespace>-<name>-<id>` (`watari-watari-3fa9c1`); with the operator
  option `clusterName` `<clusterName>-<namespace>-<name>`, without the
  identifier `<namespace>-<name>`; an explicit `spec.peers.cluster` is taken
  as is. A default longer than the 40 characters the agent allows is no
  longer shortened with a hash (a name that is not the object's own): the
  object is not applied, `Reconciled=False` with the reason `InvalidSpec`
  and a message that names the value and asks for `spec.peers.cluster`.
- **The controller's ServiceAccount and RoleBinding are `<object>-controller`.**
  They were `watari-controller-<object>` while every other derived name is
  `<object>-…` (the controller's Deployment, Service, PDB and NetworkPolicy
  are `<object>-controller`; different kinds share a name without a clash).
  The node-reader ClusterRoleBinding lists `<namespace>/<object>-controller`.
  The chart's admission policies follow: the controller Deployment must run
  as `<Egress>-controller`, a controller RoleBinding is `*-controller`. As
  the name alone is no longer distinctive (other software has `*-controller`
  accounts), the controller role carries a marker verb, `watari-controller`
  on `egresses`, that no API server acts on: the DaemonSet policy applies to
  a ServiceAccount named `*-controller` that holds the marker and may not
  delete namespaces (administrators with every verb are not mistaken for a
  controller). `deploy/k8s` has the marker too.
- **Commands that change or delete Egress objects use the full resource
  name `egresses.watari.ifzenelse.space`.** The short name `egress` may
  name the kind of another API group installed in the same cluster (another
  product, an installation with an earlier group): a `kubectl delete egress
  --all -A` could hit those objects. The promote command the product prints
  (`status.rollout.hint`, conditions, events, the web UI) is now `kubectl -n
  <ns> annotate egresses.watari.ifzenelse.space <name> …` (built from
  `internal/apigroup`), and so are the annotate, patch and delete commands
  in the README, the docs, the chart README, NOTES.txt and the examples;
  read-only examples keep `egress`, with a note at its first use.
- **The registration command carries a slot limit.** `status.peers.registerCommand`
  (and the controller's `accounts.register_command` and refusal texts)
  registered the client without `-max-slots`, while the agent warns about
  clients without a limit when several share a server. The command now
  ends with `-max-slots <n>`, computed by the controller for the object
  (`accounts.register_slots`): `copies.count` plus the eligible nodes —
  the most slots it can hold at one agent, both sets existing while the
  mode is switched; a rollout needs no extra slot; count alone while the
  nodes cannot be read; at most 250. A client registered by the documented
  command therefore has its own limit. The docs say how the number is
  derived and to run the new command with `-update` after raising
  `copies.count` or adding nodes.

### Added

- **Documentation: several exit points.** README (section "Several exit
  points") and `docs/operator.md` describe one operator with many `Egress`
  objects in one or several namespaces: what each object gets (its own
  controller, instances, proxy address `http://<object>.<namespace>.svc:8888`,
  key, registration at each agent, web UI), a two-object example, peers
  cluster names, several objects on one VPN server, the conflict rule,
  `kubectl get egress -A` and the labels that select the pods of one or of
  all objects, and how to publish the web UI of more than one object (the
  chart's `uiIngress`/`uiHTTPRoute` serve one object: an Ingress by hand for
  the others).
- **Documentation: coming from an installation with another API group.**
  `docs/operator.md`, "Upgrade": nothing is upgraded in place; the new
  version is installed beside the old one (its own release and operator
  namespace), the objects are created and registered anew, applications
  move to the new proxy addresses, and only then are the old objects (with
  the old operator running) and the old release removed.

### Fixed

- **Deleting an object that holds no slots no longer waits for
  `spec.deletion.timeout`.** Three objects that their agent never let in
  (`AgentSourceNotAdmitted`, no slot ever created) took the full 5 minutes
  each: the operator waited for the controller to release slots that did
  not exist. On deletion the controller now asks every agent at once
  (whatever backoff earlier failures left) and registers nothing, a join
  with a token included; an agent is done when its slots are released,
  when it refuses the controller's key (the key is not a client there, so
  it owns nothing there), or when it does not answer or refuses the address
  and the cluster has never had a slot there. Where slots were seen is kept
  in the new `status.peers.slotsHeldAt` (and passed to the controller as
  `accounts.servers[].held` on deletion), so a restarted controller still
  knows which agents to wait for. Waiting for such an agent ends at the
  timeout as before; the `SlotsReleaseTimeout` event and the controller's
  text now name the servers, the slots and the command that removes them
  (`runuser -u bannin -- bannin delete -cluster <cluster> -yes`).
  `hack/e2e-k3d.sh` deletes an object the agent never let in within 30 s.
- **bannin README: updating vs installing again.** The README described an
  in-place update (`install.sh -v <new version> -u …`, "to go back, run
  install.sh with the previous version") while release candidates are not
  upgraded. The rule is stated once: from 1.8.0 an agent is updated in place
  by `install.sh -v <new version>` (config, keys, state and slots kept); a
  release candidate of 1.8.0 is removed and installed anew. "Removing the
  agent" separates removing for good (the firewall rule too) from removing
  to install again (keep the firewall rule, a unit drop-in and cosign).
- **bannin quick start verifies `install.sh`.** It ran the downloaded script
  unchecked while the installation details said to verify it first. The
  quick start now downloads `SHA256SUMS` and its signature, verifies the
  signature with cosign and `install.sh` against `SHA256SUMS`, runs it with
  `-S`, and says what `-S` covers (the release files, not the running
  script) and what is checked without cosign.
- **The Flux example works with a Helm chart in OCI.** The `OCIRepository`
  had no `layerSelector` (`application/vnd.cncf.helm.chart.content.v1.tar+gzip`,
  `operation: copy`), which a HelmRelease `chartRef` needs for a Helm chart;
  it followed `semver: "1.8.x"` (every new chart starts a rollout of every
  egress: now an exact `tag`); it set `clusterName: prod`, which the docs
  call not required (removed, with when to set it). The docs now say that
  Flux `verify` covers the chart only and the image is pinned by
  `image.digest` after `cosign verify` by hand.

## v1.8.0-rc.15 — 2026-12-12

### Fixed

- **bannin: a controller key rotation no longer fails a request.** The agent
  judged a client certificate by the `clients` of the moment the
  connection's ClientHello arrived. A handshake in flight while the new
  fingerprint was added ("add the new fingerprint → switch the key") could
  reach the agent before the reload and carry the new key after the
  controller had switched: it was refused with `tls: bad certificate` (seen
  once in the release run of v1.8.0-rc.14). The certificate is now judged by
  the config of the moment it arrives, so a fingerprint added before the
  client sends its key is accepted and one removed before is refused. Tests
  no longer rely on the file system clock to notice a replaced key pair;
  `hack/e2e-k3d.sh` starts its 20 s bound on a count edit only once the
  StatefulSet has settled.
- **A replaced file is noticed whatever the file system clock says.** The
  agent (config and included files, certificate pair, client CA, join
  tokens), the agent client (key pair, CA, pins file), the controller
  (agent fingerprint file, own key pair, CA, API server CA) and the
  operator's API client (CA) noticed a changed file by its size and
  modification time only: a file of the same size written within one tick
  of that clock (a few milliseconds on Linux) — a new key pair, a pins file
  with another fingerprint — went unnoticed until it changed again. The
  check now also compares the identity of the file (device and inode: a
  rename into place) and, for files up to 1 MiB, a SHA-256 of the content (a
  file rewritten in place); an unchanged file still causes no reload.
- **A Kubernetes API refusal is no longer hidden by a passing error of
  another list.** The controller took the API error of a plan from the
  first list with an error (StatefulSet, then pods, then nodes). While the
  StatefulSet watch was reconnecting, a 403 on pods was not looked at: the
  plan was not blocked, no `scaling_forbidden` issue was raised, and a
  scale-down could be carried out on pod data the controller was no longer
  allowed to refresh. A refusal of any list now wins: the plan is blocked by
  `forbidden` in the same evaluation.

## v1.8.0-rc.14 — 2026-12-12

### Changed

- **An edit of `spec.copies.count` (fixed mode) no longer waits for
  `copies.changeInterval`.** On a cluster, count 3 → 2 and 50 s later 2 → 3
  waited 70 s for the interval. The interval damps changes nobody asked
  for one by one — the node count (per-node), the capacity of the nodes,
  the further steps of a scale-down — not a person's edit: a count edited
  after the previous change is acted on at once (`scaling.plan.manual:
  true`). Everything that makes a change unsafe still applies (a previous
  change Kubernetes is still carrying out, a rollout, the readiness of the
  remaining instances, one instance at a time for a scale-down, whose
  further steps keep the interval), and a controller that has just
  restarted keeps the interval (it does not know whether the count was just
  edited). `hack/e2e-k3d.sh` changes the count 3 → 2 → 3 back to back with
  `changeInterval: 5m` and requires each within 20 s.

### Added

- **A change of the number of instances that waits is visible everywhere,
  with the reason and the time.** Before, VERDICT `ok`, READY `2/3`, "no
  planned changes" and nothing else told that the third instance was
  accepted and coming. Now: the new `status.copies.pending` (`from`, `to`,
  `blockedBy`, `notBefore`, `message`), `status.message` (with verdict
  `ok`), the `Progressing` condition with the new reason `ScalingPostponed`
  (not for a dry run), one Normal event `ScalingPostponed` per postponed
  change (not per reconciliation, not again when only its reason moves);
  in the controller's `/status` `scaling.plan.waiting` (one sentence per
  `blocked_by` code, en and ru, naming the setting as the person knows it:
  "at least 2m between changes (spec.copies.changeInterval)"),
  `scaling.plan.not_before` and the new `planned.waiting[]` ("instance count
  2 → 3: waiting, not earlier than 14:02:10 UTC — …"; on a follower the
  leader's reason, not `follower`); the text view and the web UI ("Planned
  changes" lists it with a "waiting" badge instead of "No planned changes
  right now"). A waiting change does not set `changing`.

### Fixed

- **The rollout phase no longer reads `off` for a few seconds while the
  controller restarts** (an operator upgrade replaces it: `kubectl get
  egress` showed ROLLOUT `done` → `off` → `canary`). A controller that has
  not evaluated yet, or has not read the StatefulSet from the API (or cannot
  reach the API), now reports the new phase and mode `unknown` with a text
  that says so, in `/status`, the text view and the web UI; `off` stays for
  "no scaling block" and "no StatefulSet". The operator keeps the last known
  `status.rollout` (and `status.version`) while the controller reports
  `unknown`, the same way it keeps the other fields while the controller
  starts; an object without a previous phase shows `unknown` and is
  followed closely until the controller tells it.

## v1.8.0-rc.13 — 2026-12-12

### Changed

- **A change of the Egress object reaches the controller within seconds**,
  not a minute or more later: the controller watches its own ConfigMap
  through the Kubernetes API (named by the new `WATARI_CONFIGMAP`, which
  the operator renders) instead of waiting for the kubelet to refresh the
  mounted file (60–80 s were measured for `spec.copies.count` and for the
  promote annotation). The file stays the start-up source and the fallback
  while the API is unreachable; the same parsing and "a refused
  configuration keeps the previous one" rules apply, nothing is applied
  twice, and a lagging file never steps the configuration back. Both
  controller replicas watch on their own. The controller role of the chart
  gets `configmaps` list/watch (its namespace only; no `resourceNames`
  possible, as the name depends on the Egress), the file-based
  `deploy/k8s/controller.yaml` the same restricted to its ConfigMap's name.
  The instances have no API access by design: their settings still arrive
  with the kubelet's refresh (up to about 90 s); `docs/operator.md` ("How
  soon a change of the object applies") lists which change takes how long.
  `hack/e2e-k3d.sh` now changes the count 2 → 3 → 2 and requires the new
  count within 20 s and a promotion acted on within 20 s.
- **A first installation writes only the events that matter: the
  registration state, then `AllHealthy`.** Until an object has been ready
  once (new `status.firstReadyTime`), a `Ready` reason of an object coming
  up — `ControllerUnreachable` (the controller Service was created a moment
  ago: "no such host"), `ControllerStarting`, `NoAnswerYet`,
  `AgentNotAskedYet`, `NoHealthyTunnels` between the registration and the
  first healthy tunnel, and the like — writes an event only if it lasts 3
  minutes (then once, also when the status no longer changes). The status
  and the conditions still show every step.
- **`status.peers.unregistered`** lists the servers whose agent answers but
  does not let the cluster in yet; empty when nothing is missing.
  `status.peers.registerCommand` stays (it is also the command for a server
  added later); `status.message` names it only while a server refuses.

### Added

- **A walk-through of the web UI** in `docs/operator.md` ("Web UI", pointer
  from the README): the Secret with the password or its bcrypt hash
  (`watari controller ui-password`, also run in the controller pod; a
  trailing newline is ignored), `spec.ui`, `kubectl port-forward
  svc/<name>-controller-ui 8080`, `trustedProxies`/`secureCookies` behind an
  Ingress or Gateway, the two replicas and signing out. The reference no
  longer says a logout stays on one replica (it is passed to the others),
  and the CRD names the UI Service correctly
  (`<name>-controller-ui`).

### Fixed

- **"Planned changes → Recent" no longer comes out empty after a completed
  change.** On a follower the list was the leader's alone, so a change the
  leader had not seen (it restarted or took over after it) was hidden
  behind its empty list; now the follower completes it with what it saw
  itself (the same change from both is listed once). A new instance that
  is already ready the first time the controller sees it (it started
  between two computations) now completes the scale-up with its
  "started and ready" line instead of none. The texts say that the list is
  kept in the memory of the controller replicas (it starts empty after they
  restart) and that on a follower it comes from the leader and this
  replica; `docs/reference.md` says what counts: one line per instance.
- **The negative NetworkPolicy checks of `hack/e2e-k3d.sh` can no longer
  pass vacuously.** A brand-new pod is refused or dropped for about its
  first second anyway, so a single refused request proved nothing. Each
  check now first reaches a target the pod is allowed to reach (the API
  server for the probe pod in the operator namespace, the proxy for the
  client pod), then tries the controller port five times over about ten
  seconds, and every attempt must fail; a pod that never reaches its
  allowed target fails the run as inconclusive.
- **Quick start wording from a run on a real server.** The root README
  says to append the lines of `bannin egress` as they are, without
  re-indenting them (the example looks indented further only because it is
  inside a list). The agent's example config has no trailing comment on
  `server.name` and `server.endpoint`, so after the quick start's `sed`
  lines nothing is shifted. `bannin keygen` prints its explanation (standard
  error) before the fingerprint (standard output, unchanged), and the agent
  README says which stream carries what.

## v1.8.0-rc.12 — 2026-12-12

### Changed

- **Before the cluster is registered at a bannin agent, the Egress object
  says why and what to run**, instead of `NoHealthyTunnels`:
  `NotRegisteredAtAgent` (the agent does not know the controller's key: TLS
  handshake rejected or 403 `unauthenticated`), `AgentSourceNotAdmitted`
  (the cluster's address is not admitted: connection closed before TLS or
  403 `forbidden_source`) or `AgentUnreachable` (no connection). The
  message carries the ready `bannin client add` command with the
  controller's fingerprint and cluster; it is also in the new
  `status.peers.registerCommand`, the controller's
  `accounts.register_command` and the web UI. `<address>` stays to be filled
  in: the controller cannot know the address the server sees. One Warning
  event per cause, not one per cycle. New controller issues
  `not_registered_at_agent`, `agent_source_not_admitted`,
  `agent_not_asked_yet` and `upstreams[].agent.refused`. While no tunnel is
  healthy and instances wait for slots, an agent issue (also
  `agent_unreachable`) is critical and heads the report; with healthy
  tunnels it stays degraded. The first reconciliation with the agents runs
  right after the first poll.
- **The quick starts build the object from `bannin egress`.** The agent
  quick start writes the config first (step 3, with two `sed` lines that
  set `server.name` and `server.endpoint` in the shipped example, so no
  editor is needed), then prints the server's entry for the object (step 4),
  then starts the service (step 5), goes live (step 6, a `sed` line too) and
  registers the cluster (step 7). The root quick start (and
  `docs/operator.md`) writes the object as a short header followed by the
  lines of `bannin egress` (`ssh … bannin egress >> egress.yaml`, or paste)
  instead of three values edited into the example; `examples/minimal.yaml`
  says to replace its server entry with them, and its `bannin client add`
  line has `-source`. The log of the first start is read by invocation id,
  so a reinstall does not show the previous installation's lines.
  Registration to `ok` takes a minute or two (50–100 s in test runs).
- **"Removing the agent" leaves nothing behind**: it starts in the cluster
  (delete the Egress object or the server entry, so the controller removes
  its slots) and lists what the five commands leave on the server (the
  firewall rule, a unit drop-in, `install.sh`, the journal, cosign) with the
  commands for each.

### Added

- **`bannin egress`** prints this server as an entry of `spec.servers` of
  an Egress object, ready to paste under `servers:`: `name` (from
  `server.name`), `endpoint` (`server.endpoint` with the detected AmneziaWG
  port), `serverPublicKey` (from the live interface), `agent.url` (the host
  of `server.endpoint`, the port of `listen.api`) and `agent.pins` (the
  agent fingerprint; none in `ca` mode); `-json` for the same as JSON. It
  detects the container and the interface like `bannin check`, changes
  nothing, and works in `read_only`, without clients, as root or as the
  service user; a stopped container, a missing `server.endpoint` or agent
  certificate are errors that say what to do.
- **An operator replica that is not ready says why.** `/readyz` answers 503
  with every watch scope (all namespaces, or a namespace of `watch.mode:
  own`/`list`) whose `Egress` objects it has not listed yet and the last
  error, in the request language; the log has one `WARN` line per scope and
  change of the error, and an `INFO` line when the replica becomes ready.
  A scope once listed is not listed again while the others are retried.
- **`hack/e2e-k3d.sh` keeps evidence of a failed run** in `diag/` of its
  work directory (nodes, pods, `describe` and logs of every pod outside
  `kube-system`, current and previous, events by time, `helm list -A`, the
  `Egress` objects, the bannin agent log); the e2e workflow uploads it as
  the artifact `e2e-diag`.

### Fixed

- **The quick start's curl through the proxy survives a new pod's first
  seconds in both forms**: the cluster's NetworkPolicy controller may refuse
  or drop them (both were seen on k3d), and `--retry-connrefused` retried
  only refusals. The documented command uses `--connect-timeout 3 --retry 5
  --retry-delay 1 --retry-all-errors`; `hack/e2e-k3d.sh` does the same for
  every request a fresh client pod makes through the proxy (negative checks
  unchanged).
- **The Egress status follows the controller within seconds while the
  egress is not at its target** (instances starting or not ready, a rollout
  step or planned change, a verdict other than `ok`, the controller
  restarting): the object is then reconciled every 5 s instead of only at
  the 15 s resync. A steady egress, or one waiting for promotion, keeps the
  15 s resync; a state that stays off target without any change for 10
  minutes falls back to it too. After a scale-up `READY 1/2` had stayed for
  a minute and more after the controller reported 2 of 2.
- **bannin: the summary of refused connections says which period it
  covers** (`from`, `to`), reads `rejected: source address not allowed:
  further connections in this period, not logged one by one`, and leaves out
  the connections of addresses that the config admits by the end of the
  period: a cluster registered in the meantime no longer gets a summary that
  reads like a fresh refusal.
- **bannin: a bracketed IPv6 `server.endpoint` without a port** was handed
  to instances as `[[2001:db8::1]]:port`.

## v1.8.0-rc.11 — 2026-12-12

### Changed

- **The bannin agent starts without any client, and its quick start follows
  that order.** Install the agent, take its fingerprint, create the Egress
  object, and only then register the cluster with `bannin client add` or a
  join token. Until then the agent runs read-only or live, reconciles,
  serves `/healthz` and refuses every API request, with a warning in its log
  and in `bannin check`. A client with its own `-source` needs no common
  `allowed_sources`. `bannin/README.md` (and `.ru.md`) has the steps as one
  numbered path. The root quick start, step 1, points to it; step 5 says
  about two minutes (the controller's retry backoff).
- **Default name of the agent's entries in the Amnezia app:
  `watari · {cluster} · {instance}`** (was `egress · …`). Ownership is
  decided by the key, so on an existing server the agent renames its own
  entries; set `peers.name_template` to the old value to keep them.
- **`bannin keygen` of the agent pair makes the key `root:bannin 0640`** when
  run as root on a server with the `bannin` account. The example config is
  installed with `install -o root -g bannin -m 0640` (a copy by root could
  not be read by the service), and `bannin check` names an unreadable file
  and the command that fixes it.

- **Every identifier that carried the old product name is renamed to
  watari. Existing installations must be reinstalled from scratch**: delete
  the Egress objects, uninstall the release, remove the CRD
  (`egresses.watari.ifzenelse.space`; the kind `Egress`, its API group and
  fields are unchanged), then install this version. An upgrade in place is
  not supported: selectors and field managers change. If you scripted
  against the old names:
  - labels: `app.kubernetes.io/name` `egress` → `watari`,
    `egress-controller` → `watari-controller`, `egress-operator` →
    `watari-operator`; `app.kubernetes.io/part-of: watari`;
    `app.kubernetes.io/managed-by: watari-operator`; the DaemonSet owner
    annotation `watari.ifzenelse.space/owner: watari-controller`;
  - environment variables `EGRESS_*` → `WATARI_*` (`WATARI_LANG`,
    `WATARI_INSTANCE`, `WATARI_NODE`, `WATARI_IMAGE`, `WATARI_LEASE` and the
    rest of the operator flags);
  - metrics `egress_*` → `watari_*` (`watari_controller_*`,
    `watari_operator_*`, `watari_upstream_*`, `watari_proxy_*`,
    `watari_config_*`, `watari_notify_*`, `watari_managed_*`, …), also in
    the chart's PrometheusRule;
  - paths `/etc/egress/…`, `/etc/egress-controller/…`, `/run/egress/…` →
    `/etc/watari/…`, `/etc/watari-controller/…`, `/run/watari/…` (default
    config files included);
  - names: the controller ServiceAccount and RoleBinding
    `watari-controller-<name>`; the chart objects of the release `watari`
    are `watari-operator`, `watari-operator-controller`,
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
  - the web UI cookies `watari_ui_session`, `watari_ui_csrf`, `watari_lang`
    (everyone signs in again);
  - the Redis `key_prefix` default `watari:` (set `key_prefix: "egress:"`
    to keep reading old keys) and the alert and text header `watari`;
  - `watari controller keygen -name` defaults to `watari-controller`.

### Removed

- **Everything that existed only for versions before 1.8.0.** 1.8.0 is
  installed from scratch: there is no upgrade path from 1.7 or from the
  1.8.0 release candidates (delete the Egress objects with the old operator
  running, uninstall the release, remove the CRD, install this version; on
  the VPN servers install the agent anew). Gone:
  - chart: the filling of values that the `values.yaml` of an earlier chart
    lacked under `helm upgrade --reuse-values` (use
    `--reset-then-reuse-values`; `--reuse-values` is not supported), and
    the values `clusterWide` and `egress.*` with their messages: the schema
    rejects them like any unknown key;
  - operator: the adoption of a file-based installation (objects of a
    derived name without an owner are left alone with `OwnedByOther` and
    the message `op.not_owned`; the event `AdoptedObject` is gone), and with
    it the `update` verb of the operator role on ConfigMaps, Services,
    StatefulSets, Deployments, PodDisruptionBudgets and NetworkPolicies
    (everything is server-side apply);
  - operator: the peers cluster default of the releases before the cluster
    identifier (`<namespace>-<name>`) is no longer kept for objects that
    hold it; the special case of the bare ConfigMap names `<name>-config`;
  - controller: the bannin agent v0.1.0 case (no `lease_ttl_seconds`, no
    `?live=0`);
  - bannin: `tls.mode` is required (a config without it fails with a message
    naming `pinned` and `ca`; it no longer means `ca`); `install.sh` no
    longer moves an installation from the agent's previous name `peers`;
    the frozen v0.1.0 and v0.2.0 client copies and their tests;
  - end-to-end run: the steps `migrate` (adoption of a file-based
    installation) and `layout` (moving an operator of `E2E_OLD_REF` to its
    own namespace) with `E2E_OLD_REF` and `E2E_NETRC`;
  - documentation: moving to the operator's own namespace, migrating from a
    file-based installation, the API group change of rc.1–rc.4, the history
    of earlier versions in "Upgrades and version skew", the bannin sections
    "Upgrading from v0.1.0 / v0.2.0", the `/status` changes against schema
    v2.

  The plain manifests in `deploy/k8s` stay: they are the installation
  without the operator. Still deprecated and kept: `scaling.mode: per-node`
  and the `partition` rollout scheme of a file-based installation.

### Fixed

- **The proxy test command of the quick start retries.** On k3s and k3d
  (kube-router) a new pod's first connection, in its first second, is
  refused until the NetworkPolicy controller has learned the pod's address.
  The `curl` of step 6 now has
  `--retry 5 --retry-connrefused --retry-delay 1`, and `docs/operator.md`
  says why.
- The bannin unit's `Description=` and the agent's help no longer use the
  old product name.

## v1.8.0-rc.10 — 2026-12-12

### Added

- **`install.sh -p` installs a release candidate of the agent.** The script
  refused every pre-release version (`-v 1.8.0-rc.9`), although every tag
  publishes the agent files, `SHA256SUMS` and its signature, so a release
  candidate could not be tried on a server the documented way. `-p` (or
  `BANNIN_ALLOW_PRERELEASE=1`) now lets a semver pre-release version
  through: `sh install.sh -p -v 1.8.0-rc.9`. It is installed like a
  release: the files of the tag `v1.8.0-rc.9`, the checksums, the signature
  of the release workflow at that tag, the version the binary reports.
  Without `-p` a pre-release version is still refused, and the message
  names the flag. `bannin/README.md`, "Installation details", has a
  "Trying a release candidate" paragraph.

### Fixed

- **The notes of a release candidate have the agent's install command.**
  The release workflow left it out for a pre-release tag, because
  `install.sh` refused such a version; now it is there with `-p`:
  `sh install.sh -p -v 1.8.0-rc.10 -u '…/releases/download/v{version}/{file}'`.
  The notes of a final release are unchanged.

## v1.8.0-rc.9 — 2026-12-12

### Fixed

- **Fixed: `helm upgrade --reuse-values` from an earlier chart failed.** An
  upgrade of a release of 1.8.0-rc.7 (or 1.7.0) with only `clusterName` set
  stopped at "egress.* is no longer supported": `--reuse-values` renders the
  new chart with the values of the old one, its defaults included, so the
  old `egress:` block (`create: false`, empty `spec`) was there although
  nobody had set it, and the values added in 1.8.0 (`serviceAccount`,
  `pdb`, the security contexts and others) were missing. Now:
  - `egress.*` fails the install only when it asks for something:
    `egress.create: true` or a non-empty `egress.spec`; the rest of the
    block is ignored. `clusterWide` fails only when it disagrees with
    `watch.mode` (`true`: `all`, `false`: `own`);
  - values of a chart before 1.8.0 get the values added since with the
    defaults of `values.yaml` (a value that is set is never changed), so
    such an upgrade renders exactly what the current defaults give;
  - `hack/chart-test.sh` renders the chart with the `values.yaml` of the
    charts 1.6.0, 1.7.0 and 1.8.0-rc.7 (`charts/watari/tests/previous`),
    both as `--reuse-values` does and with `-f`, and compares.

  `--reset-then-reuse-values` (Helm ≥ 3.14) stays the recommended way: it
  takes the new defaults; with `--reuse-values` a changed default keeps its
  old value (`uiIngress.host`). `docs/operator.md`, "Upgrade", and the chart
  README say so.
- Documentation: the `global.imageRegistry` example uses the chart's
  placeholder image (`registry.example.com/watari` →
  `<imageRegistry>/watari`).

## v1.8.0-rc.8 — 2026-12-12

### Security

- **Security: parameters delivered to an instance can no longer replace the
  far-side DNS under the operator.** `PUT /v1/tunnels/{upstream}` on the
  instance's service port has no authentication (the NetworkPolicy closes
  it), and the instance used the DNS servers of the delivered parameters
  whenever `tunnels.dns` was not set — which the operator left unset unless
  `spec.tunnels.dns` was given. Whoever reached the port (a cluster without
  NetworkPolicy support) could repeat a delivery with other DNS servers and
  have the destination names of that upstream resolved by them. Now:
  - the operator always writes `tunnels.dns` for an object with managed
    servers: `spec.tunnels.dns`, or the built-in `1.1.1.1, 1.0.0.1` when it
    is empty. **Behaviour change:** an object with an empty
    `spec.tunnels.dns` used the DNS servers its bannin agent reports
    (`server.dns` of the agent, `1.1.1.1, 1.0.0.1` unless changed there); if
    your agent reports other servers and you want them, write them into
    `spec.tunnels.dns`, or set the new `spec.tunnels.dnsFromServer: true`
    (the previous behaviour; only with the NetworkPolicy in force). Objects
    with key files only are unchanged (the `DNS` line of the key file);
  - the instance's `/status` shows the DNS of the applied parameters:
    `upstreams[].managed.server_dns`, and the controller compares it with
    the agent's: parameters that differ only in DNS are delivered again
    (an instance that does not report the field is not compared);
  - `SECURITY.md` and the threat-model texts no longer claim that
    substituting DNS never works: it does not when `tunnels.dns` is set.
- **Security: the operator refuses unsafe security contexts of the
  instances.** `spec.copies.securityContext` and `podSecurityContext` are
  passed to the instance pods as written (the CRD keeps them schemaless), so
  whoever could write an Egress could ask for a privileged pod. **Behaviour
  change — an existing Egress can be rejected after the upgrade:** an object
  whose `spec.copies.securityContext` has `privileged: true`,
  `allowPrivilegeEscalation: true`, a non-empty `capabilities.add`, a
  `procMount` other than `Default`, `seccompProfile.type: Unconfined`,
  `appArmorProfile.type: Unconfined` or `windowsOptions.hostProcess: true`,
  or whose `spec.copies.podSecurityContext` has one of the last three, is no
  longer applied: `Reconciled=False`, reason `InvalidSpec`, the field named
  in the message, a Warning event. Its running pods are not touched, but no
  later change of the object reaches them until the field is removed or the
  cluster administrator starts the operator with
  `-allow-unsafe-security-context` (`EGRESS_ALLOW_UNSAFE_SECURITY_CONTEXT=true`,
  chart value `allowUnsafeSecurityContext`). `runAsUser: 0` and a context
  that leaves `allowPrivilegeEscalation` out are not refused. The
  documentation now says plainly that write access to Egress objects equals
  administering the namespace (any image, any Secret of the namespace
  mounted) and recommends Pod Security Admission `restricted` there.
- **Security: the admission policies constrain the controller's DaemonSet
  pod template** (`admissionPolicy.enabled`). The controller policy checked
  only the owner annotation, the set label and the `-node` name, so a stolen
  controller token could create a privileged `hostNetwork` DaemonSet. Its
  pod template is now held to the rules of the operator's pod templates (no
  host namespaces, `hostPath`, privileged or init containers) and must have
  `automountServiceAccountToken: false` and no ServiceAccount of its own.
  Both policies additionally deny `allowPrivilegeEscalation: true`, anything
  in `capabilities.add`, a `procMount` other than `Default` and `Unconfined`
  seccomp/AppArmor profiles (fields and the legacy AppArmor annotation).
  With the policies on, an Egress with such a `spec.copies.securityContext`
  is denied at apply time (`ApplyFailed`) even when the operator runs with
  `allowUnsafeSecurityContext`. The "what remains" paragraph of
  `docs/operator.md` says what a stolen controller token can still do.
- **Security: web UI cookies behind a TLS gateway.** New setting
  `ui.secure_cookies` (`spec.ui.secureCookies`): `auto` (the default, as
  before: `Secure` when a trusted proxy says the request is HTTPS), `always`,
  `never`. In `auto`, the first login that arrives with `X-Forwarded-Proto:
  https` from an address outside `ui.trusted_proxies` is logged as a warning
  naming the address: without that setting the cookie has no `Secure` and
  the login attempt limit counts every client as the gateway. The
  documentation now requires `trustedProxies` whenever the UI is published
  through an Ingress or Gateway.
- **Security: a web UI logout ends the session on every controller
  replica.** A logout was remembered only by the replica that served it, so
  a copied cookie stayed valid on the other replica until `session_ttl`. The
  replica now passes the logout to the addresses behind `replicas.dns`
  (`POST /internal/revoke` on the UI port, signed with the session key; the
  endpoint accepts nothing without the signature). Not covered: a replica
  unreachable for three attempts (a warning in the log) or started after the
  logout.
- **Security: proxy limits against one client taking the whole instance.**
  Both new limits are opt-in hardening: not set (or `0`), the proxy behaves
  as before.
  - `proxy.max_connections_per_client` (`spec.proxy.maxConnectionsPerClient`):
    concurrent connections of one client address (IPv6: a /64). A client
    over it gets HTTP 503 with the reason or a SOCKS5 "general failure"
    reply, counted as `result="client_limit"` in
    `egress_proxy_connections_total` and logged once per 10 s. Recommended:
    about half of `max_connections` (512 with the default 1024), unless all
    clients reach the proxy from one address (a NodePort/LoadBalancer
    Service without the client address) or one client pod needs most of the
    connections.
  - `proxy.response_header_timeout` (`spec.proxy.responseHeaderTimeout`):
    a plain HTTP request to a destination that accepts it and never answers
    hangs until the client gives up; with the timeout set it ends with 504.
    Not set by default because a non-streaming request to an LLM API can
    wait minutes for its headers; set it above the slowest such request
    (for example `10m`), or `60s` when no client makes such requests.
  - SOCKS5 clients refused over `max_connections` also get a failure reply
    instead of a closed connection.
- **Security: build inputs pinned.** `deploy/Dockerfile` pins the Dockerfile
  frontend (`docker/dockerfile:1`) and the builder image
  (`golang:1.27.5-alpine`) by digest, so a moved tag cannot change what is
  built; `go.mod` has `toolchain go1.27.5`, so a build from source with an
  older Go 1.27.x switches to the release CI uses instead of carrying the
  standard library advisories fixed since.
- **Security (documentation): the controller replicas do not authenticate
  each other.** The threat model (`docs/operator.md`, `SECURITY.md`) now
  says what a pod with the controller's labels in the namespace of an
  Egress can do (pose as the leader, reach the service port of the
  instances: denial of service) and what it cannot. No change in behaviour.

### Changed

- **Fixed: an upgrade no longer hands a new configuration to pods of the
  previous version.** The operator rewrote the instance and controller
  ConfigMaps in the format of its own version at once, while the pods were
  replaced later — the controller within a minute, the instances only after
  the rollout (hours with the default manual promotion). The binaries
  refused a file with a key they did not know: a running process kept its
  previous configuration, but a container that restarted in that window did
  not start and crash-looped (for example, an instance of the previous
  version after `spec.metrics.enabled` was turned on while the canary
  awaited promotion). Now there are two layers
  (`docs/operator.md`, "Upgrades and version skew"):
  - **A configuration per operator version.** The ConfigMaps are named
    `<name>-config-<gen>` and `<name>-controller-config-<gen>`, where `<gen>`
    is derived from the operator's image and build version, and the pod
    templates name them. Pods started by the previous operator keep the
    ConfigMap they were started with, which is no longer written; pods of
    the current template read the current one, and a `spec` change within
    one operator version is reloaded without a restart as before. The
    previous ConfigMaps (those named `<name>-config` and
    `<name>-controller-config` by earlier operators included) are listed in
    the annotation `watari.ifzenelse.space/previous-configs` of the
    StatefulSet and the Deployment and deleted once the Deployment, the
    StatefulSet and the controller's rollout report show that no pod reads
    them. **The chart grants the operator `delete` on `configmaps`** for
    that (own objects only: the owner is checked; with an older chart the
    deletion is retried and nothing else is affected).
  - **Behaviour change:** while instances of the previous version are still
    running (a canary awaiting promotion), a `spec` change that lands in
    the instance configuration reaches only the instances already replaced;
    the others get it when the rollout replaces them. The `Reconciled`
    condition says so in its message ("…the instances that are not on the
    target version yet keep the configuration written for their version…").
    Promote the rollout (or set `spec.rollout.promote: auto`) when a change
    must reach every instance at once. An operator upgrade now always
    changes the instance pod template, so instances pinned by `spec.image`
    also go through a (gated) rollout once.
  - **Unknown configuration keys are a warning for the running services.**
    The instance and the controller, at start and on reload, skip keys
    their version does not know and apply the rest: one `WARN` log line per
    content of the file, `reload.unknown_config_keys` in the instance's
    `/status`, `controller.config_unknown_keys`,
    `instances[].reload.unknown_config_keys` and the new note kind
    `config_unknown_keys` in the controller's `/status`. Everything else
    (a wrong type, a duplicate key, a failed validation) is an error as
    before, and `-check`, `-check-config` and `controller -check` still
    refuse unknown keys.
  - When a file-based installation is adopted, its ConfigMaps are no longer
    taken over (the operator writes its own); delete the old ones by hand
    after the rollout.
  - Not covered: upgrades carried out by an operator up to 1.8.0-rc.7
    (it writes one shared ConfigMap), and instances pinned by `spec.image`
    to a version before 1.8.0 under a newer operator (when the configuration
    has a key that version does not know, the canary does not start and the
    rollout stops at it).
- **Chart and installation.** A review of the chart and of the path from
  nothing to a working proxy; what changes for an existing installation is
  marked **Action**.
  - **The proxy NetworkPolicy always admits the object's own namespace.**
    `spec.proxy.networkPolicy.from` used to *replace* the own namespace, so
    an object that listed other namespaces (as `examples/minimal.yaml` did,
    with the comment "besides its own namespace") locked out the pods next
    to it. Now the own namespace is admitted unless the new field
    `spec.proxy.networkPolicy.allowSameNamespace` is `false` (default
    `true`), and `from` adds to it. **Action:** an object that set `from` to
    keep its own namespace *out* needs `allowSameNamespace: false`.
  - **The chart no longer creates an Egress object.** `egress.create`
    rendered the object in the release that also carries the CRD as a
    template: a first install failed with `no matches for kind "Egress"`,
    and `helm uninstall` deleted the object together with the operator that
    had to release its slots. Setting any `egress.*` value now fails the
    install with a message. **Action** if a release created the object:
    `kubectl -n <ns> annotate egress <name> helm.sh/resource-policy=keep`,
    then remove `egress.*` from the values and upgrade; without the
    annotation the upgrade deletes the object and its instances.
  - **`uiIngress` and `uiHTTPRoute` name the object and require TLS.** New
    required values `egressName` and `egressNamespace` (they defaulted to
    `egress.name` and the release namespace, where no object lives);
    `uiIngress` also requires `host` and `tls` (the default host was
    `egress.example.com`, and an Ingress without TLS was rendered although
    the UI is plain HTTP); `uiHTTPRoute` requires `parentRefs`. **Action:**
    set them before upgrading a release that exposes the UI.
  - **Namespace owners can create Egress objects.** New aggregated
    ClusterRoles `<base>-egress-edit` (to `admin` and `edit`) and
    `<base>-egress-view` (to `view`), behind `rbac.aggregate` (default
    `true`), rendered with the CRD. Write access to `Egress` equals
    namespace admin (the object chooses the image and mounts Secrets), which
    is why it goes to roles that already have that power. **Action:** set
    `rbac.aggregate: false` where namespace editors must not create objects.
  - **The chart works as a subchart**: the schema accepts `global`, and
    `global.imageRegistry` (replaces the registry host of
    `image.repository`) and `global.imagePullSecrets` (put in front of
    `imagePullSecrets`) are honoured.
  - **New values:** `nameOverride`, `fullnameOverride`, `commonLabels`,
    `serviceAccount.create`/`name`/`annotations`, `extraArgs`, `extraEnv`,
    `topologySpreadConstraints`, `strategy`, `podSecurityContext`,
    `securityContext` (a key set to `null` is dropped: OpenShift),
    `pdb.enabled`, `service.annotations`, `terminationGracePeriodSeconds`,
    `metrics.serviceMonitor.namespace`/`scrapeTimeout`/`relabelings`/`metricRelabelings`,
    `metrics.podMonitor.*` (one PodMonitor for the controllers and
    instances), `metrics.prometheusRule.*` (alerts `WatariEgressVerdict`,
    `WatariRolloutWaitingPromotion`, `WatariOperatorNoLeader`). The names of
    the objects of an existing release do not change.
  - **The values schema is strict where typos are likely** (`resources`,
    `tolerations`, `imagePullSecrets`, `uiIngress.tls`, `parentRefs`,
    `networkPolicy.metricsFrom`, `affinity`, `strategy`): a mistyped key
    that used to be ignored is now an error at install time.
  - **Examples.** `examples/full.yaml` was rejected by the CRD
    (`image.tag: ""`, `notifications.language: ""`); a test now checks every
    example against the schema of the generated CRD. `examples/minimal.yaml`
    asks for one instance (instances are one per node, so "READY 2/2" was
    out of reach on a one-node cluster) and no longer sets `from`.
  - **Package.** `charts/watari/README.md`, an icon, maintainers and
    Artifact Hub metadata; `ci/` and `tests/` are no longer packaged
    (`.helmignore`); the release workflow lints and renders the archive it
    is about to publish and checks its default image. The comment in
    `values.yaml` about the image repository is true in the tree and in the
    published chart alike.
  - **Documentation.** The quick start (README, `docs/operator.md`) is one
    numbered path with its assumptions (Kubernetes ≥ 1.30, a CNI that
    enforces NetworkPolicy, one node per instance, the network). New
    sections in `docs/operator.md`: who may create Egress objects, names
    and several releases, verifying signatures and air-gapped install,
    upgrade, uninstall (delete the objects before the operator; what to do
    when a finalizer hangs), GitOps (Flux, Argo CD, fields owned by the
    controllers, promotion), scrape configuration and alerts, what an
    instance restart does to long connections.
- Chart: `egress.create` and the other `egress.*` values are removed (see
  "Chart and installation" above for how to keep an object a release
  created).
- **Instance draining follows `spec.copies.terminationGracePeriodSeconds`.**
  The operator wrote `shutdown.timeout: 25s` whatever the grace period, so
  raising it did not give open connections more time. The timeout is now
  the grace period minus the 5 s `preStop` sleep and 5 s to exit, at least
  25 s (the default 35 s gives 25 s as before).

### Added

- **Added: TLS to the Redis of the notification queue.**
  `notify.queue.redis.tls` (`enabled`, `ca_file`, `server_name`,
  `insecure_skip_verify`, off by default) and
  `spec.notifications.queue.redis.tls` (`caSecretRef`, `serverName`,
  `insecureSkipVerify`; the block present means TLS on). The server
  certificate is verified against the CA file (or the system roots) and the
  host of the address unless `insecure_skip_verify` is set explicitly; TLS
  settings without `enabled: true` are a configuration error. Without TLS
  the Redis password and the notification texts cross the cluster network
  in the clear, as before.

### Fixed

- **Wording under the operator:**
  - The web UI warning "N instances requested, M can be placed" named both
    `spec.copies.count` and `scaling.count`; it now names only the setting
    the reader edits: `spec.copies.count` of the Egress object under the
    operator (`scaling.setting_names: egress`), `scaling.count` otherwise —
    as the other scaling texts do.
  - `/check?release=` said "git has version …" for an operator-managed
    installation, where the target version comes from the Egress object; it
    now says "the Egress object has version …, … required" there.
  - `status.message` of an Egress said "3 of 3 instances ready" while
    `READY` showed `3/4` (ready of requested); when the requested number
    differs from the number the controller keeps, the message now names it:
    "3 of 3 instances ready (4 requested)".
  - docs/operator.md: the two overlapping sections "Who may create Egress
    objects" and "Who may write Egress objects" are one, "Who may create and
    change Egress objects", in "Permissions and threat model"; the chart
    README, `values.yaml` and SECURITY.md link to it.
- **Tests: no timing-sensitive tests.** Tests of the notifier, the tunnel
  pool, the proxy, the controller and the bannin API that depended on
  narrow real-time windows (a sleep, a 200–500 ms Redis, probe or poll
  timeout, a fixed 5 s wait) failed now and then on slow CI runners and on
  loaded machines; they now wait for the condition itself with a generous
  deadline (`internal/testwait`, scalable with
  `WATARI_TEST_TIMEOUT_SCALE`), drive timers themselves, or use generous
  timeouts where the timeout is not what is tested.
- **Fixed: a switch from fixed to daemonset briefly showed `degraded`.** The
  controller creates the DaemonSet and Kubernetes starts its pods at once; a
  poll cycle that saw the new instances ("<node> is not ready: no healthy
  tunnels") before the next scaling evaluation had no planned transition for
  them yet, so one report (and the Egress status for some seconds) said
  `degraded` before "a planned change is in progress". The DaemonSet
  instances of a mode switch are now part of the switch from their first
  appearance in a report.
- **Fixed: a raw value in a text for people** ("…; verifying n1 —
  {rollout.verify.healthy map[for:map[duration_ms:54643 style:0] …]}" in the
  `planned_change` note, the rollout phase, the web UI). A text that carries
  another message as a parameter (the verification state with its durations,
  the desired number in a scaling action) and was rebuilt from its code a
  second time in the same process (a follower renders the leader's rollout in
  its own language and then in the reader's) printed that parameter as a Go
  value. Nested messages, durations and numbers now render the same whether
  the codes came over JSON or stayed in memory.
- **Fixed: a recreated instance pod of the released version looked like a
  rollout.** Deleting an instance pod (by hand, a drain) made the controller
  count the terminating pod as "outdated": the rollout went `promoting`, then
  `verify` ("rollout vX: promoting, updated 3 of 3; verifying <instance>") for
  the pause time, and a "done" entry was added to the rollout history,
  although no version was changing. This showed whenever the controller did
  not remember a finished rollout of that version (after a controller
  restart or a mode switch). A terminating pod of the target version is now
  an instance on the target version whose pod is being recreated: the
  rollout stays `idle`/`done`, the restart is covered by the ordinary start
  grace.
- **Fixed: a controller restart in the middle of a rollout could show the
  rollout as `stopped`.** The memory of which instances had passed
  verification is per process; after all controller replicas restarted, a
  canary older than `rollout.verify_timeout` whose tunnel had come back less
  than the soak time ago was declared failed at once. A pod first seen after
  its verification time is now verified again from that moment.
- **Fixed (controller), smaller things:**
  - Kubernetes API data counted as fresh for as long as a watch looked open,
    whatever `scaling.kubernetes.stale_after` said; a connection that died
    silently stayed "fresh" until the stream deadline, and the immediate
    deletion of slots of instances stopped as planned relied on it. Data is
    now fresh only if it was confirmed (a list, an event, a bookmark, a watch
    opened or ended) within `stale_after`; a watch is reopened every
    `stale_after/2` (at most a minute), so a healthy quiet one stays fresh;
  - if the Kubernetes API client could not be created at start (for example
    the CA file was not mounted yet), scaling stayed off until the settings
    changed; it is retried with a growing pause (2 s to 1 min);
  - a join token file that exists but cannot be read (permissions, not a
    token) looked like "no token" and the controller silently never
    registered; it is now `agent.join.state: failed` with the code
    `join_token_unreadable` and the `agent_join_failed` issue names the file.
- **Fixed: `watari -check` failed on every configuration with a managed
  upstream.** It tried to read a key file for each upstream, also for
  `key_source: managed`, which has none (the controller delivers the key).
  Managed upstreams are now listed as such and not read; key file upstreams
  are checked as before.
- **Fixed (operator): the default peers cluster no longer moves when the
  cluster identifier stops being readable.** An object that held the default
  with the identifier (`<base>-<6 hex>`) lost it and got the identifier-less
  default when the operator could no longer read the `kube-system` namespace
  (RBAC tightened, `controllerNodeAccess: false`), which changes the slots at
  the VPN servers under a working controller. Such a held value is now kept
  while there is neither an identifier nor a cluster name. An operator that
  was refused the identifier (403) asks again every 5 minutes instead of
  never until restart; the warning is still logged once.
- **Fixed (operator): the instances' PodDisruptionBudget dropped to
  `minAvailable: 1` in daemonset mode whenever the controller was unreachable
  or had just started.** The budget is "expected instances − 1" by the
  controller's number; without a live report the number was taken as unknown.
  The last number the controller told is now kept (in the operator's memory
  and, across an operator restart, from `status.copies.desired`): the budget
  is never lowered for lack of data.
- **Fixed (operator), smaller things:**
  - while the controller is silent (restart, unreachable), `status.peers`
    keeps `servers`, `serversReachable` and `clientKeyFingerprint` instead of
    showing them empty;
  - a generated Secret (`<name>-peers-client`, the web UI session key) that
    was deleted is created again within a minute, not only after an operator
    restart (pods no longer hang in `ContainerCreating`); a recreated client
    key pair is a new key, announced by the `ClientKeyGenerated` event;
  - events about a status change are written after the status is stored, so
    a write conflict (409) no longer repeats them;
  - `/readyz` of the operator answers 200 only after the Egress kind was
    listed successfully once: with the CRD missing the operator pod stays
    not ready and `helm install --wait` shows it.
- **Fixed: operator leader election.** A leader whose requests to the API
  hung (the client timeout is 15 s, the renew deadline 10 s) kept leading
  about 16 s too long; every attempt is now cut at the renew deadline. A lease
  lost and acquired again could run two copies of the leader's work in one
  process; the previous one is now waited for. The expiry of another
  replica's lease was judged by comparing the holder's clock with the local
  one, so a clock skew above 15 s took a live lease away; the lease now
  expires when its record has not changed for the lease duration by the local
  clock (as in client-go; a replica that starts next to an abandoned lease
  therefore waits one lease duration, 15 s, before taking it). On a stop the
  leader's work is cancelled and finished before the lease is released, not
  after.
- **Fixed: the operator could give a peers cluster to a second object right
  after its start.** The conflict check read the list of Egress objects before
  every watched namespace had been listed (`watch.mode: list`), and a new
  leadership term started its workers on the queue and cache of the previous
  one. An object reconciled before the namespace of the cluster's holder was
  listed got the cluster, and its controller deleted the holder's slots at
  the VPN servers as orphans. Objects with managed servers are now reconciled
  only after every watched namespace has been listed by the current leader
  (a namespace that cannot be listed holds them back; the operator log names
  it), and a leadership term starts with an empty cache and queue.
- **Fixed: the controller could hang for good (deadlock).** A report (the
  poll loop, `/status`, `/healthz`, metrics) took the controller lock and then
  the scaler's, a scaling evaluation took them in the opposite order; when the
  two overlapped, the poll loop, `/status` and `/healthz` stopped answering
  until the pod was restarted. The two locks are no longer held together.
- **Fixed: a reload that removed the `ui` block while a web UI request was
  being served crashed the handler** (the handlers read the configuration
  again after the "UI enabled" check). A request is now served with the
  configuration it started with.
- **Fixed: `proxy.idle_timeout` and keep-alive connections of the HTTP
  proxy.** The idle timeout of a keep-alive connection between requests was
  the value the instance started with; a reload now applies to it as it does
  to tunnelled connections.
- **Fixed: notifications after Telegram was switched off and on.** Health
  changes that happened while `notify.telegram.enabled` was `false` were
  dropped, and the notifier went on from the state it had before: an
  upstream that recovered meanwhile stayed "down" for it (the next loss
  was not reported), and an instance started with notifications off
  reported "no healthy tunnel" after they were switched on. The state is
  now tracked while notifications are off, and what was sent or suppressed
  before the switch is forgotten: after switching on, an outage that is
  still going on is reported, a recovery nobody was told about is not.
- **Fixed: a failed "N events skipped" note was retried for ever.** When the
  note was the only thing left to send and the Bot API failed, it was sent
  again every 2 s, logged as attempt 0, without a limit. It now has the
  same backoff and `max_attempts` as any message.
- **Fixed: a changed `notify.queue` was silently ignored until a restart.**
  The queue is set up at start. A reload that changes the block now logs a
  WARN (once per changed value) and the instance `/status` shows
  `notify.restart_needed: true` until the instance is restarted or the
  block is back to what runs; the controller relays it
  (`instances[].notify.restart_needed`) with the note
  `notify_restart_needed` naming the instances.
- **Fixed: one address that does not answer used up the whole connect
  timeout.** When a name resolves to several addresses,
  `proxy.connect_timeout` is now split between them (an equal share of the
  time left, at least 1 s; the last address gets all that is left), so the
  next address is still tried. A single address has the whole timeout, as
  before.

## v1.8.0-rc.7 — 2026-12-12

### Fixed

- **Rollout texts under the operator name the Egress object.** While a canary
  awaited promotion, `status.rollout.message` (and the controller's
  `/status`, the web UI, planned changes) told the person to write
  `rollout.promote` "in the controller configuration (CI job promote)", a
  file nobody edits under the operator, and a finished rollout was "promoted
  in git". Now, when the configuration is generated from an Egress object:
  - awaiting promotion reads "…awaiting promotion: annotate the Egress object
    with watari.ifzenelse.space/promote=v1.6.0 (or set spec.rollout.promote:
    "v1.6.0")"; while the annotation is already set to another value only the
    annotation is named, since it overrides the field ("set the annotation
    …=v1.6.0 on the Egress object (it is v1.5.0 now and overrides
    spec.rollout.promote)");
  - "promoted by" names the actual place: "promoted on the Egress object:
    annotation watari.ifzenelse.space/promote=v1.6.0" or "…
    spec.rollout.promote: v1.6.0"; "automatically (spec.rollout.promote:
    auto)";
  - the gate in words, the canary rule (`spec.rollout.canary`), the
    `minAvailable` block, a stopped or reverted rollout and the causes of
    planned changes no longer speak of git or of `rollout.*` keys, and the
    cause of a mode switch says `spec.copies.mode`;
  - the web UI labels say "Target version", "target version", "Egress
    object" (initiator) instead of "Version in git", "version from git",
    "configuration in git".

  The operator tells the controller where the promotion is set with the new
  key `rollout.promote_source` (`spec` or `annotation`; empty, the default,
  means the configuration file) next to `scaling.setting_names: egress`. A
  controller run from its own configuration file keeps its texts, except
  that the awaiting-promotion text no longer mentions a "CI job promote".
  Machine values (phases, reasons, issue kinds) and `/status` fields are
  unchanged.
- **Fixed: a false `critical` on every controller start.** The very first
  poll of a freshly started controller pod (first installation, every
  upgrade or restart of the controller Deployment) could fail for all
  instances at once with `connection refused` although they were serving —
  the network had not yet admitted the new pod (a NetworkPolicy that selects
  the controller by labels reaches a new pod with a small delay). For one
  poll interval the controller said `critical`, "no instance is answering",
  and the operator copied it into the object: `critical 0/N` in `kubectl get
  egress`, `Ready=False`, a Warning event `NoInstancesReachable`. Now:
  - a controller that has just started and has not had an answer from any
    instance says `unknown` with the new issue kind `no_answer_yet` ("the
    controller has just started … the first poll of the instances is in
    progress") for at most `poll.stale_after` (15 s) from its start; once
    anything answers the usual rules apply, and if nothing has answered by
    then the verdict is `critical` as before — a real total outage at start
    is reported `poll.stale_after` later than it used to be (the alert's
    `alert.hold` counts from that moment);
  - in that window the poll is repeated after 1 s and 2 s instead of a whole
    `poll.interval`, so the unknown state usually lasts about a second;
  - scaling, rollouts and mode switches do nothing in the window (`unknown`
    blocks them as it always did);
  - the operator keeps the last known state of the Egress for up to a minute
    while the controller is not reachable or says it has just started
    (`no_poll_yet`, `no_answer_yet`): `status.verdict`, READY, `Ready` and
    `Degraded` do not move and no event is written; `Progressing` is
    `Unknown` with reason `ControllerUnreachable` / `ControllerStarting`.
    Before, a restart of the controller turned `Ready` to `Unknown` and back
    with two events. A controller silent for more than a minute, and any
    `critical`, are shown as before.

  No setting was added; `/status` fields are unchanged (one new issue kind).
  Details: `docs/reference.md`, "The start of the controller";
  `docs/operator.md`, "A controller restart does not flip the object".

## v1.8.0-rc.6 — 2026-12-12

### Changed

- **Capacity wording and the READY column.** With more instances requested
  than the nodes can take (`spec.copies.count: 4`, three worker nodes and a
  tainted control-plane node):
  - The hints name the setting the person actually edits. Under the operator
    the controller's texts (the `CapacityLimited` condition, events, issues,
    planned changes, the web UI) say `spec.copies.count`, `spec.copies.min`,
    `spec.copies.mode`, `spec.copies.manage`, `spec.copies.respectCapacity`,
    `spec.copies.nodeSelector`; a controller run from its own configuration
    file keeps `scaling.count` and the like. The switch is the new key
    `scaling.setting_names` (`config`, the default, or `egress`), which the
    operator sets in the configuration it generates. Messages about the
    configuration file itself keep its key names.
  - A control-plane node (taint `node-role.kubernetes.io/control-plane` or
    `…/master` that the pod template does not tolerate) is "not for
    instances" with the reason "control-plane node (taint …)", never "under
    maintenance", and gets no `node_maintenance` note; before, it was
    reported as under maintenance, and counted towards capacity, when the
    taint appeared while the controller was running. The `scaling_capacity`
    warning now ends with the nodes that do not count and why ("Not counted:
    cp-1 — control-plane node (…)"). A taint without maintenance markers on
    a formerly suitable node is still handled as maintenance, but reads
    "closed by a taint" / "node … is closed for new instances".
  - `kubectl get egress` shows the shortage: READY (`status.ready`) is ready
    out of the **requested** number, `3/4` instead of `3/3`; the new field
    `status.copies.requested` carries that number (`copies.desired` is, as
    before, what the controller keeps). The verdict stays `ok`. Update the
    CRD together with the operator (the chart does it; `deploy/crd/egresses.yaml`
    otherwise): without the new schema the API server drops the new field.

### Added

- **An unreachable bannin agent: the retries are visible.** The controller
  retried with a backoff (30 s … `accounts.retry_max`, 5 min) but said so
  only at the first failure, so for minutes it looked as if it had stopped
  trying. Now:
  - the log has an `INFO` `bannin agent still unreachable` for every further
    failed attempt (`attempt`, `since`, `unreachable_for`, `retry_in`; at the
    cap one line per `retry_max`, never more than one a minute), and
    `bannin agent reachable again` carries `unreachable_for`, `since` and
    `failed_attempts`; the first `WARN` `bannin agent unreachable` also has
    `attempt` and `since`;
  - `/status` `upstreams[].agent` gets `unreachable_since`, `attempts` and
    `next_try_at` (fields only added; absent while the agent answers);
  - the `agent_unreachable` text says when the next attempt is ("next
    attempt in 4m", whole minutes), the text table too;
  - the web UI shows "Unreachable since", the failed attempts and "Next
    attempt" for the server's agent.

  What makes an attempt at once and what `retry_max` means for the longest
  wait: `docs/reference.md`, "Retries after an agent failure".

## v1.8.0-rc.5 — 2026-12-11

### Changed

- **Breaking: the API group is now `watari.ifzenelse.space`.** The `Egress`
  type (kind `Egress`, version `v1alpha1`, plural `egresses`, the short
  names) is the same; the CRD is `egresses.watari.ifzenelse.space`, objects
  are written with `apiVersion: watari.ifzenelse.space/v1alpha1`, and
  everything derived from the group moved with it: the
  `watari.ifzenelse.space/promote` annotation (the command in
  `status.rollout.hint` prints the new key), the finalizer
  `watari.ifzenelse.space/release-slots`, the labels
  `watari.ifzenelse.space/egress` and `/copies`, the DaemonSet annotations
  (`/owner`, `/source`, `/template-hash`, `/spec-hash`, `/excluded`), the
  `/key-fingerprint` annotation, the chart's RBAC rules and admission
  policies. New installations need nothing.
  - **Installations of earlier (pre-release) versions need a migration;
    there is no automatic one.** The operator does not read objects of the
    earlier group, and upgrading the chart alone leaves them unreconciled
    (the instances keep running). The objects are created again in the new
    group and everything the old ones own is re-pointed to them before the
    old ones are deleted: `docs/operator.md`, "Changing the API group and
    project name".
  - The `layout` step of `hack/e2e-k3d.sh` is skipped, with the reason
    printed, while `E2E_OLD_REF` (1.7.0-rc.1 by default) has another group
    than the tree.
- **Public home: `github.com/ifZenElse-team/watari`.** The Go module path is
  `github.com/ifZenElse-team/watari` (imports, among them the agent client
  `…/bannin/client`, and the `-ldflags -X …/internal/app.Version` path of a
  build change with it). The chart is installed from
  `oci://ghcr.io/ifzenelse-team/charts/watari`, the image is
  `ghcr.io/ifzenelse-team/watari`; the chart in a checkout keeps the
  placeholder image repository `registry.example.com/watari`, so installing
  from the tree needs `--set image.repository=…`. The agent's `install.sh`
  downloads from the releases of the repository by default.
- **The default peers cluster no longer repeats the name and differs between
  Kubernetes clusters by itself.** For an object without
  `spec.peers.cluster` (an explicit value is taken as is, as before) the
  operator now makes it from: the object name when the namespace has the
  same name, otherwise `<namespace>-<name>`; and at the end the first 6 hex
  characters of the UID of the `kube-system` namespace — a stable identifier
  of the Kubernetes cluster. The documented default installation (object
  `watari` in namespace `watari`) gets `watari-3fa9c1` instead of
  `watari-watari`, and another Kubernetes cluster gets another value, so two
  default installations no longer ask one VPN server for the same cluster.
  The value in use is in `status.peers.cluster`, as before: copy it from
  there. See `docs/operator.md`, "Multiple objects" ("The default").
  - **Existing installations do not change.** An object whose
    `status.peers.cluster` already holds the earlier default
    (`<namespace>-<name>`) keeps it through the upgrade and every restart;
    nothing to do at the agents. Only objects that get their cluster for the
    first time use the new default.
  - With `clusterName` the default is `<clusterName>-<name>`
    (`east-watari`; `<clusterName>-<namespace>-<name>` when the namespace is
    not named as the object) and has no identifier. Setting `clusterName` on
    a running installation moves every default to this form, as it did —
    including objects that kept the earlier default, which thereby lose the
    doubled name (`watari-watari` → `east-watari`); the procedure is the
    documented one ("Setting `clusterName` on a running installation").
    **Release candidates 1.8.0-rc.2 – rc.4 with `clusterName`:** an object
    in a namespace of its own name had `<clusterName>-<name>-<name>` there
    and gets the shorter `<clusterName>-<name>` after the upgrade — allow
    the new value at the agents first, by the same procedure.
  - RBAC: the operator may `get` the Namespace object `kube-system` (by
    name; nothing else of namespaces). `watch.mode: all`: a rule of its
    ClusterRole. `own`/`list`: a rule of the ClusterRole
    `<release>-operator-nodes-binding`, which exists with
    `controllerNodeAccess: true` (the default). With `controllerNodeAccess:
    false` there are still no cluster-wide objects: the operator works
    without the identifier (the default is then `<name>` or
    `<namespace>-<name>`), says so once in its log, and a default given this
    way is kept if the permission appears later.
  - The operator reads the identifier once at start; while the read fails
    for another reason than a refusal, objects are not reconciled (the
    default must not depend on a passing error).

## v1.8.0-rc.4 — 2026-12-11

### Changed

- **Default names follow the product name.** The documentation, the examples
  and the chart comments now install the operator as release `watari` into
  namespace `watari-system` (was: release `egress`, namespace
  `egress-system`) and name the example Egress object `watari` in namespace
  `watari` (was `egress` in `egress`): proxy address
  `watari.watari.svc:8888`, default peers cluster `watari-<id>` (see the
  entry above). Existing
  installations keep their names: nothing to migrate, nothing is renamed by
  an upgrade. The API group, the kind `Egress`, labels, environment
  variables, metric names and the names the operator derives from an object
  are unchanged.
  - Chart: a release named `watari` gets objects `watari-operator…` (a
    release name containing `watari` is used as is, like one containing
    `egress`; before, it would have been `watari-egress-operator…`). Every
    other release name renders exactly as before.
- Chart: the default of `egress.name` is `watari` (was `egress`). If you
  create the object from values (`egress.create: true`) without a name, set
  `egress.name: egress` before upgrading: otherwise the chart replaces the
  object `egress` with a new one named `watari`.
- **A release build reports its tag.** The image and the `watari` binary
  built from a tag `vX.Y.Z` report `vX.Y.Z` (the "started" log lines,
  `-version`, `/status`, the build info metric) instead of the commit hash;
  builds of `main` and of merge requests still report the commit. For this
  the image of a tag is now built from the tagged commit instead of
  re-tagging the image of `main` (its digest differs from the `:<short-sha>`
  one). `deploy/Dockerfile`: build argument `RELEASE` (wins over `VERSION`
  when not empty).

## v1.8.0-rc.3 — 2026-12-11

### Added

- **A cluster registers itself at a bannin agent with a one-time join
  token**, like a CI runner. See `bannin/README.md`, "Registering a cluster
  with a join token", and `docs/operator.md`, "Quick start".
  - Agent: `bannin token create -cluster C -source CIDR [-name N]
    [-max-slots N] [-ttl 1h]`, `bannin token list`, `bannin token revoke ID`;
    API `POST /v1/join` (details and the security notes: `bannin/CHANGELOG.md`).
    Only `tls.mode: pinned` and `mixed`. Without an active token the agent
    behaves exactly as before.
  - Egress: `spec.servers[].agent.joinTokenSecretRef` (`name`, `key` —
    default `token`). The Secret is mounted into the controller pod as an
    optional projected volume (`/etc/egress-controller/peers-join/<server>`);
    no new permissions for the controller or the operator. Without the field
    the rendered objects are unchanged.
  - Controller: `accounts.servers[].join_token_file`. When the agent answers
    that it does not know the controller's key (`unauthenticated`,
    `forbidden_source`), the leader presents the token once and continues in
    the same pass. A refusal that cannot change (`invalid_join_token`,
    `forbidden_cluster`, an agent without the endpoint) is remembered by the
    hash of the token value and not repeated until the file changes;
    `join_conflict`, `join_unavailable`, `read_only` are retried with the
    usual backoff. New issue `agent_join_failed` (degraded),
    `upstreams[].agent.join` in `/status` (also relayed from the leader to a
    follower), `op="join"` in `egress_controller_accounts_operations_total`.
  - Status: `status.servers[].agentJoin` / `agentJoinMessage`, events
    `AgentJoined` (Normal) and `AgentJoinFailed` (Warning).
- **Agent: a cluster is registered with a command, not by editing YAML.**
  `bannin client add -name east -key sha256:… -cluster east-egress-egress`
  on the VPN server (the two values are in the Egress status) validates the
  whole agent config with the new client and writes one file,
  `/etc/bannin/clients.d/east.yaml`; the service applies it by itself.
  `bannin client list` shows every client, its clusters, slots and file;
  `bannin client remove NAME [-delete-slots -yes]` removes the file (and the
  slots). Behind it: the agent config key `include` (glob patterns of files
  that hold only `clients` and `allowed_sources`, e.g.
  `include: [clients.d/*.yaml]`), followed by the live reload. An existing
  agent config keeps working unchanged; `bannin client add` needs the
  `include` line in it and prints it when it is missing. See
  `bannin/README.md`, "Registering a cluster", and `bannin/CHANGELOG.md`.

## v1.8.0-rc.2 — 2026-12-11

### Changed

- **Several Kubernetes clusters on one VPN server.** See `docs/operator.md`,
  "Several Kubernetes clusters on one VPN server", and `bannin/README.md`,
  "Several clusters on one server".
  - Operator: option `-cluster-name` / `EGRESS_CLUSTER_NAME` (chart value
    `clusterName`, `[a-z0-9-]{1,20}`, empty by default). When set, the
    default peers cluster starts with it (`<clusterName>-<name>`, see the
    entry above for the exact form) so that the values are readable at a
    shared VPN server. An explicit `spec.peers.cluster` is never prefixed.
    Setting it on a running installation is a change of the peers cluster of
    every object with the default: allow the new values at the agents first;
    the slots are created anew after the old ones are gone.
  - Agent, **behaviour change:** a cluster belongs to one client. A config
    that lists the same cluster under two `clients[]` entries no longer
    starts (and is not applied on reload); `bannin check` reports it. Two
    controllers of one cluster would delete each other's slots. Several
    fingerprints in one entry (key rotation) are fine; a `ca` → `pinned`
    migration is one rule with both `uri` and `public_key_sha256`.
  - Agent: `clients[].max_slots` — a slot limit per client (none by
    default), so that one cluster cannot take every slot of
    `peers.max_slots`. Refusals use the existing code `slot_limit`; the
    protocol is unchanged.
  - Agent: `bannin delete -cluster NAME -yes` removes the slots of a cluster
    that is gone without waiting for the lease; `bannin list -cluster NAME`.

### Added

- **Metrics on a separate read-only port.** The service port (9090) of the
  instances and the controller also carries endpoints without
  authentication, so the operator's NetworkPolicies keep it closed, and
  Prometheus could not collect anything. New: `spec.metrics` of the Egress
  (`enabled`, `from`, `podAnnotations`) — port 9091 (container port
  `metrics`) on the instance and controller pods that answers only
  `GET /metrics`, an ingress rule for it in both NetworkPolicies (`from`;
  empty: everyone) and the `prometheus.io/*` pod annotations. Off by default:
  the objects of an existing installation do not change. Turning it on
  changes the pod templates: the controller is rolled, the instances go
  through a rollout. Config keys behind it: `listen.metrics` (instance) and
  `metrics_listen` (controller), both empty by default; `/metrics` on the
  service port stays. See `docs/operator.md`, "Metrics".

## v1.8.0-rc.1 — 2026-12-11

### Changed

- **The project is now watari** (渡り, *crossing*), one repository with the
  agent inside. **Breaking for builds and installs:** the binary is `watari`
  (`/watari` in the image), the chart is `charts/watari`, the Go module path
  ends in `/watari`. Unchanged: the API group and the `Egress` kind, every
  name inside a cluster (objects, labels, environment variables, metrics) and
  the agent protocol — an existing installation keeps working after
  `helm upgrade` to the new chart and image.
- **The agent is bannin** (番人, *watchman*; formerly the separate project
  peers) and lives in `bannin/`: binary `bannin`, unit `bannin.service`,
  system user `bannin`, `/etc/bannin`, `/var/lib/bannin`, `BANNIN_LANG`,
  metric prefix `bannin_`. One version for everything: a `vX.Y.Z` tag
  publishes the image, the chart, the `watari` binary and the agent files.
  The build no longer needs a private module.
- The controller replicas must run on different nodes (a topology spread
  constraint next to the preferred anti-affinity).
- CI: the `deploy` and `promote` jobs are removed — no job touches a cluster.

### Added

- Object status: condition `CapacityLimited` (`ScalingCapacity` /
  `CapacityFits`) and an event when more instances are requested than the
  nodes can take.

### Fixed

- Chart: the node-reader ClusterRoleBinding no longer sets `subjects` (the
  list belongs to the operator) — `helm upgrade` with server-side apply needs
  no `--force-conflicts`.
- Web UI: the dashboard reconnects to the WebSocket by itself after a
  controller restart, a network change or sleep; when the server comes back
  after an outage it returns to the WebSocket at once instead of polling
  for up to a minute.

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
