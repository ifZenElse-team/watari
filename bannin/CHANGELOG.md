# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project uses
[Semantic Versioning](https://semver.org/). Machine-readable parts — the API
protocol (`api/openapi.yaml`), error and result codes, the Go package
`client`, config keys — change only backward-compatibly within a major
version.

## [Unreleased]

## [1.10.2] — 2026-12-22

Released together with watari 1.10.2. Updated in place from 1.10.1 or 1.10.0
(`sh install.sh -S -v 1.10.2`), or from a 1.10.0 candidate, 1.9.3, 1.9.2,
1.9.1, 1.9.0 or 1.8.0 (the notes of 1.10.0 and 1.10.1 apply as well): config,
keys, clients, state and slots are kept; no new config key, and the API
(protocol 1.4) is unchanged. Or keep the agent you run: a watari controller
of 1.10.2 works with agents of 1.8.0 to 1.10.1 (those older than 1.10.0
without their metrics). A watari controller of 1.8.0 to 1.10.1 works with
this agent.

### Added

- **The journal says what a registration, a deletion and a lease expiry
  change on the server** (#128): `reconcile: done` per action carried out and
  `drift` per slot found different, the records of the periodic
  reconciliation, with `op` (`put`, `delete`, `expire`). The slot the
  operation itself changes is not reported as drift. Before, a change of the
  interface made by a registration was visible only as its `audit` record.
  A registration that changes nothing and a renewal log nothing new. Log
  only: nothing else changes.

## [1.10.1] — 2026-12-21

Released together with watari 1.10.1. Updated in place from 1.10.0
(`sh install.sh -S -v 1.10.1`), or from a 1.10.0 candidate, 1.9.3, 1.9.2,
1.9.1, 1.9.0 or 1.8.0 (the notes of 1.10.0 apply as well): config, keys,
clients, state and slots are kept; no new config key, and the API
(protocol 1.4) is unchanged (`503 busy` is a code it already had). Or keep
the agent you run: a watari controller of 1.10.1 works with agents of 1.8.0
to 1.10.0 (those older than 1.10.0 without their metrics). A watari
controller of 1.8.0 to 1.10.0 works with this agent.

### Fixed

- **One client no longer holds the agent lock against the others** (#98).
  An API request waits for the lock at most 5 s, or until its client gives
  up, and is then answered `503 busy` with `Retry-After` — a code the API
  already had and the watari controller already shows as a passing note and
  retries. Before, a request waited behind every operation queued ahead of
  it, past its client's timeout. A registration that changes nothing (same
  key, PSK and label, and the last convergence left the slot on the server
  without drift) is answered from the known state without a single
  `docker exec`; only the confirmation is written, as by a renewal. Before,
  each such repeat ran about eight `docker exec` under the lock. A change
  made on the server meanwhile is repaired by the next reconciliation (at
  most `peers.reconcile_interval` later), not by the repeat.
- **`bannin rejected -json`** writes `<`, `>` and `&` as they are, like the
  other `-json` outputs, not as `\u003c`, `\u003e`, `\u0026` (#121). Field
  names and values are unchanged: a JSON parser reads the same output.
- **A pasted join token with a line break or spaces around it** is accepted
  (`POST /v1/join`); spaces around the argument of `bannin token revoke` are
  ignored as well (#121).

### Security

- **Connections to the API port are limited** (#98): at most a quarter of
  the open-file limit of the process at a time, within 16…256 (256 with
  `LimitNOFILE=1024` of the unit; logged as `max_connections` at start).
  Before, an allowed source could open connections until the process ran
  out of descriptors. Over the limit the next connections wait in the
  kernel's listen backlog; none is refused by the agent. No config key.
- **ca and mixed modes: a changed client CA or an expired client
  certificate applies to connections already open** (#98). The chain of a
  CA certificate is verified on every request against the current
  `tls.client_ca_file` and the time of the request, not only in the
  handshake: such requests get `403 unauthenticated` and the connection is
  closed (logged once a minute per key and address, `rejected: request on
  an open connection`). A connection whose client certificate expires
  within 5 minutes is closed after each response, so that the client
  reconnects with its renewed certificate before the old one expires.
  Pinned keys are unchanged (certificate validity is not checked for them).

## [1.10.0] — 2026-12-20

Released together with watari 1.10.0. Updated in place from 1.9.3, 1.9.2,
1.9.1, 1.9.0 or 1.8.0, or from a 1.10.0 candidate (`sh install.sh -S -v
1.10.0`): config, keys, clients, state and slots are kept; `rejected.json`
only gains a field (`chain_verified`), `bannin rejected -json` only gains
`identities[].placeholder` and `identities[].chain_verified`, and the API
(protocol 1.4) only an added path. Or keep the agent you run: a watari
controller of 1.10.0 works with agents of 1.8.0 to 1.9.3, only without
their metrics (they answer `GET /v1/metrics` with 404), and with those of
the 1.10.0 candidates. A watari controller of 1.8.0 to 1.9.3 works with
this agent.

### Added

- **`GET /v1/metrics`** on the API port (mTLS, any registered client):
  the agent's health and the calling client's own figures in the
  Prometheus text format (`bannin_client_slots`,
  `bannin_client_slots_limit`, `bannin_client_operations_total{op,result}`,
  `bannin_client_rejected_total{reason}` next to the agent-wide
  `bannin_build_info`, `bannin_read_only`, `bannin_slots`,
  `bannin_slots_limit`, `bannin_reconcile_total`,
  `bannin_reconcile_last_success_timestamp_seconds`, `bannin_drift`,
  `bannin_tls_certificate_not_after_timestamp_seconds`); nothing about
  other clients. The watari controller of 1.10.0 serves it on its metrics
  port, so the agent's metrics reach Prometheus without a new port or
  firewall rule on the server. The API protocol is 1.4 (`api/openapi.yaml`,
  only an added path); the local `/metrics` is unchanged.

### Security

- **`bannin rejected` no longer prints a ready key replacement for a
  registered client** (#104). A key refused from an address in a
  registered client's `allowed_sources` was offered as `bannin client add
  -update -name A -key <refused key> …` ("if its key changed, replace
  it"), although anyone able to connect from that address can present a
  key of its own. The fingerprint is shown with the warning to compare it
  with what the cluster itself reports (`status.peers.registerCommand`, or
  the controller's own output), and the command has `KEY` (`URI`, `CN` for
  a client known by certificate) in its place; `-json` gains
  `identities[].placeholder`. A client that is not registered at all still
  gets a ready command (`NAME`, `CLUSTER` to fill in) under the same
  warning.
- **Certificate names of a refused peer are cleaned** (#104): the CN and
  URI SANs of a certificate the handshake refused are stored in
  `rejected.json`, logged (`rejected: client not allowed`) and printed by
  `bannin rejected` with every control or format character escaped (ESC,
  newlines, bidi overrides: `\x1b`, `\n`, `\u202e`), at most 256
  characters each and 8 URIs; so is the `http` error-log message. In
  `mixed` mode they count as a registered client's names only when the
  certificate chained to the client CA (`rejected.json`:
  `"chain_verified"`, `-json`: `identities[].chain_verified`).
- **Refused handshakes with fresh keys are no longer logged without
  bound** (#113). The once-a-minute limit of `rejected: client not
  allowed` was per key, and the key is the peer's choice: a fresh
  self-signed key on every handshake was a record every time, from any
  address the agent admits. The records are now also bounded per address:
  at most 5 a minute, then one record `…: more refused handshakes from this
  address, not logged one by one` for the rest of the minute; the next
  record of the address carries `not_logged_before`. The limiter's table
  of keys is a hard cap now (4096): it is swept of old entries at most
  every 10 s instead of scanned on every new key, and the records of keys
  that do not fit are left out and reported once a minute (`log rate
  limiter full: …`, `not_logged`). The metric still counts every refusal.
- **`bannin check` reports an agent key readable by others in every TLS
  mode** (#114): the check of the key file's permissions
  (`check.key_world_readable`) ran in `pinned` and `mixed` modes only; with
  `tls.mode: ca` a key file of mode 0644 passed silently.

### Fixed

- **`bannin rejected` no longer lists refusals the service dropped at its
  restart** (#118). At its start the service takes back only the entries of
  `rejected.json` seen in the last 24 hours, but left the file as it was
  until the next refusal; on a quiet server the command, which reads the
  file, went on listing addresses and keys of a week before while the log
  said `list of rejected source addresses restored … sources 0`. The
  service now rewrites the file right after a restore that left anything
  out (the log record gains `dropped`), and `bannin rejected` and `bannin
  client add` without `-source` leave out an entry not seen for 7 days, the
  age at which the running service drops it from the list (a file the
  service has not rewritten for a while, a stopped agent's, one of an
  older agent). The file's format and the fields of `-json` are unchanged.

## [1.9.3] — 2026-12-15

No change in the agent; released together with watari 1.9.3. Updated in
place from 1.9.2, 1.9.1, 1.9.0 or 1.8.0 (`sh install.sh -S -v 1.9.3`), or
keep the agent you run: a watari controller of 1.9.3 works with agents of
1.8.0 to 1.9.3.

## [1.9.2] — 2026-12-15

No change in the agent; released together with watari 1.9.2. Updated in
place from 1.9.1, 1.9.0 or 1.8.0 (`sh install.sh -S -v 1.9.2`), or keep
the agent you run: a watari controller of 1.9.2 works with agents of
1.8.0 to 1.9.2.

## [1.9.1] — 2026-12-15

Updated in place from 1.9.0 or 1.8.0 (`sh install.sh -S -v 1.9.1`):
config, keys, clients, state and slots are kept. A watari controller of
1.8.0, 1.9.0 or 1.9.1 works with this agent; the `-json` outputs only gain
fields. The new file `<state dir>/clients-seen.json` starts empty (a 1.9.0
agent ignores it after a downgrade).

### Added

- **`bannin client list` shows when each client last reached the agent**
  (#52): a LAST SEEN column with the time of its last admitted request
  (reads included) and its source address; `-json` gains `last_seen`,
  `last_source` and `seen_since`. The service keeps it in memory and writes
  `<state dir>/clients-seen.json`: a new client or address within a second,
  later requests of the same client at most once a minute, once more at
  stop; restored at start. No log line per request. `bannin check` warns
  about a client that holds slots and has not reached the agent for longer
  than a quarter of `peers.lease_ttl` (6 h by default).

### Fixed

- **`bannin rejected`: "admitted by the config now, but its key is
  refused"** was said after that key was registered (#53), driven by an
  older refused key of the same address. The row now counts only a key not
  registered by now, not superseded, and refused at or after the address's
  last refusal. An older key of a client that has since had a newer key
  registered from the same address is shown as superseded, without a
  command (`-json`: `superseded`, added).

## [1.9.0] — 2026-12-15

Updated in place from 1.8.0 (`sh install.sh -S -v 1.9.0`): config, keys,
clients, state and slots are kept. A watari controller of 1.8.0 or 1.9.0
works with this agent and the agent of 1.8.0 with a 1.9.0 controller; the
API and the state file only gain fields.

### Changed

- **The startup grace is granted once per confirmation.** A slot is
  removed at its last confirmation + `peers.lease_ttl`, or — if the service
  started less than `peers.startup_grace` before that or after it — at the
  first such start since the confirmation + `startup_grace`, whichever is
  later. The grace is written to the state file (`grace_until` of the
  slot); a later restart does not extend it and the next confirmation ends
  it. Before, it was counted from each start of the process and never
  written, so a service restarted at least once per grace period never
  expired a slot whose controller did not come back. An older agent
  ignores the field.
- **A client change is applied at once.** `bannin client add` and `bannin
  client remove` tell the running service on the local port (`POST /reload`
  on `listen.local`, new; it only makes the service check its config files,
  answered 202), and the service checks the main file and the included ones
  every second (was 10 s), so a hand edit is applied within a second too.
  The printed line says what happened: the service was told; an older
  service (404) applies it by its poll within 10 s; nothing answers (not
  running).
- **`bannin egress` decides by the agent certificate, not by `tls.mode`**
  (#30): a self-signed certificate (`bannin keygen`) is always printed with
  `agent.pins`, also in `ca` and `mixed` modes — the recommended setup is a
  client certificate from a CA (`tls.mode: ca`) with the agent's own key
  pinned by the cluster. A certificate issued by a CA gets no pins outside
  `pinned` mode and the hint about `spec.peers.caSecretRef`.
- **Repeated refusals of a client are logged once a minute.** A watari
  controller of 1.9.0 asks an agent that refuses it every 10 s while a
  person registers it (or fixes a limit). `rejected: client not allowed`
  for the same key, `rejected: source address not allowed for this client`
  for the same client and address, and the audit record of a slot refused
  for `slot_limit`, `read_only`, `address_exhausted` or `forbidden_cluster`
  for the same client and slot are now one record a minute, the next one
  with `repeated`: how many were left out. An address whose connections were
  closed before TLS in the previous minute too gets no record of its own
  again, only the minute's summary: a steady stream is one line a minute.
  The metrics count every refusal as before. `rejected: client not
  allowed` also carries `remote`.
- **http.Server error lines are rate-limited.** Every handshake refused for
  the client's identity added `http: TLS handshake error from …: client
  not allowed` lines next to the once-a-minute `rejected: client not
  allowed … repeated=N`; those duplicates are dropped (the refusal is
  logged and counted already). Other handshake errors and other http.Server
  messages are logged once a minute per source address and error, with
  `repeated`; `bannin_rejected_total{reason="tls"}` still counts every
  failed handshake.
- **`install.sh` says what an update replaced**: `updated bannin v1.8.0 →
  v1.9.0 (/usr/local/bin/bannin)` instead of the line of a first
  installation, then that the configuration, the keys, the registered
  clients and the state were not touched; on the version already running,
  `already at bannin v<version> and running: nothing replaced, nothing
  restarted` (it said `no changes: version … is already installed and
  running`).
- **The installer says when it replaces the systemd unit.** A unit that
  differs from the one of the installed version (an older version's, or
  edited by hand) was replaced with only `installed
  /etc/systemd/system/bannin.service`. Now: the same unit is left alone and
  not mentioned; a different one is kept as `bannin.service.bak`, replaced,
  followed by `systemctl daemon-reload`, and the installer says `replaced
  the systemd unit … (the previous one saved as ….bak; put your own changes
  into a drop-in: systemctl edit bannin)`. A first installation still says
  `installed …`.
- **Reload log wording.** A reload that changes nothing logs `config
  reloaded: no changes` (was `config reloaded: no changes applicable live`,
  which read as if changes had been left out); one whose only changes need
  a restart (`config.RestartOnly`) logs `config reloaded: changes need a
  restart, nothing applied` with the fields, after the existing warning.

### Added

- **`bannin rejected`: what the service refused recently** (#33). Two
  tables. The source addresses it refused (closed before TLS, or a
  registered key from an address outside its client's own
  `allowed_sources`); and the identities it refused at an admitted address
  — a key (pinned, mixed) or a certificate's CN and URI SANs (ca, mixed) no
  client has: a cluster not registered yet, or one whose object was
  recreated with a new key. Each with the first and last time, the number
  of connections and, for an identity, whether it is registered by now;
  whether an address is admitted is decided when the list is read, against
  the config as it is then. Under the tables the command to run: `bannin
  client add` with `-source`, `-update` with all its addresses for a
  registered cluster that connects from a new address, `-update` of the
  client registered for an address whose key changed, or a new client with
  placeholders; the closing advice only while something is still refused.
  The service keeps the last 32 of each in memory and in
  `<state dir>/rejected.json` (0600), written at most a second after a
  change and when it stops, and takes back those of the last 24 hours at
  its start. `bannin rejected -json` has `sources` and `identities` (each
  with `reason: identity`, `mode`, `public_key_sha256`, `cn`, `uris`,
  `first_seen`, `last_seen`, `connections`, `registered`, `registered_as`,
  `client`, `command`), `updated_at`, `checked_at` and `config_error` when
  the config cannot be loaded. `bannin client add` without `-source` (the
  common `allowed_sources` empty) leads with the refused addresses and the
  command with `-source` (or, before the cluster has connected, the command
  with `-source <address>` and where the address comes from) and ends with
  one short line: nothing written, and why. Nothing is ever admitted by
  itself. The log line `rejected: source address not allowed` stays.
- **The list tells a client how it is identified** (#30): `limits` of
  `GET /v1/peers` gets `uri`, `cn` and `public_key_sha256` of the caller's
  own entry, as registered, so that a controller writes an `-update`
  command that keeps the identification the administrator chose (a client
  registered by its URI SAN stays one). Fields only added; a controller of
  1.8.0 ignores them.
- **`bannin check` in `ca` and `mixed` modes says how a controller verifies
  the agent** (#30): whether the server certificate is self-signed (pinned
  by its fingerprint, `servers[].agent.pins`) or issued by a CA (verified
  through it, `spec.peers.caSecretRef`). It also warns about an unused
  client CA: a client CA installed (`client-ca.crt` next to the agent pair,
  or the file the commented `client_ca_file` line names) while `tls.mode`
  is `pinned`, with the two config values to set.
- **A quick start for the recommended setup** (#31): "Quick start: client
  certificate from a CA" in the README (controller certificate from your
  CA, the agent's own key pinned by the cluster, registration with `-uri`),
  with the cluster side in docs/operator.md. `bannin keygen … -client-ca
  FILE` (or `-client-ca FILE` alone) checks that FILE holds CA certificates
  only and installs it as `client-ca.crt` next to the agent pair (0644,
  root:bannin), printing the config lines and that FILE is no longer
  needed; the example configs carry the `client_ca_file` line ready,
  commented out, and one `sed` line switches them to `tls.mode: ca`. The
  hint of `install.sh` uses the README's step numbers (2 the key … 7 the
  registration), has the step "go live", and its config step names the
  choice of the mode; the README's quick starts (pinned and CA, English and
  Russian) use the same numbers and names, and a test keeps them in step.

### Fixed

- **`bannin list` shows when the service removes a slot.** The command
  counted the startup grace from its own start, so within a grace period of
  the end of a lease EXPIRES was "an hour after now" (and moved with every
  run). It now shows the service's rule, from the state file; `-no-live`
  too (it ignored the grace).
- **`bannin client remove -name NAME`** works (it failed with `flag
  provided but not defined: -name`); the name is still the argument, and
  the usage says so: `bannin client remove [-config F] [-delete-slots]
  [-yes] NAME (or -name NAME)`, also in `bannin client remove -h`.
  `bannin client add` takes the name as the argument too.
- **`bannin client add -update` with the same content** writes nothing,
  does not tell the service, and says `… already has this content: nothing
  changed, nothing to apply` (it said the service applies the change now,
  while the service logged that nothing changed). The notice after a real
  change names both log lines the service may write (`config reloaded and
  applied`, or `config reloaded: no changes` when the effective
  configuration stays the same).
- **`bannin keygen`: the fingerprint is the last line also over ssh.** The
  explanation went to stderr first, but over ssh without a terminal the two
  streams are separate pipes that sshd forwards in whatever order it reads
  them, so with `2>&1` the fingerprint could come first. When stderr is a
  pipe of its own the command now pauses briefly after the explanation;
  stdout still holds the fingerprint alone.
- **README: the update command checks the signature**: the closing
  note gave `sh install.sh -v <new version>`; it is `sh install.sh -S -v
  <new version>` everywhere now.

## [1.8.0] — 2026-12-12

**Renamed to bannin and moved into the watari repository** (`bannin/`); the
agent was `peers`, last released as 0.2.0. Versions now follow the watari
releases. 1.8.0 is installed anew on a server: `install.sh` does not move an
installation of `peers`, and a 1.8.0 release candidate is removed and
installed again (README, "Removing the agent"). From 1.8.0 on,
`install.sh -v <new version>` updates the agent in place (config, keys,
state and slots kept). Public home: `github.com/ifZenElse-team/watari`.

### Security

- **`install.sh` verifies the release signature.** `SHA256SUMS` of a release
  is signed with cosign (keyless) by the release workflow
  (`SHA256SUMS.sigstore.json`). With `cosign` installed the script runs
  `cosign verify-blob` against the workflow identity at the tag of the
  version and stops on a signature that does not verify or a release
  without the signature file; without `cosign` it prints a loud warning
  with the command to verify by hand. `-S` (`BANNIN_REQUIRE_SIGNATURE=1`)
  makes the signature mandatory; for another download source the signer is
  given with `-I` (`BANNIN_SIGNER_IDENTITY`, `BANNIN_SIGNER_ISSUER`). With
  a download token (`-t`, `-H`) the script follows redirects itself and
  sends the header only to the host and port of the download URL;
  redirects to non-HTTPS addresses are refused.
- **A client may be confined to its own addresses**: `clients[].allowed_sources`.
  The connection filter admits `allowed_sources` and the lists of all
  clients; on every request the address is checked for the identified
  client — a client with a list of its own only from it, any other client
  only from the common list (`403 forbidden_source`,
  `bannin_rejected_total{reason="client_source"}`). Before, the key of one
  client was accepted from the addresses listed for another. `bannin client
  add -source` and a join token write the client's own list. The common
  `allowed_sources` may be empty when every client has its own.
- `bannin check` and the service log warn when several clients share the
  server and some have no `max_slots` (one of them can take every slot of
  `peers.max_slots`).

### Changed

- **Names**: the binary, the unit, the system user and the directories are
  `bannin` (`/etc/bannin`, `/var/lib/bannin`), the environment variable is
  `BANNIN_LANG`, metrics start with `bannin_`; the unit's `Description=`,
  the command help, the OpenAPI title, the organisational unit of the
  certificates `bannin keygen` makes (`bannin pinned`) and the temporary
  file of a conditional write (`<file>.bannin-tmp`) follow. The Go package
  of the agent client is `github.com/ifZenElse-team/watari/bannin/client`.
- **The default name of an entry in the Amnezia app is
  `watari · {cluster} · {instance}`** (`peers.name_template`; was
  `egress · …`). Ownership is decided by the public key in the state file,
  never by the name.
- **Behaviour change: a cluster belongs to one client.** A config that lists
  the same cluster under two `clients[]` entries is an error: the service
  does not start with it, a reload keeps the previous config, `bannin
  check` reports it. Several `public_key_sha256` in one entry (key
  rotation) are fine; a `ca` → `pinned` migration is one rule with both
  `uri` and `public_key_sha256`.
- **An agent without any client is a valid configuration**: it starts,
  serves `/healthz`, reconciles and refuses every API request; the log and
  `bannin check` say `no clients yet: register a cluster with \`bannin
  client add\` or a join token`. The quick start installs it this way and
  registers the cluster last.
- **`tls.mode` is required** (`pinned`, `ca` or `mixed`): a config without
  it fails with a message naming the values; it no longer means `ca`.
- **The example config starts the quick start way**: pinned mode,
  `clients: []`, `allowed_sources: []`, `include: [clients.d/*.yaml]`,
  `read_only: true`; CA mode is shown as an alternative. A Russian copy
  (`deploy/config.example.ru.yaml`) is installed next to it.
- **Default language of human-readable output is English** (was Russian);
  `language: ru` or `BANNIN_LANG=ru` keeps Russian, API clients send
  `Accept-Language: ru`. Log messages, error strings of the `client`
  package, metric help texts and `/healthz` reasons are English. Machine
  fields (`code`, `result`, drift codes, metrics) are unchanged.
- **`bannin keygen`**: run as root on a server with the `bannin` account,
  the agent pair is `root:bannin` and the key `0640`; the explanation goes
  to standard error before the fingerprint (standard output, unchanged);
  `-client` names the pair `watari-controller` by default (the CN; was
  `egress-controller`).
- **`bannin check` says what to do about a file the service cannot read**
  (a hint with `chown root:bannin … && chmod 0640 …`; run as root it checks
  the owner and the mode against the service account).
- **`install.sh`** downloads from the project releases by default
  (`https://github.com/ifZenElse-team/watari/releases/download/v{version}/{file}`;
  `-u` or `BANNIN_URL` overrides it, `-d` takes the files from a
  directory), installs both example configs, creates
  `/etc/bannin/clients.d` (`root:bannin 0750`), never creates or edits
  `config.yaml` (it prints the `include` line when an existing config has
  none), and its hint follows the quick start.
- A state file or a backup written by a `bannin` command that root runs
  keeps the owner of the file it replaces (or of the state directory).

### Added

- **`bannin client add -name N (-key sha256:… | -uri U | -cn CN) -cluster C
  [-cluster C2 …] [-max-slots N] [-source CIDR …] [-update]`** writes
  `clients.d/N.yaml` after validating the whole config with the new entry;
  `bannin client list [-json]`; `bannin client remove NAME [-delete-slots
  -yes]` (the client is removed first, the command waits for the service
  to reload, then deletes the slots). Behind them the config key
  `include`: glob patterns of files that hold only `clients` and
  `allowed_sources`, read in path order, followed by the live reload;
  `bannin check` lists the included files and warns about files in
  `clients.d` the config does not read.
- **`bannin egress [-json]`**: this server as an entry of `spec.servers` of
  a watari Egress object (`name`, `endpoint` with the detected port,
  `serverPublicKey` from the live interface, `agent.url`, `agent.pins`),
  ready to paste under `servers:`. Reads only; works in `read_only`,
  without clients, as root or as the service user.
- **A cluster registers itself with a one-time join token**, like a CI
  runner: `bannin token create -cluster C -source CIDR [-name N]
  [-max-slots N] [-ttl 1h]` (the token is printed once, only its SHA-256 is
  stored), `bannin token list [-json]`, `bannin token revoke ID`; API
  `POST /v1/join` with the error codes `invalid_join_token`,
  `already_registered`, `join_conflict`, `join_unavailable`. While a token
  is active, and only in `pinned` and `mixed` modes, a client with an
  unknown key may connect from the token's sources and call `POST
  /v1/join` only. Audit lines `op=join`, metric `bannin_join_total{result}`.
  The unit has `ReadWritePaths=-/etc/bannin/clients.d`.
- `clients[].max_slots` (0…250): a limit of slots in the clusters of one
  client, refused with `slot_limit`.
- `bannin delete -cluster NAME -yes` deletes every slot of one cluster;
  `bannin list -cluster NAME` shows them.
- **`GET /v1/peers` answers `limits`**: the caller's client name,
  clusters, own sources, `max_slots`/`slots` and
  `server_max_slots`/`server_slots`; a `slot_limit` error carries
  `error.limit` (`scope` client or server, `max`, `used`). `api/openapi.yaml`
  1.3 (fields and endpoints only added); package `client`: `Join`,
  `Error.Limit`, `PeerList.Limits`, `ClientLimits` and the code constants.
- `install.sh -p` (or `BANNIN_ALLOW_PRERELEASE=1`) installs a pre-release
  version such as a release candidate; without it a pre-release version is
  refused and the message names the flag.
- Two languages for everything people read (English, Russian): command
  output and help, configuration errors, the human-readable API fields.
  Config key `language`, `BANNIN_LANG`, `-lang` on every command, the
  locale for one-off commands; `Accept-Language` on the API, responses
  carry `Content-Language`.
- Package `client`: `ErrInvalidSlot`, `TLSOptions.CheckEvery`.
- `LICENSE` (MIT), README in English and Russian, CONTRIBUTING.md,
  SECURITY.md, this changelog.

### Removed

- `install.sh` no longer moves an installation of the agent's previous name
  `peers`.
- The frozen copies of the v0.1.0 and v0.2.0 clients and their tests.

### Fixed

- **Key rotation without a failed request**: a handshake in flight while a
  new fingerprint was added was refused with `tls: bad certificate`; a
  client certificate is now judged by the config of the moment it arrives.
- **A replaced file is noticed whatever the file system clock says**: the
  identity of the file and, up to 1 MiB, a SHA-256 of the content are
  compared too, not only size and modification time.
- **A config that could not be applied was never tried again** until its
  files changed, even when the cause was outside them; the poll retries it.
- **A server file could be replaced with a cut copy** when the `docker
  exec` client died mid-stream; the write script verifies the sha256 of the
  new content before the rename.
- **`allocation: after_last` refused new slots with a nearly empty pool**
  once the highest address was in use; it wraps around.
- **Rewriting an own `[Peer]` section dropped a hand-written comment above
  the next section.**
- **The log of connections from addresses outside `allowed_sources` is
  bounded**: the first connection of an address within a minute is a
  record (at most 10 addresses a minute), the rest one summary a minute
  that names its period and leaves out addresses admitted meanwhile.
- The rate limiters no longer forget every bucket once they hold 1000; the
  bucket used longest ago is evicted.
- A bracketed IPv6 `server.endpoint` without a port was handed out as
  `[[…]]:port`.

### Compatibility

- The protocol only gained endpoints, fields and error codes; existing
  calls are unchanged.
- A 0.2.0 config is accepted when it sets `tls.mode` and lists no cluster
  under two `clients[]` entries.

## [0.2.0] — 2026-12-09

### Added

- Pinned-key mode (`tls.mode: pinned`): no certificate authority; client and
  agent trust pre-exchanged SHA-256 SPKI fingerprints. `mixed` mode for
  migrating between `ca` and `pinned` without downtime.
- `bannin keygen` (Ed25519 or ECDSA P-256 key and a self-signed certificate
  without expiry) and `bannin fingerprint`; `client.WriteKeyPair`,
  `client.PinnedTLSConfig`, `client.NewTLSConfig` with a re-read pins file.
- Live config reload (`systemctl reload bannin` / SIGHUP and file polling);
  clients are re-checked on every request, including open connections.
- `?live=0` on `GET /v1/peers` and `GET /v1/peers/{cluster}/{instance}`
  (no `awg show`).
- `lease_ttl_seconds` in `GET /v1/server`.
- Metrics `bannin_tls_mode`, `bannin_config_reloads_total`; `ExecReload` in the
  unit.

### Compatibility

- A v0.1.0 config is accepted unchanged and means `tls.mode: ca`; v0.1.0
  clients keep working.

## [0.1.0] — 2026-12-09

First version of the agent.

### Added

- Slot model (`<cluster>/<instance>`): register, replace the key in place
  (address, name and position kept), delete — only agent-owned entries; the
  agent state is the only source of ownership.
- Leases with batch renewal, startup grace period, automatic expiry.
- Reconciliation of the interface config, the live interface and the clients
  table with the agent state; drift codes; dry run.
- Compatibility with the AmneziaVPN app: atomic conditional writes, targeted
  `awg set`, app-compatible address allocation and file formats, backups.
- mTLS API (TLS 1.3, client CA, URI SAN/CN, per-client clusters), source
  address filter, rate limits, audit log, Prometheus metrics, `/healthz`.
- Commands `serve`, `check`, `list`, `reconcile`, `delete`, `version`;
  hardened systemd unit; `install.sh`.
