# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project uses
[Semantic Versioning](https://semver.org/). Machine-readable parts — the API
protocol (`api/openapi.yaml`), error and result codes, the Go package
`client`, config keys — change only backward-compatibly within a major
version.

## [Unreleased]

**Renamed to bannin and moved into the watari repository** (`bannin/`). Breaking
for a server: the binary, the unit, the system user and the directories are
now `bannin` (`/etc/bannin`, `/var/lib/bannin`), the environment variable is
`BANNIN_LANG`, metrics start with `bannin_`. The API, the config keys and the
entries on the server are unchanged. Versions follow the watari releases.

Preparation for publication: two languages, neutral examples, documentation.

Public home: `github.com/ifZenElse-team/watari`.

- `install.sh` downloads from the project releases by default
  (`DEFAULT_URL`: `https://github.com/ifZenElse-team/watari/releases/download/v{version}/{file}`);
  `install.sh -v X.Y.Z` is enough. `-u` and `BANNIN_URL` override it as
  before, `-d` takes the files from a directory.
- The Go package of the agent client is
  `github.com/ifZenElse-team/watari/bannin/client` (the module path of the
  repository changed).

Refusals and slot limits (v1.8.0-rc.17):

- **`GET /v1/peers` tells the caller its registration and the slot limits**
  (`limits`, fields only added; OpenAPI 1.3): `client` (its name),
  `clusters`, `sources` (its own `allowed_sources`), `max_slots` and `slots`
  (`clients[].max_slots` and the slots of its clusters), `server_max_slots`
  and `server_slots` (`peers.max_slots` and all slots). A controller can say
  that a limit is near before a slot is refused, and write the exact
  `bannin client add -update` command (the file is replaced, so the command
  repeats the name, the clusters and the sources).
- **`slot_limit` says which limit it is as a machine value**: `error.limit`
  `{"scope": "client" | "server", "max": N, "used": M}`; before, only the
  localized message told the client's limit from the agent's. Package
  `client`: `Error.Limit`, `ErrorInfo.Limit`, `SlotLimit`,
  `LimitScopeClient`/`LimitScopeServer`, `PeerList.Limits`, `ClientLimits`.

- Quick start, step 1: the command block itself says what a release
  candidate needs (`# a release candidate: add -p` above
  `sh install.sh -S -v $V`; the text around it said so only in brackets),
  and it removes the three downloaded files after the installation
  (`rm -f install.sh SHA256SUMS SHA256SUMS.sigstore.json`).

Quick start and operations (v1.8.0-rc.12):

- `bannin egress [-json]`: this server as an entry of `spec.servers` of a
  watari Egress object (`name`, `endpoint` with the detected port,
  `serverPublicKey` from the live interface, `agent.url`, `agent.pins`),
  indented to paste under `servers:`. Reads only; works in `read_only`,
  without clients, as root or as the service user; clear errors for a
  stopped container, a missing `server.endpoint` or agent certificate.
- The quick start: config first (two `sed` lines for `server.name` and
  `server.endpoint`, tested against both example configs), then
  `bannin egress`, then the first start with the log of this start only
  (`_SYSTEMD_INVOCATION_ID`), going live with a `sed` line; `install.sh` is
  downloaded in step 1. `install.sh` prints the new order.
- "Removing the agent": the cluster first, then the server, and what the
  commands leave (firewall rule, unit drop-in, `install.sh`, journal,
  cosign).
- The summary of refused connections names its period (`from`, `to`),
  reads `rejected: source address not allowed: further connections in this
  period, not logged one by one`, and leaves out addresses admitted by the
  end of the period (a cluster registered meanwhile).
- A bracketed IPv6 `server.endpoint` without a port was handed out as
  `[[…]]:port`.

Join tokens (README, "Registering a cluster with a join token"):

- **A cluster registers itself with a one-time join token**, like a CI
  runner. `bannin token create -cluster C -source CIDR [-name N] [-max-slots N]
  [-ttl 1h]` prints a token once (`bnj_<id>.<secret>`; only its SHA-256 is
  stored, in `tokens.json` of the state directory); `bannin token list
  [-json]`, `bannin token revoke ID`. A token is valid once, until it expires
  (default 1h, at most 7 days), and only from its `-source` addresses.
- API: `POST /v1/join` `{"token", "cluster"?}` → `{"name", "clusters",
  "max_slots"}`. The agent registers the key of the connection as a client
  by writing `clients.d/<name>.yaml` through the same validation as `bannin
  client add`, and reloads the config. New error codes: `invalid_join_token`
  (403; one answer for every reason), `already_registered` and
  `join_conflict` (409), `join_unavailable` (503). `api/openapi.yaml` is
  version 1.2; the Go package `client` has `Join`, `JoinRequest`,
  `JoinResponse` and the code constants. Existing calls are unchanged.
- **While a join token is active** (and only then), in `pinned` and `mixed`
  modes: connections from the token's sources are accepted even outside
  `allowed_sources`, and a client with an unknown key may complete TLS from
  there; it can call `POST /v1/join` only — everything else answers 403 and
  closes the connection. Join attempts have their own limit (6 per minute per
  address). `bannin check` reports active tokens. `ca` mode: not supported,
  `token create` refuses.
- The service writes into `clients.d` itself: `token create` (as root) adds
  group write permission to the directory, the unit has
  `ReadWritePaths=-/etc/bannin/clients.d`. Install the new unit when
  upgrading.
- Audit log lines `op=join` with the token id, the client key fingerprint
  and the address (never the token); metric `bannin_join_total{result}`.

Several clusters on one server (README, "Several clusters on one server"):

- **Behaviour change: a cluster belongs to one client.** A config that lists
  the same cluster under two `clients[]` entries is now an error
  (`clients[1].clusters: demo is already in clients[0]`): the service does
  not start with it, a reload keeps the previous config, `bannin check`
  reports it. Two controllers of one cluster would delete each other's
  slots. Several `public_key_sha256` in one entry (key rotation) are fine. A
  `ca` → `pinned` migration is written as one rule with both `uri` and
  `public_key_sha256` (the README no longer suggests a second rule).
- `clients[].max_slots` (0…250; absent or 0 — none): a limit of slots in the
  clusters of one client. A new slot over it is refused with the existing
  code `slot_limit` (the message names the client's limit); existing slots
  and `bannin` commands are not limited; `peers.max_slots` still applies to
  the whole agent. The API shapes are unchanged.
- `bannin delete -cluster NAME -yes` deletes every slot of one cluster (a
  cluster that is gone and will not release them itself);
  `bannin list -cluster NAME` shows them.

The config split over files and a command to register a client (README,
"Registering a cluster"):

- Config key `include`: a list of glob patterns, absolute or relative to
  the directory of the main file (`include: [clients.d/*.yaml]`). The
  matching files are read in the order of their paths and may hold only
  `clients` and `allowed_sources` (anything else, a nested `include`
  included, is an error that names the file); their entries are appended to
  the main lists and the whole validation runs on the result. Problems of
  an entry in an included file name the file and the index within it
  (`clients.d/west.yaml: clients[0].clusters: east is already in clients[0]
  of clients.d/east.yaml`); messages about the main file are unchanged. No
  matching files is fine; a malformed pattern or a file that cannot be read
  or parsed is a config error. Without the key nothing changes.
- The live reload follows the included files: a changed, added or removed
  file is noticed by polling (every 10 s) like a change of the main file,
  and a broken included file keeps the previous config. `bannin check`
  lists the included files and warns when `clients.d` has files that the
  config does not read.
- `bannin client add -name N (-key sha256:… | -uri U | -cn CN) -cluster C
  [-cluster C2 …] [-max-slots N] [-source CIDR …] [-update]` writes
  `clients.d/N.yaml` next to the main config (0640, the group of the
  directory, atomically) after validating the whole config with the new
  entry: a taken cluster, a duplicate fingerprint or a bad CIDR is refused
  with the usual message and nothing is written. It never edits
  `config.yaml`: when the config has no matching `include` it prints the
  line to add. `-update` replaces an existing file.
- `bannin client list [-json]`: every client of the effective config, its
  clusters, the number of slots it holds by the state file, its limit and
  the file it is defined in.
- `bannin client remove NAME [-delete-slots -yes]` removes
  `clients.d/NAME.yaml` (a client defined elsewhere is refused with the name
  of the file to edit; a removal that would leave the config invalid is
  refused). Without `-delete-slots` it says how many slots stay until their
  lease expires and how to delete them; with it the slots of the client's
  clusters are deleted first, through the path of `bannin delete -cluster`.
- `install.sh` creates `/etc/bannin/clients.d` (`root:bannin 0750`) on a new
  installation and on an upgrade; it still never creates or edits
  `config.yaml`, and prints the `include` line when an existing config has
  none. The example configs have `include: [clients.d/*.yaml]`.
- A state file or a backup written by a `bannin` command that root runs
  keeps the owner of the file it replaces (or of the state directory):
  before, such a command left a `state.json` that the service user could not
  read.

Fixes after the code and security review:

- **Fixed: a join could use the token up and leave the controller
  unregistered.** When the config reload right after `POST /v1/join` failed,
  the agent answered 500 with the token already marked used, and every retry
  got `invalid_join_token`. Now the registration is taken back (the client
  file is removed, the token is valid again) and the retry goes through.
- **Fixed: a config that could not be applied was never tried again** until
  its files changed, even when the cause was outside them (a certificate
  file of a new `tls` section that is not there yet, a file that could not
  be read). The poll (every 10 s) now retries such a config and reports the
  same failure once, not every interval; the log record has `retry: true`. A
  file that is wrong in itself is still reported once and waits for an edit.
- **Fixed: a server file could be replaced with a cut copy.** The write
  script moved whatever arrived on its stdin into place; if the `docker exec`
  client died mid-stream (timeout, service stop), `awg0.conf` or
  `clientsTable` could be left truncated. The script now gets the sha256 of
  the new content and verifies the temporary file before the rename; on a
  mismatch nothing is written (the change is finished by reconciliation).
- **Fixed: `allocation: after_last` refused new slots with a nearly empty
  pool.** Once the highest address of the subnet was in use, every new slot
  got `address_pool_exhausted`. The allocation now wraps around and takes the
  lowest free address; the section with the highest address still stays last
  in `awg0.conf`.
- **Fixed: rewriting an own `[Peer]` section dropped a hand-written comment
  above the next section** (for the parser the comment is the tail of the
  agent's section). A replaced section — a key replacement, a repaired
  mismatch — now keeps the lines after its last key. A deleted section still
  takes them with it.
- **The log of connections from addresses outside `allowed_sources` is
  bounded.** It was one `WARN` per TCP connection on a public port. Now the
  first connection of an address within a minute is a record
  (`rejected: source address not allowed`, at most 10 addresses a minute),
  and the rest is one summary record a minute with `connections` and
  `sources` counts. `bannin_rejected_total{reason="source"}` still counts
  every connection.
- **Fixed: `bannin client remove -delete-slots` deleted the slots before the
  client**, so a controller that was still running registered them again.
  The file is now removed first, the command waits for the running service
  to reload without the client (it reads `bannin_config_reloads_total` on
  the local port; up to 22 s, no wait when the service is not running) and
  then deletes the slots. A failed deletion no longer keeps the file: the
  message names the clusters and the `bannin delete -cluster … -yes` to run.
- The rate limiters (per client, and per address for join attempts) no
  longer forget every bucket once they hold 1000 of them — which gave every
  caller a fresh burst; the bucket used longest ago is evicted instead.
- **New config key `clients[].allowed_sources`**: the CIDRs one client
  connects from. The connection filter admits `allowed_sources` and the
  lists of all clients; on every request the address is checked for the
  identified client — a client with a list of its own is accepted only from
  it, any other client only from the common list (`403 forbidden_source`,
  log `rejected: source address not allowed for this client`,
  `bannin_rejected_total{reason="client_source"}`). Before, the key of one
  client was accepted from the addresses listed for another. A config
  without the key behaves as before. The common `allowed_sources` may now be
  empty when every client has its own.
- **Behaviour change for new registrations:** `bannin client add -source`
  and a join token write the addresses as the client's own
  `allowed_sources` (inside the client entry) instead of a top-level
  `allowed_sources` of the file, so the new client is confined to them.
  Files written earlier keep working with their previous meaning; rewrite
  one with `bannin client add … -update` to confine its client.
  `bannin client list -json` shows `allowed_sources` of a client.
- `bannin check` and the service log at start warn when several clients
  share the server and some have no `max_slots` (one of them can take every
  slot of `peers.max_slots`). The default is unchanged.
- **`install.sh` verifies the release signature.** `SHA256SUMS` of a release
  is signed with cosign (keyless) by the release workflow;
  `SHA256SUMS.sigstore.json` is the signature. With `cosign` installed the
  script runs `cosign verify-blob` against the workflow identity at the tag
  of the version and stops on a signature that does not verify or on a
  downloaded release without the signature file. Without `cosign` it prints
  a loud warning with the command to verify by hand and goes on; `-S`
  (`BANNIN_REQUIRE_SIGNATURE=1`) makes the signature mandatory. For another
  download source the signer is given with `-I` (`BANNIN_SIGNER_IDENTITY`,
  `BANNIN_SIGNER_ISSUER`); without it the script warns that nothing was
  verified. `-d DIR` takes `SHA256SUMS.sigstore.json` from the directory
  when it is there.
- **Fixed: `install.sh` could send a download token to another host.** With
  `-t` and a header other than `Authorization` (`-H PRIVATE-TOKEN`,
  `-H DEPLOY-TOKEN`) curl carried the header along a redirect to a different
  host. With a token the script now follows redirects itself and sends the
  header only to the host and port of the download URL; redirects to
  non-HTTPS addresses are refused.
- Go package `client`: optional `TLSOptions.CheckEvery` — how often, at
  most, the certificate, CA and pins files are looked at for changes
  (default 2 s, as before).
- Tests: the certificate reload test asserted nothing after a broken file
  (now: the previous certificate is still served); the reload and key
  rotation tests no longer sleep for the real 2 s and 5 s periods; package
  `internal/state` has tests; the frozen copies of the v0.1.0 and v0.2.0
  clients are built only for tests.
- SECURITY.md: vulnerabilities are reported through GitHub private
  vulnerability reporting of the repository; the section about release
  integrity describes the signature and how to verify it.

### Added

- `install.sh -p` (or `BANNIN_ALLOW_PRERELEASE=1`) installs a pre-release
  version, e.g. a release candidate: `sh install.sh -p -v 1.8.0-rc.9`. It
  goes the way of a release (the files of the tag `v<version>`, the
  checksums, the signature of the release workflow at that tag, the version
  the binary reports); without `-p` a pre-release version is still refused,
  and the message names the flag.
- `LICENSE`: the project is released under the MIT license.
- Two languages for everything people read: English (default) and Russian.
  Command output, help and flag descriptions, configuration errors, and the
  human-readable API fields (`error.message`, `problem`, `problems`,
  `live_error`) come from a message catalog (`internal/i18n`).
- Language selection: config key `language: en|ru`, environment variable
  `BANNIN_LANG`, flag `-lang` on every command (also `bannin -lang ru <cmd>`);
  one-off commands also follow the locale (`LC_ALL`, `LC_MESSAGES`, `LANG`)
  when nothing else is set.
- API: `Accept-Language` request header selects the language of
  human-readable fields (default: the config `language`, else English);
  responses carry `Content-Language`.
- `client.ErrInvalidSlot`: slot parsing errors wrap it (`errors.Is`).
- `deploy/config.example.ru.yaml` — the example config with Russian comments
  (same values; a test keeps the two in sync).
- `install.sh`: configurable download source (`-u` URL template with
  `{version}` and `{file}`, or `PEERS_URL`; a single `DEFAULT_URL` variable to
  set on publication), optional token (`-t`, `-H`); installs both example
  configs; placeholder for release signature verification.
- Tests: catalog completeness (every key in every language, same parameters),
  every key used in code exists and every catalog key is used, no Cyrillic
  outside the Russian catalog and `*.ru.*` files.
- `scripts/check-neutral.sh` and a CI job that keep the tree free of names of
  the original environment.
- README in English and Russian, CONTRIBUTING.md, SECURITY.md, this changelog,
  a ready GitHub Actions setup in `.github/workflows-disabled/`,
  `.gitleaks.toml`.

### Changed

- **The default name of an entry in the Amnezia app is
  `watari · {cluster} · {instance}`** (`peers.name_template`; was
  `egress · …`), after the product. Ownership is decided by the public key
  in the state file, never by the name, so nothing is orphaned: on an
  existing server the next reconciliation renames the agent's own entries to
  the new default. To keep the old names, set
  `peers.name_template: "egress · {cluster} · {instance}"` explicitly before
  upgrading.
- **An agent without any client is a valid configuration.** `clients: []`
  (or none at all, with an empty `clients.d`) used to fail with
  `clients: at least one allowed client is required`, so the agent could not
  be started before a cluster existed to register, the order the quick start
  needs. Now it starts, serves `/healthz`, reconciles and refuses every API
  request (no address is admitted); the service log (at start and after a
  reload) and `bannin check` say `no clients yet: register a cluster with
  \`bannin client add\` or a join token`. The common `allowed_sources` is
  needed only as soon as a client without a list of its own exists:
  `bannin client add -source` alone is enough. `bannin client remove` may
  remove the last client. Every other config error is refused as before.
- **The example config starts the quick start way:** `clients: []` and
  `allowed_sources: []` (the sample client and source are comments),
  `read_only: true`. Its `server.name` and `server.endpoint` lines carry no
  trailing comment (it is above them), so the quick start's `sed` lines
  leave `name: <name>` and `endpoint: '<host>'` with nothing shifted.
- **`bannin keygen` prints the explanation (standard error) before the
  fingerprint (standard output)**, so on a terminal the fingerprint is the
  last line and does not mix with the next command. Standard output is
  unchanged: the fingerprint alone, also when setting the owner fails
  (exit code 1 as before). The README says which stream carries what.
- **`bannin keygen` of the agent pair, run as root on a server with the
  `bannin` account, makes the pair `root:bannin` and the key `0640`** and
  says so (`key: … (secret, root:bannin 0640: readable by the service)`).
  The README's separate `chown`/`chmod` step is gone. A client pair
  (`-client`), a run by another user or a server without the account keep
  the key `0600`.
- **`bannin check` says what to do about a file the service cannot read.** A
  config, an included file or a TLS file that the calling user cannot read
  gets a hint line with `chown root:bannin … && chmod 0640 …`. Run as root,
  where every file is readable, the command also checks the owner and the
  mode against the service account: `FAIL the service user bannin cannot
  read /etc/bannin/config.yaml (owner root:root, mode -rw-r-----): …`.
- `install.sh`: the hint of a new installation follows the quick start
  (`bannin keygen`, `install -o root -g bannin -m 0640` of the example,
  `runuser -u bannin -- bannin check`, `systemctl enable --now bannin`,
  `bannin client add … -source`); its own check runs `bannin check` with the
  default config path.
- **`bannin keygen -client` names the pair `watari-controller` by default**
  (the CN; was `egress-controller`), like `watari controller keygen`. The
  name is only for the agent log; pinned keys and CA trust do not depend
  on it, so existing pairs keep working. Pass `-name` for another CN.
- The old product name is gone where it was used as a name: the unit's
  `Description=`, the command help header, an error message, the OpenAPI
  title, the organisational unit of the certificates `bannin keygen` makes
  (`bannin pinned`), the temporary file of a conditional write
  (`<file>.bannin-tmp`), and the Vault role names in the CA example.

- **Default language of human-readable output is now English** (was Russian).
  Set `language: ru` (or `BANNIN_LANG=ru`) to keep Russian. API clients that
  need Russian messages send `Accept-Language: ru`. Machine fields (`code`,
  `result`, drift codes, metrics) are unchanged.
- **Log messages are now English** (stable `msg` strings, unchanged field
  names), regardless of `language`. Update alerts or searches that match the
  old Russian `msg` texts.
- Error strings of the `client` package are English.
- Metric help texts are English (names and labels unchanged).
- Example config: pinned mode (no CA) is the primary example; CA mode is shown
  as an alternative. The default for a config without `tls.mode` is still `ca`.
- `install.sh` no longer has a built-in download source or default token
  file: pass `-u` (or `-d`), and `-t` for a token.
- `/healthz` reasons are English.

### Fixed

- **Key rotation without a failed request.** A client certificate was
  judged by the `clients` of the moment the connection's ClientHello
  arrived; a handshake in flight while a new fingerprint was added could
  carry the new key (the client had just switched) and was refused with
  `tls: bad certificate`. It is now judged by the config of the moment the
  certificate arrives: a fingerprint added before is accepted, one removed
  before is refused.
- **A replaced file is noticed whatever the file system clock says.** The
  config and included files, the certificate pair, the client CA, the join
  tokens file and, in package `client`, the key pair, CA and pins file were
  compared by size and modification time only: a file of the same size
  written within one clock tick went unnoticed. The identity of the file
  (device and inode) and, for files up to 1 MiB, a SHA-256 of the content
  are now compared too; an unchanged file causes no reload.

### Compatibility

- A v0.2.0 config is accepted unchanged, unless it lists one cluster under
  two `clients[]` entries (see above); behavior is otherwise unchanged except
  the language of human-readable output (see above).
- The protocol is unchanged; v0.1.0 and v0.2.0 clients keep working (tested
  with frozen copies of the v0.1.0 and v0.2.0 clients, `internal/compat/testdata`).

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
