# bannin

Russian version: [README.ru.md](README.ru.md)

`bannin` is an agent that runs on an AmneziaWG VPN server (a server set up by
the AmneziaVPN app, where WireGuard/AmneziaWG runs in a Docker container
named `amnezia-awg*`). Over mutually authenticated TLS it creates, replaces
and deletes **only its own** client entries on that server, on behalf of the
controller of the watari Kubernetes operator (the rest of this repository: it
runs egress replicas tunnelled through VPN servers). The design goals:

- a replica's private key is generated inside the replica and never leaves it;
- the controller sends the agent only the **public** key;
- the agent can manage nothing but its own entries — compromising the
  cluster gives no access to the server itself or to the entries of people
  who use the same server through the Amnezia app.

```
 watari replica pod ── generates a key pair, gives the controller the public key
       │
 watari controller (Kubernetes cluster "demo")
       │  HTTPS, mTLS (TLS 1.3): pinned keys without any CA (mode pinned)
       │  or certificates from a CA (mode ca)
       ▼
 bannin on the VPN server ── docker exec ──► container amnezia-awg2
   agent state                awg0.conf (interface config)
   (what is "own")            awg set … peer … (live interface)
                              clientsTable (names shown in the Amnezia app)
```

One static Go binary (standard library plus `go.yaml.in/yaml/v3` for the
config), a systemd unit and a YAML config. The Go package for controllers is
`<module>/client` (the module path is set in `go.mod`).

## Contents

1. [How it works](#how-it-works)
2. [Quick start (pinned keys, no CA)](#quick-start-pinned-keys-no-ca)
3. [Configuration](#configuration)
4. [Languages](#languages)
5. [API](#api)
6. [Security and threat model](#security-and-threat-model)
7. [Operations](#operations)
8. [Installation details](#installation-details)
9. [Compatibility](#compatibility)
10. [Limitations](#limitations)
11. [Development and tests](#development-and-tests)
12. [Release process](#release-process)
13. [License](#license)

## How it works

### Slot

A **slot** is a stable identifier of a connection, `<cluster>/<instance>`,
for example `demo/egress-1`; strict format `[a-z0-9-]{1,40}/[a-z0-9-]{1,63}`.
An entry on the server belongs to a slot, not to a key:

- a new slot gets a tunnel address; the entry is added to the interface
  config, to the live interface and to the clients table;
- the same slot with a **new** public key — the key is replaced **in the same
  entry**: the name, the address, the position of the section in `awg0.conf`
  and the position of the entry in `clientsTable` are kept, the old key is
  removed from the server;
- the number of entries equals the number of slots, no matter how many times
  replicas restart.

In the clients table the entry is shown under a name built from
`peers.name_template`, by default `watari · demo · egress-1`. The default
starts with the product name, so people who see the entry in the Amnezia app
know where it comes from. Set your own template in the config if you prefer
another name. The name does not decide what belongs to the agent (see the
next section): when the template changes, the next reconciliation renames
the agent's own entries (`table_mismatch`) and leaves people's entries
alone.

### Own and foreign

The agent keeps a state file (`/var/lib/bannin/state.json`): slot → public
key, PSK (if any), address, label, creation time, confirmation time. **This
is the only source of what is "own".** An own entry is one whose public key
is in the state — as the current key of a slot or as a retired key that still
has to be removed (the `retired` list: after a key replacement, deletion,
lease expiry). The name in the clients table does not affect ownership (a
person may rename it).

- An entry that is not in the state is never modified or deleted, by any
  request and by any reconciliation.
- Registering a public key that already exists on the server in a foreign
  entry (in the config, in the live interface or in the clients table) is
  refused with `public_key_in_use`. An own key on a different slot is refused
  too.
- Before every write of a server file the agent compares the foreign
  sections and `[Interface]` before and after the edit (ignoring trailing
  blank lines) and refuses to write if the plan would touch anything foreign.
  The same check applies to foreign entries of the clients table. This is a
  second line of defence against bugs.
- A corrupted state file means refusal to work (the service does not start),
  not "empty state": otherwise own entries would become foreign and be lost.

### Lease

The controller periodically confirms its slots (`POST /v1/renew` — a list,
one state write, no calls to the Amnezia server). Registration and key
replacement also count as confirmation. A slot not confirmed for longer than
`peers.lease_ttl` (default 24 h) is deleted by the agent itself: a background
check runs every `peers.lease_check_interval` and logs a WARN record
(`lease expired: deleting slot`).

Startup grace (`peers.startup_grace`, 1 h): while the agent was not running
(update, server reboot) the controller could not confirm anything — without
the grace period the agent would delete every slot right after a long
downtime. When the service starts, a slot whose lease ends within
`startup_grace` of that start (or has already ended) is kept until start +
`startup_grace`; this is written to the state file and granted once per
confirmation: a later restart does not extend it, the next confirmation ends
it.

So a slot is removed at exactly this time (the EXPIRES column of `bannin
list`, `expires_at` of the API, the controller's `slotsExpireAt`): its last
confirmation + `lease_ttl`, or — if the service started less than
`startup_grace` before that or after it — the first such start since the
confirmation + `startup_grace`, whichever is later. The check runs every
`peers.lease_check_interval` (1 min), so the removal comes within a minute
after that time. If the controller never comes back, the slots are removed
at that time however often the service restarts. (Before 1.9.0 the
grace was counted from each start of the process and not written: every
restart extended it, and `bannin list` counted it from the start of the
command, showing an expiry an hour after the command once the lease was
less than an hour from its end.)

> If the controller is unreachable for longer than `lease_ttl`, the agent
> deletes all slots and the egress replicas lose their tunnels to this
> server. This is the deliberate price of leases: choose `lease_ttl` with a
> margin over the worst controller outage and alert on its unavailability.

### Reconciliation

At startup and every `peers.reconcile_interval` (1 min) the agent compares its
state with the actual server — the interface config, the live interface
(`awg show dump`) and the clients table — and fixes drift in its own entries
**towards the agent state**. Foreign entries are not touched.

| Code | What was found | What is done |
|---|---|---|
| `missing_in_config` | own section missing from `awg0.conf` | section added (with the previous address) |
| `config_mismatch` | own section differs (address, PSK, extra keys such as `PersistentKeepalive`) | section rewritten |
| `config_duplicate` | own section repeated | duplicates removed |
| `missing_in_interface` | own peer missing from the live interface | `awg set … peer …` |
| `interface_mismatch` | peer present, but address or PSK differ | `awg set … peer …` |
| `missing_in_table` | own entry missing from `clientsTable` | entry added |
| `table_mismatch` | own entry renamed / duplicated | name restored, duplicate removed |
| `address_conflict` | own address taken by a foreign entry or outside the subnet | the slot gets a new address (WARN in the log); the controller sees it in responses |
| `retired_present` | a retired own key is still on the server | removed everywhere |
| `interface_unavailable` | the live interface cannot be read | config and table are still fixed; the peer appears when the interface comes up |
| `table_invalid` | `clientsTable` cannot be parsed | the table is not touched |
| `server_key_mismatch` | live interface key differs from the key in the config | reported only |

`GET /v1/peers` shows unfixed drift for each slot; metrics:
`bannin_drift{kind}` and `bannin_drift_found_total{kind}`.

How events are survived:

- **Server reboot.** The Amnezia container brings the interface up from
  `awg0.conf`, which contains the own sections too — nothing to reconcile
  (covered by a test). If `bannin` starts before the container, reconciliation
  fails (`server_unavailable`), the API answers 503 to changes, the next
  attempt is a minute later.
- **Amnezia container re-created** (re-installed from the app): new server
  keys, empty config. Reconciliation restores all own sections with their
  previous addresses (if free; otherwise new ones), peers and table entries.
  The server public key is new, so `server_fingerprint` changes (in
  `/v1/server`, `/v1/peers`, `/v1/renew` responses): the controller must
  re-read `/v1/server` and rebuild replica configs. The container name is
  detected again (the cache is reset on a Docker error).
- **Manual edits by people** (editor, Amnezia app): own entries are restored
  by reconciliation, foreign edits are not touched. An agent entry cannot be
  deleted through the app — reconciliation brings it back; delete it via the
  API or `bannin delete`.
- **Failure in the middle of an operation.** The state is written **before**
  the server is changed (intent), so any failure leaves "how it should be" in
  the state, and the next reconciliation finishes the job. A test runs
  registration, replacement and deletion with a failure on every command —
  before and after its execution — and checks the exact result after
  reconciliation.

### Consistency with the Amnezia app

The AmneziaVPN app (used by people) edits the same files without any locks.
How the agent copes:

- **One lock for all changes:** a process mutex plus `flock` on
  `/var/lib/bannin/lock` (the service and the `bannin reconcile`/`bannin delete`
  commands do not interfere). An API request waits for it at most 5 s, or
  until its client gives up, and is then answered `503 busy` with
  `Retry-After`: the requests of one client do not keep the others waiting
  until their own timeout. A registration that changes nothing (the slot
  already has this key, PSK and label, and the last convergence left it on
  the server without drift) is answered from the known state without a
  single `docker exec`: only its confirmation is written, as by a renewal; a
  change made on the server meanwhile is repaired by the next reconciliation.
- **Re-read before write and conditional write.** Every change starts by
  reading the files; the write is a fixed script inside the container: new
  content to a temporary file next to the target, check of its sha256
  against what the agent sent (a stream cut on the way — a killed `docker
  exec` — never becomes the file), check of the current file's sha256
  against what was read, `chmod` as the old file, `sync`, `rename`, `sync`. If the file changed since it was read (a person saved it), the write
  is cancelled, the agent re-reads and retries (up to 5 times; after that —
  `busy`, reconciliation will finish). The checksum check and `rename` run
  back to back in one process — the race window is narrowed to microseconds
  (closing it completely is impossible without the app's cooperation).
- **Point changes of the live interface:** `awg set <if> peer <key>
  preshared-key /dev/stdin allowed-ips <address>/32` and `… peer <key>
  remove`. No `awg syncconf` and no restarts: foreign peers of the live
  interface are not affected, even if file and interface have diverged. The
  PSK is passed via stdin, not as an argument (not visible in the process
  list).
- **Addresses compatible with the app.** The app gives a new client "the
  last `AllowedIPs` in the file + 1". By default (`allocation: after_last`)
  the agent gives "the highest used + 1" and places the section so that the
  section with the highest address stays last in the file (a new section with
  a lower address goes before the last `[Peer]` section). So the app never
  hands a person an address already in use. Holes left by deleted clients are
  not reused while there is an address above the highest used one; once the
  top of the subnet is taken, the lowest free address is given (`lowest_free`
  always reuses holes; safe only if people do not create clients with the app
  on this server). The network address, the interface
  address, `.1` and the broadcast address are never assigned; the first
  address is `.2`, as in the app.
- **File formats exactly as the app writes them:** `[Peer]` / `PublicKey` /
  `PresharedKey` / `AllowedIPs` and a blank line; the table is JSON indented
  with 4 spaces, `creationDate` in the app's format. The config parser keeps
  every line byte for byte (fuzzing: parse→write equals the input for any
  content); unknown fields and key order in the table are preserved.
- **Copies of files before every write** — `/var/lib/bannin/backups/` (the last
  `state.backups`, mode 0600; `awg0.conf` contains the server private key).

## Quick start (pinned keys, no CA)

The main path needs nothing but the `bannin` binary: no certificate authority.
Trust is a one-time exchange of public-key fingerprints (public data; send
them over a channel where they cannot be substituted: your repository, a
direct message, an SSH session).

Prerequisites: a Linux server (amd64 or arm64) with systemd and Docker, on
which the AmneziaVPN app has set up AmneziaWG (a running container
`amnezia-awg*`).

The steps follow what each side needs from the other. The cluster needs the
agent fingerprint before its Egress object can be created, and only that
object produces the controller key and the cluster name the agent
registers. So the agent is installed and started first, **without any
client**, and the cluster is registered at the end. Every command below is
run on the VPN server as root.

1. **Install** ([Installation details](#installation-details)). `V` is the
   release without `v`, the same as the watari chart:
   ```sh
   V=1.10.1
   base=https://github.com/ifZenElse-team/watari/releases/download/v$V
   curl -fsSL -O $base/install.sh -O $base/SHA256SUMS -O $base/SHA256SUMS.sigstore.json
   # install.sh itself is listed in the signed SHA256SUMS: check the signature, then the script
   cosign verify-blob --bundle SHA256SUMS.sigstore.json \
     --certificate-identity https://github.com/ifZenElse-team/watari/.github/workflows/release.yml@refs/tags/v$V \
     --certificate-oidc-issuer https://token.actions.githubusercontent.com SHA256SUMS
   sha256sum -c --ignore-missing SHA256SUMS        # install.sh: OK
   # a release candidate (X.Y.Z-rc.N): add -p
   sh install.sh -S -v $V
   rm -f install.sh SHA256SUMS SHA256SUMS.sigstore.json   # no longer needed
   ```
   `-S` makes `install.sh` refuse release files (binary, unit, examples)
   without a verified signature; it cannot vouch for `install.sh` itself —
   that is already running — hence the two checks before it. Without cosign
   run `sh install.sh -v $V`: the files are then checked only against
   `SHA256SUMS` from the same source (a corrupted download, not a
   compromised source; [Release signature](#installation-details)). The
   three downloaded files are not needed after the installation (an update
   downloads them again), hence the `rm -f`.
   This creates the system user `bannin` (member of `docker`), installs
   `/usr/local/bin/bannin`, the unit and `/etc/bannin/config.example.yaml`,
   and creates `/etc/bannin/tls` and `/etc/bannin/clients.d`. It also prints
   the next steps.
2. **Agent key:**
   ```sh
   bannin keygen -cert /etc/bannin/tls/agent.crt -key /etc/bannin/tls/agent.key \
     -name vpn1 -host vpn1.example.com
   # key: /etc/bannin/tls/agent.key (secret, root:bannin 0640: readable by the service), …   (standard error)
   # sha256:…                                                                                 (standard output: the agent fingerprint)
   ```
   Standard output carries the fingerprint and nothing else, so
   `PIN=$(bannin keygen …)` captures it; the explanation goes to standard
   error and comes first, so the fingerprint is the last line — on a
   terminal, and also over ssh with `2>&1` (where the two streams are
   separate pipes, the command lets the explanation through first).
   Run as root on a server where `install.sh` created the `bannin` account,
   `keygen` gives the agent pair to `root:bannin` with the key `0640`, so the
   service can read it and nobody else can. Anywhere else, and for a client
   pair (`-client`), the key is `0600` and belongs to the caller.
3. **Config.** No client is needed yet. The mode stays `pinned` as shipped
   (this quick start; for a client certificate from a CA it becomes `ca` —
   step 3 of [the CA quick start](#quick-start-client-certificate-from-a-ca)).
   Two values are this server's own:
   `server.name` (its name in the cluster and in the logs) and
   `server.endpoint` (the public name or address the cluster connects to).
   Put yours into the first line and run the three commands as they are:
   ```sh
   NAME=vpn1 HOST=vpn1.example.com
   install -o root -g bannin -m 0640 /etc/bannin/config.example.yaml /etc/bannin/config.yaml
   sed -i -e "s/^  name: vpn1$/  name: $NAME/" -e "s/^  endpoint: vpn1\.example\.com$/  endpoint: '$HOST'/" /etc/bannin/config.yaml
   grep -E '^  (name|endpoint):' /etc/bannin/config.yaml   # your two values
   ```
   Use `install`, not `cp`. The service runs as `bannin` and must be able to
   read the file. A copy made by root stays `root:root 0640`, and the agent
   then fails with `permission denied` (`bannin check` names the file and the
   command that fixes it). The `sed` expressions match the two lines of the
   shipped example (English and Russian alike) and nothing else; any other
   value can be changed the same way or in an editor. The example is ready
   for this path: `tls` in `pinned` mode with the files of step 2,
   `clients: []`, `allowed_sources: []`, `read_only: true` and the line that
   reads `clients.d`. The effective part is:
   ```yaml
   server:
     name: vpn1
     endpoint: vpn1.example.com
   tls:
     mode: pinned
     cert_file: /etc/bannin/tls/agent.crt
     key_file: /etc/bannin/tls/agent.key
   clients: []                    # registered in step 7, one file per cluster in clients.d
   allowed_sources: []            # each client brings its own (bannin client add -source)
   include: [clients.d/*.yaml]
   read_only: true
   ```
4. **The entry for the cluster** (step 3 of the
   [watari quick start](../README.md#quick-start)): this server as an entry
   of `spec.servers` of the Egress object, from the config and the running
   AmneziaWG container (it detects the container, the interface and the
   port, and changes nothing):
   ```sh
   bannin egress
   ```
   ```yaml
       - name: vpn1
         endpoint: "vpn1.example.com:33355"     # server.endpoint and the AmneziaWG UDP port
         serverPublicKey: "…"                   # the server public key
         agent:
           url: "https://vpn1.example.com:7443" # server.endpoint and the port of listen.api
           pins: ["sha256:…"]                   # the agent fingerprint (step 2)
   ```
   Copy the lines as they are and do not re-indent them: they already start
   with the four spaces an entry under `servers:` needs (the block above
   looks indented further only because it sits inside this list), so they
   replace the entry of the example object or follow `servers:` as printed. `bannin egress -json` prints the same
   as JSON. If the container is not running, the command says so and how to
   start it.
5. **First run, read-only:**
   ```sh
   runuser -u bannin -- bannin check                 # OK lines, the agent key; WARN read_only and "no clients yet: register a cluster …"
   systemctl enable --now bannin
   journalctl --no-pager _SYSTEMD_INVOCATION_ID=$(systemctl show -p InvocationID --value bannin)   # this start only: "bannin started", read_only: true, WARN "no clients yet: …"
   runuser -u bannin -- bannin reconcile -dry-run    # "No drift."
   curl -s 127.0.0.1:9201/healthz                    # {"status":"ok"}
   ```
   The `journalctl` line shows the log of the current start of the service
   only (`-u bannin -n 20` would also show the end of an earlier
   installation's log).
   An agent without clients is a valid state. It runs, reconciles and serves
   `/healthz`, and it refuses every API request: until a client is
   registered, no address is admitted and no key is accepted.
6. **Go live.** Set `read_only: false` and apply it; no restart is needed,
   and nothing happens yet because no client is registered:
   ```sh
   sed -i 's/^read_only: true/read_only: false/' /etc/bannin/config.yaml
   systemctl reload bannin
   ```
7. **Register the cluster.** In the cluster, install the operator and apply
   the Egress object with the entry of step 4 (steps 2–3 of the watari
   quick start). Its status then gives the controller key fingerprint and the
   name of its slots on this server, and the command that registers them:
   ```sh
   kubectl -n watari get egress watari -o jsonpath='{.status.peers.registerCommand}{"\n"}'
   # bannin client add -name watari-watari-3fa9c1 -key sha256:… -cluster watari-watari-3fa9c1 -max-slots 4 -source <address>
   ```
   Run it with `<address>` replaced by the address the cluster connects from
   (the controller cannot know it). The cluster already tries to connect,
   and the agent remembers the addresses it refused:
   ```sh
   bannin rejected
   # ADDRESS       LAST SEEN                FIRST SEEN               CONNECTIONS  WHY
   # 198.51.100.7  2026-12-13 10:04:31 UTC  2026-12-13 10:01:02 UTC  7            in no allowed_sources
   ```
   (the same addresses are in the log: `journalctl -u bannin | grep 'rejected: source address not allowed'`).
   An address you do not recognize is a scanner of the public port: do not
   admit it. `bannin client add` without `-source` prints these addresses
   and the command with `-source`; it never admits one by itself. A
   cluster that is already registered and now connects from a new address
   (its nodes or NAT changed): the same command with `-update` and all its
   addresses (`-source` may be repeated); its object shows the exact command.
   ```sh
   bannin client add -name watari-watari-3fa9c1 -key sha256:… -cluster watari-watari-3fa9c1 -max-slots 4 -source 198.51.100.7/32
   ```
   `-source` becomes the client's own `allowed_sources`: the agent accepts
   connections from that address, for this key only. The common
   `allowed_sources` can stay empty. Without `-source` the client uses the
   common list, and the command refuses while that list is empty. The
   command tells the running service, which applies the new file at once
   (an older service picks it up within 10 s); no restart is needed. Instead of carrying the
   fingerprint here, you can issue a one-time join token with which the
   cluster registers itself: `bannin token create -cluster watari-watari-3fa9c1 -max-slots 4
   -source 198.51.100.7/32`
   ([Registering a cluster with a join token](#registering-a-cluster-with-a-join-token)).

   While the agent refuses, the controller asks it every 10 s, so the
   instances get their slots within seconds of the registration and the
   object reaches `VERDICT ok` usually well under a minute after it. In the Amnezia app the instances appear as
   `watari · watari-watari-3fa9c1 · …`, and people's entries are left intact.

Controllers other than the watari operator follow the same steps.
`bannin keygen -client -cert ctl.crt -key ctl.key -name demo-controller`
creates their pair and prints the fingerprint for `bannin client add -key`
(the private key stays with the controller). The agent fingerprint goes into
the controller's settings: `client.PinnedTLSConfig`, or a pins file with
`TLSOptions.ServerPinsFile`.

If the controller is refused, the agent log has the line
`rejected: client not allowed` with the `public_key_sha256` of the key that
arrived: compare it with the registered one. A connection from an address
that is not admitted is closed before TLS. Look at the client's
`allowed_sources` (`bannin client list`) and at the addresses refused
recently (`bannin rejected`). `bannin rejected` also lists the keys and
certificates refused from an admitted address (a second table: the key
fingerprint, or the CN and URI SANs in `ca` mode, the address, when and how
often), with the command that registers each. A refused key proves
nothing about who presented it: anyone who can connect from an admitted
address (any pod behind the cluster's NAT) can present a self-signed
certificate with a key and names of its own. So for an address that a
registered client has in its `allowed_sources` the command is `bannin client
add -update` of that client with `KEY` in place of the key (`URI` or `CN` for
a client known by its certificate; `-json`: `"placeholder"`, since 1.10.0):
compare the listed fingerprint with the one the cluster itself reports — the
`status.peers.registerCommand` of its Egress object (for example, the object
was deleted and created again and has a new key), or the controller's own
output — and run that exact command; never put a key from this list into a
registered client unchecked. A client that is not registered at all gets a
ready command with the refused key and `NAME`, `CLUSTER` to fill in (a new
client takes no cluster from another one: a cluster under two clients is
refused), under the same warning. The certificate names (CN, URI SANs) are
the peer's own text: the service keeps and logs them, and `bannin rejected`
prints them, with every control or format character escaped (`\x1b`,
`\n`, `\u202e`), at most 256 characters each and 8 URIs; in `mixed` mode
they count as a registered client's names only when the certificate chained
to the client CA (`"chain_verified": true` in the file). A key whose client has since had a newer key registered from the same
address is shown as superseded, without a command (`-json`:
`"superseded": true`), and the address row says that its key is refused
only for a key still not registered that was refused at or after the
address's last refusal (since 1.9.1).

### Quick start: client certificate from a CA

The recommended setup for clusters that already issue certificates
(cert-manager, Vault PKI): the controller presents a short-lived client
certificate from your CA, reissued as often as you like (daily), and the
agent verifies it by the CA (`tls.mode: ca`); the agent keeps its own
self-signed key from `bannin keygen`, which the cluster pins by fingerprint
(docs/reference.md, "Recommended setup"). The VPN server needs no server
certificate from the CA and nothing to renew. The client is registered by
the URI SAN of its certificate, so a reissued certificate (a new key)
needs no new registration.

Everything is the [Quick start](#quick-start-pinned-keys-no-ca) above,
with three differences. You need the certificate of the CA that issues
the controller certificates (public; here `/root/client-ca.crt`) and the
URI SAN the controller certificate carries (here
`spiffe://example.com/watari/east`).

1. **Install** — step 1 above.
2. **Agent key and the client CA:**
   ```sh
   bannin keygen -cert /etc/bannin/tls/agent.crt -key /etc/bannin/tls/agent.key \
     -name vpn1 -host vpn1.example.com -client-ca /root/client-ca.crt
   # client CA: /etc/bannin/tls/client-ca.crt (certificates: 1; public, 0644; root:bannin …)   (standard error)
   # sha256:…                                                                                 (standard output: the agent fingerprint)
   ```
   `-client-ca` checks that the file holds CA certificates and nothing else
   (a private key is refused) and installs it next to the agent pair as
   `client-ca.crt`, readable by the service. `bannin keygen -client-ca FILE`
   alone installs only the CA (a CA added later, or a new one with `-force`).
   The original `/root/client-ca.crt` is no longer needed after that.
3. **Config** — step 3 above, then switch the example to `tls.mode: ca`
   (it has the `client_ca_file` line ready, commented out):
   ```sh
   sed -i -e 's/^  mode: pinned  /  mode: ca      /' -e 's|^  # client_ca_file: |  client_ca_file: |' /etc/bannin/config.yaml
   grep -E '^  (mode|client_ca_file):' /etc/bannin/config.yaml   # mode: ca, client_ca_file: /etc/bannin/tls/client-ca.crt
   ```
   Skipped, the agent stays in `pinned` mode and does not use the CA:
   `bannin check` warns about it (`a client CA is installed … but tls.mode is
   pinned`).
4. **The entry for the cluster** — step 4 above: `bannin egress` prints
   `agent.pins`, because the agent certificate is self-signed.
5. **First run, read-only** — step 5 above. `bannin check` also says "the
   server certificate is self-signed (bannin keygen): … a controller
   verifies the agent by its key fingerprint" and `client CA
   /etc/bannin/tls/client-ca.crt`.
6. **Go live** — step 6 above.
7. **Register the cluster by its URI SAN.** The Egress object of the
   cluster uses the client certificate from the CA
   (`spec.peers.clientSecretName`, [docs/operator.md](../docs/operator.md#client-certificate-from-a-ca),
   "Client certificate from a CA"), and its `status.peers.registerCommand`
   then carries `-uri` instead of `-key`:
   ```sh
   bannin rejected                                    # the address the cluster connects from
   bannin client add -name watari-watari-3fa9c1 -uri spiffe://example.com/watari/east -cluster watari-watari-3fa9c1 -max-slots 4 -source 198.51.100.7/32
   ```
   Register with `-uri` (or `-cn` for a certificate without a URI SAN), not
   with `-key`: the fingerprint of today's certificate stops working at the
   next reissue.

### Alternative: CA mode

The setup above keeps the agent's own key; this one issues the agent's
server certificate from a CA too (and the cluster trusts it through
`spec.peers.caSecretRef`, with no pins), at the price of renewing it on
every VPN server.

Use `tls.mode: ca` when you already run and maintain a PKI. The agent
trusts any client certificate issued by `tls.client_ca_file` that has an
allowed URI SAN (preferred) or CN, `extKeyUsage clientAuth`, and is within
its validity period.

- Use a CA dedicated to `bannin`: the CA the agent trusts as the issuer of
  client certificates must not issue certificates for anything else.
- Client certificate (controller): client usage only, a URI SAN per cluster,
  e.g. `spiffe://example/demo/watari-controller`, EC P-256, short lifetime
  (e.g. 24 h, max 72 h) — "revocation by expiry" without any action.
- Server certificate (agent): server usage only, the name(s) of the VPN
  server (`vpn1.example.com`; an IP SAN when connecting by address).
- Put `client-ca.crt` (the issuer certificate, public) on the server; the
  controller trusts the same issuer for the agent certificate.
- Renewing the server certificate on the VPN server is the operator's job
  (a timer with a narrow policy that can only issue this server's
  certificate, or a longer-lived certificate issued manually). The agent
  picks up new files by itself.

Example with a dedicated Vault PKI mount, e.g. `pki-agent`:

- role `bannin-client` (for the controller): `client_flag=true`,
  `server_flag=false`, `allowed_uri_sans="spiffe://example/demo/watari-controller"`
  (one URI per cluster), `allow_any_name=false`, `enforce_hostnames=false`,
  `require_cn=false`, `key_type=ec`, `key_bits=256`, `ttl=24h`, `max_ttl=72h`;
  in Kubernetes it can be issued by the Vault Secrets Operator
  (`VaultPKISecret` with `role: bannin-client`, `uriSans: [spiffe://example/demo/watari-controller]`,
  renewal before expiry) and mounted into the controller pod;
- role `bannin-server` (for the agent): `server_flag=true`, `client_flag=false`,
  `allowed_domains` — VPN server names (`vpn1.example.com`, …),
  `allow_bare_domains=true`, `allow_subdomains=false`, `allow_ip_sans=true`
  when connecting by address, `key_type=ec`, `ttl` according to how renewal
  on the server is done.

Config: `tls.mode: ca`, `cert_file`/`key_file` (server certificate),
`client_ca_file`, and in `clients` — `uri` (or `cn`) and `clusters`:

```yaml
tls:
  mode: ca
  cert_file: /etc/bannin/tls/server.crt
  key_file: /etc/bannin/tls/server.key
  client_ca_file: /etc/bannin/tls/client-ca.crt
clients:
  - uri: spiffe://example/demo/watari-controller
    clusters: [demo]
```

```sh
install -o root -g bannin -m 0640 server.crt server.key client-ca.crt /etc/bannin/tls/
```

## Configuration

YAML (the same format as Kubernetes manifests and the watari operator; TOML
would need another dependency and JSON has no comments). An unknown key, a
second document or an invalid value is an error listing all problems at
once. Fully commented examples: [`deploy/config.example.yaml`](deploy/config.example.yaml)
(English comments) and [`deploy/config.example.ru.yaml`](deploy/config.example.ru.yaml)
(Russian comments; the same values — a test checks that both pass validation
and are identical). The file has no secrets: only paths and public-key
fingerprints. Default path: `/etc/bannin/config.yaml`. Check it with
`runuser -u bannin -- bannin check` (as the service user: the file must be
readable by it, `root:bannin 0640`; another file: `-config F`).

The config may be split over files: `include` lists more files that hold
clients, e.g. one file per cluster in `/etc/bannin/clients.d`, written by
`bannin client add` ([Registering a cluster](#registering-a-cluster-bannin-client)).

### Reference

| Key | Default | Meaning |
|---|---|---|
| `server.name` | — (required) | server name in API responses and logs; `[a-zA-Z0-9._-]`, up to 63 chars |
| `server.endpoint` | empty | address given to replicas, `host[:port]`; without a port — the interface `ListenPort`. The agent does not detect its external address |
| `server.dns` | `[1.1.1.1, 1.0.0.1]` | DNS for replica configs |
| `server.mtu` | `0` | `0` — from the interface config (if it has `MTU`), otherwise omitted; else 576…9000 |
| `server.client_allowed_ips` | `"0.0.0.0/0, ::/0"` | `AllowedIPs` for replica configs |
| `server.persistent_keepalive` | `"25"` | seconds or a range `"25-35"` (as in Amnezia exports) |
| `amnezia.docker` | `/usr/bin/docker` | path to docker |
| `amnezia.container` | empty | empty — the only **running** container whose name matches `container_pattern`; several matches — error "set it explicitly" |
| `amnezia.container_pattern` | `^amnezia-awg` | regular expression for auto-detection |
| `amnezia.interface` | empty | empty — the only interface from `awg show interfaces` inside the container |
| `amnezia.dir` | `/opt/amnezia/awg` | directory of Amnezia files inside the container |
| `amnezia.config_file` | empty | empty — `{dir}/{interface}.conf` |
| `amnezia.clients_table` | empty | empty — `{dir}/clientsTable` |
| `amnezia.awg` | `awg` | the `awg` command inside the container |
| `amnezia.exec_timeout` | `15s` | timeout of one `docker exec`; 1s…2m |
| `peers.max_slots` | `32` | limit of own slots; 1…250 |
| `peers.lease_ttl` | `24h` | an unconfirmed slot is deleted after this; at least 10m |
| `peers.startup_grace` | `1h` | a slot whose lease ends within this of the service start is kept until start + this, once per confirmation (see [Lease](#lease)); 0…168h |
| `peers.name_template` | `watari · {cluster} · {instance}` | name in the clients table; must contain `{cluster}` and `{instance}`, may contain `{label}`; not translated |
| `peers.allocation` | `after_last` | `after_last` (compatible with the Amnezia app) or `lowest_free` |
| `peers.exclude` | `[]` | IPv4 addresses never assigned |
| `peers.reconcile_interval` | `1m` | 10s…1h |
| `peers.lease_check_interval` | `1m` | 10s…1h |
| `state.dir` | `/var/lib/bannin` | state (the truth about own entries), backups of server files, join tokens (`tokens.json`: hashes only) |
| `state.backups` | `20` | copies kept per file; 0…1000 (0 — none) |
| `listen.api` | `:7443` | HTTPS API, mTLS only |
| `listen.local` | `127.0.0.1:9201` | `/healthz`, `/metrics` and `POST /reload` (check the config files now; what `bannin client add/remove` call); loopback only (no authentication on this port) |
| `tls.mode` | — (required) | `pinned` (no CA), `ca` or `mixed` (both — during a migration) |
| `tls.cert_file`, `tls.key_file` | — (required) | the agent certificate and key; re-read on change |
| `tls.client_ca_file` | — | required in `ca` and `mixed`; must not be set in `pinned` |
| `clients[].uri` | — | exact URI SAN of the client certificate (`ca`, `mixed`; preferred) |
| `clients[].cn` | — | exact Common Name (if no URI; `ca`, `mixed`) |
| `clients[].public_key_sha256` | — | client public-key fingerprints `sha256:…` (`pinned`, `mixed`); several — during key rotation; one fingerprint may appear in only one rule |
| `clients[].name` | — | client label for logs; required with `public_key_sha256` |
| `clients[].clusters` | — (required) | clusters whose slots this client manages; a cluster may be listed under one client only ([Several clusters on one server](#several-clusters-on-one-server)) |
| `clients[].max_slots` | `0` | limit of slots in the clusters of this client; 0…250, `0` or absent — no limit of its own (only `peers.max_slots`) |
| `clients[].allowed_sources` | — | CIDRs this client connects from. When set, the client's requests are accepted **only** from them (`403 forbidden_source` otherwise) — not from the common `allowed_sources` and not from the addresses of other clients; absent — the common list |
| `allowed_sources` | — (required as soon as a client has no list of its own) | CIDRs connections are accepted from, for the clients without a list of their own. Connections from addresses in neither this list nor any client's list are closed before TLS |
| `include` | `[]` | glob patterns of more files, absolute or relative to the directory of the main file (`[clients.d/*.yaml]`); see the notes below |
| `limits.requests_per_minute` | `120` | token bucket per client |
| `limits.burst` | `30` | |
| `limits.max_body_bytes` | `4096` | 256…1048576 |
| `limits.max_renew_slots` | `256` | slots in one `POST /v1/renew` |
| `read_only` | `false` | `true` — change nothing on the server (first install) |
| `log_level` | `info` | `debug`, `info`, `warn`, `error` |
| `language` | empty (English) | `en` or `ru` — language of human-readable output and default language of API messages; see [Languages](#languages) |

Notes:

- `read_only: true` (or `bannin serve -read-only`) is the first-check mode:
  the server is not changed, leases are not enforced (the log says "would
  delete"), reconciliation only reports drift, PUT/DELETE answer
  `503 read_only`. The `-read-only` flag is not cleared by a config reload.
- In `ca` mode fingerprints are a config error; in `pinned` mode — `uri`/`cn`.
- A cluster listed under two `clients[]` entries is a config error
  (`clients[1].clusters: demo is already in clients[0]`): the service does
  not start with such a file, a reload keeps the previous config, and
  `bannin check` reports it. Several fingerprints in one entry (key rotation)
  are one client.
- `include`: the matching files are read in the order of their paths. An
  included file may hold **only** `clients` and `allowed_sources` (any other
  key, a nested `include` or a second document is an error that names the
  file); its entries are appended to the lists of the main file, and the
  whole validation runs on the result, so a cluster or a fingerprint taken
  in one file is refused in another. A problem of an entry in an included
  file names the file and the index within it:
  `clients.d/west.yaml: clients[0].clusters: east is already in clients[0] of clients.d/east.yaml`.
  A pattern that matches nothing is fine (an empty directory); a malformed
  pattern or a matching file that cannot be read or parsed is a config
  error, exactly like a broken main file. `*` does not cross a `/` and
  there is no `**`. The files need the same access as the main one
  (`root:bannin 0640`); they hold no secrets.

### Registering a cluster (`bannin client`)

A new cluster — a new controller — is registered with one command on the VPN
server, the way a CI runner is registered; no YAML is edited. The two values
come from the status of the Egress object in that cluster:

```sh
kubectl -n NS get egress NAME -o jsonpath='{.status.peers.clientKeyFingerprint} {.status.peers.cluster}'
# sha256:…  east-watari-watari
```

On the server, as root (the config directory belongs to root):

```sh
bannin client add -name east -key sha256:… -cluster east-watari-watari -max-slots 12 -source 198.51.100.7/32
```

```
written /etc/bannin/clients.d/east.yaml:
  clients:
    - name: east
      public_key_sha256:
        - sha256:…
      clusters:
        - east-watari-watari
      max_slots: 12
      allowed_sources:
        - 198.51.100.7/32
the running service was told and applies the change now (its log: "config reloaded and applied", or "config reloaded: no changes" when the effective configuration stays the same)
```

`-update` with exactly the content the file already has writes nothing,
does not tell the service and says `… already has this content: nothing
changed, nothing to apply`.

The command writes one file, `clients.d/<name>.yaml` next to the main config
(mode 0640, the group of the directory; a temporary file and a rename, so
the service never reads half a file), and touches nothing else. Before
writing it loads the whole configuration with the new file in place and runs
the full validation: a cluster that another client already has, a
fingerprint that is already pinned, a bad CIDR are refused with the usual
messages and nothing is written. The running service is not contacted: it
notices the file by its own reload.

| Flag | Meaning |
|---|---|
| `-name N` | client name: the file name and the label in the log; `[a-z0-9][a-z0-9-]{0,39}` |
| `-key sha256:…` | public-key fingerprint of the controller (`pinned`, `mixed`); repeat it while a key is rotated |
| `-uri U`, `-cn CN` | instead of `-key` in `ca` and `mixed` modes: URI SAN or Common Name of the client certificate |
| `-cluster C` | cluster whose slots the client manages; repeatable |
| `-max-slots N` | limit of slots of this client (`clients[].max_slots`); absent — only `peers.max_slots` |
| `-source CIDR` | where the controller connects from: written as the client's own `allowed_sources`, so its key is accepted only from there; repeatable. Without it the client uses the common `allowed_sources` of the main config |
| `-update` | replace the existing file of this client (a changed key, cluster list or limit); without it an existing file is an error |

The main config must read the directory: `include: [clients.d/*.yaml]` (the
example config has the line). A config written before this feature keeps
working as it is; `bannin client add` then writes nothing and prints the
line to add — it never edits `config.yaml` itself.

```sh
bannin client list            # -json for automation
```

```
NAME             CLUSTERS            SLOTS  MAX  LAST SEEN                             FILE                 IDENTITY
demo-controller  demo                3      -    2026-12-15 10:04:31 UTC 198.51.100.7  config.yaml          sha256:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=
east             east-watari-watari  2      12   -                                     clients.d/east.yaml  sha256:…
LAST SEEN: the last request the service admitted and its source address, written by the service within a minute; kept since 2026-12-15 09:00:02 UTC (- : none since then)
```

Every client of the effective configuration (the main file and the included
ones), where it is defined and how many slots its clusters hold by the state
file (the live server is not read; `?` when the state directory is not
readable by the calling user). LAST SEEN (since 1.9.1) is when the client
last reached the service — its last request the service admitted
(authenticated, from an allowed address), reads included — and the address
it came from. The agent logs changes and refusals, not reads, so this is
where to see that a cluster which only reads is connecting at all. The
service keeps it in memory and writes `<state dir>/clients-seen.json`: a new
client or a new address within a second, later requests of the same client
at most once a minute (the time shown is at most a minute old while it keeps
coming), and once more when it stops; it is kept across restarts. Nothing
is logged per request. `-json`: `last_seen` (null when not seen) and
`last_source` per client, `seen_since` — since when the list is kept.
`bannin check` warns about a client that holds slots and has not reached the
agent for longer than a quarter of `peers.lease_ttl` (6 h by default): a
watari controller asks every `accounts.interval` (30 s) and renews well
within the lease, so a quarter of it without a request means it does not
reach the agent, with three quarters of the lease left to act before its
slots expire.

```sh
bannin client remove east                       # the slots stay until their lease expires
bannin client remove east -delete-slots -yes    # the file, then the slots of its clusters
```

`remove` deletes only a file that `add` writes — `clients.d/<name>.yaml`; for
a client defined in the main config or in another file it says which file to
edit. Without `-delete-slots` it reports how many slots stay and the command
that deletes them (`bannin delete -cluster … -yes`); with `-delete-slots`
(needs `-yes`) the file is removed first, the command waits until the
running service has reloaded its config without the client (it asks the
local port, up to 22 s; no wait when the service is not running), and only
then deletes the slots through the same path as `bannin delete -cluster` —
so a controller that is still running cannot register them again in
between. If deleting a slot fails, the file is already gone and the command
says which `bannin delete -cluster … -yes` to run. A removal that would
leave the configuration invalid (for example, the file holds the common
`allowed_sources` other clients rely on) is refused. The last client may be
removed: an agent without clients is valid and refuses every request.

`client add` and `client remove` need write access to the config directory
(root); `client list` needs only to read the config.

### Registering a cluster with a join token

The same registration without carrying the fingerprint from the cluster to
the server: the server administrator issues a **one-time join token**, the
cluster presents it, and the agent registers the cluster's controller by
itself — the way a CI runner is registered with a registration token. It
needs `tls.mode: pinned` or `mixed` (the client is registered by the
fingerprint of the key it connects with) and `include: [clients.d/*.yaml]` in
the config (as in the example config).

On the server, as root:

```sh
bannin token create -cluster east-watari-watari -source 198.51.100.7/32 -name east -max-slots 12 -ttl 1h
```

```
join token 5d0c2a9e41b7f3a8 (shown once; store it as a secret): client east, clusters east-watari-watari, max slots 12, accepted from 198.51.100.7/32 until 2026-12-11 15:04 UTC (1h0m0s); see: bannin token list
bnj_5d0c2a9e41b7f3a8.Qm9…
```

The token itself is the only line on stdout (`TOKEN=$(bannin token create …)`);
the description goes to stderr. `-cluster` (repeatable) is what the client
will be allowed, `-source` (required, repeatable) is the address or CIDR the
controller connects from, `-name` is the client and file name (default: the
first cluster), `-max-slots` is the client's slot limit, `-ttl` is at most
`168h` (7 days, default `1h`). The command validates the future client entry
against the whole config (a taken cluster or name is refused right away) and
refuses in `ca` mode.

In the cluster the token goes into a Secret that the Egress object refers to
(`servers[].agent.joinTokenSecretRef`, `docs/operator.md`):

```sh
kubectl -n watari create secret generic vpn-1-join --from-literal=token="$TOKEN"
```

The controller connects with its own key; the agent does not know it, sees
an active token for that address, lets the connection through to
`POST /v1/join` only, checks the token and writes
`/etc/bannin/clients.d/east.yaml` — the same file, through the same
validation, as `bannin client add -name east -key <the key of the connection>
-cluster east-watari-watari -max-slots 12 -source 198.51.100.7/32` would (the
token's sources become the client's own `allowed_sources`). The
token is marked used, the config is reloaded, and the controller goes on to
register its slots in the same pass.

```sh
bannin token list
# ID                NAME  CLUSTERS            SOURCES          EXPIRES           STATE  USED BY
# 5d0c2a9e41b7f3a8  east  east-watari-watari  198.51.100.7/32  2026-12-11 15:04  used   sha256:… 198.51.100.7
bannin token revoke 5d0c2a9e41b7f3a8     # a token that is no longer needed
```

What to know:

- **The token is a secret until it is used**, and only then: it is valid
  once, for a limited time, from the listed addresses, and gives exactly the
  clusters and the limit written into it. The agent stores only its SHA-256
  (`tokens.json` in the state directory, 0600); the log, the audit records
  and `token list` carry the token **id** (the part before the dot), never
  the token.
- **While a token is active** the agent accepts connections from the token's
  `-source` addresses even if they are not in `allowed_sources`, and lets a
  client with an unknown key finish the TLS handshake from there. Such a
  client can call `POST /v1/join` and nothing else: every other path answers
  `403` and closes the connection. `bannin check` reports active tokens.
  Without an active token nothing changes: an unknown key is rejected in the
  handshake, a foreign address before TLS.
- Wrong, expired, used, revoked, issued for another address — the answer is
  the same `403 invalid_join_token`; the reason is only in the agent's log
  (`op=join`, `reason=…`, `token_id=…`). Attempts are rate-limited per
  address (6 per minute) on top of the common limit.
- A conflict with the configuration at the moment of use (the cluster was
  given to another client meanwhile, the client file exists) is
  `409 join_conflict` and does **not** use the token up; a key that is
  already a client gets `409 already_registered`.
- **The service writes the client file itself**, so `token create` (as root)
  gives the service group write access to `clients.d`
  (the main config and the keys stay read-only for the service), and the
  systemd unit lists `ReadWritePaths=-/etc/bannin/clients.d`. After an
  upgrade from a version without join tokens install the new unit
  (`systemctl daemon-reload`, restart); otherwise the answer is
  `503 join_unavailable` and the token stays valid.
- In `-read-only` mode join answers `503 read_only`; the token stays valid.
- Used and expired tokens are kept in `token list` for 7 days, then dropped.
- Removing a cluster is the same as before: `bannin client remove east`.

### Several clusters on one server

One agent can serve several clusters — several Egress objects of one
Kubernetes cluster, or several Kubernetes clusters. The agent keeps them
apart by the cluster part of the slot name, and a controller treats **every**
slot of its cluster as its own (it deletes the ones it does not know), so:

- **one cluster value — one client.** Give every controller its own entry in
  `clients` — its own file in `clients.d` — with its own key and its own
  `clusters`. The config does not accept a cluster under two entries, in one
  file or in two: two controllers of one cluster would delete each other's
  slots;
- **the values must differ.** The watari operator's default ends with an
  identifier of the Kubernetes cluster (`<namespace>-<name>-<id>`: `watari-watari-3fa9c1`), so defaults differ
  by themselves; for readable values set the operator's cluster name
  (`clusterName` in the chart: the default becomes `<clusterName>-<namespace>-<name>`,
  `east-watari-watari` in the examples here) or an explicit `spec.peers.cluster`
  (see `docs/operator.md`, "Several Kubernetes clusters on one VPN server");
- **`clients[].max_slots`** bounds one client: when the clusters of the
  client hold that many slots, a new slot is refused with `409 slot_limit`
  (the message names the client's limit); confirming a slot, changing its
  label or replacing its key is not a new slot. `peers.max_slots` remains the
  limit of the whole agent and is checked too, so without the per-client
  limits one cluster can take every slot: with several clients, give each
  one a limit (`bannin client add -max-slots`, `bannin token create
  -max-slots`) — `bannin check` and the service log at start warn while some
  client has none. Lowering a limit below the current
  number deletes nothing: only new slots are refused. `bannin` commands on
  the server are not limited by `clients[].max_slots`;
- **addresses.** Every slot takes one address of the interface subnet, next
  to people's entries: the sum of the limits should fit into
  `peers.max_slots` and into the free addresses (otherwise
  `409 address_pool_exhausted`).

One file per cluster, each written by one command
([Registering a cluster](#registering-a-cluster-bannin-client)):

```sh
bannin client add -name east -key sha256:… -cluster east-watari-watari -max-slots 12   # the key of the controller in cluster east
bannin client add -name west -key sha256:… -cluster west-watari-watari -max-slots 12   # another key
```

```
/etc/bannin/config.yaml             peers: {max_slots: 32}, include: [clients.d/*.yaml], everything else
/etc/bannin/clients.d/east.yaml     the client of cluster east
/etc/bannin/clients.d/west.yaml     the client of cluster west
```

```yaml
# /etc/bannin/clients.d/east.yaml
clients:
  - name: east
    public_key_sha256: ["sha256:…"]
    clusters: [east-watari-watari]
    max_slots: 12
```

The files can also be written by hand (`root:bannin 0640`), and the same
entries may still be listed under `clients` in the main file — the result is
the same; `bannin client list` shows all of them and where each one is.

**A cluster that is gone.** A controller deletes its slots when its Egress
object is deleted. If the whole Kubernetes cluster disappeared without that,
its slots stay until the lease runs out (`peers.lease_ttl`, 24 h) and keep
counting against the limits. To remove them at once together with the
client (its key no longer gets in):

```sh
bannin client list                                # the client, its clusters, how many slots
bannin client remove east -delete-slots -yes      # as root: clients.d/east.yaml, then the slots of its clusters
```

For a client that is written in the main config: delete it from `clients`
by hand, then

```sh
runuser -u bannin -- bannin list -cluster east-watari-watari       # what is there
runuser -u bannin -- bannin delete -cluster east-watari-watari -yes
```

`bannin delete -cluster` deletes every slot of that one cluster (and nothing
else); without `-yes` it only says how many there are. Do not run either
command for a cluster whose controller is alive: the controller registers the slots again
within its reconciliation interval, and the tunnels of that cluster to this
server drop in between.

### Changing the config without a restart

`systemctl reload bannin` (SIGHUP) or simply write the file — the service
checks the main file and the included ones every second (since 1.9.0;
10 s before), and `bannin client add` / `remove` tell it at once on the
local port (`POST /reload` on `listen.local`: it only makes the service
check its files; an older service answers 404 and the command says that its
poll applies the change; nothing answering — the service is not running —
is said too, and the command succeeds anyway): a changed file, a new
file that an `include` pattern matches (what `bannin client add` writes) and
a removed one are all noticed (by the set of matching paths, their sizes and
modification times). The new config is validated completely (as at startup)
and, if the `tls` section changed, together with the certificate files; an
invalid file — the main one or an included one — is not applied (the previous one keeps working, the log says
`new config not applied; keeping the previous one`,
`bannin_config_reloads_total{result="error"}`). Mutating operations
(registration, deletion, reconciliation) see either the old or the new
config as a whole.

| Applied on the fly | Only with `systemctl restart bannin` |
|---|---|
| `clients` (including fingerprints — also for already open connections), `allowed_sources`, `read_only`, `limits.*`, `tls.*` (mode, file paths), `server.*` (name, endpoint, DNS, MTU…; `server_fingerprint` is recomputed), `peers.max_slots`, `peers.lease_ttl`, `peers.startup_grace`, `peers.name_template` (reconciliation renames entries), `peers.allocation`, `peers.exclude`, `state.backups`, `log_level`, `language` | `listen.*` (ports), `state.dir`, `amnezia.*` (container, paths, commands), `peers.reconcile_interval`, `peers.lease_check_interval` — when they change the log says the change requires a restart, the previous values stay in effect, everything else is applied |

## Languages

Two languages are supported: **English (default)** and **Russian**. The
language applies to everything a human reads: command output (`check`,
`list`, `reconcile`, `delete`, `keygen`, `fingerprint`, help/usage and flag
help), config validation errors, and human-readable API fields
(`error.message`, `problem`, `problems`, `live_error`).

Language selection for commands, first match wins:

1. the `-lang en|ru` flag (accepted by every command, also before the command:
   `bannin -lang ru check`);
2. the environment variable `BANNIN_LANG`;
3. `language:` in the config file;
4. for one-off commands only (not `serve`) — the locale: `LC_ALL`, then
   `LC_MESSAGES`, then `LANG` (e.g. `ru_RU.UTF-8`);
5. English.

API: the `Accept-Language` request header (q-values are honoured; `en`,
`ru`), otherwise `language` from the config, otherwise English. Responses
carry `Content-Language`. Machine fields never change: `error.code`,
`result`, drift codes, metric names and labels.

What is deliberately not translated:

- **The service journal** (JSON logs) is always English, with stable `msg`
  strings and structured fields, so logs are searched and parsed the same way
  on every installation. `language` does not affect logs.
- **Low-level diagnostic causes** appended to messages (OS, Docker and parse
  errors) are English in both languages.
- **Machine output:** `reconcile -json` and `list -json` are English and
  stable.
- **`install.sh`** messages are English only.
- **The Amnezia app entry name** (`peers.name_template`, default
  `watari · {cluster} · {instance}`) is a setting, not a translation.

Adding a language: add `internal/i18n/messages_xx.go` with the same keys as
the English catalog, add the `Lang` constant and register the catalog map;
`TestCatalogComplete` checks that every key exists in every language with the
same set of parameters. See [CONTRIBUTING.md](CONTRIBUTING.md).

## API

HTTPS on `listen.api` (default `:7443`), **mTLS only**, TLS 1.3. Full
description: [`api/openapi.yaml`](api/openapi.yaml) (linted in CI).

| Method and path | What it does |
|---|---|
| `GET /v1/server` | what a replica needs for its tunnel config: server public key, port, obfuscation parameters (Jc, Jmin, Jmax, S1–S4, H1–H4, I1–I5 etc. as strings), subnet, default DNS/AllowedIPs/MTU/keepalive, server endpoint (from the config), agent version, server name, `fingerprint`, `lease_ttl_seconds` (lease duration; not part of `fingerprint`). No secrets |
| `GET /v1/peers` | own slots (only of the client's clusters): slot, key, whether a PSK is set, address, name, created, confirmed, expires, latest handshake, traffic counters, replica endpoint, unfixed drift. `?live=0` — without live interface data (`live: null`, the agent does not call `awg show`). `limits`: the caller's own registration and the slot limits with their use — `client`, `clusters`, `sources` (its own `allowed_sources`), `max_slots` and `slots` (`clients[].max_slots` and the slots of its clusters), `server_max_slots` and `server_slots` (`peers.max_slots` and all slots): the controller warns before a limit is hit and writes the exact `-update` command |
| `GET /v1/peers/{cluster}/{instance}` | one slot (404 if absent); `?live=0` as above |
| `PUT /v1/peers/{cluster}/{instance}` | register or replace the key, idempotent. Body `{"public_key": "…", "preshared_key": "…"?, "label": "…"?}`. Response `201 created` / `200 replaced\|updated\|unchanged`: the slot with its address, `applied`, `problem`, server info |
| `POST /v1/renew` | confirm a list of slots `{"slots": ["demo/egress-0", …]}`; per-slot result `renewed`/`not_found`/`forbidden`; plus `server_fingerprint` |
| `POST /v1/peers/{…}/renew` | confirm one slot (404 if absent) |
| `DELETE /v1/peers/{…}` | delete an own slot, idempotent: `deleted` / `absent` |
| `POST /v1/join` | register the key of this connection as a client with a one-time join token: `{"token": "bnj_…", "cluster": "…"?}` → `{"name", "clusters", "max_slots"}`. The only call open to a key the agent does not know, and only while a token for the caller's address is active ("Registering a cluster with a join token"); `cluster`, when sent, must be one of the token's clusters |
| `GET /v1/metrics` | (1.10.0) metrics for the calling client in the Prometheus text format: the agent's health (`bannin_build_info`, `bannin_read_only`, `bannin_slots`, `bannin_slots_limit`, `bannin_reconcile_total`, `bannin_reconcile_last_success_timestamp_seconds`, `bannin_drift`, `bannin_tls_certificate_not_after_timestamp_seconds`) and the caller's own figures (`bannin_client_slots`, `bannin_client_slots_limit`, `bannin_client_operations_total{op,result}`, `bannin_client_rejected_total{reason}`); nothing about other clients, no client names. The watari controller reads it once a minute and serves it on its own metrics port, so the agent's metrics reach Prometheus with no new port on the server |

Design decisions:

- **Batch renewal** — a controller has dozens of slots on each server: one
  request, one atomic state write, no `docker exec`. The single-slot form is
  for convenience.
- **`applied`** in PUT/DELETE responses: `true` — the server (config,
  interface, table) already matches; `false` — the change is recorded in the
  state but not fully applied to the server (interface down, the file keeps
  changing, Docker failure); the reason is in `problem`, reconciliation will
  finish. An error (4xx/5xx) means nothing was recorded.
- **`server_fingerprint`** changes when something a replica needs changes
  (server key, port, obfuscation, endpoint, defaults): the controller
  compares it in renewal responses and re-reads `/v1/server` when it changes.
- **PSK** is optional; when not sent the entry has no PSK (on replacement the
  previous one is removed). It never appears in responses or logs
  (`preshared_key: true/false`).

Errors use one JSON shape `{"error": {"code": "...", "message": "..."}}`;
`code` is stable English, `message` is human-readable (language per
`Accept-Language`):

| HTTP | Codes |
|---|---|
| 400 | `bad_request`, `invalid_slot`, `invalid_public_key`, `invalid_preshared_key`, `invalid_label` |
| 401/403 | `unauthenticated`, `forbidden_source`, `forbidden_cluster`, `invalid_join_token` (join: one answer for wrong, expired, used, wrong address) |
| 404/405 | `not_found`, `method_not_allowed` |
| 409 | `public_key_in_use`, `slot_limit`, `address_pool_exhausted`; join: `already_registered`, `join_conflict` |
| 413 | `body_too_large` |
| 415 | `bad_request` (body is not `application/json`) |
| 429 | `rate_limited` (with `Retry-After`) |
| 502 | `server_state_invalid` — the interface config cannot be parsed, the agent does not write to it |
| 503 | `server_unavailable` (Docker or the container unavailable), `busy` (also: other requests held the agent lock for more than 5 s), `read_only`; join: `join_unavailable` (the service cannot write `clients.d`) |
| 500 | `internal` |

`slot_limit` also says which limit it is, as a machine value:
`"limit": {"scope": "client" | "server", "max": N, "used": M}` —
`clients[].max_slots` of the caller or `peers.max_slots` of the agent. The
watari controller shows every code it may get for a slot as a cause of its
own, with the command for this server (docs/reference.md, table of codes).

### Authentication

A connection is accepted only from `allowed_sources` and from the
`clients[].allowed_sources` of the clients (others are closed before TLS).
On every request the address is checked again for the client that was
identified: a client with `allowed_sources` of its own is accepted only from
them, any other client only from the common list (`403 forbidden_source`,
log `rejected: source address not allowed for this client`,
`bannin_rejected_total{reason="client_source"}`) — the key of one cluster
does not work from the addresses of another. A client certificate is mandatory; how it is checked depends on
`tls.mode`:

- `ca`: against the CA in
  `tls.client_ca_file` (with `extKeyUsage clientAuth` and validity checks).
  The client identity is the exact URI SAN (`clients[].uri`, preferred) or CN
  (`clients[].cn`).
- `pinned`: no CA. The public-key fingerprint of the client certificate
  (`sha256:…`, see [ca and pinned](#ca-and-pinned-modes-compared)) must be in
  `clients[].public_key_sha256` (several — during key rotation); validity,
  issuer and names in the certificate are not checked. The client name in the
  log is `<clients[].name>@sha256:<first 12 characters>`.
- `mixed`: either of the two (for migrating between modes).

A client that is not allowed fails the handshake; the log records the
fingerprint of its key (not a secret — handy for pinning during setup). Each
client in the config has its clusters: the cluster in the slot identifier
must be among them (otherwise `403 forbidden_cluster`), and `GET /v1/peers`
shows only their slots. The server certificate, key and CA are files,
re-read on change (checked at most every 5 s on handshakes): short-lived CA
certificates and pinned keys can be replaced without a restart; an invalid
new file is not applied (the previous one keeps working, the error is logged
and counted in `bannin_tls_reloads_total{result="error"}`).

**Limits.** `limits.requests_per_minute`/`burst` — a token bucket per
client; `limits.max_body_bytes` (4 KiB); `limits.max_renew_slots`;
`peers.max_slots` (32) — own slots in total; `clients[].max_slots` — slots
of one client (none by default). Both answer `409 slot_limit`. Each limiter
keeps at most 1000 buckets; when it is full, the bucket used longest ago is
dropped. The API port holds at most a quarter of the open-file limit of the
process in connections at a time, within 16…256 (256 with `LimitNOFILE=1024`
of the unit; the number is in the `bannin started` log record as
`max_connections`). Connections from sources that are not allowed are closed
at once and do not count. Over the limit no connection is refused: the next
ones wait in the kernel's listen backlog until one closes (the TLS handshake
and request headers must arrive within 5 s), and once the backlog is full
the kernel drops new connection attempts, which clients retry. A few
controllers need a few connections each.

**`/healthz` and `/metrics`** — only on the local port `listen.local`
(`127.0.0.1:9201`; the config rejects a non-loopback address). They are not
on the API port: without a certificate nothing answers there.

**Journal** — JSON to stdout (journald), English. Every mutating action is a
record with `"msg":"audit"`: `op`, `actor` (identity from the certificate or
`cli`), `remote`, `slot`, `result`, `address`, `key_id` (a short key
fingerprint `k:…`; the key itself is never logged), `applied`, `problem`, on
error — `code`. Keys and PSKs never appear in the log (checked by tests).
What was changed on the server is a record `reconcile: done` per action
(`action`: a section of the interface config, a peer of the interface, an
entry of the clients table), whatever caused it: the periodic reconciliation
(no `op`) or, since 1.10.2, a registration, a deletion or a lease expiry
(`op`: `put`, `delete`, `expire`). A slot found different from the state is a
`drift` record (WARN: `slot`, `kind`), not for the slot the operation itself
changes. A registration that changes nothing and a renewal (`renew` never
touches the server) add no such records. With `op` only the actions carried
out are logged, those of an operation that failed midway included.
Connections from addresses outside `allowed_sources` are logged sparingly
(the port is public): the first connection of an address within a minute is
a record `rejected: source address not allowed` (at most 10 addresses a
minute), the rest is one summary record at the end of the minute,
`rejected: source address not allowed: further connections in this period,
not logged one by one`, with the counts `connections` and `sources` and the
period it covers, `from` and `to`. An address refused in the previous minute
too (a cluster awaiting its registration asks every 10 s) gets no record of
its own again, only the summary: a steady stream is one record a minute.
Connections from an address the config admits by then (a cluster registered
in the meantime) are left out of the summary. A repeated refusal of a client
— `rejected: client not allowed` for the same key, a request from outside
the client's own `allowed_sources`, a slot refused for a slot limit,
read-only mode, exhausted addresses or a cluster not allowed — is one record
a minute per client (and slot), the next one with `repeated`: how many were
left out. Refused handshakes are also bounded per address, whatever keys
it presents (a fresh self-signed key each time is a new key): at most 5
records a minute from one address, then one record `rejected: client not
allowed: more refused handshakes from this address, not logged one by
one` for the rest of the minute; the next record from that address
carries `not_logged_before`, how many were left out. The memory of these
limits is bounded too: when it is full, the records of new refusals are
counted and reported once a minute (`log rate limiter full: records of
new refusals not logged one by one`, with `not_logged`). The metric counts
every connection and refusal.

**Metrics** (`/metrics`): `bannin_slots`, `bannin_slots_limit`,
`bannin_read_only`, `bannin_operations_total{op,result}`,
`bannin_reconcile_total{result}`, `bannin_reconcile_last_run_timestamp_seconds`,
`bannin_reconcile_last_success_timestamp_seconds`,
`bannin_reconcile_duration_seconds`, `bannin_drift{kind}`,
`bannin_drift_found_total{kind}`, `bannin_lease_expired_total`,
`bannin_rejected_total{reason}` (source, tls, identity, cluster, rate_limit, …),
`bannin_tls_certificate_not_after_timestamp_seconds` (year 9999 in pinned
mode), `bannin_tls_reloads_total`, `bannin_tls_mode{mode}`,
`bannin_config_reloads_total{result}` (ok, unchanged, error),
`bannin_build_info{version}`. The client-scoped series of `GET /v1/metrics`
(`bannin_client_*`) are only there, on the API port.

### Client package for controllers

```go
import "<module>/client" // the module path is set in go.mod

// pinned mode: own self-signed pair and the agent key fingerprint(s)
tlsCfg, err := client.PinnedTLSConfig("/keys/tls.crt", "/keys/tls.key", "sha256:…")
// ca mode
tlsCfg, err := client.TLSConfigFromFiles("/tls/tls.crt", "/tls/tls.key", "/tls/ca.crt", "vpn1.example.com")
// general form: pins from a file (re-read), CA and pins together (migration)
tlsCfg, err := client.NewTLSConfig(client.TLSOptions{CertFile: …, KeyFile: …,
	ServerPinsFile: "/pins/vpn1", CAFile: "", OnError: func(err error) { log.Warn(…) }})

c, err := client.New("https://vpn1.example.com:7443", tlsCfg)
slot, _ := client.MakeSlot("demo", "egress-1")
resp, err := c.Put(ctx, slot, client.PutRequest{PublicKey: pub})   // resp.Peer.Address, resp.Server
rn, err := c.Renew(ctx, slots...)                                   // rn.ServerFingerprint, rn.Results
l, err := c.List(ctx, client.WithoutLive())                         // ?live=0 — no awg show
si, err := c.Server(ctx)                                            // si.LeaseTTLSeconds
if client.IsCode(err, client.CodePublicKeyInUse) { … }

// client key pair for pinned mode (what an operator's keygen command does):
pin, err := client.WriteKeyPair("/keys/tls.crt", "/keys/tls.key",
	client.KeygenOptions{Name: "demo-controller"}, false)           // pin.String() → into the agent's clients
pin, err := client.FingerprintFile("/keys/tls.crt")                 // fingerprint of an existing pair
```

All files (own pair, CA, pins file) are re-read on change (at most every 2 s,
on new connections; `TLSOptions.CheckEvery` changes the period); an invalid
new file is not applied. The agent
certificate is checked in `VerifyConnection` (so the CA can change on the
fly); for an IP address without `serverName`, `client.New` takes the name
from the address — if you use the `tls.Config` outside `client.New`, set
`serverName`. Request and response types are the same ones the server uses.

## Security and threat model

To report a vulnerability, see [SECURITY.md](SECURITY.md).

**What the agent protects.** People's connections and any entries that are
not in its state; the server itself (there are no arbitrary commands); the
private keys of replicas (the agent never has them).

**Someone who stole the controller's client certificate and key** (and can
connect from an address allowed for that client — its own
`clients[].allowed_sources` when set, else the common `allowed_sources`) can, within the
clusters of that client: create slots (no more than the client's
`max_slots`, if set, and `peers.max_slots`) with their
own keys and get Internet egress through the VPN server; replace the keys of
replica slots (replicas lose tunnels — denial of service) or delete them;
read the list of its slots and the server parameters. They cannot: touch
people's entries or other clusters' entries, learn the server private key or
PSKs, run commands on the server. Mitigations: source addresses, rate limit,
a log record for every change with the client identity and address; in `ca`
mode also a short certificate lifetime (pinned has no lifetime — see below).

**Someone who obtained an unused join token** and can connect from one of
its `-source` addresses can register their own key as the client the token
describes — and then do what is listed above within the token's clusters and
slot limit, nothing more. The token does not help from another address,
after it was used (the legitimate controller is then not let in at all and
says so in its status — a signal to look at `bannin token list`, which shows
the key and address that used the token) or after it expired. Keep the lifetime short and the sources
narrow; revoke a token that will not be used.

**Someone who compromised the cluster** — the same as above (the controller
credentials live in the cluster), plus the private keys of running replicas.
This gives no access to the server, SSH, or people's entries.

### ca and pinned modes compared

| | `ca` | `pinned` (no CA) |
|---|---|---|
| What the agent trusts | any certificate from `client_ca_file` with an allowed URI SAN/CN, `clientAuth`, within validity | only keys whose fingerprints are listed in `clients[].public_key_sha256` |
| What the client trusts | the agent certificate from the CA with the expected name | the agent key with the pinned fingerprint; name and validity do not matter |
| Client key stolen | valid until the certificate expires (e.g. `ttl=24h`, `max_ttl=72h`): "revocation by expiry" with no action | valid **until its fingerprint is removed** from `clients` on every agent (manually; applied on the fly, including open connections) |
| Agent key stolen | valid until its certificate expires | the attacker can impersonate the agent until the fingerprint is removed on the client |
| CA / CA policy compromised | certificates for any allowed name — access to all agents of this CA | there is no CA; access requires a specific pinned key |
| Infrastructure needed | a PKI, issuing and renewing certificates (e.g. Vault + an operator in the cluster, a timer on the server) | nothing: the binary creates keys, fingerprints are exchanged once |
| Key replacement | automatic with every certificate | manual, by the procedure below (no downtime) |
| Adding a client | issue a certificate with an allowed URI (agents untouched if the URI is already in `clients`) | add the fingerprint to the config of every agent |

When to choose which:

- **ca** — when a PKI already exists and is maintained: short-lived
  certificates limit the damage of theft without human action; new clients
  and servers can be added without touching every side's config.
- **pinned** — when there is no CA and setting one up for one agent is not
  worth it (a separate site, a customer's server, recovery from scratch, the
  CA unavailable). The key consequence: **revocation is only by removing the
  fingerprint**, so keep track of where each fingerprint is pinned and be
  ready to remove it from all agents on suspicion of theft. Rotate keys on a
  schedule (e.g. yearly) and when people with access to them leave.
- **mixed** — only for the duration of a migration between modes.

Design decisions:

- **A fingerprint is SHA-256 of SubjectPublicKeyInfo**, like `pin-sha256` in
  HPKP (RFC 7469) and `curl --pinnedpubkey sha256//…`: the key is pinned, not
  the certificate — the certificate can be re-issued (name, validity) with the
  same key, and the fingerprint can be checked with standard tools
  (`openssl x509 -pubkey -noout -in agent.crt | openssl pkey -pubin -outform der | openssl dgst -sha256 -binary | base64`).
  Written as `sha256:<base64>`; `sha256//<base64>` and `sha256:<64 hex>` are
  also accepted. Comparison is constant-time and scans all fingerprints.
- **Ed25519 by default** (`-alg ecdsa-p256` for tools without Ed25519): fast,
  deterministic signatures (no risk of a bad random number while signing),
  short keys; supported by Go TLS 1.3, OpenSSL and curl.
- **Certificates without expiry** (`notAfter` = 99991231235959Z, "no
  well-defined expiration date" per RFC 5280): in pinned mode neither side
  checks validity — trust is defined by the key alone; otherwise the expiry
  would be a hidden time bomb ("after a year everything stopped working")
  without adding protection (revocation is by removing the fingerprint
  anyway).
- **Mixed mode is a separate value, `mixed`**, not the default: in `ca`
  fingerprints are forbidden, in `pinned` a CA is forbidden — the config
  states explicitly which way in is allowed. `mixed` exists for migration
  without downtime: the agent accepts both CA clients and pinned clients, and
  a client (package `client`) can trust both a CA and an agent fingerprint.
- In pinned mode TLS accepts any client certificate (`RequireAnyClientCert`)
  and the agent decides by fingerprint; possession of the private key is
  proven by the TLS 1.3 handshake itself (CertificateVerify). In `mixed` the
  chain to the CA is verified by the agent itself (the same `x509.Verify`),
  so a self-signed certificate with the "right" URI SAN but without a pinned
  key is rejected (covered by a test).
- The client is identified again **on every request** against the current
  config: a removed fingerprint or client loses access on already open
  connections too. In `ca` and `mixed` the chain of a CA certificate is also
  verified again on every request, against the current `tls.client_ca_file`
  and the time of the request: after a CA change, or once the client
  certificate has expired, requests on connections opened before are refused
  (`403 unauthenticated`, the connection is closed, a log record `rejected:
  request on an open connection` once a minute per key and address). A
  connection whose client certificate expires within 5 minutes is closed
  after each response, so that the client opens the next one with the
  certificate it has by then. Pinned keys are accepted whatever the validity
  of their certificates, as before.

### Key storage

Only **private keys** (`*.key`) are secret; certificates and fingerprints are
public (they can be sent around, kept in git and configs).

- Agent: `/etc/bannin/tls/agent.key` — `root:bannin 0640` (the service can read
  it but cannot change it; `/etc` is read-only for the service); the
  directory `/etc/bannin` — `root:bannin 0750`. `bannin check` in pinned/mixed
  modes fails if the key is world-accessible. No copy of the key is needed:
  if lost — a new pair and a fingerprint replacement on the client.
- Controller: the key is a Kubernetes secret (or a 0600 file of an operator),
  never in an image or git. `client.WriteKeyPair` writes the key with mode
  0600 atomically and does not overwrite existing files.
- Join tokens: only the SHA-256 of a token is on the server
  (`<state dir>/tokens.json`, 0600, written atomically under a file lock);
  the token itself exists in the output of `token create` and wherever the
  administrator put it (a Kubernetes Secret). It is worthless once used,
  expired or revoked.
- The other side's fingerprints live in the config (agent) or in a file /
  ConfigMap (controller); substituting a fingerprint grants access, so the
  right to change these files is equivalent to the right to the key.

### What the agent does not protect against

- The server against a compromise of the `bannin` process itself: the service
  is in the `docker` group, and access to the Docker socket is effectively
  root on the host. systemd hardening limits only what the process could do
  by itself, without Docker. The narrowness is in the interface: a fixed set
  of commands (`docker inspect/ps`, `docker exec … awg show/set`, two fixed
  scripts for reading and writing a file), strict validation of all inputs
  (key — canonical base64 of 32 bytes, slot — a regular expression, label —
  printable characters up to 64), no input string is ever substituted into a
  shell — only exec with an argument array; arguments contain only a
  validated key and an address computed by the agent. Before HTTP parsing a
  request passes the source filter and TLS with certificate and identity
  checks. A test checks that no invalid input reaches command execution.
- A person with root on the server: they can edit the agent state too.
- Secrets on the server's disk: slot PSKs are stored in the agent state (0600,
  directory 0700) — reconciliation must be able to restore a missing entry;
  the server private key is in the `awg0.conf` copies in `backups/` (as in
  `awg0.conf` itself).
- Replica traffic through the server is the tunnel's concern, not the agent's.

## Operations

### Commands

```
bannin serve     [-config F] [-read-only] [-lang L]        the service
bannin check     [-config F] [-lang L]                    config, certificates, Docker, container, files, interface, trial reconcile
bannin egress    [-config F] [-json] [-lang L]            this server as an entry of spec.servers of a watari Egress object:
                endpoint (server.endpoint, the detected port), serverPublicKey (live), agent url
                (server.endpoint host, listen.api port) and pins (the agent fingerprint); reads only,
                works in read_only and without clients, as root or as the service user
bannin list      [-config F] [-json] [-no-live] [-cluster C] [-lang L] own slots (locally); -cluster — of one cluster
bannin reconcile [-config F] [-dry-run] [-json] [-lang L] reconcile now (-dry-run — only show)
bannin delete    [-config F] [-lang L] (-all -yes | -cluster C -yes | cluster/instance …)
bannin client add    [-config F] -name N (-key sha256:… | -uri U | -cn CN) -cluster C [-cluster C2 …]
                     [-max-slots N] [-source CIDR …] [-update] [-lang L]
                register a client (the controller of a cluster): validates the whole config
                with the new entry, then writes clients.d/N.yaml; -update replaces the file
bannin client list   [-config F] [-json] [-lang L]        clients of the effective config: clusters, slots, limit, last seen (time, address), file
bannin client remove [-config F] [-delete-slots] [-yes] [-lang L] NAME   (or -name NAME)
                remove clients.d/NAME.yaml; -delete-slots -yes then deletes the slots of its clusters
bannin token create  [-config F] -cluster C [-cluster C2 …] -source CIDR [-source …]
                     [-name N] [-max-slots N] [-ttl 1h] [-lang L]
                one-time join token: the cluster's controller registers itself with it;
                the token is the only line on stdout and is shown once
bannin token list    [-config F] [-json] [-lang L]        join tokens: active, used, expired (never the token itself)
bannin token revoke  [-config F] [-lang L] ID             delete a token by its id
bannin rejected  [-config F] [-json] [-lang L]            source addresses the service refused recently (the
                last 32 of the last 7 days, with times and counts, <state dir>/rejected.json,
                written within a second of each refusal; those of the last 24 h survive a
                restart or an update, the older ones leave the file at the start): where a cluster that is not registered yet
                connects from; nothing in it is ever admitted by itself. Then the keys and
                certificates refused from admitted addresses (the last 32: fingerprint or
                CN/URI SANs, address, times, count) with the command that registers each
                (-json: "identities"); for a registered client with KEY in place of the
                key: compare with the cluster's own status.peers.registerCommand first
bannin keygen    [-client] -cert F -key F [-name N] [-host H …] [-alg ed25519|ecdsa-p256] [-client-ca F] [-force] [-lang L]
                key pair for pinned mode: private key and a self-signed certificate
                without expiry; prints the fingerprint. The agent pair made by root on a
                server with the bannin account is root:bannin, key 0640; otherwise key 0600. Without -client — the agent pair
                (serverAuth), with -client — a client pair (clientAuth). Existing files
                are overwritten only with -force. -client-ca F also installs the CA of the
                controller certificates as client-ca.crt next to -cert (tls.mode ca;
                bannin keygen -client-ca F alone: only that, into /etc/bannin/tls)
bannin fingerprint FILE …   public-key fingerprint: certificate, public or private key in PEM
bannin version
```

`-lang en|ru` is accepted by every command, also as `bannin -lang ru <cmd>`.
Run commands as the service user: `runuser -u bannin -- bannin list` (they need
access to the state directory and the docker group). The exception is
`bannin client add`, `bannin client remove` and `bannin token create`, which
write to the config directory (`token create` makes `clients.d` writable for
the service) and are run as root; a state file written by a command that root
runs keeps the owner of the state directory. Default config:
`/etc/bannin/config.yaml`. Exit codes: 0 — done, 1 — failed (the message
says why; nothing is half-written), 2 — wrong usage.

### Key rotation (pinned mode, no downtime)

The order for either side: **add the new fingerprint on the other side →
switch the key → remove the old fingerprint**. Both sides re-read files by
themselves (agent — certificate and config; client — its pair and pins
file).

*Controller key:*
1. Create a new pair next to the old one (the operator's keygen command, or
   `bannin keygen -client -cert ctl-new.crt -key ctl-new.key`) — get the new
   fingerprint.
2. On **every** agent add it as a second value in
   `clients[].public_key_sha256` (applied within a second by itself; the
   log says `config reloaded and applied`).
3. Switch the controller to the new pair (replace the secret; client files
   are re-read by themselves, at most every 2 s, on new connections).
4. Make sure in the agent logs that requests come with the new fingerprint
   (`actor` … `@sha256:<new>`) and remove the old fingerprint from all agents.
   From that moment the old key does not work, including on open connections.

*Agent key:*
1. On the server: `bannin keygen -cert /etc/bannin/tls/agent-new.crt -key
   /etc/bannin/tls/agent-new.key -name vpn1` (permissions as above) — the new
   fingerprint.
2. On the controller add the new fingerprint next to the old one (a pins file
   is re-read by itself; fingerprints in the controller config — the
   controller's way).
3. Replace the agent files: `mv agent-new.key agent.key && mv agent-new.crt
   agent.crt` (key first, then certificate; the agent checks the files every
   5 s, a mismatched pair in between is not applied) — or point
   `tls.cert_file`/`key_file` to the new files and `systemctl reload bannin`.
4. Remove the old fingerprint on the controller.

On suspicion of key theft do the "remove the old fingerprint" step right
away (everywhere first), even at the price of a short outage.

### Migrating ca → pinned without downtime

1. Agent: `tls.mode: mixed` (the CA stays, the agent certificate is still
   from the CA); in `clients` add `name` and `public_key_sha256` with the
   fingerprint of the new controller key **to the same rule** that has the
   `uri` (a second rule for the same cluster is not accepted: a cluster
   belongs to one client). `systemctl reload bannin`.
2. Controller: a new self-signed pair and `client.NewTLSConfig` with **both**
   `CAFile` **and** the fingerprint of the future agent key (the agent is
   still verified by the CA).
3. Agent: `bannin keygen` (the agent pair), `tls.cert_file`/`key_file` pointed
   to it, `systemctl reload bannin`; the controller now recognises the agent
   by fingerprint.
4. Agent: `tls.mode: pinned`, remove `client_ca_file` and the `uri` rule;
   controller: remove `CAFile`. The reverse migration is the same in reverse
   order.

### Network

- Open port `7443/tcp` on the VPN server only to the addresses the controller
  reaches the Internet from (public addresses of the cluster nodes) — the same
  addresses as in `allowed_sources`. The controller → agent connection must go
  **directly**, not through egress itself.
- Do not expose the local port `9201` (it listens on 127.0.0.1 anyway).

### systemd unit

`deploy/bannin.service`: user `bannin` + group `docker`, `NoNewPrivileges`,
empty `CapabilityBoundingSet`, `ProtectSystem=strict` (writes only to
`StateDirectory=/var/lib/bannin`, 0700), `ProtectHome`, `PrivateTmp`,
`PrivateDevices`, `ProtectKernel*`, `ProtectProc=invisible`,
`RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6`, `RestrictNamespaces`,
`MemoryDenyWriteExecute`, `SystemCallFilter=@system-service` without
`@privileged` and others, `UMask=0077`, memory and task limits, `ExecReload`
(SIGHUP). `PrivateUsers=` is not enabled — with it the docker group stops
working. A comment in the unit shows how to add `IPAddressAllow=` on top of
the firewall.

### Everyday operations

- **See own entries:** `runuser -u bannin -- bannin list` (slot, address, key,
  confirmation, expiry, handshake, traffic); from the cluster —
  `GET /v1/peers`. In the Amnezia app — entries named
  `watari · <cluster> · <instance>`.
- **What reconciliation would do:** `bannin reconcile -dry-run` (`-json` for
  automation).
- **Delete one slot:** `bannin delete demo/egress-3` or
  `DELETE /v1/peers/demo/egress-3`.
- **Add a cluster:** `bannin client add -name <name> -key sha256:… -cluster
  <cluster>` (as root) — [Registering a cluster](#registering-a-cluster-bannin-client);
  **see the clients:** `bannin client list`; **remove a cluster:**
  `bannin client remove <name> -delete-slots -yes`.
- **Delete the slots of one cluster** (the cluster is gone and will not
  delete them itself): `runuser -u bannin -- bannin delete -cluster <name> -yes`
  ([Several clusters on one server](#several-clusters-on-one-server)).
- **Delete everything own:** `runuser -u bannin -- bannin delete -all -yes` —
  all own entries are removed from the config, the interface and the table;
  foreign ones are not touched.
- **The Amnezia container was re-created:** nothing to do — within a minute
  reconciliation restores own entries; `server_fingerprint` changes and the
  controller must rebuild replica configs (new server key). Check:
  `bannin list` (every slot has a handshake after the rebuild),
  `bannin reconcile -dry-run` — empty. If the container was renamed so that two
  containers match the pattern, set `amnezia.container`.
- **A person deleted an agent entry in the app:** reconciliation brings it
  back — delete agent entries via the controller or `bannin delete`.
- **Entries created manually before the agent** (e.g. clients added by hand
  or by scripts) are foreign to the agent: it never touches them. After the
  controller has created its slots through the agent and replicas switched to
  them, remove the old entries the usual way (app or script).
- **Update:** from 1.8.0 on, `sh install.sh -S -v <new version>` updates
  the agent in place: the config, the keys, the state and the slots are
  kept; the service restarts in seconds and the startup grace protects the
  slots. It says `updated bannin v<old> → v<new>` and that the configuration,
  keys, clients and state were not touched; on the version already running,
  `already at bannin v<version>`. A release candidate of 1.8.0 is not updated: remove it to install
  again ([Removing the agent](#removing-the-agent)) and install the release
  anew.
- **Change the config:** edit `/etc/bannin/config.yaml` (or a file in
  `/etc/bannin/clients.d`); the service applies it within a second by itself (or `systemctl reload bannin`); the log says `config reloaded and applied`,
  `config reloaded: no changes` (the effective configuration is the same),
  `config reloaded: changes need a restart, nothing applied` (only fields
  that take effect after `systemctl restart bannin`: `listen`, `state.dir`,
  `amnezia`, `peers.reconcile_interval`, `peers.lease_check_interval`) or
  `new config not applied; keeping the previous one` with the reason.
- **Backups of server files:** `/var/lib/bannin/backups/{conf,clientsTable}.<time>.bak`.
  Restoring a file manually: `docker exec -i amnezia-awg2 sh -c 'cat > /opt/amnezia/awg/awg0.conf' < file`
  and `awg syncconf` — the way the app does it (this affects people too — do it
  only deliberately).
- **Suggested alerts:** `bannin_reconcile_last_success_timestamp_seconds` older
  than 5 min, `bannin_drift` > 0 for more than 10 min, growth of
  `bannin_lease_expired_total`, `bannin_tls_certificate_not_after_timestamp_seconds`
  closer than a day, growth of `bannin_rejected_total`. Taken through a
  watari controller instead (the `bannin_*` series it re-exposes), the
  series come from the leading controller only and move to another pod
  when the leader changes: aggregate them by the object, never by `pod`
  (docs/operator.md, "Metrics").

### Removing the agent

Two purposes:

- **to remove it for good**: steps 1–3 below, everything goes, the
  firewall rule included;
- **to install it again** (a release candidate replaced by the release):
  steps 1 and 2; keep the firewall rule, a unit drop-in and cosign, and
  skip step 3. The new installation has a new agent key and no clients:
  put its `bannin egress` lines into the objects again (`agent.pins`) and
  register the clusters again.

The cluster first, then the server, so that nothing is left behind and the
cluster stops calling an agent that is gone:

1. **In the cluster:** delete the Egress object (`kubectl -n watari delete
   egresses.watari.ifzenelse.space watari --wait`), or remove this server from its `spec.servers`.
   The controller then deletes its slots on this server through the agent,
   which must still be running and not `read_only`. Do this for every
   cluster registered here (`bannin client list`).
2. **On the server, as root:**
   ```sh
   runuser -u bannin -- bannin delete -all -yes   # own entries the clusters did not delete (all of them, if a cluster is gone)
   systemctl disable --now bannin
   rm -f /etc/systemd/system/bannin.service /usr/local/bin/bannin && systemctl daemon-reload
   rm -rf /etc/bannin /var/lib/bannin             # config, keys, clients.d; state (slot PSKs), join tokens, copies of server files
   userdel bannin                                 # the account and its membership in docker
   ```
   Without the first command the agent's entries stay on the server as
   ordinary clients (people can delete them with the app — nobody reconciles
   them any more).
3. **What those commands leave**, to remove as well when the agent goes for
   good:
   - **The firewall rule** for the agent port, if you opened one
     ([Network](#network)): remove it the way it was added, for example
     `ufw status numbered` and `ufw delete <number>`, `firewall-cmd
     --permanent --remove-rich-rule='…' && firewall-cmd --reload`, or the
     line in your nftables/iptables rules.
   - **A drop-in of the unit**, if you added one (`IPAddressAllow=`, see
     [systemd unit](#systemd-unit)): `rm -rf /etc/systemd/system/bannin.service.d
     && systemctl daemon-reload`.
   - **`install.sh`** and any release files you downloaded: `rm -f
     install.sh` in the directory where you downloaded it (with `-d DIR`,
     that directory).
   - **The service log** in journald (`journalctl -u bannin`). journald
     drops it by its own retention limits and cannot delete the lines of one
     unit. To drop them now, the archived journal of the whole system has to
     go: `journalctl --rotate && journalctl --vacuum-time=1s` (only if
     losing the log of every other service is acceptable).
   - **cosign**, if you installed it only for `install.sh -S`: remove it the
     way it was installed (`rm -f /usr/local/bin/cosign`, or the package
     manager).

## Installation details

The agent installs nothing by itself. A release contains:
`bannin-linux-amd64`, `bannin-linux-arm64`, `bannin.service`,
`config.example.yaml`, `config.example.ru.yaml`, `install.sh`, `SHA256SUMS`
and its signature `SHA256SUMS.sigstore.json`.

```
install.sh -v VERSION [-p] [-u URL_TEMPLATE] [-t TOKEN_FILE] [-H HEADER] [-d DIR] [-S] [-I IDENTITY] [-n]
```

- `-v` — version without "v" (required): a release version `X.Y.Z`, or a
  pre-release version (`1.2.3-rc.1`) together with `-p`.
- `-p` — allow a pre-release version (also `BANNIN_ALLOW_PRERELEASE=1`).
  Without it a pre-release version is refused, so that a release candidate
  is never installed by mistake.
- `-u` — download URL template with the placeholders `{version}` (without
  "v") and `{file}`; also the environment variable `BANNIN_URL`. The default is
  the `DEFAULT_URL` variable at the top of `install.sh`: the project
  releases,
  `https://github.com/ifZenElse-team/watari/releases/download/v{version}/{file}`.
  Use `-u` for a mirror or your own build.
- `-t` — optional file with a token for private registries. `-H` — header
  name for the token (default `Authorization`, sent as
  `Authorization: Bearer <token>`; any other name sends the raw token, e.g.
  GitLab `-H DEPLOY-TOKEN` or `-H PRIVATE-TOKEN`). The token is sent only when
  `-t` is given, and only to the host (and port) of the download URL: with a
  token the script follows redirects itself, one request at a time, and a
  redirect to another host is fetched **without** the token (curl on its own
  drops only `Authorization` there; a header with another name would travel
  to the other host). Redirects to anything but `https://` are refused.
- `-d DIR` — take the files from a local directory instead of downloading
  (when the server cannot reach the download host: download the release on
  your machine, `scp` it, then `-d`). Put `SHA256SUMS.sigstore.json` there
  too to have the signature verified.
- `-S` — require a verified release signature (also
  `BANNIN_REQUIRE_SIGNATURE=1`): the installation fails when `cosign` is not
  installed or the signature cannot be checked.
- `-I IDENTITY` — the expected signer for a source other than the project
  releases (also `BANNIN_SIGNER_IDENTITY`; `{version}` is substituted;
  the issuer is `BANNIN_SIGNER_ISSUER`, by default GitHub Actions).
- `-n` — do not run `bannin check` before the restart.

Examples:

```sh
# the project releases (the default)
sh install.sh -v 1.2.3
# the same, written out (or a fork's releases)
sh install.sh -v 1.2.3 -u 'https://github.com/ifZenElse-team/watari/releases/download/v{version}/{file}'
# GitLab generic package registry with a deploy token
install -d -m 700 /root/.config/bannin && (umask 077; cat > /root/.config/bannin/registry-token)
sh install.sh -v 1.2.3 \
  -u 'https://gitlab.example.com/api/v4/projects/group%2Fwatari/packages/generic/bannin/{version}/{file}' \
  -H DEPLOY-TOKEN -t /root/.config/bannin/registry-token
# from a local directory
sh install.sh -v 1.2.3 -d /root/bannin-1.2.3
```

`install.sh` verifies the SHA256 of every file against `SHA256SUMS`, checks
the version reported by the binary, creates the system user `bannin` (no
login) and adds it to the `docker` group, installs `/usr/local/bin/bannin`,
`/etc/systemd/system/bannin.service`, `/etc/bannin/config.example.yaml` and
`/etc/bannin/config.example.ru.yaml` (`/etc/bannin` — `root:bannin 0750`), and
creates `/var/lib/bannin` (0700) and `/etc/bannin/clients.d` (`root:bannin
0750`, the files of `bannin client add`; created on an upgrade too). It is idempotent: running the same version
again changes nothing and does not restart the service. A unit file that
differs from the one of the installed version (the unit of an older version,
or one edited by hand) is replaced, and the installer says so: the previous
one is kept as `/etc/systemd/system/bannin.service.bak`, followed by `systemctl
daemon-reload`. Put your own changes into a drop-in (`systemctl edit
bannin`, `/etc/systemd/system/bannin.service.d/`), which an update never
touches. It does nothing to
Amnezia or Docker and never creates or overwrites `config.yaml`: an
existing config is used as it is, and if it has no `include` line the
installer prints the line that `bannin client add` needs. If a
config exists, it runs `bannin check` and only then restarts the service.

**Release signature.** `SHA256SUMS` comes from the same source as the
files, so on its own it detects corrupted downloads, not a compromised
source. The release workflow therefore signs `SHA256SUMS` with cosign
(keyless: a short-lived certificate issued to the workflow, recorded in the
public transparency log); the signature is the release file
`SHA256SUMS.sigstore.json`. What `install.sh` does with it:

| Situation | Result |
|---|---|
| `cosign` is installed, project releases (the default URL) or `-d DIR` with the bundle | `cosign verify-blob` against the release workflow of this repository at the tag `v<version>`; a signature that does not verify **stops the installation** |
| `cosign` is installed, the release was downloaded and has no bundle | stops (removing the bundle must not be a way around the check); for a release from before signing use `-d DIR` |
| `cosign` is not installed | a loud warning with the command to verify by hand, the installation goes on; with `-S` it stops |
| another download source (`-u`, `BANNIN_URL`) without `-I` | a warning (the signer of a mirror cannot be guessed), the installation goes on; with `-S` it stops. With `-I` the bundle of the mirror is verified against that identity |

By hand, next to the downloaded `SHA256SUMS` and `SHA256SUMS.sigstore.json`
(cosign 2.4 or newer):

```sh
cosign verify-blob --bundle SHA256SUMS.sigstore.json \
  --certificate-identity https://github.com/ifZenElse-team/watari/.github/workflows/release.yml@refs/tags/v1.2.3 \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com SHA256SUMS
sha256sum -c --ignore-missing SHA256SUMS
```

`cosign` needs the network (the Sigstore trust root). `install.sh` itself is
one of the files listed in the signed `SHA256SUMS`: check it the same way
before running it. See also [SECURITY.md](SECURITY.md#release-integrity).

**Trying a release candidate.** Every tag, a release candidate included,
publishes the same files, `SHA256SUMS` and its signature. Install one with
`-p` and the version without "v", on a test server first:

```sh
sh install.sh -p -v 1.2.3-rc.1
```

Everything else is the same as for a release: the files of the tag
`v1.2.3-rc.1`, the checksums, the signature of the release workflow at that
tag, the version reported by the binary (`bannin v1.2.3-rc.1`), idempotence.
A release candidate is for trying, not for keeping: it is not updated in
place to another candidate or to the release — remove it to install again
([Removing the agent](#removing-the-agent)) and install the new version.
From 1.8.0 on, a release is updated in place by `sh install.sh -S -v <new
version>` (config, state and slots are kept).

## Compatibility

### What has been verified

Verified:

- **AmneziaWG:** amneziawg-tools v3.1.20260812 in the `amneziavpn/amneziawg-go`
  image — an integration test and a run of the binary against the real `awg`:
  `docker exec`, the read and conditional-write scripts on busybox (file mode
  preserved, no temporary files left, a concurrent edit → write refused),
  `awg show dump`, `awg set … preshared-key /dev/stdin|/dev/null allowed-ips …`,
  `awg set … remove`, `awg show interfaces` (auto-detection), registration
  with a PSK, key replacement without a PSK, deletion of an entry "like the
  app" with `awg syncconf` and its restoration by reconciliation, interface
  down and brought up from the file, `awg-quick strip` accepts the config
  after the agent's edits; people's entries unaffected.
- **Platforms:** static binaries for Linux amd64 and arm64, built with Go 1.27.

Assumed (not covered by automated tests):

- **AmneziaVPN app:** its file formats and its races are reproduced only by
  the fake container (`internal/host/fake`); there is no automated test
  against the real app.
- **Servers set up by the app** use the container `amnezia-awg2`; it is
  assumed to be built on the same base image as `amneziavpn/amneziawg-go`.
- **systemd hardening** of the unit was checked against documentation only.

Tunnel addresses: IPv4 only, interface subnet /16…/30.

## Limitations

- IPv4 tunnel addresses only (as Amnezia servers use by default); interface
  subnet /16 to /30.
- The race window with the Amnezia app is narrowed but not closed: if the app
  writes the file in the microseconds between the checksum check and
  `rename`, its edit is lost (reconciliation restores the agent's entries, but
  not the person's lost section). After its write the app runs `syncconf`
  from the file — then the person's peer also disappears from the interface
  and they notice immediately.
- The agent does not know its external address — `server.endpoint` is set in
  the config.
- Part of the config (`listen`, `state.dir`, `amnezia`, reconcile and lease
  check intervals) changes only with a service restart; the rest — on the
  fly.
- Pinned mode has no automatic revocation: a stolen key works until its
  fingerprint is removed manually on all sides.
- An agent entry cannot be deleted with the Amnezia app (reconciliation
  restores it) — by design.
- systemd hardening has been checked only against documentation.

## Development and tests

```sh
go test -race ./...                 # everything against the fake container (internal/host/fake)
go test -fuzz FuzzParseConf ./internal/amnezia/
scripts/it-container.sh             # a container amneziavpn/amneziawg-go with a real awg
BANNIN_IT_CONTAINER=bannin-awg-it go test -race -run Integration -v ./internal/agent/
golangci-lint run ./...
govulncheck ./...
```

Everything the agent does to the server is behind a command-executor
interface (`internal/host.Executor`); the fake container `internal/host/fake`
behaves like `docker` + an Amnezia container: files, the live interface,
`awg show dump`, `awg set`, conditional writes; it can imitate people
(add/remove a client like the app — with syncconf), a reboot, re-creation of
the container, a stopped container, a down interface, a file edit between
the agent's read and write, failure of any command (before and after it
runs). The fake rejects unknown commands — tests check that the agent stays
within its command set.

Covered by tests:

- **Model and server:** registration, key replacement keeping address, name
  and position, deletion, idempotency, refusal on a foreign key (in the
  config, interface, table), "foreign unchanged" in every test of a mutating
  operation (config, table, interface), exhausted addresses and slot limit,
  address allocation compatible with the app, leases and auto-deletion,
  startup grace, read-only mode, every kind of drift, reboot, container
  re-creation, stopped container, interface down, corrupted table and config,
  a failure on every command followed by reconciliation, concurrent requests
  (`-race`), a person editing files during a write and continuous edits.
- **mTLS and API:** no certificate, a foreign CA, an identity not allowed,
  expired, a server certificate instead of a client one, TLS 1.2, a source
  not allowed, a foreign cluster; certificate reload and a broken file; input
  validation (injection into key, PSK, label, slot, path); no secrets in logs
  and responses.
- **TLS modes:** pinned — full cycle, client name in the log, refusal of an
  unpinned key (with its fingerprint in the log), of a CA certificate, of a
  wrong agent fingerprint on the client, of a ca-mode client; an expired
  certificate of a pinned key is accepted; mixed — both kinds of clients, a
  forgery with a URI SAN but no key and an expired CA certificate are
  rejected, switching the agent certificate to a self-signed one; rotation of
  client and agent keys under continuous load — not a single failed request.
- **Config reload:** read_only, lease_ttl, limits, clients (including on an
  open connection), sources, invalid file, missing CA file, restart-only
  fields, file polling.
- **Several clusters:** a cluster under two clients is rejected (at startup
  and on reload); the per-client slot limit (its clusters only, new slots
  only, not the command line, changed by a reload); `bannin list -cluster`
  and `bannin delete -cluster` (confirmation, only that cluster).
- **Protocol:** `?live=0` without `awg show`; `lease_ttl_seconds`;
  `tls.mode` required; mode checks.
- **Client package:** re-reading the CA and the pins file, IP address without
  `serverName`, CA and pins together; `keygen`/`fingerprint` (both
  algorithms, file modes, refusal to overwrite, fingerprint from a
  certificate, a public and a private key).
- **Files:** parsing and writing on real samples (`internal/amnezia/testdata`),
  fuzzing of the config and table parsers.
- **Languages:** `TestCatalogComplete` (every key in every language, same
  parameters), `TestKeysUsed` (every key used in code exists, no dead keys,
  keys are string literals), `TestNoCyrillicOutsideCatalog` (no Cyrillic in
  code, comments, tests, scripts, CI and English docs — only in the Russian
  catalog and `*.ru.*` files).

CI: the pipeline of the repository (`.github/workflows/` in its root: lint,
`test -race`, govulncheck, OpenAPI lint, static binary builds of the agent;
release on tags). The commands above are run from the `bannin/` directory.
The integration test with a real `awg` does not run in CI: it needs Docker
with `/dev/net/tun` and `NET_ADMIN`.

## Release process

Merging into the main branch publishes nothing (test binaries are built as a
CI artifact). A tag `vX.Y.Z` on the main branch, after all checks, builds
static binaries for `linux/amd64` and `linux/arm64` (`CGO_ENABLED=0`,
`-trimpath`, version embedded via `-ldflags`, shown by `bannin version`) and
publishes them together with the unit, both example configs, `install.sh`
and `SHA256SUMS`, signed with cosign (`SHA256SUMS.sigstore.json`).
Re-publishing the same version is refused. Installation on
servers is done with `install.sh`, manually. Changes: [CHANGELOG.md](CHANGELOG.md).

## License

[MIT](../LICENSE).
