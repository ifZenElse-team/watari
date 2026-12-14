# Changelog

## Unreleased

## v1.9.0-rc.6 — 2026-12-14

Findings of the fourth round on 1.9.0-rc.5 (a real VPN server; a
controller refused by source for a day; an object deleted and applied
again at once). **Upgrading** from 1.8.0 is as for rc.1 (see its section);
from an rc it is the same `helm upgrade` and promotion (no CRD change; the
`Reconciled` condition and the events gain the reason
`WaitingForPrevious`). `/status` and the CRD status are unchanged. The
agents are updated whenever it suits (`sh install.sh -p -S -v
1.9.0-rc.6`): the state file gains `grace_until` per slot, which an older
agent ignores; with an older agent every restart still extends the
startup grace and `bannin list` shows the expiry as before.

### Changed

- **The agent's startup grace is granted once per confirmation** (round 4;
  bannin): a slot not confirmed by its controller is removed at its last
  confirmation + `peers.lease_ttl`, or — if the service started less than
  `peers.startup_grace` (1 h) before that or after it — at the first such
  start since the confirmation + `startup_grace`, whichever is later. The
  grace is written to the state file (`grace_until` of the slot); a later
  restart does not extend it, the next confirmation ends it. Before, the
  grace was counted from each start of the process and never written: an
  agent restarted at least once an hour never expired a slot of a
  controller that did not come back. An agent of an earlier version ignores
  the new field. See the bannin README, "Lease".

### Fixed

- **`bannin list` showed a wrong expiry** (round 4: EXPIRES 13:46 at 12:46,
  13:47 at 12:47, for slots last confirmed at 13:01 the day before): the
  command counted the startup grace from its own start, so within an hour
  of the end of a lease it showed "an hour after now". It shows the time the
  service removes the slot now (`-no-live` too), and so do the API's
  `expires_at` and the controller's `slotsExpireAt`.
- **The controller did not say when the slots at an agent that refuses it
  expire**: `source_not_admitted` and `not_registered_at_agent` (after the
  cluster has held a slot there) said only what to run on the server, while
  the slots there were not renewed — a day of refusals by source in round 4
  ended with no warning. They now add "the slots of this cluster there
  expire in … (at … UTC)", as `agent_unreachable`, and that they expired;
  `slotsExpireAt` was already set.
- **A recreated object went `critical` for ~14 s** (round 4): deleted and
  applied again at once, while the previous object's pods were still
  terminating, the object showed `critical` `NoHealthyTunnels` →
  `NoInstances` → `NoInstancesReachable` before `AwaitingRegistration`; a
  new object never did. The new controller could not take the pod lists
  that tell its own instances from the previous object's within the 3 s its
  first poll cycle waits (the network admits a new controller pod to the
  API late), so it polled every pod in DNS, the previous object's included:
  their tunnels had been healthy, so "starting" no longer applied, and the
  StatefulSet not known yet made the empty DNS answer that followed
  `NoInstances`. Now, while those lists are not taken (with `object_uid`
  and a scaling block, as the operator writes them), the controller polls
  no instance — for at most the startup window (`poll.stale_after`), then
  every instance found, as before — and a StatefulSet not known yet for
  that reason, within that window and before any instance answered, counts
  as a new object's. The object stays `unknown` (`ControllerStarting`,
  `NoAnswerYet`, `TunnelsStarting`) until its own instances and the agent
  answer. The e2e step `firststart` now also deletes the object and applies
  it again at once and checks: never critical, no Warning event of the new
  object, never `ok` before its registration, never the previous key.
- **A false `OwnedByOther` Warning on re-creation** (round 4): an object
  deleted and applied again at once found the RoleBinding of the deleted
  one (same name, the old UID) not collected yet and said "RoleBinding
  watari-controller already belongs to another object (Egress/watari)". An
  object whose controlling owner is an Egress of the same name with another
  UID (necessarily the deleted one), or that is being deleted, is now left
  to the garbage collector: the operator waits quietly — `Reconciled` False
  with the new reason `WaitingForPrevious`, a Normal event, retried every
  2 s — and creates its own once it is gone. One check for every kind it
  creates (StatefulSet, Deployment, Services, ConfigMaps, ServiceAccount,
  RoleBinding, NetworkPolicies, PDB…). The generated Secrets, which the
  operator may only create, never read, are waited for too when the object
  has found another dependent of the deleted one: the deleted object's
  client key is then not taken as this object's. Still there after 2 min:
  `OwnedByOther` (Warning), untouched (a Secret: used, as before).
  A live owner of another name is `OwnedByOther` at once, as before.

## v1.9.0-rc.5 — 2026-12-14

Findings of the third round on 1.9.0-rc.4 (a real VPN server, an object of
two instances deleted and created again, registered late). **Upgrading**
from 1.8.0 is as for rc.1 (see its section); from an rc it is the same
`helm upgrade` and promotion (no CRD change). The controller configuration
gains `object_uid` (written by the operator); `/status` only gains
`controller.object_uid`; a controller that does not report it is taken at its
word, as before. The agents are updated whenever it suits
(`sh install.sh -p -S -v 1.9.0-rc.5`); with an older agent everything works,
but `bannin rejected` does not list refused keys.

### Added

- **`bannin rejected` lists refused keys and certificates** (round 3): an
  address can be admitted while the key (pinned) or certificate (ca) it
  presents belongs to no client — a cluster not registered yet, or an object
  deleted and created again with a new key. Such refusals were only in the
  agent log (`rejected: client not allowed`), and `bannin rejected` showed
  the address as "admitted by the config now". A second table now lists
  them: address, key fingerprint (or CN and URI SANs), first and last seen,
  count, and whether the key is registered by now; under it the command for
  each — `bannin client add -update` of the client registered for that
  address (its key changed), or a new client; the object's
  `status.peers.registerCommand` has the exact command. `-json` gains
  `identities` (`reason: identity`); `sources` is unchanged. Kept like the
  source list (the last 32, those of the last day across a restart). Needs
  the agent of this release.
- **The controller tells whose it is**: `/status` `controller.object_uid`
  and the `/healthz` header `X-Watari-Object-Uid`, from the new controller
  configuration key `object_uid` that the operator writes (the UID of the
  Egress object). See the fixes below.

### Fixed

- **A recreated object showed the previous object's state** (round 3): after
  `kubectl delete egress` and an apply under the same name, for ~3 s
  `kubectl get egress` showed `ok 2/2` and `registerCommand` carried the
  deleted object's key. The controller Service still reached the previous
  object's controller pods (terminating), and the operator took their
  answer; that also set `firstReadyTime`, so the start reasons that followed
  were written as Warning events. The operator now takes the state only from
  a controller that reports this object's UID (one that reports none — older
  than 1.9.0-rc.5 — as before) and shows the state of a controller that has
  not answered yet meanwhile; its memory of an object is bound to the UID.
  The controller replicas of another object are not peers in the leader
  election.
- **The new controller polled the previous object's instances** (round 3):
  the pods of a deleted object of the same name stay in the DNS of the
  headless Service while they terminate. The controller counted their
  healthy tunnels as its own, so after the registration the verdict was
  `critical` `NoHealthyTunnels` instead of `TunnelsStarting`. With
  `object_uid` and a scaling block (the operator's default) it does not poll
  an instance pod owned by a StatefulSet (or DaemonSet) of that name other
  than its object's, nor takes such a StatefulSet for its own.
- **False alarms on an ordinary first start** (round 3; the rc.4 fix covered
  only the moment before the first tunnel): after the registration the
  object went `critical` → `degraded` `InstancesMissing` →
  `InstanceNeverAnswered` → `InstanceNotReady` → `ok`, with a Warning event
  for each. Within the start window (3 min from the later of the controller's
  start and the agent's admission), while the verdict has never been ok and
  no instance says it was healthy before the controller started, the
  instances not there yet, not answering yet, not ready yet or waiting for
  their slot are notes, and the verdict is `unknown` `tunnels_starting`
  ("the egress is starting: 1 of 2 instances are ready…"): `Ready` False with
  `TunnelsStarting`, `Degraded` False, a Normal event, no alert. So is a new
  object (its StatefulSet created at most 3 min before the controller
  started) whose instances are not there or do not answer yet, which was
  `critical` `NoInstances`. A start that does not complete within the
  window, any other problem, an egress that was ok once or up before the
  controller started are reported as before.
- **The second instance waited 30 s for its slot** (round 3: 31 s): only the
  first poll cycle triggered a reconciliation of the slots; an instance that
  appeared later waited for the next one (`accounts.interval`, 30 s). A poll
  cycle that brings an instance the last reconciliation did not see now
  reconciles at once: a new or recreated pod gets its slot and parameters
  within a poll cycle. (Why the second pod itself appeared only after the
  registration: its name was still taken by the previous object's pod,
  which was terminating, and the Kubernetes StatefulSet controller retries
  the creation with a growing backoff; it created the pod when the first
  pod's readiness changed. An object created fresh starts both at once.)
- **"expire in 1d" with 23 h 56 min left**: the time left before the slots
  at an unreachable agent expire was rounded up; it is rounded down now
  ("23h"; whole hours above an hour, minutes below, seconds in the last
  minute).
- **`bannin client remove -name NAME`** failed with "flag provided but not
  defined: -name"; it works now, and the usage shows the positional form
  `bannin client remove [-config F] [-delete-slots] [-yes] NAME`.
- **The agent log repeated identity refusals**: each refused handshake added
  `http: TLS handshake error from …: client not allowed` lines next to the
  once-a-minute `rejected: client not allowed … repeated=N`. Those lines are
  dropped; other handshake errors are logged once a minute per address and
  error.
- **`bannin client add -update` with unchanged content** said the service
  applies the change ("config reloaded and applied") while the service
  logged that nothing changed. It now writes nothing and says nothing
  changed. The agent logs `config reloaded: no changes` (was `… no changes
  applicable live`), and `config reloaded: changes need a restart, nothing
  applied` when only restart-only fields changed.
- **The agent installer says when it replaces the systemd unit**: a unit
  that differed from the one shipped was replaced with only "installed
  /etc/systemd/system/bannin.service". The previous unit is now kept as
  `bannin.service.bak`, `systemctl daemon-reload` runs, and the message says
  so and points to a drop-in (`systemctl edit bannin`). An identical unit is
  neither touched nor mentioned.

## v1.9.0-rc.4 — 2026-12-13

Findings of the second round on 1.9.0-rc.3 (a real VPN server).
**Upgrading** from 1.8.0 is as for rc.1 (see its section); from an rc it is
the same `helm upgrade` and promotion (the CRD gains
`status.servers[].slotsExpireAt`). The agents are updated whenever it suits
(`sh install.sh -p -S -v 1.9.0-rc.4`); with an older agent everything works,
but `bannin client add` there is applied by the agent's own 10 s poll and
`bannin rejected` lags as before. `/status` and the CRD status only gain
fields; the issue kind `tunnels_starting` (reason `TunnelsStarting`) is new.

### Changed

- **A silent agent is retried at least once a minute** (`accounts.retry_max`
  defaults to `1m`, was `5m`; round 2 measured 4 m 16 s between fixing a
  firewall and the reconnection). An agent that does not answer at all is
  retried 30 s, then every minute; the reconnection comes within 1.5 min of
  the fix. The 10 s retry of an agent that refuses is unchanged; the same
  limit applies to the per-slot retries. An explicit `retry_max` in a
  hand-written controller config is kept.

### Added

- **The controller says when the slots at an unreachable agent expire**
  (round 2): while an agent cannot be reached the leases are not renewed,
  and when they run out (a day by default) the agent deletes the slots and
  the tunnels die with no warning before. `agent_unreachable` now adds
  "the slots of this cluster there expire in 18h (at … UTC) unless the agent
  is reached: then the agent deletes them and the tunnels through this
  server stop" (the agent's own expiry; for an agent that does not tell
  one, the last confirmation plus its lease). It is a note while more than
  a quarter of the lease or 6 h (whichever is smaller) is left, then
  degraded (`Ready` reason `AgentUnreachable`, a Warning event), and says
  so when they have expired. New fields: `/status`
  `upstreams[].agent.slots_expire_at`, the CRD `status.servers[].slotsExpireAt`
  (the chart's CRD is updated by `helm upgrade`), the web UI ("Slots
  expire") and the text view. The per-slot `account_lease_expiring` is not
  repeated for such an agent.

### Fixed

- **A false `critical` and outage between the registration and the
  tunnels** (round 2 of rc.3): the moment the agent admitted a cluster that
  had waited for its registration, and before the instances got their slots
  and brought the tunnels up (seconds), the object showed `critical`
  `NoHealthyTunnels`, and after a wait longer than `alert.hold` the
  controller logged `outage` at once (a configured alert fired at the moment
  of a successful registration). Two causes: an `unknown` verdict (the wait)
  did not end the alerter's critical stretch, so a critical cycle before the
  wait counted it towards `alert.hold`; and "no healthy tunnel" did not tell
  a first start from a loss. Now an `unknown` cycle restarts the count of
  `alert.hold`, and while no tunnel has ever been healthy (none reported to
  the controller since it started, none by an instance's own word since it
  started) for less than 3 min from the later of the controller's start and
  the agent's admission, the verdict is `unknown` with the new issue kind
  `tunnels_starting` (the object: `Ready` False, reason `TunnelsStarting`,
  `Degraded` False, a Normal event) — no alert. Tunnels that were healthy
  and are lost, a start that does not complete within 3 min, and an agent
  that refuses or cannot be reached stay critical as before.
- **The agent applies `bannin client add` / `remove` at once** (round 2:
  9.5 / 7.6 / 4.7 s measured, half of the registration delay): the command
  now tells the running service on its local port (`POST /reload` on
  `listen.local`, which only makes it check its config files), and the
  service checks the files every second instead of every 10 s (a hand edit).
  The command says what is true: told and applying now; an older service
  (404) applies it by its own poll within 10 s; nothing answering is said as
  such and the command still succeeds. The 10 s interval had not changed
  since 1.8.0: the 1.2–1.5 s seen on rc.1 were the phase of the poll.
- **`bannin rejected` lagged up to a minute** (LAST SEEN, CONNECTIONS): the
  agent wrote the list it reads only for a new address and once a minute;
  now within a second of each refusal (at most a write a second), and on
  shutdown. The log line stays once a minute.
- **`bannin rejected` also says what to do when a registered cluster
  connects from a new address** (its nodes or NAT changed): the same
  command with `-update` and all its addresses.
- **`bannin keygen` over ssh with `2>&1` could print the fingerprint before
  the explanation** (separate pipes forwarded by sshd in the order it reads
  them); it is reliably the last line now, and stdout still holds it alone.
- **The quick start manifests name their namespace** (`metadata.namespace:
  watari`, `egress` in the example with several objects), next to the `-n`
  of the command: a manifest copied and applied without `-n` no longer
  lands in `default`.

## v1.9.0-rc.3 — 2026-12-13

rc.2 was tagged but not published; rc.3 = rc.2 + this fix. Upgrading is as
for rc.2 (see its section).

### Fixed

- **A connection reset during connect from an agent that closes a
  not-admitted connection was reported as an unreachable agent** (a Warning
  `AgentUnreachable` instead of awaiting the registration, on Linux): the
  agent's source filter closes such a connection right after accepting it,
  and when the reset arrives before the client's `connect()` returns, the
  dial itself fails with `connect: connection reset by peer`. That form now
  counts as the source refusal; a refused connect (nothing listens), a
  timeout, no route and DNS stay unreachable.

## v1.9.0-rc.2 — 2026-12-13

Findings of the first round on 1.9.0-rc.1 (a real cluster and VPN server,
both modes). **Upgrading** from 1.8.0 is as for rc.1 (see its section);
from rc.1 it is the same `helm upgrade` and promotion. The agents are
updated whenever it suits (`sh install.sh -p -S -v 1.9.0-rc.2`); with an
agent of 1.8.0 or rc.1 everything works, but while a cluster waits for its
registration that agent logs each refused handshake (this controller asks
every 10 s), which the agent of this version rate-limits. `/status` and the
CRD status only gain fields; `kubectl get egress` gains the REASON column.

### Changed

- **`kubectl get egress` shows REASON by default** (the reason of the
  `Ready` condition: `AllHealthy`, `AwaitingRegistration`, …, between
  ROLLOUT and AGE; it was only in `-o wide`, which keeps MODE). A script
  that reads the default columns by position sees one more; `-o jsonpath`
  and `-o custom-columns` are not affected.
- **`install.sh` on an update says what it replaced**: `updated bannin
  v1.8.0 → v1.9.0-rc.2` (it printed the line of a first installation) and
  that the configuration, keys, clients and state were not touched; on the
  version already running, `already at bannin v<version>`.

### Fixed

- **A refusing agent read as unreachable now and then** (a Warning
  `AgentUnreachable` while an object waited for its registration, frequent
  with the 10 s retry): the agent refuses by closing the connection, and
  the controller recognised only some of the forms the client then reads.
  A broken pipe or a reset while writing (the ClientHello, the HTTP/2
  preface) and HTTP/2's "client conn could not be established" now count
  too — by the source filter before the handshake reached the agent, by
  the key after it; a connection never made, DNS and timeouts stay
  unreachable. The reported cause changes from one failure to another only
  when two consecutive attempts agree, so one odd attempt changes no reason
  and writes no event.
- **`status.reason` (the REASON column) follows the headline in every
  state**: it is the reason of the `Ready` condition, also when the
  operator keeps the last known state through a controller restart from a
  status that had none (`kubectl get egress` showed an empty REASON while
  `conditions[Ready].reason` said `AwaitingRegistration`).
- **Agent quick start: one numbering**: the hint of `install.sh` uses the
  README's step numbers (it said "-client-ca FILE in step 1" where step 1 of
  the README is the installation), gains the "go live" step and names the
  choice of the mode in the config step, as the README's quick starts now
  do too. `bannin check` warns when a client CA is installed but
  `tls.mode` is `pinned` (the CA is not used).
- **CA quick start**: after `bannin keygen … -client-ca FILE` the command
  and the README say that FILE is no longer needed (the agent reads its
  copy).
- **`bannin client add` without `-source`** (the common `allowed_sources`
  empty) leads with the refused addresses and the command to run, the
  reason last in one short line, instead of starting with the config's
  validation error. **`bannin rejected`** prints its closing advice only
  while a listed address is still refused; "admitted" is computed when the
  list is read (`-json` gains `checked_at` and `config_error`).
- **`bannin rejected` was empty after an agent restart or update**: the
  service now takes back the refusals of the last 24 hours from
  `<state dir>/rejected.json` at its start instead of overwriting the file
  with the new ones; the text of an empty list no longer says "since it
  started".

- **Silence after `bannin client add`**: the slots came 31–110 s after the
  registration, because the controller backed off from an agent that
  refused it (30 s, 1 min, 2 min, … up to `retry_max`), so the longer the
  object had waited, the longer the person who had just run the command
  saw nothing. An agent that answers and refuses for a cause fixed on the
  server — the cluster not registered (`awaiting_registration`,
  `not_registered_at_agent`), its address not admitted, or a slot refused
  for a slot limit, a full server, a cluster not allowed, exhausted
  addresses or read-only mode — is now asked every 10 s (or
  `accounts.interval` if shorter) for as long as it refuses, between the
  regular reconciliations and only that agent: the slots follow the fix
  within seconds. An agent that does not answer keeps the backoff. The
  controller logs such a refusal as one WARN, then an INFO a minute (a
  refusal no longer reads as a new error when the transport says EOF one
  time and a reset the next), a refused slot as a WARN at most once a
  minute, and tells the waiting instances once per interval. The agent of
  this version rate-limits its log of these refusals (see
  `bannin/CHANGELOG.md`); a 1.8.0 agent logs every refused handshake
  (`rejected: client not allowed`), six a minute per controller replica
  while the cluster waits. The e2e `ca` step registers after the object
  has waited 3 minutes and asserts the slot within 20 s.

- **A starting instance of a rollout read as broken** for a few seconds
  (verdict `degraded`, READY 1/2, a Warning `InstanceNotReady: … no
  healthy tunnels`): seen during the operator upgrade on a real server,
  where the canary's tunnel takes a few seconds to come up. The successor
  pod existed and was starting, and the report of a controller replica that
  had not evaluated since (the follower between two of its evaluations, or a
  controller just replaced by the upgrade, which had not evaluated at all)
  did not know it was part of a rollout. The report now derives it from the
  fresh lists in both modes: a pod on the target version, created within
  the start grace (the verification time with a controller-run rollout),
  not ready and never ready since its creation, while other pods of the set
  are still on another version, or while the last evaluation named it as
  the instance being verified, evicted or next. A pod recreated outside a
  rollout is still reported at once. The end-to-end upgrade step now runs
  with a VPN server that applies new peers late (`E2E_UPGRADE_PEER_DELAY`,
  8 s), so it would catch this.

## v1.9.0-rc.1 — 2026-12-13

**Upgrading from 1.8.0.** In place: `helm upgrade` to the 1.9.0 chart with
`--reset-then-reuse-values`, then promote the canary of every object (the
command is in `status.rollout.hint`). Nothing is registered again: the peers
cluster, the controller's client key and the slots at the agents stay; an
object whose client certificate comes from a CA, registered by hand with
`-uri` under 1.8.0, keeps that registration and now prints the `-uri`
command itself. The agents on the VPN servers are updated whenever it
suits (`sh install.sh -S -v <version>`): a 1.8.0 agent works with this
controller, which then repeats its own identification in the `-update`
commands. **On by default after the upgrade:** the admission policies, in
`[Warn, Audit]` (they report and never refuse), and the operator
NetworkPolicy (ingress to port 9090 only). To keep them off set
`admissionPolicy.enabled=false` and `networkPolicy.enabled=false`; an
install with namespace rights only must set `admissionPolicy.enabled=false`;
a release that had `admissionPolicy.enabled: true` (then `Deny`) sets
`admissionPolicy.validationActions={Deny}` to keep denying. **Removed:**
`scaling.mode: per-node` and the rollout scheme with `RollingUpdate` and
`partition`. Neither is reachable under the operator, so an installation
under it is not affected; in an installation without the operator a
controller configuration that still says `per-node` is refused (`-check`
fails, the controller does not start with it, a running one keeps its
previous configuration on reload), and a StatefulSet with an update
strategy other than `OnDelete` gets `rollout.blocked_by: update_strategy`
and the warning `statefulset_update_strategy` while Kubernetes keeps
updating it by itself (see Removed for how to move). `/check` answers 400
to a parameter it does not know. New waiting states instead of failures:
`AwaitingRegistration` for an agent that has not registered the cluster
yet, `introducing` for a server being added, `leaving` for a server removed
while its slots are released. `/status` and the CRD status only gain fields.

### Security

- **Hardening on by default** (#36): the chart's admission policies, which
  limit what the operator's and the controllers' ServiceAccounts may write,
  and the operator NetworkPolicy are installed by default, the policies in
  `[Warn, Audit]` (they report, never refuse). See Changed for what an
  upgrade turns on and how to enforce them with `[Deny]`.

### Changed

- **`/check` answers 400 to a parameter it does not know** (it used to
  ignore it): a misspelt parameter no longer yields a false ok (#29). The
  accepted parameters are `level`, `wait`, `instance`, `upstream`,
  `version`, `converged`, `settled`, `rollout`, `release` and `lang`; the
  400 answer lists them.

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
  `client_identity`. With a controller of 1.8.0 the operator prints the
  `-key` command as before.
- **Waiting for the registration is not a failure** (#32). An agent at
  which the cluster has never held a slot and that does not let it in yet
  (a new object, a server just added) is the issue
  `awaiting_registration`: a note while other tunnels work, `unknown`
  (not `critical`, no alert) while none does; the object shows `Ready`
  False with the reason `AwaitingRegistration`, `Degraded` False and only
  Normal events. Once the cluster has held a slot there, a refusal is
  `NotRegisteredAtAgent` / `AgentSourceNotAdmitted` as before. The operator
  now writes `servers[].held` into the controller configuration for a
  working object too (it did only on deletion).
- **Adding a server to a working object raises no warnings** (#34). A
  server that has never been healthy on all its instances is being
  introduced (added while the controller runs, or a managed server at
  whose agent the cluster has never held a slot) while its agent awaits
  the registration or within the start grace (`scaling.start_grace`, 3
  min): its `upstream_not_configured`, `upstream_down`, `upstream_partial`
  and `account_pending` are not raised, a `planned_change` note and the
  planned change `server_added` say what is going on, the verdict stays
  `ok`. `upstreams[].introducing` in `/status`,
  `status.servers[].introducing`, one Normal event `ServerAdded` and one
  `ServerIntroduced`. The instances report the loss of an upstream added
  to their configuration only after it has been healthy once or 3 minutes
  have passed.
- **`account_pending` counts from when the agent lets the controller in**
  (#35): the time a person had not yet registered the cluster, and the
  time the agent refused a slot, are not counted; no warning in the
  reconciliation in which the registration succeeds.
- **`bannin egress` prints `agent.pins` whenever the agent certificate is
  self-signed** (#30), also in `ca` and `mixed` modes; the
  `spec.peers.caSecretRef` hint only for a CA-issued one. `bannin check`
  says how a controller verifies the agent.
- **Chart defaults: the admission policies and the operator NetworkPolicy
  are on** (#36). `admissionPolicy.enabled` and `networkPolicy.enabled` are
  `true` by default. The policies come with the new value
  `admissionPolicy.validationActions`, by default `[Warn, Audit]`: a
  violation is reported (a warning that the operator logs as `Kubernetes API
  warning`, an audit annotation, the API server's
  `apiserver_validating_admission_policy_check_total`) and never refused,
  so turning them on cannot stop the reconciliation of an egress; set
  `[Deny]` to enforce them once the log is clean. The operator
  NetworkPolicy admits only the service port 9090 (metrics, probes) and
  leaves egress open (`docs/operator.md`, "The operator NetworkPolicy").
  **An upgrade of a release that relied on the old defaults turns them
  on**: to keep them off set `admissionPolicy.enabled=false` and
  `networkPolicy.enabled=false`. The policies are cluster-wide objects: an
  install with namespace rights only (`watch.mode: own` without the CRD and
  node access) must set `admissionPolicy.enabled=false`, or the upgrade
  fails with a permission error. **A release that set
  `admissionPolicy.enabled: true` before** had them in `Deny` and now gets
  `[Warn, Audit]`: set `admissionPolicy.validationActions={Deny}` to keep
  denying.
- The admission policies follow the operator where it is told to accept
  more: with `allowUnsafeSecurityContext` their security context rules
  (privileged, privilege escalation, added capabilities, procMount,
  Unconfined profiles) are left out, as the operator's own check is; and
  the label `app.kubernetes.io/managed-by` is no longer required of
  Services, whose labels `spec.proxy.service.labels` may replace (the Egress
  owner still is). Before, such valid objects were refused under the
  policies.

### Added

- **The agent tells a client how it is identified** (#30): `limits` of
  `GET /v1/peers` gets `uri`, `cn`, `public_key_sha256` of the caller's own
  entry (fields only added; a controller of 1.8.0 ignores them).
- **`bannin rejected`: the source addresses the agent refused recently**
  (#33): the last 32 distinct addresses with times and counts
  (`<state dir>/rejected.json`); `bannin client add` without `-source`
  shows them with the command to run. Nothing is admitted by itself. The
  messages with the register command say where `<address>` is found:
  `bannin rejected` on the VPN server, or the agent log line `rejected:
  source address not allowed`.
- **A quick start for the recommended setup** (#31): a client certificate
  from a CA, the agent's own key pinned by the cluster — "Quick start:
  client certificate from a CA" in `bannin/README.md`, the cluster side in
  `docs/operator.md` ("Client certificate from a CA") and step by step in
  `docs/reference.md`. `bannin keygen … -client-ca FILE` installs the
  client CA with the right owner and mode and prints the config lines; the
  example config has the block ready; the `install.sh` hint names the
  choice of mode.
- The operator logs the warnings the Kubernetes API server returns with a
  response (`"msg":"Kubernetes API warning"`, with the method, the path and
  the text): an admission policy in `Warn` mode, a deprecated API.
- End-to-end run (`hack/e2e-k3d.sh`): the step `upgrade` (first in the
  default order) upgrades a release of the **published** chart
  `E2E_FROM_VERSION` (1.8.0), installed with default values, to the chart and
  image of the tree with `helm upgrade --reset-then-reuse-values`, with a
  fixed and a daemonset object carrying traffic, the fixed one in CA mode as
  production runs it (a client certificate from a CA, the agent in mixed
  mode, registered by hand with `-uri`; `E2E_UPGRADE_CA=0` keeps everything
  pinned): no failed request through the proxies, no new registration at
  the agent (peers cluster, client key, slots unchanged; the `-uri`
  registration survives and is now printed), promotion with the command of
  `status.rollout.hint`, the old ConfigMaps retired, no unexpected Warning
  event, the admission policies of the defaults never refuse or warn. When
  the released chart or image cannot be pulled the step is skipped and the
  final line says so; `E2E_REQUIRE_UPGRADE=1` makes that a failure.
  `E2E_OLD_AGENT=1` runs the released agent (checked against the
  release's `SHA256SUMS`) with the tree's controller. New steps `ca` (a
  client certificate from a throw-away CA: `AwaitingRegistration`, the
  `-uri` command works as printed, a reissue with a new key changes
  nothing) and `addserver` (a second VPN server added to a healthy object:
  no Warning event, one `ServerAdded` and one `ServerIntroduced`). The run
  waits for a usable cluster (every node Ready, CoreDNS available and a
  name resolved from a pod), retries every image and chart pull (5 times,
  15 s apart) and can have the nodes pull docker.io images through a mirror
  (`E2E_REGISTRY_MIRROR`). The e2e workflow has the inputs `from_version`,
  `upgrade_modes`, `old_agent`, `registry_mirror` and `require_upgrade`
  (on by default: in the workflow a skipped upgrade step is a failure), and
  runs every step when `steps` is empty (its default now).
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

### Removed

- **`scaling.mode: per-node`** (#28), deprecated in 1.8.0. It is reachable
  only through the controller configuration of an installation without the
  operator (the `Egress` API offers `fixed` and `daemonset`). A
  configuration that still says `per-node` is refused: `-check` fails, the
  controller does not start with it, and a running controller that meets
  it on reload keeps its previous configuration (`controller.config_error`
  says why). With it go the warning `scaling_mode_deprecated` and the
  `blocked_by` codes `nodes_unknown`, `nodes_stale`, `no_gain`, the issues
  `scaling_clamped`, `scaling_nodes_stale`. The `/status` fields
  `scaling.deprecated` and `scaling.clamped` stay (fields are only added)
  and are always `""`. **How to move:** set `scaling.mode: daemonset` (one
  instance on every suitable node, a real DaemonSet derived from the
  StatefulSet template and run by the controller); `min` and
  `node_selector` keep their meaning, remove `max`. The switch happens
  without an interruption (`docs/reference.md`, "Switching modes"); an
  installation under the operator is not affected.
- **The previous rollout scheme** (#29): a StatefulSet with
  `updateStrategy: RollingUpdate` and `partition`, rolled out by
  Kubernetes step by step while the controller only reported it. The
  controller-run rollout (`OnDelete`: canary, verification, promotion gate,
  the rest one by one) is the only scheme; the operator has always rendered
  `OnDelete`, so only a hand-written StatefulSet of an installation without
  the operator can still have another strategy. The controller now treats
  that as a configuration problem: `rollout.phase: blocked`,
  `rollout.blocked_by: update_strategy` and the warning
  `statefulset_update_strategy` saying how to fix the manifest. It does not
  follow `partition`, evicts nothing and no longer holds scaling back with
  `blocked_by: rollout` for it; Kubernetes keeps updating such instances by
  itself. Gone: `rollout.mode` and `rollout.phase` `partition`.
  `scaling.actual.partition` stays in `/status` as information (the value
  read, or 0). `/check` keeps `version=` and `converged=1` (they look at
  the versions the instances report, under any scheme) and now answers an
  unknown parameter with 400 and the list of the known ones instead of
  ignoring it. **How to move:** in the StatefulSet manifest set
  `updateStrategy: {type: OnDelete}` and remove `rollingUpdate`; release
  versions by changing the image in git and promoting the canary
  (`rollout.promote`, `/check?rollout=canary|done&release=…`) instead of
  `deploy-canary` / `deploy-all` with `partition`.

### Fixed

- The controller's `/metrics` failed as a whole (a recovered panic) while a
  tunnel was absent on an instance (the upstream not in its configuration):
  the exit metric read the absent tunnel's exit.
- Documentation: the agent is updated with `sh install.sh -S -v <new
  version>` (the signature checked) everywhere; `docs/operator.md` and the
  closing note of `bannin/README.md` gave it without `-S`.
- A tunnel whose slot the agent refuses because it does not know this
  cluster said "the agent does not know this cluster's key" in its status
  and in the planned-change phase even when the agents recognise the
  controller by its certificate's URI SAN or Common Name (CA mode): the
  short text now names the certificate identity
  (`accounts.client_identity_kind`).
- Operator: an Egress with the AppArmor annotation
  `container.apparmor.security.beta.kubernetes.io/*: unconfined` in
  `spec.copies.podAnnotations` was applied and then refused by the chart's
  admission policy, so the object did not say why its pods did not change.
  The operator now refuses it itself (`Reconciled=False`, reason
  `InvalidSpec`, the same text as the other unsafe security-context
  settings) unless `allowUnsafeSecurityContext` is on.
- Documentation: `docs/operator.md` did not list the event reasons
  `SecretCreated`, `VerdictDegraded`, `SlotsReleasing`, `SlotsReleased` and
  others; it now has a table of every event reason the operator writes
  (type and when), and a test keeps it complete against the source.
- An object waiting for its registration at an agent still got one
  instance-side `managed_waiting` notification after `managed.alert_after`:
  the instance cannot know the agent refuses the cluster. The leader now
  tells the waiting instances so (`PUT /v1/tunnels/{upstream}/awaiting`, an
  additive endpoint; the instance shows it as
  `managed.awaiting_registration_until`), and they hold the notification
  while it is said, counting the wait from the last word. Instances of
  1.8.0 have no such endpoint and notify as before.
- **Removing a server releases its slots** (#43). A server removed from
  `spec.servers` of a working object left the instances' slots at its
  agent until their lease ran out: the controller forgot the server at once
  and sent no delete, the object was `ok` without an event. Now the
  operator keeps the removed server's agent address, name and fingerprints
  in `status.peers.leaving` (written before the new configuration is
  applied, so an operator or controller restart does not lose it; never a
  secret) and lists it in the controller configuration as
  `accounts.leaving`; the controller waits until no instance reports the
  server (at most 3 minutes), then releases the cluster's slots there, as
  the deletion of the object does, and reports it in `/status`
  `accounts.leaving` (an additive field). Meanwhile it is a planned change
  (`server_removed`), the verdict stays `ok`, `status.peers.slotsHeldAt`
  keeps the server, and the events `SlotsReleasing` / `SlotsReleased` name
  it; bounded by `spec.deletion.timeout`, after which the Warning
  `SlotsReleaseTimeout` names the slots that may be left and the cleanup
  command; `spec.deletion.releaseSlots: false` applies. A server added back
  before the release keeps its slots; a renamed server (the same agent URL)
  releases nothing. Removing the last managed server releases its slots
  too: the controller keeps the `accounts` block (with only the leaving
  server; `accounts.servers` may be empty then) and the client key pair
  until the release is over. A 1.8.0 controller (only during an upgrade:
  it reads its own generation's configuration) does not release a removed
  server; the operator then stops at the timeout with the Warning. The web
  UI lists the servers being removed. Closes #43.
- A controller replica that did not evict a pod itself (the follower, of
  the two the chart runs) could report an instance being recreated by a
  rollout as missing (`instances_missing`, verdict degraded, a Warning
  `InstancesMissing` on the object) for up to one evaluation interval: when
  the old pod was gone before that replica's next evaluation and the
  successor was not created yet. Seen in the end-to-end upgrade of a
  daemonset-mode object during the promotion. The report now covers the
  instances whose pod an active controller-run rollout is replacing by the
  fresh pod list (terminating or gone), in both modes.
- A text relayed from another process (an instance's `/status`, the
  leader's `/v1/replica`) rendered as empty the part of it that was a
  nested message with a code this binary does not have (a peer of another
  version during an upgrade); it now falls back to the text as received.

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
