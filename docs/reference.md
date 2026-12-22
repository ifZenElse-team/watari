# watari: instances and the controller

Russian version: [reference.ru.md](reference.ru.md)

> **Names in this document** are those of a file-based installation
> (`deploy/k8s`): namespace `watari`, StatefulSet `watari`, instances
> `watari-0`…, controller `watari-controller`. Under the operator they follow
> the Egress object: an object `watari` in namespace `watari` (the names used
> in `docs/operator.md` and `examples/`) gives the same names and the proxy
> address `watari.watari.svc:8888`.

A cluster's way out to the internet abroad: an HTTP and SOCKS5 proxy on top of
multiple AmneziaWG tunnels brought up **inside the process**: no tun device, no
NET_ADMIN and no root, unlike the usual setup of "an AmneziaWG client in the
pod + a separate proxy + an upstream switcher".

- Tunnels use the `github.com/amnezia-vpn/amneziawg-go/v3` library (v3.1.20260828) with the built-in
  gVisor network stack (`tun/netstack` — our own copy with a fixed race on
  close, `internal/netstack`). No tun device, no capabilities, no root.
- Multiple tunnels to different servers work at the same time; every new
  connection goes into one of the **healthy** ones. A tunnel failure is handled
  without an operator: a failed connection is retried at once through another
  tunnel, and a tunnel with a confirmed failure is taken out of the selection.
- HTTP proxy on 8888 and SOCKS5 on 1080; CONNECT by default only to 443 and
  563, clients only from allowed networks.

## How it works

```
 client ──HTTP CONNECT / GET http://… ─┐
 client ──SOCKS5 CONNECT ──────────────┤  watari (one process, no privileges)
                                       ▼
                       ┌──── proxy: client admission, CONNECT port, connection limit
                       │
                       ▼
                 upstream pool ── selection: round robin among healthy / least latency
                  │     │           retry through another healthy one on failure
          tunnel vpn-1  tunnel vpn-2 …   (amneziawg-go + gVisor netstack)
            │  far-side DNS, internal networks denied, TCP
            ▼
        UDP to the AmneziaWG server ──► internet (Anthropic, OpenAI, Telegram…)

 probe: every interval, through EACH tunnel, an HTTPS request to health.targets
 tunnel server: the name from upstreams[].endpoint or the key file is resolved by the cluster DNS,
                an address change is applied on the fly, without recreating the tunnel
 exit: every 5 min through the tunnel — "where did the request come from" (address, country)
 service port: /healthz /readyz /status /metrics
 reload: the config and key files are polled every reload.interval
 notifications: Telegram through a healthy tunnel (queue in memory or in Redis)
```

Destination names are resolved **on the far side of the tunnel** (DNS from the
AmneziaWG config or `tunnels.dns`): a local DNS in Russia is not trustworthy for
these names. After resolution the addresses are checked: private, loopback,
link-local, CGNAT, special-purpose and multicast networks are denied (403), so
that the proxy cannot be used to reach the VPN server's network. Exceptions go
to `proxy.allowed_destinations`. IPv6 addresses with an embedded IPv4 address —
NAT64 `64:ff9b::/96`, 6to4 `2002::/16` and the deprecated IPv4-compatible
`::/96` — are decided by the embedded IPv4 address under the same rules
(`64:ff9b::a9fe:a9fe` is denied just like `169.254.169.254`). An IPv6 address
with a zone (`fe80::1%eth0`, `[fc00::1%25x]:443`) is not accepted at all: HTTP
gets 400, SOCKS5 gets 0x08; a zone only makes sense on this machine, and
matching a zoned address against denied networks is unreliable.

## Packages

| Package | Responsibility |
|---|---|
| `cmd/watari` | startup, signals, `-check` (check the config and keys), `-check-config` (config file only, for CI), `-version`, `-lang`; the `controller` subcommand (and `controller keygen`, `fingerprint`, `ui-password`) |
| `internal/config` | YAML schema, defaults, validation (an unknown key is an error for the checks and a warning for the running service), key path template |
| `internal/awg` | parsing an AmneziaWG client config into UAPI (keys base64→hex, on/off→true/false, ranges as is), bringing up a device with netstack, counters |
| `internal/netstack` | a copy of `tun/netstack` from amneziawg-go with the race on close fixed (see [Our copy of netstack](#our-copy-of-netstack)) |
| `internal/upstream` | upstream pool: tunnel lifecycle, probes with hysteresis, selection, connecting with retries, DNS cache, server address by name (`endpoint.go`), exit detection (`exit.go`), upstream metrics |
| `internal/proxy` | HTTP proxy (CONNECT and absolute URI), SOCKS5, client admission, limits, copying, shutdown |
| `internal/netpolicy` | client networks and denied destinations |
| `internal/notify` | Telegram notifications: decisions (hold, flapping), queue (memory / Redis), delivery |
| `internal/admin` | service endpoints |
| `internal/app` | wiring everything together, reload on the fly, `/status`, the parameters endpoint of managed upstreams (`PUT /v1/tunnels/{upstream}`) |
| `internal/managed` | an instance's managed upstreams: an X25519 key born in the process, the state directory, checking and accepting parameters from the controller, building the tunnel config |
| `internal/controller` | the controller (`watari controller`): discovering and polling instances, the `/status` summary, `/check`, the table, metrics; the connection manager (`accounts.go`), leader election (`leader.go`), scaling (`scaling*.go`) and a minimal Kubernetes API client — list/watch, scale (`kube.go`) |
| `internal/webui` | the controller's web UI (the `ui` block): read-only, password login, sessions across two replicas, live updates over WebSocket; `uiconfig` is the block's schema |
| `internal/i18n` | message catalogs (English and Russian), language selection, rendering texts in the reader's language, codes for texts passed between processes |
| `internal/peerstest` | a fake bannin agent for tests (HTTPS, mTLS, the agent contract; agent key from a CA or self-signed, client verification ca / pinned / mixed) |

## Configuration

A single YAML file (`-config`, default `/etc/watari/config.yaml`).
An unknown key, a second document or an invalid value is an error that lists
all problems at once. Lists, when set, replace the defaults entirely.

**Unknown keys: an error for the checks, a warning for the running
service.** `-check` and `-check-config` (and `controller -check` for the
controller file) refuse a file with a key this version does not know, so a
typo is caught by a person or by CI. The running instance and the running
controller, at start and on every reload, skip such keys and apply the
rest: a file written for a newer version (an upgrade in progress, an older
image next to a newer operator) must not keep an older binary from
starting or from reloading. They say so, never silently: one `WARN` line in
the log per content of the file (`configuration has keys this version does
not know…`, field `unknown_keys` with the paths, e.g. `listen.quic`,
`upstreams[0].weight`), `reload.unknown_config_keys` in the instance's
`/status`, `controller.config_unknown_keys` and the note
`config_unknown_keys` in the controller's `/status`. Only unknown keys are
forgiven: a wrong type, a duplicate key, a second document or a value that
fails validation is an error as before, also next to an unknown key (the
file is refused, the previous configuration keeps working; at start the
process exits).
There are no secrets in the file — only paths to files. A full annotated
example is `deploy/k8s/configmap.yaml` (a test checks that it passes validation).

```yaml
instance: ""            # instance name; empty — $WATARI_INSTANCE, then the host name
log_level: info         # debug | info | warn | error
language: en            # en | ru: language of /status texts, notifications and command output
                        # (logs are always English); -lang and $WATARI_LANG take precedence

listen:
  http: ":8888"         # HTTP proxy (required)
  socks5: ":1080"       # SOCKS5; "" — disabled
  admin: ":9090"        # service port (required)
  metrics: ""           # metrics port: only GET /metrics; "" — disabled (":9091" under the operator)

tunnels:
  # Path template of the AmneziaWG config: {instance} — instance name, {upstream} — upstream name.
  config_file: /etc/watari/tunnels/{instance}.{upstream}.conf
  dns: []               # far-side DNS; empty — from the config's DNS line, otherwise 1.1.1.1, 1.0.0.1
  mtu: 0                # 0 — from the config or 1280
  dns_cache_ttl: 30s    # cache of far-side DNS answers per upstream; 0s — no cache
  endpoint_resolve_interval: 5m  # re-resolving server names; 0s — only at bring-up and when unhealthy
  missing_key_reloads: 3  # reloads in a row without the key file before a working tunnel stops

upstreams:              # upstreams (servers) by name
  - name: vpn-1
  - name: vpn-2
    config_file: /other/{instance}-vpn2.conf   # optional: its own path
    endpoint: "vpn-2.example.net:33355"   # optional: server address, OVERRIDES the Endpoint of the key files
    title: "VPN-02"   # optional: server description (see "Server description")
    hosting: HostCo
    city: Stockholm
    country: SE           # expected exit country, ISO 3166-1 alpha-2
  - name: vpn-3
    key_source: managed   # optional: file (default) | managed — see "Managed connections"
    server_public_key: "<server public key, base64>"   # required with managed: the server's pinned public key

exit_detection:         # exit detection (see "Exit detection")
  enabled: true
  url: https://www.cloudflare.com/cdn-cgi/trace
  format: cloudflare-trace   # cloudflare-trace | plain-ip | json
  json_fields: {ip: ip, country: country, colo: ""}   # json only
  interval: 5m
  timeout: 10s

selection:
  policy: round_robin   # round_robin (round robin among healthy) | least_latency

managed:                # managed upstreams (key_source: managed)
  state_dir: ""         # directory of keys and last parameters; "" — memory only (in Kubernetes — emptyDir medium: Memory)
  alert_after: 10m      # waiting for parameters from the controller longer than this — ⚠️ in Telegram (one per wait); 0s — never

health:
  targets:              # HTTPS requests through each tunnel; healthy if at least one answered
    - https://api.telegram.org/
    - https://www.cloudflare.com/cdn-cgi/trace
  expect_status: []     # success codes; empty — any HTTP response
  interval: 5s
  timeout: 5s           # deadline of one whole probe request
  fall: 2               # failures in a row before "unhealthy"
  rise: 2               # successes in a row before "healthy"
  close_stalled: true   # on an unhealthy tunnel, close connections with no incoming bytes for longer than timeout

proxy:
  max_connections: 1024 # total limit of simultaneous connections (HTTP + SOCKS5)
  max_connections_per_client: 0  # of one client address (IPv6: a /64); 0 or not set = no limit (the default);
                        # opt-in: about half of max_connections (512) when the clients come with their own addresses;
                        # over it: HTTP 503 with the reason / SOCKS5 reply 1, result="client_limit" in the metrics
  connect_timeout: 3s   # per connection attempt through a tunnel (DNS + TCP); shared between the addresses of a name
  idle_timeout: 10m     # idle time of a tunnelled connection (like tinyproxy's Timeout 600) and of a
                        # keep-alive proxy connection between requests
  response_header_timeout: 0s  # a plain HTTP request waits this long for the destination's response headers, then 504;
                        # 0 or not set = no limit (the default): a non-streaming request to an LLM API can wait
                        # minutes for its headers. Opt-in: 60s when no client makes such requests, else above the slowest
  read_header_timeout: 10s
  allowed_clients: [10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 127.0.0.0/8, ::1/128]
                        # the RFC 1918 networks most pod networks live in; pods in the shared address
                        # space 100.64.0.0/10 (EKS custom networking, some GKE setups) need it added;
                        # a list replaces the default as a whole
  connect_ports: [443, 563]   # for CONNECT and SOCKS5
  allowed_destinations: []    # exceptions from the denied internal networks

reload:
  interval: 5s          # polling of the config file and the key files
shutdown:
  timeout: 25s          # how long to wait for current connections on SIGTERM (a long poll in flight
                        # finishes only if it is held shorter; see "Shutdown" below)

notify:
  telegram:
    enabled: false
    token_file: /etc/watari/telegram/token  # the secret is a file
    chat_id: "-100…"
    thread_id: 0          # message_thread_id; 0 — no topic
    silent_recovery: true # recoveries without sound
    hold: 45s             # hold time before a message about a loss
    min_interval: 10m     # at most one loss message per upstream; flapping goes into a summary
    prefix: cluster-a
    notify_start: false
    timeout: 10s
    max_attempts: 5
    api_url: https://api.telegram.org
    language: ""          # en | ru; "" — the instance language (language above)
  queue:
    store: memory         # memory | redis
    size: 50              # limit of the in-memory queue (and of groups in Redis)
    merge_window: 20s     # window for merging identical events of different instances (redis)
    max_age: 15m          # older events are not "fresh" and go into a summary
    lease: 30s            # how long an instance takes a group of events into work
    redis:
      addr: ""            # a single address…
      sentinel_addrs: []  # …or Sentinel
      master_name: ""
      username: ""
      password_file: ""   # the password is a file
      db: 0
      key_prefix: "watari:"
      timeout: 500ms
      tls:                # TLS to Redis and Sentinel; off: the password and the texts go in the clear
        enabled: false
        ca_file: ""       # PEM with the CA of the server certificate; "" — the system roots
        server_name: ""   # name expected in the certificate; "" — the host of the address
        insecure_skip_verify: false  # no certificate check (a test Redis only)
```

`language` selects the language of everything the instance writes for people:
`/status` texts (unless the request asks for another language, see
[The GET /status contract](#the-get-status-contract-schema_version-3)), Telegram notifications
(unless `notify.telegram.language` is set) and the output of one-off commands.
The order is: the `-lang` flag → `$WATARI_LANG` → `language` → `en`. Logs and
metric descriptions are always English; machine values (states, verdicts,
codes) never depend on the language. To keep an existing Russian installation
Russian after an upgrade, set `language: ru`.

### What is applied on the fly

Every `reload.interval` the service reads the config file and the key files and
compares fingerprints (sha256). Polling rather than file system events: in
Kubernetes a Secret and a ConfigMap are updated by swapping the `..data`
symlink, and only re-reading sees that reliably.

- The key of one upstream changed — only its tunnel is restarted.
  The other tunnels are not touched. The order:
  1. the new file is parsed (`Inspect`) and **checked on a separate device
     without bringing it up** (configured through UAPI without `Up`: no packets
     go out, no port is taken) — this catches what only the library rejects
     (for example, overlapping `H1…H4`). If the check fails, the previous
     tunnel keeps working, `problem: "new key file rejected by the device, the
     previous one is working: …"`, and the `tunnel` reload is an error;
  2. client connections through the old tunnel are closed, the service waits
     for quiet (the device's outgoing counter does not grow for 200 ms, at most
     2 s) and closes the tunnel — one key cannot be held by two devices that
     are up;
  3. the new one is brought up. If it does not come up, **the previous key is
     restored**, `problem: "the new key did not come up, the previous one is
     working: …"`, and the reload is an error. A rejected file is not tried
     again until it changes (or DNS/MTU change).
- A change that affects multiple working tunnels at once (DNS/MTU, reissuing
  all keys in one Secret update) is applied **one tunnel at a time**: unhealthy
  ones first, then healthy ones; before stopping the next healthy one the
  service waits until the one restarted before it becomes healthy (at most
  rise × (interval + timeout) + timeout + 5 s, between 10 s and a minute) — an
  instance never has zero healthy tunnels because of a restart.
- The new key file is invalid — the previous tunnel keeps working; the error
  goes to the log, to `/status` (`problem`) and to the metric
  `watari_config_reloads_total{source="tunnel",result="error"}`.
- The key file of a **working** tunnel is missing (or unreadable) — the tunnel
  keeps working with the previous key for `tunnels.missing_key_reloads` more
  reloads in a row (3 by default, i.e. ~15 s with `reload.interval: 5s`):
  `problem: "key file is unreadable: file not found, the previous one is
  working (…)"`. If the file comes back, nothing is restarted. If it does not,
  the tunnel stops and the upstream is "unavailable" (`state: unavailable`)
  with a clear reason; no crash. Without a working tunnel it is "unavailable"
  at once. When the file appears, the tunnel is brought up. A failed bring-up
  is retried with a backoff of 5 s … 1 min. Reading a key file does not count
  as a reload error.
- An invalid config is not applied, the previous one keeps working:
  `watari_config_reloads_total{source="config",result="error"}`,
  `watari_config_last_reload_success 0`, `/status.reload.last_error`.
- A config with keys this version does not know is applied without them (a
  successful reload); the keys are listed in
  `/status.reload.unknown_config_keys` and in one warning in the log (see
  "Configuration").
- The reload state is tracked **separately per source**: `config` (the config
  file) and `tunnel` (key files). The combined result (`/status.reload.ok`,
  `watari_config_last_reload_success`) is "ok" only if both are ok: a
  successful key change does not hide an invalid config, and vice versa.
  The breakdown is `/status.reload.sources.{config,tunnel}` and
  `watari_config_reload_source_success{source}`. A source goes back to "ok"
  when its error is fixed: a corrected file is applied, or, after a read
  failure, the file is readable again (if its content is unchanged, the state
  follows the result of parsing it: a previous parse error stays an error).
- `exit_detection` enabled or changed by a reload starts working at once on
  all working tunnels, without restarting them.
- `upstreams[].key_source` and `server_public_key` — on the fly: moving an
  upstream from a file to a managed key does not stop the working tunnel until
  parameters arrive from the controller; moving back to a file restarts the
  tunnel on the file at once. `managed.state_dir` — only with a restart (a
  warning in the log).
- The selection policy, probes, proxy limits, client networks, ports, log
  level, the set of upstreams, Telegram settings, server descriptions
  (`title`/`hosting`/`city`/`country`), `exit_detection`,
  `endpoint_resolve_interval`, `language` — at once. A change of
  `upstreams[].endpoint` changes the peer address on the fly, the tunnel is
  not recreated (see below). The `listen.*` addresses,
  `proxy.read_header_timeout` and the whole `notify.queue` block (the store,
  its limits, Redis and its TLS) — after a restart: a warning in the log,
  and for the queue also `notify.restart_needed: true` in `/status` (and
  the controller's note `notify_restart_needed`) until
  the instance is restarted or the block is back to what runs. Tunnel DNS and MTU — by restarting the
  affected tunnels.

## Instances and keys

In a cluster this is a StatefulSet of 2–3 instances (`watari-0`, `watari-1`,
`watari-2`). Each instance has **its own account on each server**: an
AmneziaWG key cannot be used from two places at once. An instance learns its
name from `WATARI_INSTANCE` (`metadata.name` in the manifest) and takes the
files by the template:

```
/etc/watari/tunnels/
  watari-0.vpn-1.conf   watari-0.vpn-2.conf
  watari-1.vpn-1.conf   watari-1.vpn-2.conf
  watari-2.vpn-1.conf   watari-2.vpn-2.conf
```

The file is a **raw AmneziaVPN export** ("Share → AmneziaWG"), as is: DNS,
MTU, empty `I2 =`, `::/0` in AllowedIPs, Table/PostUp — everything is
understood or skipped, there is no need to clean it up.

Adding upstream `vpn-3` for three instances:
1. On the vpn-3 server create **three** clients (one per instance) and export them.
2. Put the keys `watari-0.vpn-3.conf`, `watari-1.vpn-3.conf`,
   `watari-2.vpn-3.conf` into the `watari-tunnels` Secret (any way you like:
   by hand, External Secrets, Vault…).
3. Add `- name: vpn-3` to `upstreams` in the ConfigMap. No restart is needed.

If there are more instances than accounts, an instance without a file simply
shows this upstream as `unavailable` and works through the others.

Without issuing keys by hand — `key_source: managed` (next section): the
instance creates the key itself, and the controller creates the account
through the bannin agent.

## Managed connections

The second way to create an instance's account on a server — **without
issuing keys by hand**. The tunnel key is born in the instance's process and
never leaves it; the slot on the server is created by the controller through
the [peers](https://github.com/ifZenElse-team/watari/tree/main/bannin) agent on the
VPN server. It is enabled **per upstream**: `upstreams[].key_source: managed`
(the default is `file` — as before, a file from the Secret). A mixed mode is
normal: for example, `vpn-1` on a managed key, `vpn-2` and `vpn-3` on files.

```
 instance watari-1                      controller (leader replica)            bannin agent (vpn-1)
 ─────────────────                      ───────────────────────────            ───────────────────
 start: an X25519 pair in memory
 /status: managed.public_key ───poll───► sees the key of a managed upstream
          state: waiting                 slot cluster-a/watari-1 with this key?
                                         no → PUT /v1/peers/cluster-a/watari-1 ─► entry in awg0.conf,
                                                 {public_key}                       awg set, clientsTable
                                         ◄── address 10.8.1.12/32 + server parameters (key, obfuscation, fingerprint)
 PUT /v1/tunnels/vpn-1 ◄─── parameters ── passes them to the instance at its pod address
 check: instance key, pinned server key, shape; the config is built
 bring-up by the existing mechanism (check on a device, restarts one by one)
 /status: state: ready ─────────────────► the instance has the parameters — from now on only renewal
                                         POST /v1/renew every renew_interval ─► lease +24 h
```

### How it is built

- **Key.** At start the instance creates an X25519 key pair for each managed
  upstream (`crypto/ecdh`, clamping as in WireGuard). The public key is
  published in `/status` (`upstreams[].managed.public_key`); the private key is
  given to no one: not to `/status`, the log, metrics, error texts or the
  controller (the key type prints as "[private key hidden]"; a guard test
  looks for it in all output of the instance and the controller in six
  encodings — base64, hex, base64url…).
- **Waiting.** While there are no parameters, the upstream is `unavailable`
  with the reason "waiting for registration by the controller"
  (`state: waiting`). This is not an error: `last_error` does not change. If a
  tunnel is already working on the upstream (the upstream is being moved from
  a file to a managed key on the fly), it **keeps working** with the note
  "…; the previous key is working" until the parameters arrive.
- **Parameters.** The controller passes only what the agent returned: the
  slot's address in the server's network, the server's public key, port and
  address, AmneziaWG obfuscation parameters (`Jc`, `Jmin`, `Jmax`, `S1`–`S4`,
  `H1`–`H4`, `I1`–`I5`), DNS, AllowedIPs, MTU, keepalive and the fingerprint.
  There are no secrets (PSK is not used). From these and its own private key
  the instance builds the tunnel config in memory and hands it to the same
  pool as the key files: checking the new key on a device without bringing it
  up, closing the old tunnel after quiet, rolling back to the previous one on
  failure, restarting multiple tunnels **one at a time** — everything as with
  files (the code is the same). `upstreams[].endpoint` overrides the server
  address here too; `tunnels.dns` and `tunnels.mtu`, if set, take precedence
  over the received values.
- **Passing the same parameters again** is `unchanged`; the tunnel is not
  touched. If the parameters changed (obfuscation, address, server key), the
  tunnel is rebuilt. If only the fingerprint changed and the tunnel config came
  out the same, there is no restart (a restart without a config change is just
  a disconnect).
- **Registration.** The slot at the agent is `<accounts.cluster>/<instance name>`
  (`cluster-a/watari-1`); the entry on the server belongs to the slot, not to
  the key: a new key of the same instance replaces the old one **in the same
  entry** (the address and the name in the Amnezia app are kept). However many
  times the pods are recreated, there is one entry per instance on the server.

### What is stored where and what survives restarts

| What | Where | Container restart (crash, liveness) | Pod recreation |
|---|---|---|---|
| private key of a managed upstream | process memory and `managed.state_dir/<upstream>.json` (0600, written through a temporary file and rename) | same key: the tunnel comes up **at once**, without the controller (`managed.key_restored: true`) | a new key; the controller replaces the key in the same entry at the agent |
| last parameters from the controller | same place | the same: the tunnel comes up with them at once | waits for a new registration (~ `accounts.interval`) |
| public key, slot, address | the instance's `/status`; at the agent — its state | — | — |
| the cluster's slots | the bannin agent's state on the server | — | — |
| the controller's client certificate | a Secret with a certificate from your CA (for example, Vault PKI — short-lived) or a self-signed pair (`watari controller keygen`) in a Secret; the client re-reads the files | — | — |
| agent key fingerprints | the controller's ConfigMap (`peers-pins.yaml`, `accounts.tls.server_pins_file`) and/or `servers[].pins` — public data | — | — |

In production `state_dir` is an `emptyDir` with `medium: Memory` (tmpfs, not
written to the node's disk, lives as long as the pod). Without `state_dir` —
memory only: a container restart = a new key and a new registration. If the
directory is not writable, the key stays in memory and the error goes to
`managed.persist_error`. A corrupted state file means a new key (a warning in
the log).

### What happens on failure

| Failure | What happens |
|---|---|
| the controller is down (both replicas) | working tunnels keep working (the instances have everything); a container restart too (state directory); **new** pods wait (`waiting`; after `managed.alert_after` — ⚠️ in Telegram from the instance through its other healthy tunnels). After `peers.lease_ttl` (24 h) without renewal the agent deletes the slots — the instances lose their tunnels to this server (the price of a lease; slots also go away this way if the cluster disappears completely) |
| one controller replica | the other one takes over the leader role from the next reconciliation (the leader's `/healthz` does not answer) |
| the agent is unreachable (service, network, 5xx) | tunnels keep working (data goes through the AmneziaWG server, not the agent); `upstreams[].agent.reachable: false`, `issues[]` `agent_unreachable`, retries with a backoff of `accounts.interval` … `retry_max` (if the agent address or the TLS files changed — for example, a Secret with a certificate appeared — an attempt is made at once); new pods wait for registration. The retries are visible all the time: `upstreams[].agent.unreachable_since`, `attempts`, `next_try_at`, the text of the issue ("next attempt in 1m"), the web UI and the log — see [Retries after an agent failure](#retries-after-an-agent-failure). Once the connection is back, the backoffs of this upstream's slots are reset |
| the agent answers but does not let the controller in (the cluster is not registered there, or with another address) | the same retries; instead of `agent_unreachable` the issue says which of the two it is (`not_registered_at_agent`: the key is not registered; `agent_source_not_admitted`: the address is not admitted), `upstreams[].agent.refused`, and gives the `bannin client add` command with the controller's fingerprint and cluster. While no tunnel is healthy it heads the report: the verdict's reason, the object's `Ready` reason and one Warning event |
| the agent knows the controller but refuses a slot (`slot_limit`, `forbidden_cluster`, `read_only`, `address_pool_exhausted`, `public_key_in_use`…) | every error code the agent may answer to a slot request has a cause of its own (`agent_slot_limit`, `agent_server_full`, `agent_cluster_not_allowed`, `agent_read_only`… — table of codes below): one issue per server and cause naming the instances, with the command for the server where one exists (`bannin client add -update …` for the first two); degraded while other tunnels work, critical and at the head of the report while none is healthy. The object's `Ready` reason (`AgentSlotLimit`…), one Warning event per reason, `status.peers.refused`, `upstreams[].agent.slot_refusals`, `tunnels[].account.refused`, the web UI and the planned change (an instance of a scale-up refused by the agent is not "starting" and the start grace does not cover it). Retries with a backoff; when the agent's list shows that the registration or the limits changed (`-update`, `peers.max_slots`, `read_only`, a freed slot) the refused slots are asked for again at once |
| the instance rejected the parameters, or a registration failed without an answer of the agent | `tunnels[].account.last_error`, `issues[]` `account_error`, retries with a backoff. The backoff is bound to the situation — the slot, the instance's public key and pod address, the instance version, the server fingerprint, the operation (registration or passing parameters): if any of them changed (pod recreated, instance updated, server parameters changed), an attempt is made in the same reconciliation and the backoff starts over |
| the Amnezia server was recreated (new server key → new fingerprint) | the controller passes the new parameters to the instances, and the instances **reject** them (server key ≠ pinned): working tunnels stay on the old parameters (and do not work, since the server key changed); `account_error`/`account_rejected`. The operator verifies the new key and updates `server_public_key` in the ConfigMap — the rest happens by itself |
| a pod was recreated | a new key, a "key replacement" registration in the same entry within one reconciliation, then the parameters are passed; until then the upstream is `unavailable` (the instance's other upstreams work) |
| an instance disappeared (pod deleted) | see "Cleanup" |

#### Retries after an agent failure

While an agent cannot be reached, the leases of the slots there are not
renewed (since 1.9.0 the controller says when they run out). With the
default lease of a day: the `agent_unreachable` issue is a note with "the
slots of this cluster there expire in 18h (at … UTC) unless the agent is
reached"; under a quarter of the lease or 6 h, whichever is smaller, it is
degraded (the object's `Ready` reason `AgentUnreachable`, a Warning event);
at the expiry it says that the slots expired — the agent deletes them at its
next lease check and the tunnels through that server stop; once the agent is
reached, the controller registers them again. `/status`:
`upstreams[].agent.slots_expire_at`; the object: `status.servers[].slotsExpireAt`.
Both are set only while the agent cannot be reached or refuses the
controller (a countdown) and are empty in normal operation; the current
lease is `upstreams[].agent.lease_expires_at` in `/status`.
The same sentence is added to `source_not_admitted` and
`not_registered_at_agent` once the cluster has held a slot there: an agent
that refuses this cluster does not renew its slots either.

The time is the agent's rule (bannin README, "Lease"), as the agent last
told it (`expires_at` of its list or renewal): the last confirmation plus
`peers.lease_ttl`, or the end of a startup grace the agent granted since
then if later. A grace the agent grants while the controller cannot reach
it (the agent restarted less than `peers.startup_grace` before the expiry)
is not known to the controller: the slots then live up to that grace
longer than the controller says, never shorter. Since bannin 1.9.0
restarts do not extend a slot more than once per confirmation.

An agent that does not answer is retried with a backoff: the first retry is
`accounts.interval` (30 s) after the failure, every next wait is twice as
long up to `accounts.retry_max` (1 min since 1.9.0; it was 5 min) —
30 s, 1 min, 1 min, … — and stays there until the agent answers. The attempt is made by the first
reconciliation at or after `next_try_at`, and reconciliations run every
`accounts.interval`, so **the longest wait between two attempts is
`retry_max` plus one `interval`** — 1.5 min with the defaults. After a fix on
the server (a firewall rule, a restarted service) the controller reconnects
by itself within that time; nothing has to be restarted.

An agent that **answers and refuses** for a cause a person fixes on the VPN
server is not backed off (since 1.9.0): the cluster is not registered
there (`awaiting_registration`, `not_registered_at_agent`) or its address is
not admitted (`agent_source_not_admitted`), or the agent refuses a slot with
a slot limit, a full server, a cluster not allowed, exhausted addresses or
read-only mode. It is asked again every 10 s (or every `accounts.interval`
if that is shorter) for as long as it refuses, between the regular
reconciliations and only that agent, so the slots come within seconds of
`bannin client add` (or of the fix) however long the object has waited. An
attempt is one TLS connection; the agent writes one log line per refused
client and minute (1.9.0 and later; an older agent logs every refused
handshake). The controller logs such a refusal as one `WARN`, then an
`INFO` a minute; a refused slot as a `WARN` at most once a minute. The
leader repeats the word to the waiting instances (`awaiting_registration`)
once per `accounts.interval`.

An agent refuses by closing the connection, and the client sees that in
whatever form its moment gives: EOF, a reset (on Linux even of the connect
itself, `connect: connection reset by peer`, when the agent closes before
the client's connect returns), a broken pipe while it writes its
ClientHello, or HTTP/2's "client conn could not be established". All
of them count as the refusal: by the source filter when the handshake had
not reached the agent yet, by the key when it had. Unreachable is a
connection never made (refused, timeout, no route, DNS) or a timeout. The
reported cause changes from one failure to another only when two
consecutive attempts agree, so a single odd attempt does not change the
reason or write an event; the agent letting the controller in is reported
at once.

Where the retries are visible while the agent is unreachable:

- `/status`: `upstreams[].agent.unreachable_since` (the first failed
  attempt), `attempts` (failed attempts since then), `next_try_at` (the
  earliest time of the next one), next to `last_error`; the three fields are
  absent while the agent answers;
- `issues[]` `agent_unreachable`: the text ends with "next attempt in 1m",
  "next attempt in less than a minute" or "retrying now". The countdown is in
  whole minutes rounded up, so the text changes at most once a minute; the
  issue is a note, so it is never the verdict, the `reason`, an alert text or
  a condition of the Egress object, and nothing is re-sent or rewritten
  because of it;
- the web UI, "Servers": "Unreachable since", the number of failed attempts
  and "Next attempt" as a live relative time, and "Slots expire";
- the log: one `WARN` `bannin agent unreachable` at the first failure (and
  again if the error changes), then an `INFO` `bannin agent still
  unreachable` for every further failed attempt with `attempt`, `since`,
  `unreachable_for` and `retry_in` — at the cap that is one line per
  `retry_max`, and never more than one a minute — and an `INFO` `bannin
  agent reachable again` with `unreachable_for` and `failed_attempts`.

What makes an attempt at once, without the accumulated backoff:

- a change of what the connection is made with: the agent address
  (`servers[].agent`), `server_name`, the TLS files of the controller — their
  paths or content (`tls.cert_file`, `key_file`, `ca_file`; for example, a
  Secret with a certificate appeared or was rotated) — and the pinned
  fingerprints of the agent (`servers[].pins`, the fingerprints file). The
  log says `situation changed (address, TLS files); retrying now without
  backoff`;
- a restart of the controller pod: the backoff is kept in memory, by every
  replica for itself. It is not worth restarting the controller for this:
  the wait is at most `retry_max` plus `interval`.

There is no command or endpoint for "retry now". `retry_max` is a key of the
`accounts` block of the controller configuration (not less than `interval`);
the same limit applies to the per-slot retries of registration and passing
parameters. An installation managed by the operator uses the default:
`spec.peers` of the Egress object has `interval` (the first step of the
backoff), but no field for `retry_max`.

### Threat model of the parameters endpoint

The `PUT /v1/tunnels/{upstream}` endpoint on the instance's service port
changes where the instance's traffic goes. Under the operator, the
NetworkPolicy of the instances (`<name>-clients`, rendered by the operator
for every Egress) lets only the controller pods of the same object reach the
service port: the proxy ports are open to the object's namespace (unless
`spec.proxy.networkPolicy.allowSameNamespace: false`), to
`spec.proxy.networkPolicy.from` and to the controller, the metrics port (when
enabled) to `spec.metrics.from`, and nothing else. That is not enough on its
own: a compromised controller, a pod that copies the controller's labels, a
cluster whose CNI does not enforce NetworkPolicies, or an installation from
the plain manifests (`deploy/k8s` has no NetworkPolicy for the instances)
could still try to substitute the parameters.

**The chosen approach is pinning the server key in the instance config**, with
no new secrets in the instance pod:

- `upstreams[].server_public_key` (required for `managed`) is the server's
  public key taken by the operator from a trusted source (the agent's
  `GET /v1/server` over mTLS, `[Peer] PublicKey` of the previous key files).
  The instance accepts parameters **only if the server key in them equals the
  pinned one**. The server key cannot be substituted, and an AmneziaWG
  handshake with a fake server will not succeed without the real server's
  private key — so the instance's traffic cannot be diverted to someone else's
  server by substituting parameters. A fake server address only gives a denial
  of service (or a relay to the real server, which is harmless: the traffic is
  encrypted up to it);
- the parameters must be issued **for the instance's current public key**
  (`public_key` in the body); otherwise `409 key_mismatch` (a stale delivery
  after a restart);
- every value is written into the config text, so validation is strict:
  known obfuscation parameter names, printable characters without `#` and line
  breaks, the address is one address with a mask, DNS is addresses, AllowedIPs
  are networks; the config is then parsed by the same parser as key files;
- a slot address, obfuscation or keepalive from a spoofed sender is only a
  denial of service for this upstream (the upstream stops being healthy; the
  probe shows it, the other upstreams work);
- `PUT /v1/tunnels/{upstream}/awaiting` from a spoofed sender can only hold
  back the waiting notification of that upstream (for at most an hour per
  request); the tunnel, the state and `/status` are not touched, and the
  wait still shows in `managed.state` and the controller's report;
- the far-side DNS from the parameters is applied **only if `tunnels.dns` is
  not set**. With it set, substituting DNS does not work. Without it, whoever
  reaches the service port can read the instance's `/status` (public key,
  slot, address, fingerprint) and deliver the same parameters with their own
  DNS servers: destination names of this upstream are then resolved by them.
  So `tunnels.dns` is set in the samples (`1.1.1.1, 1.0.0.1`), and the
  operator always writes it for an object with managed servers (the built-in
  `1.1.1.1, 1.0.0.1` when `spec.tunnels.dns` is empty) unless
  `spec.tunnels.dnsFromServer: true` asks for the DNS of the agent. In that
  case, and in a file-based installation without `tunnels.dns`, the
  NetworkPolicy is what protects the DNS; the applied servers are in
  `/status` (`upstreams[].managed.server_dns`).

Rejected: "trust on first use and pin" — pinning in pod memory would be reset
on every recreation (a window for substitution after every restart); a shared
token from a Secret — a new secret in the instance pod, which gives the same
result as pinning but protects only the sender, not the content (a
compromised controller with the token could substitute the server).
The limitation of the chosen approach: when the Amnezia container is recreated
(a new server key), the parameters will not be applied until the operator
updates `server_public_key` — on purpose: a change of the server key must be
noticed by a human.

Controller ↔ agent is mTLS (TLS 1.3): the agent is verified by a CA or by a
pinned key (see [Talking to agents: CA and pinned keys](#talking-to-agents-ca-and-pinned-keys));
the threats and limits of the agent itself are in the bannin README (`bannin/README.md`), "Threat
model".

### The manager in the controller

Enabled by the `accounts` block of the controller config; without the block the
controller only observes, as before. A reconciliation runs every
`accounts.interval` (30 s), and at once after a poll cycle that brings an
instance the last reconciliation did not see (a new pod, the second instance
of a new object, a recreated pod: it gets its slot and parameters within a
poll cycle, not up to `accounts.interval` later; since 1.9.0; a pod
recreated under the same name — another address or key, the canary of a
rollout — since 1.9.1, and a poll cycle that ends while a reconciliation
runs is not missed), for each agent in `accounts.servers`:

1. `GET /v1/peers?live=0` — the cluster's own slots and the server fingerprint,
   **without** live interface data (the agent does not call `awg show`); live
   data (handshakes) is read every 5 min for display, and separately at the
   moment of deciding to delete a slot (cleanup below). `GET /v1/server` (agent
   version, lease term, server parameters) — when the parameters fingerprint
   changed, after every new connection to the agent (the agent was restarted,
   for example updated) and at least every 5 min; the connection to the agent
   is recreated at least every 5 min (a new handshake is a new check of the
   agent key);
2. for each instance with fresh data whose upstream is managed: the slot
   `<cluster>/<instance>` is registered with its current public key (otherwise
   `PUT`), and the instance has the parameters with this address and
   fingerprint (otherwise they are passed to the instance's service port **at
   the pod address**);
3. renewal (`POST /v1/renew`) of the slots in use every `renew_interval` (1 h),
   but at least every quarter of the agent's lease term (`lease_ttl_seconds`
   from `GET /v1/server`), and at every reconciliation if some slot expires sooner
   than this interval;
4. cleanup (below).

Agents are reached **directly** (the peers client without a proxy; the agent
port is open only to the cluster's node addresses), not through egress.

**Two controller replicas.** Mutating calls (PUT, DELETE, renewal, passing
parameters to instances) are made by one replica — the leader: the same
election as for the alert (`leader.go`): the lowest address among the replicas
answering `/healthz`; replicas are found through `replicas.dns` (by default
`alert.peers`). If the leader disappears, the other replica becomes the leader
from the next reconciliation.

**Consistent answers from replicas.** After every poll cycle a controller
replica polls the internal endpoint `GET /v1/replica` of the other replicas
(addresses from `replicas.dns`, port `replicas.port`; the answer is the
replica's own state without secrets: role, version, config hash, mutating-call
errors per slot, renewal per agent, the scaling plan and actions, alert
delivery). A follower puts into its `/status` what only the leader does —
`tunnels[].account.last_error` (and the resulting `status_text`, `issues[]`
`account_error`), `upstreams[].agent.last_renew_at`/`renew_error`,
`upstreams[].agent.join` (the leader presents a join token),
`scaling.plan`, `last_action`, `actions`, `alert.last_sent_*`/`last_path`/`last_error` —
with the source marked (`*_source`: `self` / `leader` / `unknown`) and the age
in `controller.leader_state`. The leader's answer is valid for
`poll.stale_after`; if there is no answer for longer (the leader is unreachable
or runs an older version without the endpoint), the follower shows this
information as `unknown` ("unknown") rather than empty. All replicas compare
the hash of the config file: if it differs (the ConfigMap has not reached
everyone), `controller.config_consistent: false` and the note
`controller_config_split`. That is why the UI behind a shared Service does not
"flicker" between the leader and the follower (covered by a test with two
controllers, `replicas_test.go`).

The follower changes nothing, but **computes the same connection state** from
the same sources of truth, not from its own (stale) lists:

- in every reconciliation — the agent's list of slots (`GET /v1/peers`), and
  for an instance whose connection is not in order from the follower's point
  of view, the slot separately as well (`GET /v1/peers/<cluster>/<instance>`):
  the leader may have registered it after the follower's list;
- after every instance poll cycle (`poll.interval`, 5 s): if
  `upstreams[].managed` in the instance's `/status` changed (key, `state`,
  address, fingerprint, `params_received_at` — the leader passed parameters),
  and the connection is not in order from the follower's point of view — the
  same read of the slot at the agent. That is why after the leader's
  registration and delivery the follower shows `active` within a poll cycle,
  not within `accounts.interval`;
- `delivered` and `state` are computed by both with one function from the
  same data (the slot at the agent + the instance's `/status`); agent read
  errors are cleared by the first successful read.

In a steady state `tunnels[].account`, `upstreams[].agent`, `issues[]` and the
verdict are the same on both replicas (covered by a test with two controllers:
the leader registers, the follower shows the same without a single mutating
call). Only `accounts.leader`/`leader_note` and **the errors of mutating
calls** differ: `tunnels[].account.last_error` and `issues[]` `account_error`
exist only on the leader (it makes the calls); a follower that used to be the
leader clears its previous errors. Each replica counts `orphan_after` on its
own (in memory), so "will be deleted in …" in `account_orphan` may differ by a
reconciliation interval. All calls are idempotent (PUT of the same key —
`unchanged`, passing the same parameters — `unchanged`, DELETE — `absent`):
if there are briefly two leaders (a DNS error), there are no extra slots and
no key flip-flopping (covered by a test with simultaneous reconciliations).

**Cleanup.** A slot is deleted only if it has been unused for longer than
`accounts.orphan_after` (30 min):

- the instance name is **outside the expected set** (`<instance_prefix>-0` …
  `-(expected_instances-1)`) **and** discovery has no instance with that name; or
- the instance is visible, answers and reports that this upstream is on a key
  file or does not exist at all (the upstream was moved back to a file or
  removed).

The slot of an **expected** instance that is merely unreachable is never
deleted (if the cluster disappears completely, the agent's lease removes it).
With the `scaling` block, the expected set is the first
`max(spec.replicas, desired)` names, and the slot of an instance outside this
set (stopped normally) is deleted right after the pod disappears, without
`orphan_after` and without waiting for a handshake (see [Scaling](#scaling),
"Cleaning up connections"). A slot with a fresh handshake (younger than
`accounts.active_handshake`, 3 min) is not deleted — the key is working
somewhere; nor while instance discovery is failing. The handshake for this
decision is read from the agent at the moment of the decision (`GET` of the
slot with live data), not taken from an old list; if it cannot be read, the
slot is not deleted. The `orphan_after` counter lives in the controller
replica's memory (a restart starts it over — erring on the side of caution).
All of this is visible in `upstreams[].agent.orphan_slots` and `issues[]`
`account_orphan` before deletion.

### Talking to agents: CA and pinned keys

The two sides of the controller ↔ agent connection are verified
**independently**:

- **the agent verifies the controller** as set in its config (`tls.mode` of the
  bannin agent: `ca` — a certificate from a CA, `pinned` — a key fingerprint,
  `mixed` — either). The controller does not care what signed its pair
  (`accounts.tls.cert_file`/`key_file`): a certificate from your CA (for
  example, Vault PKI) or a self-signed one from `watari controller keygen`;
- **the controller verifies the agent** — per server: by a CA
  (`accounts.tls.ca_file`, shared) and/or by fingerprints of the agent's public
  key (`servers[].pins` and the server's entry in `accounts.tls.server_pins_file`).

| Configured for the server | The agent is accepted with | `upstreams[].agent.trust_mode` |
|---|---|---|
| a CA only (`ca_file`, no fingerprints) | a certificate from the CA with the agent's name (as before) | `ca` |
| fingerprints only (`ca_file` not set) | a key with a pinned fingerprint; name, validity and issuer are not checked | `pin` |
| a CA and fingerprints | **either** — for a switch without downtime | `ca+pin` |
| nothing | not at all: no connection, an error in `agent.last_error`, a warning in `-check` | `none` |

`ca_file` is required while some server has no fingerprints in the
configuration and no fingerprints file is set (config validation names such
servers). The previous `accounts` block (only `cert_file`, `key_file`,
`ca_file`) is accepted without changes and means `ca` for all servers.

**The fingerprints file** (`server_pins_file`) is YAML "upstream → fingerprint
or list":

```yaml
vpn-1: ["sha256:…"]           # output of bannin keygen / bannin fingerprint / bannin check
vpn-2:
  - "sha256:…"                 # the previous key — until the replacement is complete
  - "sha256:…"
```

Why a map and not a shared list: one agent's fingerprint must not open a
connection to another (a stolen key of one VPN server does not let anyone
impersonate another). Entries are `sha256:<base64>`, `sha256//<base64>` (as in
curl) and `sha256:<64 hex>`; a duplicate is an error. The file is re-read in
every reconciliation when it changes (in Kubernetes — for example, the
`peers-pins.yaml` key of the controller's ConfigMap mounted as a directory: the
update arrives without a restart). An invalid new file is **not applied** —
the previous fingerprints stay in effect (log, `accounts.server_pins_file.error`);
if the file is missing since start, the servers that have no other way of
verification are unreachable. Fingerprints from the file are added to
`servers[].pins`. If a server's fingerprints change, the connection to the
agent is recreated and verification uses the new ones at once, without the
accumulated backoff.

What is visible in `/status` (`upstreams[].agent`): `trust_mode`, `pins`,
`verified_by` (`ca`/`pin` — how the agent was accepted in the last handshake),
`key_fingerprint` (which key it presented), `rejected_key_fingerprint` (the key
of a rejected handshake — compare it with the pinned one); in `accounts` — the
fingerprint of the controller's own pair `client_key_fingerprint` and the state
of the fingerprints file. The connection to the agent is recreated at least
every 5 min, so a change of the agent key without a service restart
(`systemctl reload bannin`) is visible within 5 min at most; an agent restart —
at once.

Commands (the same binary, no network):

```sh
watari controller keygen -cert ctl.crt -key ctl.key -name cluster-a-controller   # the controller's pair (key 0600), prints sha256:…
watari controller fingerprint ctl.crt [agent.crt …]   # fingerprint of a PEM certificate or key (a private key is not printed)
watari controller -check -config controller.yaml      # for each server — how the agent is verified; own pair's fingerprint; warnings
```

`keygen` is a wrapper around peers' `client.WriteKeyPair` (Ed25519 by default,
`-alg ecdsa-p256`; a self-signed certificate without expiry, `clientAuth`;
existing files only with `-force`).

#### Recommended setup

**The controller's client uses a short-lived certificate from a CA (for
example, Vault PKI); the agent on the VPN server uses a self-signed key pinned
at the controller by fingerprint.** The agent in `ca` (or `mixed`) mode keeps
verifying the controller by the CA.

```
 controller                                   bannin agent (VPN server)
 tls.crt/key — from the CA (24 h)  ──mTLS──► verifies with client-ca.crt (tls.mode: ca)
 verifies the agent by fingerprint  ◄──────── agent.crt/key — bannin keygen, no expiry
 (peers-pins.yaml: vpn-N: [sha256:…])
```

What this gives: VPN servers **need neither access to the CA nor renewal of a
server certificate** (no timer, no issuing of a server certificate, no risk of
"the certificate expired and the connection is gone"); the controller does not
need the agents' CA (`ca_file` is removed). The strong side of a CA is kept
where it matters: the controller's key lives for a day, a stolen one stops
working by itself, and a new cluster or replica gets access without editing the
agents' configs. The price: the agent key is changed by hand (procedure below,
without downtime); a stolen agent key lets someone impersonate the agent until
its fingerprint is removed at the controller (the attacker also needs a network
path between the cluster and the server); the instances' traffic cannot be
diverted this way — the instances compare the server key with
`server_public_key` ([Threat model of the parameters endpoint](#threat-model-of-the-parameters-endpoint)),
which leaves only a denial of service for registration.

**A fully autonomous setup** (no CA at all — a separate site without a CA):
both sides by fingerprints. The controller's pair comes from
`watari controller keygen` (on the operator's machine; the binary from the image:
`crane export registry.example.com/infrastructure/watari:<tag> - | tar -x watari`),
the private key goes into the controller's Secret (any way you like, files
`tls.crt`/`tls.key` at the same paths); agents use `tls.mode: pinned`,
`clients[].public_key_sha256` is the controller's fingerprint; the controller
has no `ca_file`, and all servers have fingerprints. The controller key does
not expire in this case: it is replaced by the procedure in the bannin README (`bannin/README.md`)
("Key replacement": the new fingerprint at all agents → a new Secret → remove
the old one).

#### The recommended setup, step by step

- **Agent** (bannin README, "Quick start: client certificate from a CA"):
  `bannin keygen … -client-ca client-ca.crt` makes the agent pair and installs
  the CA of the controller certificates; the shipped example config switches to
  `tls.mode: ca` with one `sed` line; `bannin egress` prints `agent.pins`
  whenever the agent certificate is self-signed, whatever `tls.mode` is.
- **Cluster** ([operator](operator.md#client-certificate-from-a-ca),
  "Client certificate from a CA"): the client certificate from the CA in a
  `kubernetes.io/tls` Secret named by `spec.peers.clientSecretName` (for
  example from cert-manager, `uris: [spiffe://…]`, `duration: 24h`), and
  `servers[].agent.pins` from `bannin egress` (no `peers.caSecretRef`).
- **Registration** by the identity of the certificate, not its key:
  `bannin client add -name C -uri <URI SAN> -cluster C -max-slots N -source <address>`
  (`-cn` for a certificate without a URI SAN); the address the cluster
  connects from is listed by `bannin rejected` on the server. A reissued
  certificate then needs no new registration; one registered with `-key`
  would stop working at the next reissue.

#### Replacing the agent key

The order is "add the new fingerprint at the controller → replace the key on
the server → remove the old fingerprint":

1. On the server: `bannin keygen -cert /etc/bannin/tls/agent-new.crt -key
   /etc/bannin/tls/agent-new.key -name vpn-2 -host …` (permissions as above) —
   the new fingerprint.
2. In `peers-pins.yaml`, both fingerprints for the upstream (`vpn-2: ["sha256:old",
   "sha256:new"]`). Check: `upstreams[vpn-2].agent.pins` has two,
   `reachable: true`.
3. On the server: `mv agent-new.key agent.key && mv agent-new.crt agent.crt`
   (the key first), `systemctl restart bannin`. Check: `key_fingerprint` is the
   new one, `verified_by: pin`.
4. Remove the old fingerprint from `peers-pins.yaml`.

If the agent key is suspected to be stolen, the old fingerprint is removed at
once (step 4 first): until the key on the server is replaced, the controller
will not connect to it (registration and renewal stop, tunnels keep working;
the lease is a day).

### The instance endpoint `PUT /v1/tunnels/{upstream}`

On the instance's service port (`listen.admin`). The body is JSON:

```json
{
  "public_key": "<the instance public key the slot is registered for>",
  "slot": "cluster-a/watari-1",
  "address": "10.8.1.12/32",
  "server": {
    "name": "vpn-1", "endpoint": "vpn-1.example.net", "public_key": "<server key>",
    "listen_port": 40001, "obfuscation": {"Jc": "4", "Jmin": "10", "H1": "…"},
    "dns": ["1.1.1.1"], "allowed_ips": "0.0.0.0/0, ::/0", "mtu": 0, "persistent_keepalive": "25",
    "fingerprint": "sha256:…"
  }
}
```

The answer is `200 {"result": "applied" | "unchanged", "upstream", "public_key", "address", "server_fingerprint"}`;
`applied` means the parameters were accepted and the tunnel is being rebuilt in
the background (at once, without waiting for `reload.interval`). Errors are
`{"error": {"code", "message"}}`:

| HTTP | `code` | When |
|---|---|---|
| 400 | `bad_request` | not JSON, wrong shape, invalid characters, unknown obfuscation parameter |
| 400 | `bad_params` | the tunnel config cannot be built or does not pass parsing |
| 404 | `unknown_upstream` | the upstream is not in the instance config |
| 409 | `not_managed` | the upstream is on a key file |
| 409 | `key_mismatch` | the parameters were issued for another key of the instance (stale) |
| 409 | `server_key_mismatch` | the server key does not equal `server_public_key` (substitution or a recreated server) |

The `X-Watari-Controller` header (the controller replica's name) is for
reference only, it goes to `managed.params_from` and the log.

`PUT /v1/tunnels/{upstream}/awaiting` (since 1.9.0): the controller says the
cluster awaits its registration at the upstream's agent (the
`awaiting_registration` note: an agent at which the cluster has never held
a slot refuses it). Body `{"public_key": "<the instance's current key>",
"for_seconds": <n>}` (at most an hour); answer `200 {"result": "accepted"}`,
errors as above (`key_mismatch` for another key). The leader sends it to the
waiting instances of that server at every attempt at the agent, for the time
until the next attempt plus a margin. While the word holds the instance
sends no waiting notification (`managed.alert_after`), and it counts the
wait from the last word: once the registration is made and the controller
stops saying it, a wait that still lasts `managed.alert_after` is notified
as usual. An instance older than 1.9.0 has no such endpoint (404): the
controller asks it once (per instance and version) and it notifies the wait
as before.

### Instance `/status`: new fields

| Field | What |
|---|---|
| `upstreams[].key_source` | `file` or `managed` |
| `upstreams[].config_file` | `""` for `managed` |
| `upstreams[].server.source` | for `managed` — `managed` (address from the agent's parameters) or `config` (`upstreams[].endpoint`) |
| `upstreams[].managed` | only for `managed`: `public_key`, `key_created_at`, `key_restored` (taken from the state directory), `state` (`waiting` / `ready` / `rejected`), `state_text`, `waiting_since`, `slot`, `address`, `server_name`, `server_endpoint`, `server_fingerprint`, `server_dns` (the far-side DNS of the applied parameters, a list; used by the tunnel only when `tunnels.dns` is not set), `params_received_at`, `params_confirmed_at` (the last delivery, including identical ones), `params_from`, `last_rejected_at`, `last_rejected_error` (the full text; multiple validation errors are separated by line breaks, by parameter name), `state_dir`, `persisted`, `persist_error`, `awaiting_registration_until` (since 1.9.0; while the controller says the cluster awaits its registration at the agent: no waiting notification until then). `state_text`, the upstream's `problem` and the waiting notification contain only the first rejection error and "… and N more". The texts `state_text`, `last_rejected_error` and `persist_error` come with `*_code` and `*_params` next to them (see [The GET /status contract](#the-get-status-contract-schema_version-3)) |

Instance metrics: `watari_managed_params_total{upstream,result=applied|unchanged|rejected|stale}`,
`watari_managed_waiting{upstream}` (1 — waiting for parameters). Notification:
an upstream waiting for parameters longer than `managed.alert_after` — ⚠️
"upstream vpn-1 on a managed key has not received parameters from the
controller: watari-1 — since …" (with sound, one per wait; through the
instance's healthy tunnels). There are no messages about moving to a managed
key or about key replacement (noise).

### Moving an upstream to a managed key

The order, using `vpn-1` as an example (the other upstreams are not affected):

0. A watari version with managed connections has been released (a tag, see
   [Rollout](#rollout)): the instances and the controller must run it before
   the steps below.
1. On the server — the bannin agent (bannin README, `bannin/README.md`, "Installation"), port 7443
   open to the node addresses; its `clients` contains
   `spiffe://example/cluster-a/watari-controller` with `clusters: [cluster-a]`.
2. In the cluster — a Secret with the controller's client certificate (from a
   CA or `watari controller keygen`) mounted into the controller pod; in the
   controller config — the `accounts` block with server `vpn-1`
   (`deploy/k8s/controller.yaml`). Check:
   `upstreams[vpn-1].agent.reachable: true`, 0 slots, `issues[]` without
   `agent_unreachable`. The instances' tunnels are still on files.
3. For the instances — a state volume (an in-memory `emptyDir`,
   `deploy/k8s/statefulset.yaml`) and `managed.state_dir` in the ConfigMap.
   This changes the pod template — the instances restart one by one (an
   ordinary rolling update, PDB).
4. In the watari ConfigMap for `vpn-1`: `key_source: managed` and
   `server_public_key` (the server key from the agent's `GET /v1/server` or
   `[Peer] PublicKey` of the previous `watari-N.vpn-1.conf` file). Applied on
   the fly, **without interruption**: each instance creates a key, the previous
   tunnel on the file keeps working until the parameters arrive; after the
   controller's first reconciliation the instances rebuild the tunnel on the
   new key one after another (each instance — only this upstream).
5. Check: the controller's `GET /status` — `tunnels[].account` of all instances
   for `vpn-1` has `state: active`, `upstreams[vpn-1].state: healthy`, the agent
   has as many slots as there are instances (`bannin list` on the server; in the
   Amnezia app — entries "watari · cluster-a · watari-N"); `issues[]` without
   `account_*`.
6. The instances' previous accounts ("Team: watari-N") are foreign to the
   agent — it does not touch them. When all instances have worked on managed
   keys for a day, they are deleted as usual (with the app or a script), and
   the `watari-N.vpn-1.conf` keys are removed from the `watari-tunnels`
   Secret. Until then they are a ready rollback.

**Rollback to a file** (while the previous accounts and files have not been
deleted): remove `key_source: managed` from `vpn-1` in the ConfigMap — the
instances restart the tunnel on the key file at once (one at a time). The
controller will see the slots of the managed keys as unused ("the instance does
not use a managed key") and delete them after `orphan_after`; or the agent's
lease removes them. The `accounts` block and the agent can stay. If the files
are already deleted, a rollback means issuing the accounts by hand again.

## Connecting to a server by name

The tunnel's server address is a **name** (`vpn-2.example.net:33355`), not
only an IP. It is set in one of two ways:

- `Endpoint` in the key file — as before; it can be an address or a name;
- `upstreams[].endpoint` in the service config — **overrides** the key file's
  `Endpoint`. The server address is described once per upstream rather than in
  nine key files, and changing it does not require reissuing keys. Forms:
  `name:port`, `address:port`, `[v6]:port`, or only a name/address — then the
  port comes from the key file. A trailing dot in the name is allowed; the
  service queries the name as absolute anyway (without trying the search
  domains from the pod's resolv.conf).

The amneziawg-go library accepts only `address:port` in UAPI, so the service
resolves the name itself — with **the system's ordinary resolver** (in a pod —
the cluster DNS), not through the tunnel.

Lifecycle:

| When | What happens |
|---|---|
| tunnel bring-up | the name is resolved; if it does not resolve, the last known address of **the same** server is used; if there is none, the tunnel does not come up: `state: unavailable`, `problem: "server address unknown: name … does not exist"`, retries with a backoff of 5 s … 1 min |
| every `tunnels.endpoint_resolve_interval` (5 min) | the name is resolved again; `0s` — no periodic resolution |
| the tunnel became unhealthy | an extra resolution, then every 30 s while unhealthy |
| `upstreams[].endpoint` changed (or was removed) | an extra resolution of the new name, the peer address changes on the fly |
| the address changed | the peer address is changed through UAPI `endpoint=` for the existing peer — **without recreating the tunnel** (keys, session and connections stay); a log entry, an extra probe and exit detection, a notification ℹ️ |
| the name temporarily does not resolve | the tunnel works with the last known address; the error goes to `/status` (`server.resolve_error`, `last_error_kind: resolve`), the metric `watari_upstream_endpoint_resolve_error`, and at the controller — the `resolve_error` discrepancy; retries every 30 s |
| the key file changed | the tunnel is brought up again (as before), the name is resolved again |

Multiple addresses for a name: IPv4 first, then IPv6, ascending within a family
(the resolver's answer order is not stable). The current address is kept as
long as it is in the answer (DNS round robin does not cause jumps); if it
disappears, the first one is taken. While the tunnel is unhealthy **and the
handshake is stale** (older than 3 min or there was none), every repeated
resolution (every 30 s) takes **the next address in turn** — this is iterating,
not a change of the server address: it goes to the log (`reason: failover`),
without a notification. A fresh handshake means the server answers at the
current address (the fault is elsewhere — for example, probes fail), and the
address does not change. Addresses of a family the pod does not have (no IPv6
route — do not use AAAA) are skipped in selection if there are others; they
are still visible in `server.addresses`.

An address in `Endpoint` (the previous form of key files) works as before and
does not touch DNS. The state is in the instance's `/status`,
`upstreams[].server` (see the table below).

## Exit detection

Each tunnel determines by itself **where it actually exits to the internet**:
a GET request through the tunnel to a service that answers "where did the
request come from" — along the same path as client traffic (far-side DNS,
internal networks denied, TLS with verification). The `exit_detection` block is
optional; by default it is enabled, `https://www.cloudflare.com/cdn-cgi/trace`,
every 5 min.

- Formats: `cloudflare-trace` (lines `ip=`, `loc=` — country, `colo=` —
  Cloudflare node, an airport code); `plain-ip` (the body is only the address,
  for example `https://api.ipify.org`); `json` (an object; the names of
  top-level fields are `json_fields.ip`, `.country`, `.colo`). The country is a
  two-letter code as the service returns it (Cloudflare may return `XX` —
  unknown and `T1` — Tor).
- When: every `interval`; extra runs after a tunnel recovers (the first
  detection — right after the first successful probe) and after the server
  address changes; extra runs at most once every 5 s. Only on a healthy tunnel.
- If the service is unreachable or the answer cannot be parsed, the last known
  values stay with their age (`exit.age_seconds`), the error goes to
  `exit.error`; older than two intervals — `exit.stale: true`. **It does not
  affect the tunnel's health.**
- The exit address changed — `exit.previous_ip`, `exit.changed_at`, a log
  entry, a notification ℹ️. The country does not match `upstreams[].country` —
  `exit.country_mismatch: true` and a warning in the log.
- Query parameters in `url` (for example, a service token) do not get into
  `/status` or the log — the address is shown without them.

## Server description

What cannot be measured is set on the upstream in the **service** config (one
place for the whole egress): `title` (the server name for people), `hosting`
(the hosting provider), `city`, `country` — the expected country, a
two-letter ISO 3166-1 code (`SE`, `NL`, `FR`), compared with the actual one.
The instance returns them in `/status`; the controller takes them **from the
instances' answers**, and the exit address and country from exit detection.
The controller config has no server description (the previous override fields
were removed, see [Controller configuration](#controller-configuration)).

## Tunnel selection and failover

- `round_robin` — round robin among healthy tunnels; `least_latency` — the
  healthy one with the lowest smoothed (EWMA) probe latency.
- If connecting through the selected tunnel failed (far-side DNS, TCP, the
  `connect_timeout` deadline) — **one** attempt through another healthy one,
  then the answer to the client. A failure also requests an extra probe of the
  tunnel.
- **A destination failure is not a tunnel failure.** If the destination
  answered with RST (connection refused — the answer came through the tunnel,
  so the tunnel is alive) or the name does not exist (the far-side DNS
  answered), such a failure is not retried through another tunnel, does not
  request an unscheduled probe, is not written to the upstream's `last_error`
  and is not counted in `connections_failed` /
  `watari_upstream_connection_failures_total`. It is counted separately:
  `destination_refused`, `destination_not_found` in `/status`,
  `watari_upstream_destination_failures_total{reason=refused|not_found}`.
  A denied destination (403) and an invalid address (400) are not retried
  either. The boundary case: if the VPN server itself answers everything with
  RST (REJECT in its firewall), the client gets a failure without a retry
  through another tunnel, but the probe still takes this tunnel out of the
  selection.
- Health is decided **only by the active probe**: through each tunnel — a real
  HTTPS request to `health.targets` along the same path as client traffic
  (far-side DNS, internal networks denied, TLS with certificate verification).
  Healthy if at least one address answered (with an expected code). The age of
  the last handshake is an informational field in `/status`, metrics and the
  log ([Traffic of an unhealthy tunnel](#traffic-of-an-unhealthy-tunnel)) and
  does not affect the decision.
- Hysteresis: `fall` failures in a row — "unhealthy", `rise` successes —
  "healthy". The first probe of a new tunnel sets the state at once (readiness
  does not wait `rise` intervals). A healthy tunnel that failed a probe is
  checked again after 1 s rather than after `interval` — a failure is confirmed
  within seconds. The worst case of failure detection with the defaults:
  ≈ interval + timeout + 1 s + timeout ≈ 16 s, but during this time client
  connections are saved by a retry through another tunnel.
- An unhealthy tunnel is taken out of the selection and keeps being probed.
- Connections already going through a tunnel that became unhealthy: those with
  **no incoming bytes for longer than `health.timeout`** are closed
  (`health.close_stalled: true`, the default) — the client sees the break at
  once and reconnects through a healthy tunnel instead of hanging until
  `proxy.idle_timeout` (10 min). Connections with data flowing are not
  touched: a tunnel may be "unhealthy" by probes while a particular connection
  is alive. The check runs on the transition to "unhealthy" and on every
  following failed probe. Counter: `stalled_connections_closed`,
  `watari_upstream_stalled_connections_closed_total`.
  `close_stalled: false` — the previous behaviour (wait for `idle_timeout`).
- When a tunnel is closed (key change, DNS/MTU, upstream removal), its client
  connections are closed first, then, after quiet, the tunnel itself.

## Proxy

- **HTTP**: `CONNECT host:port` (the port from `connect_ports`) and ordinary
  requests with an absolute URI `http://…` (to any port). Hop-by-hop headers
  (`Proxy-Authorization`, `Proxy-Connection`…) are not forwarded, `Via` and
  `X-Forwarded-For` are not added (like tinyproxy with `DisableViaHeader Yes`).
- **SOCKS5**: CONNECT only, no authentication, IPv4/IPv6/name addresses (a name
  goes into the tunnel as is). Our own implementation (~200 lines): only the
  CONNECT command is needed, while ready-made servers (armon/go-socks5 and
  forks) resolve names locally by default, pull in BIND/UDP and are not
  maintained.
- Codes: 403 — the client is not in `allowed_clients`, the port is not allowed,
  the destination is in an internal network; 503 — no healthy tunnels or
  `max_connections` exceeded; 504 — the destination did not answer within
  `connect_timeout`; 502 — other failures; 400 — not a proxy request or an IPv6
  address with a zone. SOCKS5: 0x02 (denied), 0x04 (no such name), 0x05
  (refused), 0x06 (timeout), 0x07 (not CONNECT), 0x08 (address type, address
  with a zone), 0x01 (other, no tunnels).
- A temporary error accepting a connection (EMFILE, ENFILE, ECONNABORTED…)
  does not stop the proxy: accepting is retried with a backoff of 5 ms … 1 s
  (HTTP — by `net/http`, SOCKS5 — the same way), counter
  `watari_proxy_accept_errors_total{proxy}`. A listener that stopped other than
  by shutdown is a failure: an error in the log, `/readyz` — 503 with the
  reason, the instance leaves the Service.
- Shutdown (SIGTERM): `/readyz` — 503, the listeners are closed, current
  connections and requests run until `shutdown.timeout`, the rest are closed
  forcibly. A CONNECT or SOCKS5 tunnel that waits for its client's next
  request is closed at once rather than at the deadline (since 1.9.1;
  HTTP/2 inside TLS since 1.10.0): a client that keeps its tunnel (an HTTP
  connection pool) drops the closed connection and sends its next request
  through another instance, instead of losing a request cut in the middle
  at the deadline. A tunnel with a request waiting for its response — a
  long poll too — or that has carried nothing yet runs on. A client that
  always has a request in flight (its answers are slower than the pace of
  its requests, or it polls one long poll after another) never leaves its
  tunnel waiting; on such a tunnel the instance holds the client's next
  request once a whole response has come (since 1.10.0, TLS 1.3): it
  closes the tunnel instead of passing the request on, as soon as the
  server has been quiet for 0.3 s, and the client sends the request again
  on a new connection (see below). It does so only on a connection that has
  shown at least three requests answered after their requests, the last
  one 0.3 s or more after its request (a whole answer, not an interim
  `100 Continue`; measured from the request's first record, not from the
  acknowledgements the client sends while it waits), with no request
  multiplexed. Only a record that can begin a new request is held: the
  client's first after the response — not when
  something it sent after the response has gone through already (the
  HEADERS of a request of an acknowledgement's size, then its DATA); not a
  record of the size of HTTP/2 control frames after 4 KiB or more of the
  server's data (a WINDOW_UPDATE or a PING while a large answer streams,
  which the server may be waiting for); and an answer whose first record is
  32 bytes or less (an interim `100 Continue` that came 0.3 s late because
  of the round trip, before the request body) counts as whole only once
  more of it comes. When in doubt the request goes through, and the tunnel
  waits for the next response or the deadline. A request held while the
  server still sends a response (the answer was not whole) is passed on — not for records that can be control
  frames only, such as the PING of a server that pings a quiet connection
  (long-poll servers do, and Go's HTTP/2 server with `SendPingTimeout`). The
  instance cannot read inside TLS; it tells the two apart this way:
  - **TLS 1.3** (since 1.10.0), by the encrypted records, whose sizes stay
    visible. A record from the server is a response unless it can be
    HTTP/2 flow-control frames only: WINDOW_UPDATE frames (and a PING or
    SETTINGS acknowledgement), two for every 4 KiB of the client's request
    body records the server's earlier records have not yet acknowledged,
    and 64 more when the client has sent a record larger than control
    frames since the server's last response — only within 1 s of the
    client's last such record (a server sends no WINDOW_UPDATE for a
    request without a body, so an answer of a few bytes to a GET or a POST
    is not taken for control frames). A record
    from the client is a
    request, unless it is an acknowledgement this very connection has
    shown: a small record (an HTTP/2 PING or WINDOW_UPDATE
    acknowledgement) sent right after the server's bytes, that the server
    did not answer and the client did not follow at once — seen twice
    since the client last followed one of that size at once (the HEADERS
    of a POST before its DATA, or an acknowledgement right before the next
    request: the record after it is a request then), and never answered by
    the server (an answer to an acknowledgement sent together with a
    request the instance took for one counts against the request). The
    tunnel waits for the next request when its last
    response came after its last request, no record is half-way and it has
    been quiet for 0.3 s. A client that has sent a request while another
    one on the same connection had no answer at all (HTTP/2 multiplexing)
    keeps its tunnel until the deadline. A pause within a request body
    that the server's flow control or a slow path made (the client's record
    comes after the server's bytes, or right after the instance finished
    passing the previous ones on) is not a new request (otherwise a POST of
    256 KiB through a slow path would be taken for multiplexing, and its
    tunnel left to the deadline).
  - **Anything else** (TLS 1.2, a protocol other than TLS): its last bytes
    went to the client and it has been quiet for 0.3 s.

  Once the instance has decided to close such a tunnel it relays nothing
  more on it: a request the client sends from then on never reaches the
  destination, and fails on the client's side before any response byte
  (clients should retry it; see "What a restart of an instance does to
  connections" in `docs/operator.md`). A request already in flight can
  still be cut early in three HTTP/2 cases the records cannot show:
  requests multiplexed on one connection that were sent together, or while
  another response was arriving, when one response ends while another
  request waits; a request as small as an acknowledgement the connection
  has sent, sent within 50 ms of a response; and a streaming upload to a
  server that answers before it has read the body, when the client pauses
  its body for more than 50 ms after that answer (the acknowledgements of
  the body sent before the pause may then be taken for a response). The
  shutdown log line `shutdown:
  tunnels idle after a response closed` counts the tunnels closed this way
  (`tunnels`), of them at a held request (`at_next_request`).

  **Long polling.** A long poll in flight when the instance gets SIGTERM
  is not closed early: it finishes if the server answers it before
  `shutdown.timeout`, and is cut at the deadline otherwise, after it has
  reached the server (the client sees the connection reset and polls
  again on a new connection). The next poll the client sends on that
  tunnel is held and the tunnel closed (above): the poll never reaches the
  server, and the client sends it again on a new connection — curl, Go
  `net/http` (a GET), browsers and urllib3 do it themselves; a client that
  does not send a POST again (Go `net/http`, aiohttp and so aiogram, httpx)
  reports an error before any response byte. That one failed poll per kept
  tunnel and stop does not depend on the length of the poll or on
  `shutdown.timeout` (#117: aiogram's 10 s `getUpdates` under 25 s logged
  `ServerDisconnectedError`): a client that sends its next poll as soon as
  the answer comes leaves no gap, and inside TLS only that next request
  shows the answer was whole. So that no poll is cut in flight, size
  `shutdown.timeout` (through the Egress's
  `spec.copies.terminationGracePeriodSeconds`: that minus 10 s,
  `docs/operator.md`) above the longest time the server holds a poll, with
  a few seconds to spare, or keep the hold below it; HTTP/1.1 and HTTP/2
  alike. The service waits for **all** handlers — those still connecting to
  the destination through a tunnel, ordinary HTTP requests and upgrades. Then
  the tunnel probes stop, and **the tunnels themselves are not closed**: there
  are no client connections left, and exiting the process closes the devices
  (closing a device at the last moment gives nothing and only added risk).

## Connection statistics per server

When a request through the proxy goes wrong *behind* the proxy (the
destination resets the connection, closes it before answering, answers after
many seconds), the tunnel stays healthy and the instance logs the connection
as established (`result: ok`): nothing in the verdict changes. The connection
statistics answer the question these cases leave open — **is it us, the VPN
server, or the far side** — with counters and fixed-bucket histograms only:
no per-connection history is kept anywhere.

**What the instance measures**, per upstream (server):

- connections established through the tunnel (`established`, the same number
  as `connections_total`) and the time to establish one: far-side name
  resolution and the TCP handshake with the destination through the tunnel
  (`connect_seconds`; successful connections);
- the time to the first byte from the destination: from the client's first
  bytes, or from the connection when the destination speaks first
  (`first_byte_seconds`);
- for plain HTTP requests (not CONNECT), the time from the request written to
  the first byte of the response (`response_header_seconds`);
- established connections that ended abnormally, by cause (`abnormal`):

| Cause | What it means |
|---|---|
| `reset` | the destination side reset the connection (RST; a write into a connection it had closed) |
| `timeout` | the TCP stack gave up (retransmission or keepalive), not the proxy's idle timeout |
| `no_data` | the connection ended without a single byte from the destination although the client had sent data: EOF before any payload (a TLS handshake the destination cut), a client that gave up waiting, the idle timeout before an answer |
| `idle_timeout` | closed by `proxy.idle_timeout` after data had come from the destination |

  Only what can be known is counted: the end of a stream that carried data
  both ways (an EOF in mid-stream) cannot be told from a normal close and is
  not counted. Connections the instance closes itself (a tunnel being closed
  or replaced, stalled connections of an unhealthy tunnel) are not counted
  here either. One connection has at most one cause, in the order of the
  table.

The buckets are fixed: 0.1, 0.25, 0.5, 1, 2, 4, 8, 16, 30 s and above. The
cost is a few atomic operations per read and write of a connection and about
40 counters per upstream; nothing is allocated per connection.

The instance's `/status` has them in `upstreams[].conn_stats` (counters since
the instance started):

```json
"conn_stats": {
  "established": 1834,
  "abnormal": {"reset": 1, "timeout": 0, "no_data": 3, "idle_timeout": 12},
  "connect_seconds": {"buckets": [0.1, 0.25, 0.5, 1, 2, 4, 8, 16, 30],
                      "counts": [1520, 280, 30, 4, 0, 0, 0, 0, 0, 0], "count": 1834, "sum_seconds": 171.2},
  "first_byte_seconds": {"…": "the same shape"},
  "response_header_seconds": {"…": "the same shape"}
}
```

`counts` are per bucket, not cumulative; the last one (one more than
`buckets`) counts those above the last bound. Metrics:
`watari_upstream_connections_abnormal_total{upstream,cause}`,
`watari_upstream_connect_duration_seconds{upstream}`,
`watari_upstream_first_byte_seconds{upstream}`,
`watari_upstream_response_header_seconds{upstream}` (histograms; established
connections are `watari_upstream_connections_total`). The per-connection log
line gets `connect_ms` and `first_byte_ms` (CONNECT and SOCKS5),
`response_header_ms` (plain HTTP) and `end` (the cause, only for an abnormal
end); `duration_ms`, `bytes_up` and `bytes_down` stay as they were.

**What the controller makes of them.** It subtracts consecutive answers of
each instance into one-minute slots (an hour per instance × server, two hours
per server); an instance that restarted contributes what it counted since the
restart, and one seen for the first time that started before the controller
is a baseline, not a burst. In its `/status`:

- `upstreams[].conn_stats` — the server over its instances: `total` (the sum
  of the instances' counters since they started), `last_5m`, `last_60m`
  (windows, with `since`: the start of the window's data, later than the
  window's start after a controller restart), `instances` (whose numbers are
  included), `instances_without_data` (reachable instances older than 1.9.0
  that do not report them), `stands_out` (below);
- `tunnels[].conn_stats` — the same for one instance × server (without the
  instance lists);
- `matrix[instance][upstream].conn` — the last hour in brief: `established`,
  `abnormal`, `slow_first_byte`, `first_byte_p95_seconds`.

Each counter block has `established`, `abnormal`, `abnormal_by_cause`,
`abnormal_ratio`, `slow_first_byte` (first byte later than 8 s),
`slow_ratio` (of the connections that got a first byte),
`connect_p50_seconds`, `connect_p95_seconds`, `first_byte_p50_seconds`,
`first_byte_p95_seconds`, `response_header_p95_seconds`, `response_headers`,
`slow_response_headers`. The estimates come from the buckets (linear within a
bucket; 30 means "30 s or more"); ratios and estimates are `null` without
observations. **No data is `null`, never zeros**: an instance of 1.8.0 has
`conn_stats: null` in its tunnels and is listed in `instances_without_data`;
a server none of whose instances report them has `conn_stats: null`.

Controller metrics (counters since the controller first saw the pair, so
they only grow whatever the instances' restarts; a pair not seen for an hour
disappears): `watari_controller_tunnel_connections_established_total{instance,upstream}`,
`watari_controller_tunnel_connections_abnormal_total{instance,upstream,cause}`,
`watari_controller_tunnel_connect_duration_seconds{instance,upstream}`,
`watari_controller_tunnel_first_byte_seconds{instance,upstream}`,
`watari_controller_tunnel_response_header_seconds{instance,upstream}`
(histograms; each also with `watari_instance`, see the controller's
`GET /metrics`), `watari_controller_upstream_stands_out{upstream,kind}` (1/0).

**The note `server_stands_out`** (severity `note`: it never changes the
verdict, the alert or the rollout). Over the last hour a server stands out

- by abnormal ends (`kind: abnormal`) — at least 2% of its established
  connections ended abnormally, at least 5 of them, and at least 3 times the
  baseline;
- by slowness (`kind: slow`) — the 95th percentile of its time to the first
  byte is at least 2 s and at least 3 times the baseline (with at least 50
  first bytes),

when it had at least 50 connections in the hour. The baseline is the median
of the other servers with at least 50 connections (`basis: others`); with no
such other server, the server's own previous hour with at least 50
connections (`basis: previous_hour`); otherwise nothing is said. The text
names the server, its value and the baseline; `upstreams[].conn_stats.stands_out`
has `kind`, `basis`, `value`, `baseline`, `text`.

**How to read them: is it us, the VPN server, or the far side.**

- One server stands out and the others do not: the path through that VPN
  server (the server itself, its provider, its exit's reputation with the
  destinations). Compare the same server across instances in the matrix: the
  same picture on every instance points at the server; one instance only
  points at that instance (its node, its tunnel).
- All servers show the same causes at the same rate: the destinations or the
  clients, not the tunnels. `no_data` with slow first bytes on every server is
  usually a destination that is slow or refuses the exit addresses;
  `idle_timeout` on every server is usually long-lived client connections.
- `connect_seconds` slow but `first_byte_seconds` normal: the tunnel or the
  far-side DNS (the connection is set up through the tunnel); the reverse —
  the destination is slow to answer.
- A single `reset` or `no_data` in hours on a busy server is noise; the log
  line of that connection (`end`, `first_byte_ms`, `upstream`, `dest`) tells
  which destination it was.

## Service port

| Path | What |
|---|---|
| `/healthz` | the process is alive (200) |
| `/readyz` | 200 — at least one healthy tunnel; 503 — none, shutting down, or a proxy listener stopped. With `?stopping=ready` (since 1.9.1; the readiness probe the operator renders) it is 200 while shutting down: a pod being deleted is out of the Service anyway, and its drain is no failed probe (a Warning event) every period. Does not depend on Redis |
| `/status` | JSON: instance, readiness, policy, for each upstream — `state` (unavailable/unknown/healthy/unhealthy), `problem`, `last_error`, `probe_latency_ms`, `handshake_age_seconds`, tunnel and payload bytes, connections (active, total, failed), probes, server and exit; the last reload; notifications (configured and active store, queue); node. No secrets (below). Texts in the language of `?lang=` / `Accept-Language`, otherwise the instance language |
| `/metrics` | metrics in Prometheus format; also served on the metrics port (below) |
| `PUT /v1/tunnels/{upstream}` | parameters of a managed upstream from the controller (see [Managed connections](#managed-connections)) |
| `PUT /v1/tunnels/{upstream}/awaiting` | the controller's word that the cluster awaits its registration at the agent: no waiting notification meanwhile (since 1.9.0) |

**Metrics port** (`listen.metrics`, off by default). The service port has no
authentication and accepts tunnel parameters, so in a cluster it is open
only to the controller. `listen.metrics` starts a second HTTP server that
answers `GET /metrics` with the same metrics and nothing else (any other
path is 404, any other method 405): it can be opened to Prometheus without
opening the service port. The address must differ from the other `listen.*`
addresses; a change takes effect after a restart. With the operator:
`spec.metrics.enabled` (`docs/operator.md`, "Metrics"); the controller has
the same in `metrics_listen`.

### Instance `/status`

Fields are only added; times are UTC (RFC 3339). Human-readable texts
(`problem`, `last_error`, `server.resolve_error`, `exit.error`, the texts in
`managed`, `reload.last_error`) are rendered in the request language: the
`?lang=en|ru` parameter, then the `Accept-Language` header, then the instance
language (`language`); the response carries `Content-Language` and
`Vary: Accept-Language`. Machine values (`state`, `last_error_kind`, codes)
do not depend on the language. An example (a local run, an upstream with the
name `localhost` in `Endpoint` and an unreachable server; the `config_file`
path replaced by the path in the pod; one upstream of three shown):

```json
{
  "instance": "watari-0",
  "version": "3d1afb8",
  "ready": false,
  "stopping": false,
  "policy": "round_robin",
  "healthy_upstreams": 0,
  "active_connections": 0,
  "started_at": "2026-12-09T15:11:03.714809Z",
  "reload": {
    "last_at": "2026-12-09T15:11:33.740308Z",
    "ok": true,
    "sources": {
      "config": {"last_at": "2026-12-09T15:11:33.740308Z", "ok": true},
      "tunnel": {"ok": true}
    }
  },
  "notify": {
    "enabled": false,
    "store": "memory",
    "active_store": "memory",
    "queued_in_memory": 0
  },
  "upstreams": [
    {
      "name": "vpn-1",
      "config_file": "/etc/watari/tunnels/watari-0.vpn-1.conf",
      "state": "unhealthy",
      "healthy": false,
      "since": "2026-12-09T15:11:13.742486Z",
      "last_error": "probe: https://www.gstatic.com/generate_204: context deadline exceeded\nhttps://www.cloudflare.com/cdn-cgi/trace: context deadline exceeded",
      "last_error_at": "2026-12-09T15:11:48.758669Z",
      "last_probe_at": "2026-12-09T15:11:48.758669Z",
      "tunnel_rx_bytes": 0,
      "tunnel_tx_bytes": 3515,
      "bytes_in": 0,
      "bytes_out": 0,
      "connections_active": 0,
      "connections_total": 0,
      "connections_failed": 0,
      "probes_ok": 0,
      "probes_failed": 4,
      "last_error_kind": "probe",
      "last_probe_fail_at": "2026-12-09T15:11:48.758669Z",
      "title": "VPN-01",
      "hosting": "HostCo",
      "city": "Amsterdam",
      "expected_country": "NL",
      "server": {
        "host": "localhost",
        "port": 40001,
        "source": "key_file",
        "is_name": true,
        "address": "127.0.0.1:40001",
        "addresses": ["127.0.0.1", "::1"],
        "resolved_at": "2026-12-09T15:11:43.75265Z",
        "last_resolve_attempt_at": "2026-12-09T15:11:43.75265Z",
        "previous_address": "[::1]:40001",
        "changed_at": "2026-12-09T15:11:43.75265Z",
        "changes": 2,
        "resolves_ok": 3,
        "resolves_failed": 0
      },
      "exit": {
        "stale": false,
        "country_mismatch": false,
        "detections_ok": 0,
        "detections_failed": 0
      }
    }
  ],
  "node": "node-0",
  "generated_at": "2026-12-09T15:12:06.20302Z",
  "uptime_seconds": 62.5,
  "exit_detection": {
    "enabled": true,
    "url": "https://www.cloudflare.com/cdn-cgi/trace",
    "format": "cloudflare-trace",
    "interval_seconds": 300
  }
}
```

The fields of the previous version are unchanged (`instance`, `version`,
`ready`, `stopping`, `policy`, `healthy_upstreams`, `active_connections`,
`started_at`, `reload`, `notify`, `upstreams[]` with `name`, `config_file`,
`state`, `healthy`, `since`, `problem`, `last_error`, `last_error_at`,
`probe_latency_ms`, `last_probe_at`, `last_handshake_at`,
`handshake_age_seconds`, `tunnel_rx_bytes`, `tunnel_tx_bytes`, `bytes_in`,
`bytes_out`, `connections_*`, `probes_*`). Added:

| Field | Type | What |
|---|---|---|
| `node` | string | the cluster node (`$WATARI_NODE`, in the manifest — downward API `spec.nodeName`); `""` — not set |
| `generated_at` | time | when the answer was built |
| `uptime_seconds` | number, s | since the process started |
| `exit_detection` | object | `enabled`, `url` (without query parameters), `format`, `interval_seconds` |
| `upstreams[].last_error_kind` | string | the kind of `last_error`: `probe` (probe), `connect` (client connection), `resolve` (server name), `config` (key file, server address not applied), `start` (the tunnel did not come up) |
| `upstreams[].probe_last_latency_ms` | number, ms | latency of the last successful probe (`probe_latency_ms` is smoothed, EWMA) |
| `upstreams[].last_probe_ok_at`, `last_probe_fail_at` | time | the last successful / failed probe |
| `upstreams[].title`, `hosting`, `city`, `expected_country` | string | server description from the service config (`country` → `expected_country`, upper case) |
| `upstreams[].server` | object / null | the tunnel's server; `null` — the key file was not accepted |
| `server.host`, `port` | string, number | name or address and port, as configured |
| `server.source` | string | `config` (`upstreams[].endpoint`) or `key_file` |
| `server.is_name` | bool | `host` is a name (resolved by the service) |
| `server.address` | string | `address:port` the tunnel works with (or will come up with); absent — the address is unknown |
| `server.addresses` | [string] | all addresses of the last successful resolution, in selection order |
| `server.resolved_at`, `last_resolve_attempt_at` | time | the last successful resolution / the last attempt |
| `server.resolve_error`, `resolve_error_at` | string, time | the error of the last attempt (no field — it succeeded) |
| `server.previous_address`, `changed_at`, `changes` | string, time, number | the address before the last change, when it changed, changes since start |
| `server.resolves_ok`, `resolves_failed` | number | resolutions since start by outcome |
| `reload.sources` | object | reload breakdown by source: `config`, `tunnel` — each with `ok`, `last_at`, `last_error`. `reload.ok` — both are ok, `reload.last_error` — errors of failing sources prefixed with `config:` / `tunnel:` |
| `upstreams[].tunnel_starts_ok`, `tunnel_starts_failed`, `key_checks_failed` | number | tunnel bring-ups by outcome; `key_checks_failed` — a new key rejected by the check without bring-up (the previous one is working) |
| `upstreams[].stalled_connections_closed` | number | connections of an unhealthy tunnel closed after no incoming data for longer than `health.timeout` |
| `upstreams[].conn_stats` | object | connection statistics since start (1.9.0): `established`, `abnormal` by cause, histograms `connect_seconds`, `first_byte_seconds`, `response_header_seconds` (see [Connection statistics per server](#connection-statistics-per-server)) |
| `upstreams[].destination_refused`, `destination_not_found` | number | destination failures while the tunnel is alive (RST, no such name); not included in `connections_failed` |
| `upstreams[].exit` | object | the exit: `ip`, `country`, `colo`, `detected_at`, `age_seconds`, `stale`, `country_mismatch`, `error`, `error_at`, `previous_ip`, `changed_at`, `detections_ok`, `detections_failed` (meaning — see [Exit detection](#exit-detection)) |
| `X_code`, `X_params` next to a text `X` | string, object | for the texts `upstreams[].problem`, `upstreams[].last_error`, `server.resolve_error`, `exit.error`, `managed.state_text`, `managed.last_rejected_error`, `managed.persist_error`, `reload.last_error`, `reload.sources.*.last_error`: the message key and its parameters (omitted when empty). They are emitted next to the text so that the controller renders the text in its own reader's language instead of relaying the instance's language; a reader that does not know the code (or an older reader that ignores these fields) shows the text as received. Low-level errors (network, file system) have no code |

There are no secrets in the answer: keys from the file are not exposed (nor
the server's public key; for a managed upstream — only the instance's own
public key), nor the bot token and the Redis password, nor client addresses,
nor the query parameters of the exit detection address. The `config_file` path
stays (a previous field); the controller does not pass it on.

Metrics:

- upstreams: `watari_upstream_healthy`, `watari_upstream_up`, `watari_upstream_state{state}`,
  `watari_upstream_probe_latency_seconds`, `watari_upstream_handshake_age_seconds`,
  `watari_upstream_tunnel_{rx,tx}_bytes_total`, `watari_upstream_bytes_total{direction}`,
  `watari_upstream_connections_active`, `watari_upstream_connections_total`,
  `watari_upstream_connection_failures_total` (only those caused by the tunnel),
  `watari_upstream_destination_failures_total{reason=refused|not_found}`, `watari_upstream_probes_total{result}`,
  `watari_upstream_tunnel_starts_total{result=ok|error|check_error}`,
  `watari_upstream_stalled_connections_closed_total`,
  `watari_upstream_connections_abnormal_total{cause}`, `watari_upstream_connect_duration_seconds`,
  `watari_upstream_first_byte_seconds`, `watari_upstream_response_header_seconds` (histograms, see
  [Connection statistics per server](#connection-statistics-per-server)),
  `watari_upstreams_healthy`, `watari_dial_retries_total`;
- server and exit: `watari_upstream_endpoint_resolves_total{result=ok|error}`,
  `watari_upstream_endpoint_resolve_error` (1 — the last resolution failed),
  `watari_upstream_endpoint_changes_total`, `watari_upstream_exit_detections_total{result}`,
  `watari_upstream_exit_age_seconds`, `watari_upstream_exit_info{exit_ip,country}` (always 1),
  `watari_upstream_exit_country_mismatch`;
- proxy: `watari_proxy_connections_total{proxy,result}`, `watari_proxy_active_connections{proxy}`,
  `watari_proxy_connect_duration_seconds{proxy}`, `watari_proxy_bytes_total{proxy,direction}`,
  `watari_proxy_accept_errors_total{proxy}`;
- reload: `watari_config_reloads_total{source,result}`, `watari_config_last_reload_success`
  (both sources are ok), `watari_config_reload_source_success{source=config|tunnel}`,
  `watari_config_last_reload_timestamp_seconds`;
- notifications: `watari_notify_messages_total{result=sent|failed|dropped}`, `watari_notify_queue_length`,
  `watari_notify_events_total{result}`, `watari_notify_store_active{store}`,
  `watari_notify_foreign_leases_total`;
- `watari_build_info{version,instance}`, `watari_instance_node_info{instance,node}`, Go and process metrics.

## Logging

JSON (slog) to stdout, always in English (`msg` is a stable string; details are
in fields), whatever `language` is set. No keys (the AmneziaWG config is
printed only as a summary, the UAPI answer with a key is parsed down to
numbers), no bot token, no request content. Each connection is **one info
line on completion**: client, destination (only `host:port` — the path and
parameters may contain tokens, for example of the Telegram Bot API), upstream,
duration, bytes. This is the same as tinyproxy wrote with `LogLevel Info`; the
volume is hundreds of lines per minute; without this line one cannot answer
"which upstream did the request go through and why did it fail". Failures and
errors are warn; details of retries and failed probes are debug. Quieter —
`log_level: warn`.

### Traffic of an unhealthy tunnel

The warnings `tunnel unhealthy, removed from selection`, `tunnel unhealthy:
closed connections without incoming data` and `tunnel failed its first probe`,
and `tunnel healthy` on a recovery (info; not for the first healthy probe of
a new tunnel), carry what the tunnel sent and received (since 1.10.2):

| Field | Meaning |
|---|---|
| `last_healthy_probe_age` | how long ago the last probe that found the tunnel healthy ended; `never` — not since the tunnel was started |
| `tx_bytes`, `rx_bytes` | sent and received since then (since the tunnel was started, if `never`); includes the traffic before the outage |
| `failing_for` | how long ago the first failed probe began |
| `failing_tx_bytes`, `failing_rx_bytes` | sent and received since the first failed probe began: the traffic of the outage itself |
| `send_errors` | failed sends in the time of `tx_bytes` |
| `handshake_age` | how long ago the last handshake completed; `never` — none since the tunnel was started |

In `tunnel healthy` the bytes, `failing_for` and `send_errors` are those of
the outage: they end where the first probe of the successful run began, so
the probes that proved the recovery are not in them. The two ages are as of
the line itself.

What the counters count. **Sent**: the UDP payload of every packet the
node's socket accepted, counted after the send: data, keepalives, and
handshake initiations with their AmneziaWG junk packets. So a tunnel without
a session still sends (an initiation about every 5 s while there is
something to send), and a sent byte does not prove that the packet left the
node: a firewall may drop it later. A failed send is not in the bytes, it is
in `send_errors`. **Received**: only packets that passed authentication
(handshake answers, data, keepalives); others are not counted. The counters
start from zero with every new tunnel (a changed key, DNS or MTU).

How to read it:

- `failing_tx_bytes` grows, `failing_rx_bytes` is 0: the instance sent,
  nothing came back — loss on the path, or the server does not answer. A few
  received bytes: partial loss.
- `failing_tx_bytes` is 0 and `send_errors` is 0: the instance sent nothing.
- `failing_tx_bytes` is 0 and `send_errors` is not: the node refused the
  packets; the reason is in the warning `tunnel packets not sent` (`error`).
  It is written at most once a minute per tunnel, the next one with
  `repeated`: how many failed sends were not logged.
- `handshake_age` in `tunnel healthy` of a few seconds: the traffic resumed
  with a new handshake; older than `failing_for`: the same session went on. A
  session in use is renewed about every 2 min; an age over 3 min means there
  is no session.

```json
{"level":"WARN","msg":"tunnel unhealthy, removed from selection","upstream":"vpn-1","error":"…","last_healthy_probe_age":"16.2s","tx_bytes":48210,"rx_bytes":39120,"failing_for":"11.1s","failing_tx_bytes":7344,"failing_rx_bytes":0,"send_errors":0,"handshake_age":"1m35.4s"}
```

## Telegram notifications

The kind of message is visible by the first icon: 🔴 upstream unhealthy, 🟢 upstream recovered, 🚨 the instance has no healthy tunnel at all, ✅ there is a tunnel again, 🟡 instability summary, ⚠️ missed or delayed events, ℹ️ start and informational events (server address change, exit address change).

Enabled by `notify.telegram.enabled`. Messages are written in
`notify.telegram.language` (`en` | `ru`); when it is empty, in the instance
language (`language`, see [Configuration](#configuration)). Events:

- an upstream became unhealthy (after probe hysteresis **and** the `hold`
  time) — with the last probe error, briefly;
- an upstream recovered — with the downtime duration (without sound with
  `silent_recovery`);
- the instance has no healthy tunnel left / has one again;
- an upstream added to the configuration of a running instance is being
  introduced until it has been healthy once: its loss is reported only
  after 3 minutes from when it was added (the start grace, as at the
  controller), then as usual; the upstreams of a starting instance get no
  grace;
- instance start (`notify_start`, off by default);
- ℹ️ a server changed its address (the name started resolving to another
  address or the address was changed in the config; iterating addresses while
  unhealthy is not reported): "ℹ️ cluster-a: server vpn-2 (amnezia-02…)
  changed its address: A → B on watari-0, watari-1." — without sound;
- ℹ️ an upstream started exiting to the internet from another address:
  "ℹ️ cluster-a: upstream vpn-2 now exits to the internet from another
  address: A → B (SE) on watari-0." — without sound.

Informational events follow the same noise rules: at most one message of one
kind per upstream per `min_interval`; changes within the interval arrive as one
summary when it ends ("Address changes in the last 10m: 3, now B"); in Redis —
the same groups per upstream and merging of identical events from different
instances. An instance of an older version that takes such an event from the
shared queue during a rolling update shows it as "cluster-a: endpoint_changed"
(the kind without a text).

The message contains: prefix, instances, upstream, time (UTC), duration,
probe error — without secrets and client addresses. The call is the Bot API
`sendMessage` (`chat_id`, `message_thread_id`, `disable_notification`).

Noise protection: a failure shorter than `hold` is not reported (three such in
a row — as a summary); about the loss of one upstream — at most once per
`min_interval`; when flapping — one summary "upstream is unstable: N losses,
M short failures, now …".

Delivery goes **through a healthy tunnel** (Telegram is not reachable directly
from the cluster), in separate goroutines with bounded timeouts: the proxy is
not affected. A Telegram error is retried with a growing backoff (2 s, 4 s, …
up to a minute, honouring `retry_after`), at most `max_attempts`; 4xx (wrong
chat, token) — no retries. Errors go to the log and metrics. The token is read
from the file on every send; HTTP client errors are stripped of the URL with
the token.

### Queue: memory and redis

- **memory** (default) — a queue in process memory. If there are no healthy
  tunnels, events wait (marked "sent with a delay"); when `size` overflows, the
  old ones are folded into "N events missed". The events of a message being
  sent are not folded (they go out or stay): during a delivery the queue may
  hold them beyond `size`, and it is trimmed once the delivery is settled
  (since 1.10.0). With multiple instances
  **duplicates are unavoidable**: if vpn-2 goes down, three messages arrive, one
  per instance. That is the reason to enable redis.
- **redis** — a queue shared by the instances. An instance without tunnels puts
  the event into Redis, and **any** instance that has a tunnel delivers it.
  Identical events of different instances that arrive within `merge_window`
  become one message: "upstream vpn-2 is unhealthy on watari-0, watari-1,
  watari-2".

Key layout (`P` is `key_prefix`, default `watari:`):

| Key | Type | What |
|---|---|---|
| `P notify:due` | ZSET | group → when it is ready for delivery (Unix ms) |
| `P notify:group:<group>` | LIST | the group's events in order (JSON), TTL 24 h, no longer than `size` |
| `P notify:lease:<group>` | STRING, TTL = `lease` | who took the group into work |
| `P notify:attempts:<group>` | STRING | failed attempts in a row |

A group is `upstream:<upstream>`, `instance` or `start`: everything about one
upstream is delivered **by one instance in order**, so a loss and a recovery are
never swapped. The algorithm:

1. Push: `RPUSH` the event into the group, `ZADD NX` deadline = event time +
   `merge_window` (the window counts from the group's first event) — in one
   transaction.
2. Claim (Lua, atomic): among groups with a deadline ≤ now — the first one on
   which `SET lease NX PX` succeeded; its events are returned, at most `size`
   (an instance with a different `size` may have made the list longer). While
   the lease is alive, another instance does not take the group. A lease
   without an expiry or with an expiry longer than its own `lease` is not
   honoured: the expiry is cut down to `lease`, a warn "notification group held
   by a foreign lease" goes to the log, counter
   `watari_notify_foreign_leases_total` (otherwise one such key would stop the
   group's delivery forever).
3. Delivery: runs of consecutive events of one kind — one message with a list
   of instances; events older than `max_age` — one summary "while
   notifications were unavailable, the following happened…".
4. Ack (Lua, only if the lease is still ours): remove the delivered events;
   empty — delete the group; a new one arrived — deadline after the window;
   remove the lease. On failure — Nack: remove what was delivered, postpone the
   rest with a backoff, after `max_attempts` — drop it. The events are removed
   by value, the ones taken in step 2 (since 1.10.0; before, the first n of
   the list): an event that arrived during the delivery stays, also when
   `size` trimmed the list's head meanwhile, and after `max_attempts` only the
   rest of the taken events is dropped. The in-memory queue's
   "N events missed" mark is removed only if this message really went out.

Guarantees and limits: delivery **at least once** — if an instance took a group
and crashed without acknowledging it, the lease expires and another instance
takes the group. If an instance crashed **between** sending and acknowledging,
the message is repeated. Two instances never send one group at the same time
(lease), except when sending takes longer than `lease` (30 s with a Telegram
timeout of 10 s — with a margin). A single Redis and Sentinel are
supported, Redis Cluster is not: the scripts build the key names of a group
inside (from `notify:due` and the prefix), and the keys of one group and
`notify:due` are in different hash slots, which Redis Cluster refuses in one
script. Events that fall into
one window are merged; an instance that saw the failure after the window gives
a separate message.

**Redis is an optional dependency of notifications only.** The connection is
lazy, the timeouts are short (`timeout`, 500 ms by default); start, proxy,
probes and `/readyz` do not depend on it. If it is unreachable or fails, the
notifier transparently switches to memory (log, `watari_notify_store_active`,
`/status.notify.active_store`), checks Redis every 5 s and, once it is back,
pushes the events from memory into it.

**Limitation.** If all instances lost all tunnels at the same time, the message
goes out only after recovery (marked as delayed). The combined state of all
instances is visible at the controller, and for this case it sends an alert
itself, trying paths to Telegram, including ones that bypass egress (below,
[Alert](#alert)).

## Controller

A separate process from the same image — `watari controller -config …`. It
knows the state of **all** instances and all their tunnels and returns it **in
one request**. It holds no tunnels, carries no traffic and needs no privileges.
With the `accounts` block it is also the manager of managed upstreams'
connections (see [Managed connections](#managed-connections)): it registers the
instances' slots at the bannin agents and passes server parameters to the
instances. With the `scaling` block it keeps the instances running
([Scaling](#scaling): fixed — a StatefulSet, daemonset — a DaemonSet that it
manages itself) and runs rollouts ([Rollout](#rollout)); only for this does the
controller talk to the Kubernetes API (its own ServiceAccount with minimal
permissions); without the block it does not.

```
 watari-0 ─┐                      GET /status   — JSON summary (contract below)
 watari-1 ─┼── /status ◄── poll ─── controller ── GET /check    — 200/503 for automation
 watari-2 ─┘   every 5 s,          ▲             GET /          — table as text
               in parallel         │             GET /metrics, /healthz, /readyz
   DNS watari-headless (SRV) ──────┘ (all instances, including not ready ones, with pod names)
```

With one command:

```sh
# from inside the cluster
curl http://watari-controller.watari.svc.cluster.local:9090/check
curl http://watari-controller.watari.svc.cluster.local:9090/          # table
# through the API server (needs get on services/proxy in the watari namespace)
kubectl get --raw /api/v1/namespaces/watari/services/watari-controller:9090/proxy/status
kubectl get --raw /api/v1/namespaces/watari/services/watari-controller:9090/proxy/
kubectl get --raw '/api/v1/namespaces/watari/services/watari-controller:9090/proxy/check?level=degraded'
# a single watari instance — through the controller (a selection), not directly
kubectl get --raw '/api/v1/namespaces/watari/services/watari-controller:9090/proxy/status?instance=watari-1'
# a particular controller replica (there are two; the follower has the same state, see "Two controller replicas" under "Alert")
kubectl get --raw "/api/v1/namespaces/watari/pods/<controller pod>:9090/proxy/status"
```

**The watari instances' service port (9090) is not reachable through the API
server.** The operator's NetworkPolicy of the instances lets only the
controller pods of the same object reach it, while a request through the
Kubernetes API server proxy (`…/pods/watari-N:9090/proxy/status`,
`…/services/watari-headless:9090/proxy/…`) comes from the API server's address
— and does not get through (a timeout or 503). This is intentional: the same
port serves the `PUT /v1/tunnels/{upstream}` endpoint, see
[Threat model of the parameters endpoint](#threat-model-of-the-parameters-endpoint).
Look at an instance's state through the controller: `/status?instance=watari-1`
(the instance's full data — `instances[]`, `tunnels[]` with
`instance=watari-1`). Only the **controller's** pods and Service are reachable
through the API server proxy (under the operator, the controller's
NetworkPolicy opens its service port to its other replicas and to the
operator pods, and its web UI port to everyone).

### How the controller works

- **Discovery.** `discovery.dns` is the name of a headless Service
  (`watari-headless`, `publishNotReadyAddresses: true`): DNS has all instances,
  including not ready ones. Every cycle the controller queries the SRV records
  `_<port_name>._tcp.<dns>` (`discovery.port_name`, default `admin` — the
  Service port name): for StatefulSet pods the record's target is the pod's
  stable name (`watari-0.watari-headless.watari.svc.cluster.local.`), and its
  address is the pod address. That is why **the instance name is known from
  the first cycle**, before it answers: the row in `instances[]`, the `matrix`
  key and the metric labels do not change when the instance answers
  (`name_source`: `dns` → `status`). If SRV did not answer (or
  `port_name: ""`), discovery uses A/AAAA, as before: until the first answer the
  instance is visible under its address (`name_source: address`), note
  `discovery_no_names`. The SRV record lags a little behind the endpoints, so
  while an instance is replaced one lookup may fail: the log line "no
  instance names from SRV, discovering by addresses" is at info level, and a
  warning only once SRV has been failing for `poll.stale_after`; after a
  warning, "instance names from SRV again" (info) says it answers again
  (since 1.10.0; the note and `srv_error` show every failure, as before).
  The address lookup itself is logged the same way (since 1.10.0):
  "instance discovery failed" is at info level the first time, a warning
  once discovery has been failing for `poll.stale_after` (and for a new
  error after that; the same error with another local port, as a DNS
  timeout has, is not a new one), and "instance discovery answers again" (info) ends it;
  `last_error` and the note `discovery_error` show every failure, as before.
  The poll port is `discovery.port`. If an instance calls
  itself differently than DNS does, the name is taken from the answer, note
  `instance_name_mismatch`. Changes in the set are picked up by themselves:
  - a new address is polled from the next cycle; until it answers —
    `unreachable` ("not answering");
  - an address disappeared from DNS — the instance is shown as `gone` until
    `poll.forget_after` (10 min), then forgotten; if the same name is already
    in discovery with a new address (the pod was recreated), the old row is
    removed at once; an address that never answered is removed at once;
  - DNS answered "no such name" — there are no instances at all (critical);
    another DNS error — the previous list stays, the error goes to
    `controller.discovery.last_error` and the note `discovery_error`.

  For tests and local runs — `discovery.static: [host:port, …]` (names come
  from the answers).
- **The expected number** is `expected_instances` (= the StatefulSet's
  replicas), and with the `scaling` block — the StatefulSet's `spec.replicas`
  from the API ([Scaling](#scaling)): if fewer are visible, the verdict is
  `degraded` ("instances missing: 2 of 3 visible").
- **Polling.** Every cycle (`poll.interval`, 5 s) all addresses are polled in
  parallel with `GET /status` with a deadline of `poll.timeout` (3 s); an answer
  larger than 1 MB is discarded. The controller keeps the last successful
  answer and its time. A single failure with fresh data does not change the
  verdict (note `instance_poll_failed`); no successful answer for longer than
  `poll.stale_after` (three intervals, 15 s) — the instance is `unreachable`:
  it stays in the answer with the data age, the last error and the last known
  state (`stale: true` on its tunnels), but is not counted in the per-upstream
  summary.
- **The polling itself is watched.** If no cycle has completed yet or the last
  one completed longer than `poll.unknown_after` ago (default
  3 × interval = 15 s; not less than `interval + 2 × timeout` — the worst gap
  between the ends of cycles), the verdict is `unknown`: the controller does
  not know the current state and does not pass off its own breakage as the
  instances' breakage. `/healthz` answers 503 in this case — liveness restarts
  a stuck controller. The rest of the answer is the last known data (the
  freshness of instance data is judged at `last_poll_at`).
- **The start of the controller.** A controller that has just started
  (first installation, an upgrade or a restart of its Deployment) may fail
  its very first poll of every instance although they are fine — for
  example, the network has not yet admitted the new controller pod (a
  NetworkPolicy that selects it by labels is applied to a new pod with a
  small delay), and the connection is refused. That says nothing about the
  instances, so while **no instance has answered since the start** and no
  more than `poll.stale_after` (15 s) has passed since it, the verdict is
  `unknown` with the issue `no_answer_yet` ("the controller has just started
  … the first poll of the instances is in progress"), not `critical`. In
  that window the poll is repeated 1 s and then 2 s after a cycle in which
  nothing answered, instead of waiting for `poll.interval`, so the window
  usually lasts about a second. As soon as any instance answers, the usual
  rules apply; if none has answered by the end of the window, the verdict is
  `critical` (`no_instances_reachable`) — a real total outage is reported,
  only `poll.stale_after` later than before (the alert counts `alert.hold`
  from that moment). `/readyz` is 200 after the first cycle as before;
  `/check` treats `unknown` as "no" at any level; scaling, rollouts and mode
  switches do nothing while the verdict is `unknown`. There is no setting
  for the window.

  The same holds for discovery (since 1.10.0): in the first second of
  a new pod its DNS may not be reachable yet (the CNI is still programming
  the pod's network) and the lookup times out. While discovery has **not
  found a single address since the start** — it fails or returns none — and
  no more than `poll.stale_after` has passed since the start, the verdict is
  `unknown` with the issue `discovery_pending` ("the controller has just
  started … has not found any instance yet: instance discovery failed
  (…)"), not `critical` `no_instances`; after the window it is `no_instances`
  as before. A controller that has found instances once keeps the usual
  rules: a discovery error keeps the previous list, "no such name" is
  `critical` at once. (Before, such a pod logged "verdict changed from ""
  to critical" with a warning "instance discovery failed" and was ok a few
  seconds later.) A new object whose instances are not there yet is
  `tunnels_starting`, as before.

  A controller that starts while a rollout stops an instance has never had
  an answer from it. SRV gives a DaemonSet pod no name (its target is the
  address with dashes), so the name (the node) comes from the pod list —
  since 1.10.0 also for a pod that is terminating. Before, such an
  instance was known only by its address, its "not answering" matched no
  planned change, and the new controller went `degraded` ("10.42.…:9090 is
  not answering") on a planned rollout, a few seconds before `ok` "… a
  planned change is in progress". Now it is part of the rollout, as for a
  controller that had polled it: suppressed within its time limit. An
  instance whose pod runs and that does not answer is `degraded` as before.

  `/readyz` answers 503 until the first poll cycle has completed. With DNS
  or the Kubernetes API not answering yet, the first cycle takes up to
  `poll.timeout` for discovery, up to 3 s waiting for the lists and up to
  `poll.timeout` for the poll, so one or two readiness probes of a new
  controller pod may fail (`Unhealthy` events on the pod): expected — the
  pod gets no traffic from the Service (and the operator does not read its
  `/status`) until it has a verdict, and the probe never fails because of
  the verdict.

  The same holds for the lists from the Kubernetes API (with the `scaling`
  block, since 1.9.3): until the controller has read them (usually well
  under a second) and evaluated with them, it does not know whether an
  instance that is stopping, missing or not ready belongs to a planned
  change (a rollout replaces instances one by one), and the StatefulSet's
  data is not stale but not there yet. Within `poll.stale_after` of the
  start of the lists, while none has failed, that is the note
  `scaling_lists_pending` (`scaling.api.pending: true`), not
  `scaling_api_error` ("Kubernetes API unavailable"), and such an instance's
  problem is a note too, with the verdict `unknown` (`lists_pending`)
  instead of `degraded`. A list that fails is reported at once, lists not
  read within the window as before. The first verdict a controller logs is
  at info level when it is `unknown`. So is a change into `unknown` whose
  every reason is one of the start (`no_poll_yet`, `no_answer_yet`,
  `lists_pending`, `discovery_pending`; since 1.10.0): a controller
  that started during a rollout says `ok` ("how many are expected is not
  known yet") and then, when an instance of the rollout begins to stop
  before the lists are read, `unknown` — before, that second change was a
  warning. A problem found once the lists are read is logged as a warning,
  as before.
- From an instance's answer the controller takes: name, version, node,
  readiness, start time, reload, notifications, open connections and, per
  upstream, state, probes, errors, counters, server, exit and server
  description. Key file paths and unknown fields are not passed on. There are
  no secrets in the answers (tests check this). An instance of an older version
  (during a rolling update) is polled as before: it has no new fields — they
  are `null` or empty in the report. Texts that come with a code
  (`*_code`/`*_params`) are rendered in the controller's output language;
  texts without a code are shown as received.
- The server description (`title`, `hosting`, `city`, `expected_country`) comes
  only from the instances' answers (the first non-empty one in instance name
  order); the exit address and country are the detected ones. The controller
  config has no description.

### Verdict

Checked top to bottom; the verdict follows the most important entry of
`issues[]`, the other conditions also go into `issues[]` (and their texts into
`problems`).

| Condition | Verdict | `issues[].kind` code |
|---|---|---|
| no poll cycle has completed yet (seconds after start) | `unknown` | `no_poll_yet` |
| the poll cycle has not completed for longer than `poll.unknown_after` | `unknown` | `poll_stalled` |
| the controller started no more than `poll.stale_after` ago and no instance has answered it yet | `unknown` | `no_answer_yet` |
| discovery by DNS has not found a single address since the controller started (it fails or returns none), no more than `poll.stale_after` ago, and the conditions of `tunnels_starting` for a new object do not hold (since 1.10.0) | `unknown` | `discovery_pending` |
| discovery has no address at all | `critical` | `no_instances` |
| no instance has fresh data | `critical` | `no_instances_reachable` |
| no instance is ready **or** there are 0 healthy tunnels, but no tunnel has ever been healthy since the controller started or an agent admitted the cluster (the later of the two), less than 3 min ago, and no other critical problem is known (since 1.9.0) | `unknown` | `tunnels_starting` |
| discovery has no address or no instance has fresh data, at a new object (its StatefulSet was created at most 3 min before the controller started: a new object, or one created again under the same name while the previous one's pods terminate), under the same conditions (since 1.9.0) | `unknown` | `tunnels_starting` |
| the first start is not complete: the verdict has not been `ok` since the controller started, no instance says it had a healthy tunnel before that, less than 3 min since the later of the controller's start and an agent's admission, nothing is critical, and every problem is one of a start — `instances_missing`, `instance_never_answered`, `instance_not_ready`, `account_pending`, `upstream_partial` / `upstream_down` — which are notes then (since 1.9.0) | `unknown` | `tunnels_starting` |
| the controller started its lists from the Kubernetes API no more than `poll.stale_after` ago, has not read them yet (or not evaluated with them), none has failed, and an instance is missing, stopping, not ready, not answering or unreachable — which the lists may show to be part of a planned change; those entries are notes then (since 1.9.3) | `unknown` | `lists_pending` |
| no instance is ready **or** there are 0 healthy tunnels | `critical` | `no_healthy_tunnels` |
| fewer than `expected_instances` are visible | `degraded` | `instances_missing` |
| an instance without fresh data (longer than `stale_after`) | `degraded` | `instance_unreachable` |
| an address never answered | `degraded` | `instance_never_answered` |
| an instance is stopping / not ready | `degraded` | `instance_stopping` / `instance_not_ready` |
| an upstream is unhealthy on some instances | `degraded` | `upstream_partial` |
| an upstream is unhealthy on all of them | `degraded` | `upstream_down` |
| an upstream from the controller's `upstreams` is not in the config of any instance | `degraded` | `upstream_not_configured` |
| a discrepancy of a kind from `verdict.degrade_on` (none by default) | `degraded` | the discrepancy kind |
| none of the above | `ok` | — |

These do not affect the verdict (`severity: note`): different versions during
a rolling update, more instances than expected, a single poll failure with
fresh data, an instance in `gone`, a DNS error with the list kept, no names
from SRV, a new controller config not applied, discrepancies (unless their kind
is in `verdict.degrade_on`). An upstream is "healthy" on an instance only with
`state: healthy` (decided by the instance's active probe); `unknown` (the first
probe after start has not completed yet), `unhealthy`, `unavailable` and a
missing upstream mean "unhealthy".

**Planned changes do not spoil the verdict.** With the `scaling` block,
transitional states caused by a normal operation (scaling down and up, a
rollout, a node under maintenance) give `ok` within the deadline, with the flag
`changing: true` and the note `planned_change`, rather than `degraded`; if the
deadline passes or a working instance is affected — the usual `degraded`.
Details in [Planned operations](#planned-operations). Configuration warnings
(`severity: warning`) do not change the verdict either.

**Controller unreachable = state unknown, not ok.** A consumer must show no
answer from the controller (timeout, 5xx, no metric) as `unknown`.

### The `GET /status` contract (schema_version 3)

JSON, `Content-Type: application/json`. Conventions:

- lists are always arrays (`[]`, not `null`);
- no value: a string is `""`, a number, time or object is `null` (there was no
  answer, no latency, the port is unknown, the instance did not report the
  server);
- times are RFC 3339 in UTC (`…Z`);
- units are in the field name: `_seconds` (s, tenths), `_ms` (ms), `_bytes` /
  `bytes_*` (bytes); next to a duration for display there is a ready string
  `_text` ("2h 10m");
- states are a machine value (`state`) and a text (`status_text`); problems are
  machine-readable (`issues[]`) and texts (`problems`, `notes`);
- human-readable texts are in the request language: `?lang=en|ru`, then
  `Accept-Language`, then the controller language (`language`); the response
  carries `Content-Language` and `Vary: Accept-Language`; machine values do not
  depend on the language;
- connection and traffic counters are since each instance's start (an instance
  restart resets them); for graphs — the instances' metrics;
- `?format=text` — the same as text; `?instance=watari-1`, `?upstream=vpn-2` —
  a selection (below).

An example — a real answer from a local run (three instances without key
files, a controller with `discovery.static`; the tunnels are not up, so the
server and exit are unknown). Shortened: of `issues`, `upstreams`, `instances`,
`tunnels`, `matrix` the first element is shown (the full answer has 9 tunnels,
3 upstreams, 3 instances, 7 `issues` entries); the example was taken before the
`alert` block appeared (it is the last field, see [Alert](#alert)).

```json
{
  "verdict": "critical",
  "reason": "no healthy tunnel on any instance",
  "issues": [
    {
      "severity": "critical",
      "kind": "no_healthy_tunnels",
      "instances": [],
      "upstreams": [],
      "text": "no healthy tunnel on any instance"
    },
    {
      "severity": "degraded",
      "kind": "instance_not_ready",
      "instances": ["watari-0"],
      "upstreams": [],
      "text": "watari-0 is not ready: no healthy tunnels"
    }
  ],
  "problems": ["no healthy tunnel on any instance", "watari-0 is not ready: no healthy tunnels", "watari-1 is not ready: no healthy tunnels", "watari-2 is not ready: no healthy tunnels", "vpn-1 is unhealthy on all instances", "vpn-2 is unhealthy on all instances", "vpn-3 is unhealthy on all instances"],
  "notes": [],
  "selection": null,
  "generated_at": "2026-12-09T16:44:00.726082Z",
  "last_poll_at": "2026-12-09T16:44:00.720816Z",
  "schema_version": 3,
  "rollout_in_progress": false,
  "versions": [
    {
      "version": "dc47a649",
      "instances": ["watari-0", "watari-1", "watari-2"]
    }
  ],
  "summary": {
    "instances_expected": 3,
    "instances_visible": 3,
    "instances_reachable": 3,
    "instances_ready": 0,
    "instances_missing": 0,
    "upstreams_total": 3,
    "upstreams_healthy": 0,
    "upstreams_partial": 0,
    "upstreams_down": 3,
    "tunnels_healthy": 0,
    "tunnels_total": 9,
    "tunnels_unhealthy": 0,
    "tunnels_unavailable": 9,
    "tunnels_unknown": 0,
    "tunnels_absent": 0,
    "connections_active": 0,
    "connections_total": 0,
    "connections_failed": 0,
    "bytes_in": 0,
    "bytes_out": 0,
    "tunnel_rx_bytes": 0,
    "tunnel_tx_bytes": 0,
    "discrepancies": 0
  },
  "upstreams": [
    {
      "name": "vpn-1",
      "title": "VPN-01",
      "hosting": "HostCo",
      "city": "Amsterdam",
      "expected_country": "NL",
      "location": "HostCo / Amsterdam / NL",
      "state": "down",
      "status_text": "unhealthy on every instance (0 of 3)",
      "healthy_instances": 0,
      "total_instances": 3,
      "healthy_on": [],
      "unhealthy_on": ["watari-0", "watari-1", "watari-2"],
      "latency_min_ms": null,
      "latency_avg_ms": null,
      "latency_max_ms": null,
      "last_error": "config: key file is unreadable: file not found",
      "last_error_instance": "watari-2",
      "last_error_at": "2026-12-09T16:43:48.722018Z",
      "server": {
        "host": "",
        "port": null,
        "addresses": [],
        "resolve_errors": 0
      },
      "exit": {
        "ip": "",
        "ips": [],
        "country": "",
        "countries": [],
        "colos": [],
        "detected_at": null,
        "age_seconds": null,
        "age_text": ""
      },
      "connections_active": 0,
      "connections_total": 0,
      "connections_failed": 0,
      "bytes_in": 0,
      "bytes_out": 0,
      "tunnel_rx_bytes": 0,
      "tunnel_tx_bytes": 0,
      "discrepancies": []
    }
  ],
  "instances": [
    {
      "name": "watari-0",
      "name_source": "status",
      "address": "127.0.0.1:19090",
      "pod_ip": "127.0.0.1",
      "node": "node-0",
      "state": "not_ready",
      "status_text": "not ready: no healthy tunnels",
      "ready": false,
      "reachable": true,
      "in_discovery": true,
      "stopping": false,
      "version": "dc47a649",
      "started_at": "2026-12-09T16:43:48.718393Z",
      "uptime_seconds": 12,
      "uptime_text": "12s",
      "policy": "round_robin",
      "tunnels_healthy": 0,
      "tunnels_total": 3,
      "data_age_seconds": 0,
      "data_age_text": "0s",
      "last_success_at": "2026-12-09T16:44:00.72078Z",
      "poll_error": "",
      "poll_error_at": null,
      "connections_active": 0,
      "connections_total": 0,
      "connections_failed": 0,
      "bytes_in": 0,
      "bytes_out": 0,
      "tunnel_rx_bytes": 0,
      "tunnel_tx_bytes": 0,
      "reload": {
        "ok": true,
        "last_at": null,
        "last_error": ""
      },
      "notify": {
        "enabled": false,
        "store": "memory",
        "active_store": "memory",
        "queued_in_memory": 0
      }
    }
  ],
  "tunnels": [
    {
      "id": "watari-0/vpn-1",
      "instance": "watari-0",
      "instance_address": "127.0.0.1:19090",
      "node": "node-0",
      "upstream": "vpn-1",
      "title": "VPN-01",
      "hosting": "HostCo",
      "city": "Amsterdam",
      "expected_country": "NL",
      "server": null,
      "exit": {
        "ip": "",
        "country": "",
        "colo": "",
        "detected_at": null,
        "age_seconds": null,
        "age_text": "",
        "stale": false,
        "country_mismatch": false,
        "error": "",
        "error_at": null,
        "previous_ip": "",
        "changed_at": null
      },
      "state": "unavailable",
      "healthy": false,
      "status_text": "tunnel is not up: key file is unreadable: file not found",
      "since": "2026-12-09T16:43:48.71914Z",
      "state_for_seconds": 12,
      "state_for_text": "12s",
      "latency_ms": null,
      "latency_last_ms": null,
      "last_probe_at": null,
      "last_probe_ok_at": null,
      "last_probe_fail_at": null,
      "probes_ok": 0,
      "probes_failed": 0,
      "last_handshake_at": null,
      "handshake_age_seconds": null,
      "connections_active": 0,
      "connections_total": 0,
      "connections_failed": 0,
      "bytes_in": 0,
      "bytes_out": 0,
      "tunnel_rx_bytes": 0,
      "tunnel_tx_bytes": 0,
      "problem": "key file is unreadable: file not found",
      "last_error": "config: key file is unreadable: file not found",
      "last_error_kind": "config",
      "last_error_at": "2026-12-09T16:43:48.719325Z",
      "stale": false,
      "data_age_seconds": 0
    }
  ],
  "matrix": {
    "watari-0": {
      "vpn-1": {
        "state": "unavailable",
        "healthy": false,
        "latency_ms": null,
        "stale": false
      }
    }
  },
  "controller": {
    "version": "dc47a649",
    "started_at": "2026-12-09T16:43:48.718524Z",
    "poll_interval_seconds": 2,
    "stale_after_seconds": 6,
    "unknown_after_seconds": 6,
    "last_poll_age_seconds": 0,
    "polls": 7,
    "degrade_on": [],
    "discovery": {
      "mode": "static",
      "dns": "",
      "port": null,
      "port_name": "",
      "addresses": ["127.0.0.1:19090", "127.0.0.1:19091", "127.0.0.1:19092"],
      "last_error": "",
      "srv_error": ""
    },
    "config_error": "",
    "config_unknown_keys": []
  }
}
```

#### Top level

| Field | Type | What |
|---|---|---|
| `verdict` | string | `ok` / `degraded` / `critical` / `unknown` — see [Verdict](#verdict); with a selection it is still the global one |
| `reason` | string | the reason in one line: for `unknown`/`critical` — the main reason, for `degraded` — up to three problems "(and N more)", for `ok` — "N of M instances ready, …" with numbers |
| `issues` | [object] | all problems and notes: `severity`, `kind`, `instances`, `upstreams`, `text` (below); by importance: unknown, critical, degraded, note |
| `problems` | [string] | texts of `issues` with `severity` ≠ `note` (derived) |
| `notes` | [string] | texts of `issues` with `severity: note` (derived) |
| `warnings` | [string] | texts of `issues` with `severity: warning` — configuration warnings (derived; they do not change the verdict) |
| `changing` | bool | a planned change is in progress within its deadline ([Planned operations](#planned-operations)); the verdict may be `ok` meanwhile |
| `selection` | object / null | the selection and its verdict (below); `null` — no selection |
| `generated_at` | time | when the answer was built |
| `last_poll_at` | time / null | the end of the last poll cycle; `null` — none yet |
| `schema_version` | number | 3 |
| `rollout_in_progress` | bool | reachable instances run different versions (a rolling update is in progress; this is not an error) |
| `versions` | [{`version`, `instances`}] | versions of the reachable instances, the most common first |
| `summary` | object | counters for tiles |
| `upstreams` | [object] | upstreams in the order of the controller config's `upstreams`, then the others by name |
| `instances` | [object] | instances by name; nameless addresses at the end |
| `tunnels` | [object] | a flat list of tunnels (instance×upstream pairs) of all instances with data; each element is self-contained |
| `matrix` | {instance: {upstream: cell}} | brief: `state`, `healthy`, `latency_ms`, `stale` |
| `controller` | object | about the controller itself |
| `alert` | object | the controller's alert (see [Alert](#alert)) |
| `accounts` | object | the connection manager (below, "Connections in the contract") |
| `scaling` | object | scaling ([Scaling](#scaling), "Contract: `/status` → `scaling`"); without the block — `enabled: false`, empty lists, `plan.action: none` |
| `planned` | object | planned changes: in progress and recent ([Planned operations](#planned-operations)); without the `scaling` block — `enabled: false`, empty lists |

#### `issues[]` and codes

| Field | Type | What |
|---|---|---|
| `severity` | string | what verdict the entry causes: `unknown`, `critical`, `degraded`; `warning` — none, but more visible than a note (a configuration warning: the service is fine, the configuration needs attention); `note` — none |
| `kind` | string | a stable code (table) — automation and the UI decide what to show by it |
| `instances`, `upstreams` | [string] | which instances and upstreams it concerns (`[]` — the whole upstream) |
| `text` | string | for people (may change; in the request language) |

| `kind` | `severity` | When |
|---|---|---|
| `no_poll_yet` | unknown | no poll cycle has completed |
| `poll_stalled` | unknown | the poll cycle has not completed for longer than `poll.unknown_after` |
| `no_answer_yet` | unknown | the controller has just started (no more than `poll.stale_after` ago) and no instance has answered it yet; after that — `no_instances_reachable` |
| `lists_pending` | unknown | (since 1.9.3) the controller has just started its lists from the Kubernetes API (no more than `poll.stale_after` ago) and has not read them yet, and an instance has a problem the lists may explain (`instances_missing`, `instance_stopping`, `instance_not_ready`, `instance_never_answered`, `instance_unreachable`, `instance_gone`, `upstream_partial`, `account_pending`, `instance_unschedulable`): a replaced instance of a rollout or a scale-down looks like that until the controller sees the plan. Those entries are notes meanwhile; once the lists are read, the usual rules apply. A list that fails, or lists not read within the window, are reported as before (`scaling_api_error`, the problems degraded). The operator keeps the object's last known state meanwhile, as for `no_answer_yet` |
| `discovery_pending` | unknown | (since 1.10.0) the controller has just started (no more than `poll.stale_after` ago) and discovery by DNS has not found a single address since: the lookup fails (the DNS of a new pod may not be reachable in its first second) or returns none. The text carries the error. After the window — `no_instances`; a controller that has found instances once reports `no_instances` at once. The operator keeps the object's last known state meanwhile, as for `no_answer_yet` |
| `no_instances` | critical | discovery has no address at all |
| `no_instances_reachable` | critical | no instance has fresh data |
| `tunnels_starting` | unknown | (since 1.9.0) no tunnel is healthy, but none has ever been: no instance has reported a healthy tunnel to this controller since it started, and none says it has had one since it started (`ready`, a healthy upstream or `last_probe_ok_at`); the slots are being issued and the tunnels are coming up. Also: no instance there or answering yet at a new object (its StatefulSet created at most 3 min before the controller started), and the rest of a first start — some instances up, others missing, not answering, not ready or waiting for their slot ("the egress is starting: 1 of 2 instances are ready…"; those entries are notes meanwhile) — while the verdict has not been `ok` since the controller started and no instance says it was healthy before that. It lasts at most 3 min from the later of the controller's start and the moment an agent admitted the cluster (the registration); then — `no_healthy_tunnels`, `no_instances`, or the problems themselves (degraded). An agent that refuses or cannot be reached is said as before (critical), not as this. The object shows it as `Ready` False with the reason `TunnelsStarting`, `Degraded` False, a Normal event; no alert |
| `no_healthy_tunnels` | critical | no instance is ready or there are 0 healthy tunnels (and they are not starting, see `tunnels_starting`): tunnels that were healthy and are lost, or a start that did not complete within 3 min |
| `instances_missing` | degraded | fewer than `expected_instances` are visible |
| `instance_unreachable` | degraded | the instance's data is older than `stale_after` |
| `instance_never_answered` | degraded | an address never answered |
| `instance_stopping` | degraded | the instance is stopping |
| `instance_not_ready` | degraded | the instance has no healthy tunnels |
| `upstream_partial` | degraded | the upstream is unhealthy on some instances (`instances` — which ones) |
| `upstream_down` | degraded | the upstream is unhealthy on all of them |
| `upstream_not_configured` | degraded | an upstream from the controller's list is not in the config of any instance |
| `rollout_in_progress` | note | instances run different versions |
| `instances_extra` | note | more instances than `expected_instances` |
| `instance_poll_failed` | note | the last poll failed, the data is still fresh |
| `instance_gone` | note | the address disappeared from discovery |
| `duplicate_instance_name` | note | one name answers from two addresses |
| `instance_name_mismatch` | note | the name in DNS and in the instance's answer differ |
| `discovery_error` | note | a DNS error, the address list is unchanged |
| `discovery_no_names` | note | SRV gave no pod names, discovery by addresses |
| `controller_config_error` | note | a new controller config was not applied |
| `config_unknown_keys` | note | the active configuration of the controller, or of the instances listed in `instances`, has keys their version does not know; the keys are skipped and the rest is applied (the file was written for a newer version: see `docs/operator.md`, "Upgrades and version skew"). One entry for the controller, one per distinct set of keys for the instances |
| `notify_restart_needed` | note | the instances listed in `instances` keep the previous `notify.queue`: the changed one is applied by restarting them |
| `server_stands_out` | note | the server in `upstreams` stands out over the last hour by abnormal ends or by slow first bytes, against the other servers or its own previous hour (see [Connection statistics per server](#connection-statistics-per-server)) |
| `controller_config_split` | note | the controller replicas have different configs (file hash): a new one does not reach the replicas at the same time |
| `country_mismatch`, `exit_ip_changed`, `exit_ip_split`, `server_address_split`, `resolve_error`, `exit_stale` | note (degraded if the kind is in `verdict.degrade_on`) | discrepancies, see below |
| `account_pending` | degraded | an instance's managed upstream has been waiting for parameters longer than `accounts.pending_grace` (2 min; without the `accounts` block — also 2 min, with the explanation "the manager is disabled"); the text says why (agent unreachable, no agent for the upstream, the last error). The wait counts from when the agent began to let the controller in and from the end of its last refusal of the slot: while the agent refuses the cluster (`awaiting_registration`, `not_registered_at_agent`, `agent_source_not_admitted`, the slot refusals) the wait is that refusal's, and the reconciliation in which the registration succeeds raises no warning |
| `account_rejected` | degraded | the instance rejected the parameters sent and has no parameters of its own (the server key does not equal the pinned one, wrong shape) |
| `account_lease_expiring` | degraded | the lease of a slot in use expires in less than a quarter of the lease term (renewal fails) — the agent will delete the slot soon |
| `agent_unreachable` | note; degraded when the slots there expire in less than a quarter of the lease or 6 h, whichever is smaller (or have expired); critical while no tunnel is healthy and the instances of this upstream wait for their slots (then it heads the report and says what to check) | the bannin agent does not answer or answers with an error (tunnels work); the text says when the next attempt is, in whole minutes, and (since 1.9.0) when the slots this cluster holds there expire unless the agent is reached — "expire in 18h (at 2026-12-14 09:53 UTC)", in whole hours, under an hour in whole minutes, in the last minute in seconds, always rounded down — and that the agent then deletes them and the tunnels through this server stop; once expired, that they did. The leases are not renewed while the agent cannot be reached; the expiry is the agent's own (`expires_at` of its last list or renewal), or the last confirmation plus the agent's lease when it did not tell (`upstreams[].agent.slots_expire_at`). The per-slot `account_lease_expiring` is not added for such an agent |
| `not_registered_at_agent` | degraded; critical while no tunnel is healthy and the instances of this upstream wait for their slots | the agent answers, but does not know the controller's key (the TLS handshake is rejected, or 403 `unauthenticated`): the cluster is not registered there. The text has the command to run on the VPN server (`bannin client add -name <cluster> -key <fingerprint> -cluster <cluster> -max-slots <n> -source <address>`, also in `accounts.register_command`); `<address>` is the address the cluster connects from, which the controller cannot know. Not with a join token (the controller registers itself) |
| `awaiting_registration` | note; unknown (not critical: no alert) while no tunnel is healthy and the instances of this upstream wait for their slots, at the first start only: no tunnel of the egress has ever been healthy (to this controller since it started, or by an instance's own answer: a healthy upstream, a successful probe). Once another server has worked, losing it is an outage: critical `no_healthy_tunnels` heads the report and the alert fires, this entry stays a note (since 1.10.0) | the agent refuses the cluster (by key or by source, as the two below) and the cluster has never held a slot there (`servers[].held`, which the operator writes from `status.peers.slotsHeldAt`, and what this replica saw): the registration has not been made yet — a new object, a server just added. The text says which of the two refusals it is, has the register command and says where the `<address>` is found (`bannin rejected` on the VPN server, the agent's log line `rejected: source address not allowed`). The object shows it as `Ready` False with the reason `AwaitingRegistration`, `Degraded` False and a Normal event. Once the cluster has held a slot there, a refusal is `not_registered_at_agent` or `agent_source_not_admitted` |
| `agent_source_not_admitted` | degraded; critical as above | the agent does not admit the address the controller connects from: it closes the connection before TLS (an agent without a client for this cluster admits no address), or answers 403 `forbidden_source` to the registered key from an address that is not its own. The same command; for a cluster registered with another address, with `-update` |
| `agent_slot_limit_low`, `agent_server_slots_low` | note | before a limit is hit: the slot limit of this cluster's client at the agent (`clients[].max_slots`) is lower than `accounts.register_slots`, or the room left under the agent's limit for all clients (`peers.max_slots`) is smaller than what this egress may still need; the text has the numbers and the `-update` command or the config key. Also in `upstreams[].agent.limit_warnings` and the object's `status.peers.limitWarnings` |
| `agent_slot_limit` | degraded; critical while no tunnel is healthy and the instances of this upstream wait for their slots | the agent knows the controller but refuses a new slot with `409 slot_limit`: this cluster's client there holds `clients[].max_slots` slots (for example, registered with `-max-slots 1` and the count raised to 2). The text says how many of how many are in use, the limit this egress may need (`accounts.register_slots`) and the command that raises it: `bannin client add -update -name <client> -key <fingerprint> -cluster <cluster> -max-slots <n> [-source …]` — with the client's name, its clusters and its own sources as the agent tells them (`limits` of its list); `<address>` only for an agent older than 1.8.0-rc.17 |
| `agent_server_full` | degraded; critical as above | `409 slot_limit` of the whole agent: it holds `peers.max_slots` slots of all its clients together. The text says to raise `peers.max_slots` in `/etc/bannin/config.yaml` (at most 250; `systemctl reload bannin`) or free slots of other clusters |
| `agent_cluster_not_allowed` | degraded; critical as above | `403 forbidden_cluster`: the controller's key is registered at the agent for other clusters (a typo in `-cluster`, or the cluster name changed). The list works and shows no slot of this cluster. The text names the client and its clusters and gives the `-update` command that adds this cluster to them |
| `agent_read_only` | degraded; critical as above | `503 read_only`: the agent is in the first-check mode of its quick start and creates no slots. The text gives step 6 of the agent's quick start (`sed -i 's/^read_only: true/read_only: false/' /etc/bannin/config.yaml && systemctl reload bannin`) |
| `agent_address_exhausted` | degraded; critical as above | `409 address_pool_exhausted`: no free address in the subnet of the VPN interface; free addresses on the server or change `peers.allocation` / `peers.exclude` |
| `agent_key_in_use` | degraded; critical as above | `409 public_key_in_use`: the instance's public key belongs to another entry on the server (a slot of this cluster under an earlier cluster name, an entry added by hand); remove it (`bannin list`) or wait for its lease to run out |
| `agent_request_invalid` | degraded; critical as above | the agent rejects the request itself (`bad_request`, `invalid_slot`, `invalid_public_key`, `invalid_preshared_key`, `invalid_label`, `body_too_large`, `not_found`, `method_not_allowed`): the agent and the controller are probably of different versions; update the agent |
| `agent_server_error` | degraded; critical as above | the agent cannot change the VPN server (`server_unavailable`, `server_state_invalid`, `internal`): see `journalctl -u bannin`, `bannin check`; the controller retries |
| `agent_busy` | note; critical as above | `busy`, `rate_limited`: passing; the controller retries |
| `agent_refused` | degraded; critical as above | a code this controller does not know (a newer agent), with the agent's message |
| `agent_not_asked_yet` | unknown, only while no tunnel is healthy and the instances of this upstream wait for their slots | the controller has just started and has not asked the agent yet (it does so right after the first poll of the instances) |
| `agent_join_failed` | degraded | the agent refused the join token of the server (`accounts.servers[].join_token_file`): wrong, expired, used, issued for another address or cluster, or the agent has no join tokens, or the token file exists but cannot be read (`join_token_unreadable`: permissions, not a token); the same value is not presented again — put a new token into the file (the Secret). Gone once the agent knows the controller |
| `account_error` | note | the last slot registration or delivery of parameters to the instance failed (retries with a backoff); an answer of the agent to a slot request is one of the `agent_*` causes above instead |
| `account_orphan` | note | the slot is unused and will be deleted after `orphan_after` (or the deletion is blocked — a fresh handshake, a discovery error); the slot of a normally stopped instance goes not here but to `account_cleanup` |
| `scaling_api_error` | degraded with `scaling.manage: true`, otherwise note | the Kubernetes API is unreachable or the StatefulSet data is stale — the number of instances does not change. Not while the controller has just started its lists and none has failed (since 1.9.3: `scaling_lists_pending`), at most `poll.stale_after` |
| `scaling_lists_pending` | note | (since 1.9.3) the controller has just started (or restarted, after a change of the access settings) its lists from the Kubernetes API and has not read them yet; nothing failed: the state is not known yet, the API is not unavailable (`scaling.api.pending`). Lists not read within `poll.stale_after` are `scaling_api_error` |
| `scaling_forbidden` | degraded with `scaling.manage: true`, otherwise note | no permissions in the Kubernetes API (401/403) — the number of instances does not change |
| `instance_stuck` | degraded | the instance is terminating on an unreachable node, and the StatefulSet will not recreate it until the node comes back or the pod is force-deleted |
| `scaling_pending` | note | the number of instances differs from the desired one, the change is postponed (the text says why: dry run, rolling update, interval, instances not ready…) |
| `scaling_failed` | note | the last change of the number of instances failed (on the leader controller replica) |
| `instance_unschedulable` | note | the instance is Pending: no suitable node (waiting for room); the text is a clear line ("waiting for a node: node-c is under maintenance, no free suitable nodes"), the scheduler's raw text is in `scaling.pods[].scheduler_message` |
| `planned_change` | note | a planned change is in progress ([Planned operations](#planned-operations)): what, who initiated it, how long it has been running and its deadline; one entry per change (= `planned.changes[]`) |
| `node_maintenance` | note | a node is under maintenance (cordon or a maintenance taint), or closed for new instances by another taint that appeared while the controller was watching, and what will happen to the instance on it. Never a control-plane node: that is the node's role, it is "not for instances" |
| `account_cleanup` | note | the slot of a normally stopped instance is being removed from the VPN server (usually seconds; stays if the agent is unreachable) |
| `scaling_capacity` | **warning** | fixed: more instances requested than can be placed under the "one instance per node" rule — "requested 5, fits 3: 3 suitable nodes (…); reduce scaling.count to 3 or add a worker node. Not counted: cp-1 — control-plane node (taint …, not tolerated by the pod template)" (the text names the setting as `spec.copies.count` under the operator, see `setting_names`, and up to five nodes that do not count, with the reason); daemonset: fewer suitable nodes than `scaling.min` |
| `daemonset_node_name` | **warning** | daemonset: a node is suitable for an instance, but its name is not usable as an instance name (the slot on the VPN server is `[a-z0-9-]{1,63}`, or it coincides with `watari-N`) — there is no instance on it |
| `daemonset_foreign` | degraded with `manage: true`, otherwise note | daemonset mode, but the DaemonSet with this name was not created by the controller (no `watari.ifzenelse.space/owner` annotation) — the controller does not touch it, the mode is not enabled |
| `mode_switch_stalled` | degraded | a mode switch (fixed ↔ daemonset) did not finish within `scaling.switch_grace`; the text says which new instances are unhealthy and why (the upstream works on the old ones) |
| `rollout_waiting` | note | rollout: the canary is healthy and awaiting promotion by a human (`rollout.promote`); verdict `ok`, no deadline |
| `rollout_failed` | degraded | the rollout stopped: an updated instance did not become healthy within `rollout.verify_timeout` (the text says what exactly: the image cannot be pulled, the instance crashes, tunnels, connections); the other instances stay on the previous version |
| `rollout_single_copy` | **warning** | a rollout with a single instance: updating it will cause an interruption |
| `statefulset_update_strategy` | **warning** | the instances' StatefulSet has an update strategy other than `OnDelete` (`RollingUpdate`, maybe with `partition`: a hand-written manifest): the controller runs no rollout (`rollout.blocked_by: update_strategy`) and does not follow `partition`, while Kubernetes updates the instances by itself; set `updateStrategy.type: OnDelete` and remove `rollingUpdate` |

New codes may appear in later versions: show an unknown `kind` by its
`severity` and `text`. Show an unknown `severity` as `note` (new levels do not
change the verdict: the verdict is in the `verdict` field).

#### `summary`

| Field | Type | What |
|---|---|---|
| `instances_expected` | number | `expected_instances` |
| `instances_visible` | number | addresses in discovery |
| `instances_reachable` | number | of them, with fresh data |
| `instances_ready` | number | ready ones |
| `instances_missing` | number | missing up to the expected number |
| `upstreams_total`, `upstreams_healthy`, `upstreams_partial`, `upstreams_down` | number | upstreams in total and by combined state |
| `tunnels_total`, `tunnels_healthy` | number | instance×upstream pairs of reachable instances / of them healthy |
| `tunnels_unhealthy`, `tunnels_unavailable`, `tunnels_unknown`, `tunnels_absent` | number | the other pairs by state (their sum with `tunnels_healthy` = `tunnels_total`) |
| `connections_active` | number | client connections open right now |
| `connections_total`, `connections_failed` | number | connections through tunnels established / failed |
| `bytes_in`, `bytes_out` | number, bytes | client traffic: from destinations to clients / from clients to destinations |
| `tunnel_rx_bytes`, `tunnel_tx_bytes` | number, bytes | traffic of the AmneziaWG devices (with overhead) |
| `discrepancies` | number | discrepancies across all upstreams |
| `instances_changing` | number | instances in a planned transition (starting, updating, waiting for a node): they are in `instances[]` but are not counted in the per-upstream and per-tunnel summary while the transition is within its deadline |
| `instances_expected_pending` | bool | the expected number is not known yet (since 1.10.0): the controller has just started and has not read or evaluated the Kubernetes lists it comes from (with a `scaling` block), so `instances_expected` is a guess; the `ok` reason then says "N instances ready (how many are expected is not known yet…)" rather than "N of M", and the operator keeps the last known number in the object |

Counters are over reachable instances (`reachable`); instances in a planned
transition are not counted in the tunnel counters and `upstreams[]`.

#### `selection`

`?instance=watari-1`, `?upstream=vpn-2` or both: the same answer, in which
`instances`, `upstreams`, `tunnels` and `matrix` are narrowed to the selection.
`verdict`, `reason`, `issues`, `problems`, `notes`, `summary`, `versions`
stay **global**; the selection's own data is in `selection`. An unknown
instance or upstream gives 404 `{"error": "instance watari-9 not found"}` (as
text with `format=text`). The selection also works for `GET /`.

| Field | Type | What |
|---|---|---|
| `instance`, `upstream` | string | what is selected (`""` — nothing) |
| `verdict` | string | global `unknown` — `unknown`; a tunnel (both parameters): healthy — `ok`, first probe or stale data — `degraded`, otherwise (and if the instance has no such upstream) — `critical`; an instance: ready and the tunnels to **all** upstreams of the report are healthy (an upstream from the controller's list that the instance does not have counts as unhealthy) — `ok`, ready — `degraded`, otherwise — `critical`; an upstream: `healthy` — `ok`, `partial` — `degraded`, `down` — `critical` |
| `reason` | string | `status_text` of the selected item (for an instance in `degraded` — also which tunnels are unhealthy) |
| `issues`, `problems`, `notes` | | the global entries that concern the selection (an instance's entry also concerns its tunnels; global entries without a binding do not, except `unknown`) |
| `tunnels_healthy`, `tunnels_total` | number | over the selection's tunnels on reachable instances |

#### `upstreams[]` — an upstream (server) across all instances

| Field | Type | What |
|---|---|---|
| `name` | string | the upstream name (`vpn-1`) — the key in `matrix` and `tunnels[].upstream` |
| `title` | string | the server name for people from the instances' config; not set — `name` |
| `hosting`, `city` | string | from the instances' config; `""` — not set |
| `expected_country` | string | the expected country (ISO alpha-2, upper case) from the instances' config |
| `location` | string | "hosting / city / country" in one line for display (from the fields above) |
| `state` | string | `healthy` — healthy on all reachable instances; `partial` — on some; `down` — on none (or no data). A server being added (`introducing: true`) is `down` until its first tunnel is healthy, then `partial` until it is healthy everywhere: that is the change, not an outage (see `introducing`). The text view (`GET /`) and the web UI show it as "down (being added)"; the value of `state` has no separate code for it |
| `status_text` | string | the same in words, with numbers and names |
| `healthy_instances` / `total_instances` | number | on how many reachable instances it is healthy / how many are reachable |
| `healthy_on` / `unhealthy_on` | [string] | instance names |
| `latency_min_ms`, `latency_avg_ms`, `latency_max_ms` | number / null, ms | smoothed probe latency over healthy pairs; `null` — no healthy ones |
| `last_error`, `last_error_instance`, `last_error_at` | string, string, time / null | the last error (probe, connection, name resolution, key file) and where |
| `server.host` | string | the server as the instances configure it (`""` — not reported: an older version or the key file was not accepted) |
| `server.port` | number / null | the port; `null` — unknown |
| `server.addresses` | [string] | addresses (`address:port`) the tunnels of reachable instances work with, without duplicates |
| `server.resolve_errors` | number | on how many instances the last name resolution failed |
| `exit.ip`, `exit.ips` | string, [string] | the most common exit address / all addresses on the instances |
| `exit.country`, `exit.countries` | string, [string] | the most common exit country / all |
| `exit.colos` | [string] | nodes of the detection service (Cloudflare: airport codes) |
| `exit.detected_at`, `exit.age_seconds`, `exit.age_text` | time / null, number / null, string | the most recent detection and its age |
| `connections_*`, `bytes_in`, `bytes_out`, `tunnel_rx_bytes`, `tunnel_tx_bytes` | number | sums over the upstream's tunnels on reachable instances |
| `discrepancies` | [object] | discrepancies of the upstream — entries of the same shape as `issues[]` (they are also in `issues`) |
| `introducing` | bool; absent when false | the server is being added to a working egress ([Planned operations](#planned-operations), `server_added`): its own problems are not raised. Its `state` reads `down` (`agentReachable: true`, `healthy 0/3` in the object) until its first tunnel is healthy — usually one to two minutes (as seen in production), while every instance gets its slot at the agent and starts the tunnel; much longer while the agent awaits the registration of the cluster. **The verdict does not count it**: `upstream_not_configured`, `upstream_down`, `upstream_partial` and `account_pending` of this server are not raised, and a `planned_change` note is made instead. What the verdict still counts: the other servers, the instances (an instance with no healthy tunnel at all is `instance_not_ready`, an unreachable one `instance_unreachable`), `no_healthy_tunnels` when nothing else works, and this server's own problems once `start_grace` (3 min) has passed since it was added (or since its agent began to let the cluster in) without it becoming healthy everywhere; while its agent refuses the cluster, `awaiting_registration` is a note |

Discrepancies are informational (`note`); kinds from `verdict.degrade_on` are
`degraded`. Each one is in `issues`, `upstreams[].discrepancies` and the metric
`watari_controller_upstream_discrepancy{kind}`:

| `kind` | When | Example `text` |
|---|---|---|
| `country_mismatch` | the exit country does not equal the expected one | vpn-3: exit country DE, expected FR (on watari-0, watari-1, watari-2) |
| `exit_ip_changed` | the exit address changed within the last day | vpn-3: exit address changed from 192.0.2.99 to 198.51.100.3 (on watari-0), last time 1h 0m ago |
| `exit_ip_split` | instances exit through one server from different addresses | vpn-3: instances exit to the internet from different addresses: 198.51.100.3 (watari-0, watari-1); 203.0.113.30 (watari-2) |
| `server_address_split` | instances have different addresses of one server | vpn-2: instances have different server addresses: 198.51.100.2:33355 (watari-0, watari-2); 198.51.100.200:33355 (watari-1) |
| `resolve_error` | the server name does not resolve, the tunnel works with the last address | vpn-2: server name amnezia-02… does not resolve on watari-1, the tunnel works with the last known address …: … |
| `exit_stale` | exit data is older than two intervals (detection fails) | vpn-2: exit data is stale on watari-1 (detected 25m ago): …: HTTP response 502 |

#### `instances[]`

| Field | Type | What |
|---|---|---|
| `name` | string | the instance name: from its `/status`, before it answers — from DNS (SRV), otherwise the address |
| `name_source` | string | `status`, `dns` or `address` |
| `address` | string | `ip:port` of the service port |
| `pod_ip` | string | the pod address (from `address`) |
| `node` | string | the cluster node (from the instance's `/status`; `""` — an older version or `WATARI_NODE` not set) |
| `state` | string | `ready`, `not_ready` (no healthy tunnels), `stopping` (shutting down), `unreachable` (no fresh data), `gone` (disappeared from discovery) |
| `status_text` | string | the same in words |
| `ready` | bool | ready (fresh data, a healthy tunnel, not shutting down) |
| `reachable` | bool | there is fresh data (not older than `stale_after`) and the address is in discovery |
| `in_discovery` | bool | the address is in DNS/static |
| `stopping` | bool | the instance reported that it is shutting down |
| `version`, `started_at` | string, time / null | from the last successful answer |
| `uptime_seconds`, `uptime_text` | number / null, string | uptime (only for a reachable one) |
| `policy` | string | the tunnel selection policy |
| `tunnels_healthy` / `tunnels_total` | number | healthy tunnels / upstreams of the report (upstreams from the controller's list that the instance does not have are in `tunnels_total`) |
| `data_age_seconds`, `data_age_text` | number / null, string | the age of the last successful answer |
| `last_success_at` | time / null | the time of the last successful answer |
| `poll_error`, `poll_error_at` | string, time / null | the error of the last poll attempt (`""`/`null` — it succeeded) |
| `connections_active` | number | client connections open right now |
| `connections_total`, `connections_failed` | number | connections through tunnels since start / failed |
| `bytes_in`, `bytes_out`, `tunnel_rx_bytes`, `tunnel_tx_bytes` | number, bytes | sums over the instance's tunnels |
| `reload` | object / null | reload of the config and keys: `ok`, `last_at`, `last_error` |
| `notify` | object / null | notifications: `enabled`, `store` (configured), `active_store` (current), `queued_in_memory`, `restart_needed` (added later; only when true: `notify.queue` changed and is applied by a restart) |
| `planned`, `planned_text` | string | the instance is in a planned transition: `scale_up` / `rollout` / `maintenance` (`""` — no) and what is happening, with the reason and the deadline; such an instance's `status_text` starts with "planned change — …" |

#### `tunnels[]` — a tunnel (instance × upstream)

| Field | Type | What |
|---|---|---|
| `id` | string | `instance/upstream` — a stable row key |
| `instance`, `instance_address`, `node` | string | the instance, its service address and node |
| `upstream`, `title`, `hosting`, `city` | string | the upstream and server description (as in `upstreams[]`) |
| `expected_country` | string | the expected country from this instance's config (no upstream — as in `upstreams[]`) |
| `server` | object / null | the server as the instance sees it; `null` — not reported (no upstream, an older version, the key file was not accepted) |
| `server.host`, `server.port`, `server.source`, `server.is_name` | string, number, string, bool | as configured; `source`: `config` / `key_file` |
| `server.address` | string | `address:port` the tunnel works with (`""` — unknown) |
| `server.addresses` | [string] | the last successful name resolution |
| `server.resolved_at`, `server.resolve_error`, `server.resolve_error_at` | time / null, string, time / null | name resolution |
| `server.previous_address`, `server.changed_at`, `server.changes` | string, time / null, number | server address changes |
| `exit` | object / null | the exit; `null` — the instance did not report it (no upstream, an older version) |
| `exit.ip`, `exit.country`, `exit.colo` | string | `""` — unknown |
| `exit.detected_at`, `exit.age_seconds`, `exit.age_text` | time / null, number / null, string | when it was detected and the data age |
| `exit.stale`, `exit.country_mismatch` | bool | the data is stale; the country does not equal the expected one |
| `exit.error`, `exit.error_at` | string, time / null | the error of the last detection |
| `exit.previous_ip`, `exit.changed_at` | string, time / null | exit address change |
| `state` | string | `healthy`, `unhealthy`, `unavailable` (the tunnel is not up), `unknown` (the first probe has not completed), `absent` (the instance has no such upstream) |
| `healthy` | bool | healthy |
| `status_text` | string | "healthy, latency 44 ms", "unhealthy for 2m 5s: …", "tunnel is not up: …"; with stale data — "; data is stale (41s ago)" |
| `since`, `state_for_seconds`, `state_for_text` | time / null, number / null, string | since when and for how long the state has lasted |
| `latency_ms`, `latency_last_ms` | number / null, ms | probe latency: smoothed (EWMA) / of the last successful one |
| `last_probe_at`, `last_probe_ok_at`, `last_probe_fail_at` | time / null | the last probe, the last successful, the last failed |
| `probes_ok`, `probes_failed` | number | probes since start |
| `last_handshake_at`, `handshake_age_seconds` | time / null, number / null | the last handshake (informational) |
| `connections_active`, `connections_total`, `connections_failed` | number | connections through the tunnel |
| `bytes_in`, `bytes_out`, `tunnel_rx_bytes`, `tunnel_tx_bytes` | number, bytes | client traffic and traffic of the AmneziaWG device |
| `problem` | string | why the tunnel is not up |
| `last_error`, `last_error_kind`, `last_error_at` | string, string, time / null | the last error, its kind (`probe`, `connect`, `resolve`, `config`, `start`) and time |
| `stale`, `data_age_seconds` | bool, number / null | the instance's data is stale (unreachable or gone); the data age |

#### Connections in the contract

Fields are only added (schema v3). Without the controller's `accounts` block:
`accounts.enabled: false`, `upstreams[].agent: null`, and tunnels have an
`account` based on the instance's data (`file` or `managed` without
registration).

`accounts` (top level):

| Field | Type | What |
|---|---|---|
| `enabled` | bool | the `accounts` block is in the config |
| `cluster` | string | the cluster in the slot name |
| `leader`, `leader_note` | bool, string | this controller replica makes changes; why |
| `last_sync_at`, `syncs` | time / null, number | the last reconciliation; reconciliations since start |
| `interval_seconds`, `renew_interval_seconds` | number / null | `accounts.interval`, `renew_interval` |
| `servers`, `servers_reachable` | number | agents in the config / that answered |
| `tunnels_managed`, `tunnels_active` | number | tunnels on a managed key on reachable instances / of them in order (`active`) |
| `client_key_fingerprint` | string | the fingerprint of the controller's own pair (`tls.cert_file`) — agents in pinned/mixed mode pin it |
| `client_identity_kind`, `client_identity` | string; absent without the certificate (and from a controller older than 1.9.0) | how the agents are to recognise this controller, decided by its own certificate: `key` — by `client_key_fingerprint` (a self-signed certificate: the pair the operator creates, a pinned pair of the user's); `uri` / `cn` — by `client_identity`, the URI SAN (the first) or the Common Name of a certificate issued by a CA (its key changes with every reissue, so the fingerprint would stop working; the agent trusts that CA: `tls.mode` `ca` or `mixed`). A CA-issued certificate with neither is `key` |
| `register_command` | string; absent without the fingerprint | the command that registers this cluster at a bannin agent, run on the VPN server as root: `bannin client add -name <cluster> -key <fingerprint> -cluster <cluster> -max-slots <n> -source <address>` (`-uri <URI SAN>` or `-cn <CN>` instead of `-key` as `client_identity_kind` says), where `<address>` is the address the cluster connects from (the controller cannot know it: the public address of the nodes or of their NAT, as the server sees it; `bannin rejected` on the server lists the addresses its agent has just refused); `<n>` is `register_slots`. The `-update` commands of refusals and limit warnings repeat the identification of the client's entry as the agent tells it (`limits` `uri`, `cn`, `public_key_sha256`, agent 1.9.0+), else the controller's own |
| `register_slots` | number; absent without the fingerprint | the slot limit in `register_command`, suggested for this cluster's client at one agent: `max(2 × n, n + eligible nodes)` with `n` instances (count in fixed mode, the eligible nodes in daemonset mode) — `2 × n` while the nodes are unknown — at least 4, rounded up to a multiple of 4, at most 250; it only goes up while the controller runs, unless it falls to a quarter or less (`docs/operator.md`, "The limit the status suggests") |
| `client_cert_not_after`, `client_cert_self_signed`, `client_cert_error` | time / null, bool, string | the expiry of its own certificate, whether it is self-signed, a file read error |
| `agents_ca` | bool | an agents' CA is set (`tls.ca_file`) |
| `server_pins_file` | object / null | the fingerprints file (`null` — not set): `path`, `ok` (the last read succeeded), `loaded`, `loaded_at`, `upstreams` (upstreams in the file), `error`, `error_at` (an invalid file is not applied — the previous fingerprints stay in effect) |
| `leaving` | array; `[]` when none, `null` without the `accounts` block (absent from a controller older than 1.9.0) | servers taken out of the egress whose slots are being released (`accounts.leaving`, written by the operator; [Planned operations](#planned-operations), `server_removed`): `upstream`, `agent`, `since` (when it was taken out), `reachable`, `slots` (the cluster's slots there by the last list), `instances` (instances that still report the upstream: the release waits for them, at most 3 minutes from `since`), `released` (nothing of the cluster is left there that this controller can release: the operator drops the entry), `outcome` (`released`; `not_client` — the agent does not know the controller's key; `never_held` — it does not answer and the cluster has never had a slot there; `shared_agent` — the agent is the agent of a server in `servers`, a renamed server, whose slots these are; empty while it goes on), `text` |

`upstreams[].agent` — the server's bannin agent (`null` — it is not in `accounts.servers`):

| Field | Type | What |
|---|---|---|
| `url`, `reachable` | string, bool | the agent address; whether it answered in the last reconciliation |
| `version`, `server_name`, `fingerprint` | string | the agent version, the server name, the fingerprint of the server parameters |
| `slots`, `foreign_slots` | number | the cluster's own slots; slots of other clusters in the answer (there should be none) |
| `orphan_slots` | [object] | unused slots: `slot`, `reason`, `since`, `delete_at` (null — blocked), `blocked`, `last_handshake_at`, `planned` (the slot of a normally stopped instance — removed at once) |
| `lease_expires_at` | time / null | the nearest lease expiry among slots in use |
| `slots_expire_at` | time, absent | (since 1.9.0) only while the agent cannot be reached (or refuses this controller) and a slot of the cluster is known there: when the slots there expire unless the agent is reached (the agent's `expires_at`, else the last confirmation plus its lease) |
| `last_renew_at`, `renew_error` | time / null, string | the last successful renewal; the error of the last one |
| `last_ok_at`, `last_error`, `last_error_at` | time / null, string, time / null | the last successful poll; the error of the last one |
| `unreachable_since`, `attempts`, `next_try_at` | time, number, time; absent while the agent answers | the current outage: the first failed attempt, the number of failed attempts since then, the earliest time of the next attempt — it is made by the first reconciliation at or after it ([Retries after an agent failure](#retries-after-an-agent-failure)) |
| `refused` | string; absent while the agent answers, when it cannot be reached at all, and with a join token | the agent answers but does not let the controller in: `key` (the controller's key is not registered), `source` (the address the controller connects from is not admitted) — see `not_registered_at_agent`, `agent_source_not_admitted` |
| `slot_refusals` | [object] | the agent lets the controller in but refuses slots, one entry per cause: `kind` (the issue kind: `agent_slot_limit`, `agent_cluster_not_allowed`…), `code` (the agent's error code), `instances`, `text` (as in `issues[]`). Empty: it refuses none |
| `limit_warnings` | [object] | a limit at the agent lower than what this egress may need, before it is hit: `kind` (`agent_slot_limit_low`, `agent_server_slots_low`), `text`. Empty: the limits are enough |
| `limits` | object / null | the controller's registration at the agent and the slot limits, as the agent's list tells them (`null` — an agent older than 1.8.0-rc.17, or not reachable): `client`, `clusters`, `max_slots` (`clients[].max_slots`; 0 — none of its own), `slots` (slots of the client's clusters), `server_max_slots` (`peers.max_slots`), `server_slots` (all clients), `read_only` |
| `trust_mode` | string | how the agent is verified according to the config: `ca` (CA), `pin` (fingerprint), `ca+pin` (either — a transition), `none` (no way — there will be no connection) |
| `pins` | [string] | pinned fingerprints of the agent key (`servers[].pins` and the entry in the fingerprints file) |
| `verified_by`, `verified_at` | string, time / null | how the agent was accepted in the last successful handshake: `ca` / `pin`; `""` — no handshakes yet |
| `key_fingerprint` | string | the key the agent presented in the last successful handshake (`sha256:…`, as `bannin keygen`/`bannin check` print it) |
| `rejected_key_fingerprint`, `rejected_at` | string, time / null | the last handshake was rejected: which key the agent presented (compare with the pinned one); `""` — not rejected |
| `server_info_at` | time / null | when the server information was read (`version`, lease term); `version` is updated after an agent update (a new connection) and at least every 5 min |
| `lease_ttl_seconds` | number / null | the agent's slot lease term; `null` — not known (the server information has not been read yet) |
| `renew_interval_seconds` | number / null | the effective renewal interval for this agent |
| `live_at` | time / null | when live slot data (handshakes) was last read as a list |
| `join` | object / null | registration with a join token (`null` — `join_token_file` is not set for the server): `state` (`""` — the agent knows the controller or nothing was attempted, `joined` — the agent registered the controller's key with the token, `failed` — the agent refused it), `at`, `code` (the agent's error code: `invalid_join_token`, `forbidden_cluster`, `join_conflict`, `join_unavailable`, `not_found` for an agent without the endpoint, …; `join_token_unreadable` is the controller's own: the token file exists but cannot be read), `error` (text), `source` (`self` / `leader` / `unknown`). Kept in memory: a restarted controller shows `""`. Never the token |

`tunnels[].account` — the tunnel's connection (`null` — the instance has no
such upstream or runs an older version):

| Field | Type | What |
|---|---|---|
| `key_source` | string | `file` / `managed` |
| `state` | string | `file`; for `managed`: `active` (a slot with the instance's current key, the instance has the parameters), `pending_registration`, `pending_delivery`, `rejected` (the instance rejected the parameters), `unknown` (the agent was not polled, no agent, the manager is disabled) |
| `status_text` | string | the same in words, with the reason |
| `slot`, `public_key`, `address` | string | the slot at the agent, the instance's public key, the instance's address in the server's network |
| `registered` | bool / null | the agent has the slot with the instance's current key; `null` — unknown |
| `delivered` | bool | the instance has this slot's parameters and the current fingerprint |
| `registered_at`, `confirmed_at`, `lease_expires_at` | time / null | slot creation, the last confirmation, lease expiry (according to the agent) |
| `params_received_at`, `waiting_since` | time / null | when the instance received the parameters; since when it has been waiting |
| `last_error`, `last_error_at` | string, time / null | the last registration or delivery error (on the leader controller replica); the whole text in one line — multiple errors separated by "; " |
| `refused` | string; absent unless refused | the agent knows the controller but refuses this slot: the issue kind of the cause (`agent_slot_limit`…, see `upstreams[].agent.slot_refusals`); `status_text` says it in words |

**Multi-line texts.** An instance answers invalid parameters with all
validation errors at once, separated by line breaks (the order is stable — by
parameter name; the full text is in the instance's `last_rejected_error`). All
of the controller's summary texts — `issues[].text`, `problems`, `notes`,
`reason`, `status_text`, the text view — are one line: the first error and
"… and N more". Detailed fields (`tunnels[].account.last_error`,
`tunnels[].last_error`, `tunnels[].problem`, `upstreams[].last_error`,
`upstreams[].agent.last_error`, `controller.config_error`,
`instances[].poll_error`, `instances[].reload.last_error`) hold the whole text,
with line breaks replaced by "; ".

The text view has an "agents" block: the role of the controller replica, the
reconciliation age, one line per agent (✅/🔴, version, how it was verified —
"by pinned key sha256:…" / "by CA", slots, extra slots, lease until, renewed;
for an unreachable one — which key the agent presented, if the handshake was
rejected) and ⚠️ lines for tunnels on a managed key that are not `active`.

Metrics: `watari_controller_accounts_leader`, `watari_controller_accounts_agent_up{upstream}`,
`watari_controller_accounts_slots{upstream,kind=own|orphan}`,
`watari_controller_accounts_lease_remaining_seconds{upstream}`,
`watari_controller_accounts_last_renew_timestamp_seconds{upstream}`,
`watari_controller_accounts_tunnels{state}`,
`watari_controller_accounts_operations_total{upstream,op=list|server|register|deliver|renew|delete|get|join|metrics,result=ok|error}`
(`get` — a follower replica reading one slot; `metrics` — reading the
agent's metrics, below); since 1.10.0 also
`watari_controller_accounts_agent_refused{upstream,reason=source|key}` (1 for
the current refusal, see `refused` above),
`watari_controller_accounts_slot_refusals{upstream,kind}` (instances whose
slots the agent refuses, by the issue kind of `slot_refusals`),
`watari_controller_accounts_agent_slots{upstream,scope=client|server}` and
`watari_controller_accounts_agent_slots_limit{upstream,scope=client|server}`
(from `limits`: this cluster's and the server's; no limit series where
there is no limit), and
`watari_controller_accounts_client_certificate_not_after_timestamp_seconds`
(the controller's client certificate, `client_cert_not_after`).

**The agents' metrics.** The replica that leads the connection manager
reads each agent's `GET /v1/metrics` (bannin 1.10.0 and newer: the agent's
health and this cluster's own figures, on the mTLS API the manager already
uses) at most once a minute, after a successful list, and serves the
answer on its `/metrics` with the label `upstream`: `bannin_build_info{version}`,
`bannin_read_only`, `bannin_slots`, `bannin_slots_limit`,
`bannin_reconcile_total{result}`,
`bannin_reconcile_last_success_timestamp_seconds`, `bannin_drift{kind}`,
`bannin_tls_certificate_not_after_timestamp_seconds`, `bannin_client_slots`,
`bannin_client_slots_limit`, `bannin_client_operations_total{op,result}`,
`bannin_client_rejected_total{reason}`. Only these names with exactly
these labels pass, at most 200 series per agent; an answer older than five
minutes is no longer served, and a follower serves none: the series
carry the leader's `pod` and move to another pod when the leader changes
(query them by the object, never by `pod`; counters merged across the
pods before `rate`, see docs/operator.md, "Metrics"). An agent without
the endpoint (1.8.0 to 1.9.x) answers 404: it gives no agent metrics, is
not counted as an error, and is asked again only when its version changes
(or after an hour).

#### The `matrix[instance][upstream]` cell

Four fields: `state` (as in `tunnels[]`), `healthy`, `latency_ms`
(smoothed latency or `null`), `stale` (the instance's data is stale); since
1.9.0 also `conn` (connections over the last hour, see
[Connection statistics per server](#connection-statistics-per-server)) when
the instance reports them and its data is fresh.
Everything else about the tunnel is in `tunnels[]` (`id` = `instance/upstream`).

#### `controller`

`version`, `started_at`, `object_uid` (since 1.9.0: the UID of the
Egress object this controller serves, the configuration's `object_uid`; `""`
— not configured), `poll_interval_seconds`, `stale_after_seconds`,
`unknown_after_seconds`, `last_poll_age_seconds` (the age of `last_poll_at`;
`null` — no cycles yet), `polls` (cycles since start), `degrade_on`
(`verdict.degrade_on`), `discovery` (`mode` dns|static, `dns` — `""` with
static, `port` — `null` with static, `port_name`, `addresses`, `last_error`,
`srv_error` — why there are no names from SRV), `config_error` (a new config
was not applied — the previous one is working), `config_unknown_keys` (added
later: the keys of the active config this version does not know and skips;
`[]` — none). `instances[].reload.unknown_config_keys` is the same for an
instance (absent when there are none).

Added (additions only): `replica` — the controller replica that built the
answer (pod name); `role` (`single` / `leader` / `follower` / `unknown` — not
elected yet), `leader` (makes changes: `single` or `leader`) and `leader_note`
— a single role indicator (election by `leader.go` once per poll cycle);
`config_hash` ("sha256:…" of the file of the effective config),
`config_loaded_at`; `config_consistent`, `config_note` — whether all replicas
that answered have the same config, or which differ; `replicas[]` — this
replica and the polled ones (`replica`, `address`, `self`, `leader`, `version`,
`config_hash`, `ok`, `error`, `fetched_at`, `age_seconds`); `leader_state` —
where the leader's information in this answer comes from (`source`: `self` /
`leader` / `unknown`, `replica`, `address`, `fetched_at`, `age_seconds`,
`error`, `fields` — which fields were substituted). Source marks on substituted
fields: `tunnels[].account.last_error_source`, `upstreams[].agent.renew_source`,
`scaling.plan_source`, `scaling.actions_source`, `alert.last_sent_source`. The
`GET /v1/replica` endpoint on the same port is the replica's own state for the
other replicas ("Two controller replicas" in [Alert](#alert)). At the
end of the text view there is a line "answered by controller replica …
(role) · config …" with ⚠️ when the configs differ or the leader's information
is unknown.

### `GET /check`: yes/no for automation

200: the condition is met; 503: it is not (including `unknown`); 400: an
invalid or unknown parameter (the answer lists the known ones, those of the
table below; before 1.9.0 an unknown one was ignored); 429: too many concurrent waits. Body (real output, a
local run, `?instance=watari-0&level=degraded`; only the first entry of
`selection.issues` is shown):

```json
{
  "pass": false,
  "verdict": "critical",
  "reason": "no healthy tunnel on any instance",
  "level": "degraded",
  "selection": {
    "instance": "watari-0",
    "upstream": "",
    "verdict": "critical",
    "reason": "not ready: no healthy tunnels",
    "issues": [
      {
        "severity": "degraded",
        "kind": "instance_not_ready",
        "instances": ["watari-0"],
        "upstreams": [],
        "text": "watari-0 is not ready: no healthy tunnels"
      }
    ],
    "problems": ["watari-0 is not ready: no healthy tunnels", "vpn-1 is unhealthy on all instances", "vpn-2 is unhealthy on all instances", "vpn-3 is unhealthy on all instances"],
    "notes": [],
    "tunnels_healthy": 0,
    "tunnels_total": 3
  },
  "unmet": ["verdict is critical, ok or degraded required"],
  "rollout_in_progress": false,
  "waited_seconds": 0,
  "timed_out": false,
  "generated_at": "2026-12-09T16:44:00.750927Z"
}
```

| Parameter | Meaning |
|---|---|
| `level=ok` (default) | verdict `ok` is required |
| `level=degraded` | `degraded` is enough: "the egress works" rather than "everything is perfect" |
| `instance=<name>` | check a single instance: `level` is compared with the verdict of the per-instance selection (`ok` means ready with all its tunnels healthy), not with the cluster-wide verdict; an unknown instance is an unmet condition (503; with `wait`, wait until it appears) |
| `upstream=<name>` | the same for an upstream (can be combined with `instance`: a single tunnel) |
| `version=<v>` | without `instance`: all expected instances are reachable and run version `v`; with `instance`: that particular instance is reachable and runs version `v` |
| `converged=1` | all expected instances are reachable and run the same version (always about all of them) |
| `settled=1` | no planned changes (`changing: false`): for automation that needs "everything is finished" rather than "it works". Not checked by default: `/check` without this parameter answers as before (during a planned change within its time limit the verdict is `ok`, so 200). The response has a `changing` field |
| `rollout=canary` | rollout: the canary on the new version has passed verification (the rollout is awaiting promotion, moving on, or finished) |
| `rollout=done` | the rollout is finished: all instances run the version from git, phase `done` or `idle` |
| `release=<version>` | git (under the operator: the Egress object) has exactly this version (image tag, digest or image reference); together with `rollout=`: "the canary / the whole rollout of exactly this version". The response has a `rollout_phase` field |
| `wait=2m` | wait up to this long until the condition is met (rechecked after every poll cycle); the limit is `check.max_wait` (10 min); on expiry, 503 with `timed_out: true`; if the client closes the connection, the wait stops. At most `check.max_waiters` (64) requests wait at the same time; beyond that, 429 with `Retry-After` |
| `lang=en\|ru` | language of the human-readable fields (`reason`, `text`, `problems`, `notes`, `unmet`); without it, `Accept-Language`, then the controller language. Does not affect the result |

With `unknown` (the controller does not know the state) `/check` always
returns 503 with `unmet: ["state unknown: …"]`: unknown does not mean "yes".

Languages. Human-readable fields (`reason`, `issues[].text`, `problems`,
`notes`, `unmet`) are rendered in the request language: `?lang=en|ru`, then
`Accept-Language`, then the controller language (`language`); the response
carries `Content-Language` and `Vary: Accept-Language`. Machine fields
(`pass`, `verdict`, `level`, `kind`, `severity`, `rollout_phase`, field
names) are never translated: automation should look at them and at the HTTP
code, not at the texts. See [Languages](#languages).

Rollout (driven by the controller, see [Rollout](#rollout)), from inside the
cluster:

```sh
C=http://watari-controller.watari.svc.cluster.local:9090
# 1. git announced v1.5.0 (deploy job): wait until the canary is updated and verified
curl -fsS "$C/check?rollout=canary&release=v1.5.0&wait=10m"
# 2. optionally: the others are not hurt, the egress as a whole works
curl -fsS "$C/check?level=degraded"
# 3. after promotion (promote job): wait for the end of the rollout and for everything to be fine
curl -fsS "$C/check?rollout=done&release=v1.5.0&level=ok&wait=10m"
```

`version=` and `converged=1` look at what the instances report (their
build), whoever replaces them. Any other parameter is answered with 400 and
the list of the known ones: a misspelt condition does not pass silently.

Through `kubectl get --raw` a long `wait` runs into the API server request
timeout (usually 60 s); for long waits, call from inside the cluster.

### Other endpoints

- `GET /` and `GET /status?format=text`: a table. The verdict on top (✅ ok,
  ⚠️ degraded, 🔴 critical, ❓ unknown), instances as rows, upstreams as
  columns; ✅ healthy, 🔴 unhealthy or the tunnel is not up, ⚠️ no data /
  first probe / stale; below: upstreams with their state, a "servers" block
  (the server address and what it resolves to, the exit: address, country,
  node and age, hosting, city, expected country; discrepancies on separate
  lines with ⚠️), problems and notes. A selection works as in JSON and is
  shown as a "selection …" line under the header. The text follows the
  request language like JSON (`?lang=`, `Accept-Language`, controller
  language). Example (the same local run):

  ```
  🔴 watari: CRITICAL — no healthy tunnel on any instance
  2026-12-09 16:44:00 UTC · instances 3/3, ready 0 · versions: dc47a649×3 · rolling update: no

  instance   ready  version   data    vpn-1  vpn-2  vpn-3
  watari-0   🔴     dc47a649  0s      🔴     🔴     🔴
  watari-1   🔴     dc47a649  0s      🔴     🔴     🔴
  watari-2   🔴     dc47a649  0s      🔴     🔴     🔴

  upstreams:
    🔴 vpn-1 (VPN-01), HostCo / Amsterdam / NL: unhealthy on every instance (0 of 3); error (watari-2): config: key file is unreadable: no such file
    🔴 vpn-2 (VPN-02), HostCo / Stockholm / SE: unhealthy on every instance (0 of 3); error (watari-2): config: key file is unreadable: no such file
    🔴 vpn-3 (VPN-03), HostCo / Paris / FR: unhealthy on every instance (0 of 3); error (watari-2): config: key file is unreadable: no such file

  servers:
    vpn-1 (VPN-01): exit unknown; HostCo, Amsterdam, expected NL
    vpn-2 (VPN-02): exit unknown; HostCo, Stockholm, expected SE
    vpn-3 (VPN-03): exit unknown; HostCo, Paris, expected FR

  problems:
    - no healthy tunnel on any instance
    - watari-0 is not ready: no healthy tunnels
    - watari-1 is not ready: no healthy tunnels
    - watari-2 is not ready: no healthy tunnels
    - vpn-1 is unhealthy on all instances
    - vpn-2 is unhealthy on all instances
    - vpn-3 is unhealthy on all instances
  ```
- `GET /healthz`: 200 while the poll loop runs; 503 if no cycle has
  completed for longer than `poll.unknown_after` (before the first cycle,
  counted from start). Liveness probe: a hung controller is restarted. With
  `object_uid` set, the answer carries it in the header `X-Watari-Object-Uid`
  (since 1.9.0): the leader election does not take a replica of another
  object for a peer.
- `GET /readyz`: 200 after the first completed poll cycle, **successful or
  not**: even when all instances are down, the controller stays in the
  Service and answers `critical`. Readiness probe.
- `GET /metrics` (also the only endpoint of the metrics port,
  `metrics_listen`: a separate read-only port that can be opened to
  Prometheus while the service port stays closed):
  `watari_controller_verdict` (0 ok, 1 degraded, 2 critical,
  3 unknown; alert on `>= 2`), `watari_controller_issues{severity}`,
  `watari_controller_instances{kind=expected|visible|reachable|ready|missing}`,
  `watari_controller_instances_expected_pending` (1.10.0; 1 while
  `summary.instances_expected_pending`: `kind="expected"` is not reliable then),
  `watari_controller_upstream_healthy{instance,upstream}`,
  `watari_controller_upstream_healthy_instances{upstream}`,
  `watari_controller_upstream_state{upstream,state}`,
  `watari_controller_instance_reachable|ready|poll_error|data_age_seconds{instance}`,
  `watari_controller_rollout_in_progress`, `watari_controller_polls_total{result}`,
  `watari_controller_check_waits_total{result=pass|timeout|cancelled|rejected}`,
  `watari_controller_config_reloads_total{result}`,
  `watari_controller_last_poll_timestamp_seconds`, `watari_controller_build_info{version}`,
  `watari_controller_tunnels{state}` (pairs by state),
  `watari_controller_upstream_discrepancy{upstream,kind}` (1/0 for each kind of discrepancy),
  `watari_controller_upstream_exit_info{upstream,exit_ip,country}` (the value is how many instances see it),
  `watari_controller_instance_node_info{instance,node}`, the connection statistics
  `watari_controller_tunnel_*{instance,upstream}` and `watari_controller_upstream_stands_out{upstream,kind}`
  (see [Connection statistics per server](#connection-statistics-per-server)), the
  scaling and rollout series `watari_controller_scaling_*`,
  `watari_controller_rollout_phase{phase}`, `watari_controller_rollout_copies{kind}`,
  `watari_controller_planned_changes{overdue}`, the alert's
  `watari_controller_alert_*`, and those of the connection manager and the
  agents (below). The `instance` label is the pod name from the first cycle
  on (SRV); every series with it also has `watari_instance` with the same
  value (since 1.10.0): a scrape gives each target an `instance` label of
  its own and renames this one to `exported_instance` unless `honor_labels`
  is set, while `watari_instance` keeps its name. Metric names, labels and
  HELP texts are English and do not depend on the language.

  Collection, the dashboard and the alerts: `docs/operator.md`, "Metrics"
  and "Alerts". The controller does not duplicate per-tunnel latencies or
  traffic and connection counters in its metrics: every instance has them
  (`watari_upstream_*`); the controller adds only what a single instance does
  not have: the combined state, the comparison of instances, discrepancies.

### Controller configuration

A separate file (`-config`, default `/etc/watari-controller/controller.yaml`);
for `controller -check` an unknown key is an error, and all errors are
reported at once; the running controller skips unknown keys with a warning
(`controller.config_unknown_keys`, note `config_unknown_keys`; see
"Configuration"). It is
re-read every `reload.interval`; with the environment variable
`WATARI_CONFIGMAP` (`namespace/name` or `name`: the ConfigMap the file is
mounted from, its key is the file's base name) the controller also watches
that ConfigMap through the Kubernetes API (`scaling.kubernetes` access,
else from inside the cluster; `configmaps` list/watch) and applies a change
within seconds instead of when the kubelet refreshes the file (a minute or
more). While the API delivers it, the file is not used; the file stays the
start-up source and the fallback while the API is unreachable or forbids
it, and a content already delivered through the API is not applied again
from the file (so a lagging file never steps the configuration back). The
same rules apply to both; an invalid file is not applied (log,
`controller.config_error`, note `controller_config_error`,
`watari_controller_config_reloads_total{result="error"}`); `listen` and
`metrics_listen` change only with a restart.

`object_uid` (since 1.9.0; the operator writes it, a hand-made
configuration leaves it out): the UID of the Egress object the controller
serves. An object deleted and created again under the same name gets objects
with the same names, and the previous object's pods terminate for up to
their grace period behind the same Services. With `object_uid` the
controller reports it (`controller.object_uid`, `/healthz`), the operator
takes the object's state only from a controller that reports this UID (or
none: older than 1.9.0), the replicas of another object are not peers
in the leader election, and — with a `scaling` block — the controller does
not poll an instance pod whose owner is a StatefulSet (or the instances'
DaemonSet) of that name other than its object's (logged once per address:
"instance address of another object of the same name"), nor takes such a
StatefulSet for its own; the first poll cycle waits up to 3 s for those
lists. While the lists are not taken yet (a new
controller pod that the network admits to the API late), the instances are
not polled at all — for at most the startup window (`poll.stale_after`),
then every instance found is polled as without the lists — and a
StatefulSet not known yet for that reason counts as a new object's: the
first answers the controller reports are always its own instances', and a
recreated object is `unknown` (`no_answer_yet`, `tunnels_starting`) until
they answer, never `critical` for the previous object's pods (round 4).
A controller never takes a configuration whose `object_uid` differs from
its own (since 1.9.1): the re-created object's ConfigMap has the same name
and reaches the previous object's terminating controller pods too; that
pod keeps its own object's configuration (logged once: "configuration of
another object of the same name") instead of acting with the previous
object's client key as the new object's controller.

`object_created` (since 1.9.1; the operator writes it — the Egress
object's `creationTimestamp`, RFC 3339; a controller older than 1.9.1 skips
the key with the unknown-keys warning): while the pod lists are not taken
yet, a controller with it does not wait for them; it polls the instances
and takes the answer of an instance started (`started_at`) at or after the
object's creation — no pod of a previous object of the same name starts
after that object is gone. An instance started before it is a previous
object's pod: its answer is not taken (logged once per address: "instance
started before this object was created"); an instance that does not answer
waits for the lists as above. A controller restarted in a running object
(an operator update) thus sees its instances, and the canary, from its
first poll cycle rather than after the startup window; when the lists are
taken, the log says after how long. Example: `deploy/k8s/controller.yaml`
(a test checks it).

```yaml
log_level: info
language: en                   # en | ru: texts of /status, /check, the web UI and the alert; "" = en (see "Languages")
listen: ":9090"
metrics_listen: ""             # metrics port: only GET /metrics; "" = off; its port must differ from listen and ui.listen
expected_instances: 3          # = StatefulSet replicas; not set with a scaling block (derived from it)
upstreams:                     # expected upstreams and their order; name only
  - name: vpn-1
discovery:
  dns: watari-headless.watari.svc.cluster.local.   # or static: ["127.0.0.1:9090", …]
  port: 9090
  port_name: admin             # Service port name for SRV (pod names); "" = no SRV
poll:
  interval: 5s
  timeout: 3s                  # not more than interval
  stale_after: 0s              # 0 = three intervals
  forget_after: 10m
  unknown_after: 0s            # 0 = 3 × interval; not less than interval + 2 × timeout
check:
  max_wait: 10m                # limit for /check?wait (not more than 1h)
  max_waiters: 64              # concurrent waits; beyond that, 429
verdict:
  degrade_on: []               # kinds of discrepancy that turn the verdict into degraded
reload:
  interval: 5s
replicas:                      # controller replicas: the leader sends the alert and makes agent changes
  dns: ""                      # headless Service of the replicas; "" = alert.peers.dns
  port: 9090
accounts:                      # managed connections; no block = observation only
  cluster: cluster-a          # required: the cluster in the slot name (allowed for the certificate on the agent)
  instance_prefix: watari      # expected slots watari-0 … watari-(expected_instances-1)
  tls:                         # files are re-read on the fly
    cert_file: /etc/watari-controller/peers-tls/tls.crt   # required: our own pair (from the CA or watari controller keygen)
    key_file: /etc/watari-controller/peers-tls/tls.key
    ca_file: /etc/watari-controller/peers-tls/ca.crt      # agents' CA; optional if every server has fingerprints
    server_pins_file: ""       # file "upstream: [sha256:…]": fingerprints of the agents' keys, re-read on the fly
  servers:                     # at least one is required, unless leaving has one (the last server taken out)
    - upstream: vpn-1          # upstream name on the instances
      agent: "https://vpn-1.example.net:7443"
      server_name: ""          # name in the agent's certificate for CA verification; "" = from agent
      pins: []                 # fingerprints of the agent's key (sha256:…); combined with the file
      join_token_file: ""      # file with a one-time join token (bannin token create): presented once when the
                               # agent does not know the controller's key; read when needed, absent/empty = none
      held: false              # slots of the cluster were seen at this agent (the operator writes it on deletion from
                               # status.peers.slotsHeldAt): decommission waits for this agent while it does not answer
  interval: 30s                # reconciliation
  renew_interval: 1h           # lease renewal (1m … 6h)
  orphan_after: 30m            # an unused slot is deleted after this (not less than 1m)
  active_handshake: 3m         # a slot with a recent handshake is not deleted
  pending_grace: 2m            # waiting for registration longer than this = account_pending (not less than interval)
  request_timeout: 15s         # one request to an agent or an instance
  retry_max: 1m                # backoff limit for retries after errors of an agent or an instance: interval, ×2, … retry_max
                               # (not less than interval; see "Retries after an agent failure")
  label: ""                    # slot label on the agent
  decommission: false          # release every slot of the cluster, register nothing (the operator, on deletion); done
                               # (/status accounts.decommissioned) when every agent has released them, refuses the key
                               # (it owns nothing there), or does not answer and never had a slot of the cluster (held);
                               # the leaving servers are released with the rest
  leaving: []                  # servers taken out of the egress (the operator writes them): the fields of servers[]
                               # (no join) and since (RFC 3339, when it was taken out). Nothing is registered or renewed
                               # there; once no instance reports the upstream (at most 3m after since) every slot of the
                               # cluster there is released; /status accounts.leaving. An upstream also in servers (added
                               # back) is a server again; an agent of a server in servers (renamed) releases nothing
ui:                            # web UI, read-only (see "Web UI"); no block = off
  enabled: false
  listen: ":8080"              # a separate port
  password_file: /etc/watari-controller/ui/password
  session_secret_file: /etc/watari-controller/ui/session-secret
scaling:                       # number of instances; no block = not managed (see "Scaling")
  mode: fixed                  # fixed | daemonset
  count: 3
  manage: false                # false = dry run
  # the rest is in "Modes: fixed and daemonset" and "Planned operations": daemonset,
  # switch_grace, respect_capacity, start_grace, stop_grace, maintenance_grace,
  # recent_keep, config_wait
rollout:                       # rollout driven by the controller ("Rollout"); no block = defaults
  promote: manual              # manual | auto | "<version>" = promotion of this version (written by the CI promote job)
  promote_source: ""           # where a person sets promote, for the texts: "" = in this file; spec | annotation = on the Egress object (spec.rollout.promote or the <group>/promote annotation), set by the operator
  soak: 2m                     # how long the canary must stay healthy (10s … 24h)
  pause: 30s                   # how long each next instance must stay healthy before the following one (0 … 1h)
  verify_timeout: 10m          # not healthy within this time: the rollout stops, degraded (1m … 2h)
  min_available: 0             # healthy instances while the next one is recreated; 0 = all the others (N-1)
  canary: ""                   # which instance to update first; "" = the rule (highest ordinal / last by node name)
```

`language` (`en` or `ru`, empty means `en`) is the controller language:
the default language of `/status`, `/check`, the text table, the web UI and
the alert. The `-lang` flag and the `WATARI_LANG` variable take precedence
over it; an HTTP request can ask for its own language. `alert.language`
(see [Alert](#alert)) sets the alert language separately. An invalid value
is a config error. Details: [Languages](#languages).

The former description-override fields of upstreams (`title`, `hosting`,
`city`, `country`, `exit_ip`, `location`) have been removed and produce an
**error** with an explanation ("fields title, location were removed in
version 3: the server description is set in the egress configuration…")
instead of being silently ignored: silently ignoring them would leave the
operator believing the label still applies. The production controller config
contains only names, so no change is needed; an invalid file is not applied
on reload (the previous one keeps working), and at start the pod does not
start, so it is visible at once.

`watari controller -check -config …` checks the file without the network
(neither DNS nor the instances are queried): 0 means valid, 1 means errors
(all at once).

`verdict.degrade_on` is empty by default: discrepancies (including the exit
country) do not affect the verdict. Enabling, for example,
`[country_mismatch]` is the owner's decision.

### Alert

The instances themselves cannot report that **none** of them has tunnels
(instance notifications go through their own tunnels). The controller
reports this.

**When.** The verdict `critical` (no healthy tunnel on any instance **or**
no instance answers, including all of them in CrashLoop) lasts longer than
`alert.hold` (60 s): 🚨 outage. A verdict other than `critical` lasts `hold`:
✅ recovery. While the outage lasts, 🚨 "still unavailable" every
`alert.repeat` (30 min; `0s` means no repeats). The decision is made only on
completed poll cycles: `unknown` (the controller has just started, the loop
is stuck, the cluster awaits its registration at an agent, the tunnels are
starting) is not an outage, and a cycle with `unknown` restarts the count of
`hold` (since 1.9.0): the time spent waiting never counts towards it,
so the first `critical` after a long wait is not an outage at once. A short
`critical` (less than `hold`) is not reported.

Texts (as with instances: icon, prefix, what happened, what is seen, UTC
time). The language is `alert.language`, or the controller `language` when
it is empty; times and durations are formatted in the same language:

```
🚨 cluster-a: egress is unavailable — no healthy tunnel on any instance.
Since 2026-12-09 12:00:00 UTC (1m 1s); instances answering 2 of 2, ready 0; tunnels healthy 0 of 4.

✅ cluster-a: egress works again. It was unavailable from 2026-12-09 12:00:00 UTC to 2026-12-09 12:33:01 UTC (33m 1s).
Now: instances ready 2 of 2, upstreams healthy on all 2 of 2; instances answering 2 of 2, ready 2; tunnels healthy 4 of 4.
```

If the alert never got through, the recovery is a single message "was
unavailable from … to …" with the remark "Failed to report the outage in
time". The recovery message is silent.

**How it is sent: paths are tried until Telegram answers.** Order:

1. `egress_pod`: the HTTP proxy of each watari instance at its pod address
   (from discovery), port `paths.proxy_port` (8888), in case the outage is
   partial;
2. `egress_service`: the shared proxy address (`paths.egress_service`);
3. `direct_dns`: directly from the cluster, bypassing egress: every address
   (A and AAAA) that `api_host` (`api.telegram.org`) currently resolves to;
4. `fallback`: directly to the fallback addresses `paths.fallback_addresses`;
   by default `149.154.166.110`, `149.154.167.220`, `2001:67c:4e8:f004::9`:
   addresses of `api.telegram.org` (DNS, December 2026), all from Telegram
   networks (AS62041) published at https://core.telegram.org/resources/cidr.txt
   (`149.154.160.0/20`, `2001:67c:4e8::/48`);
5. `proxy`: additional HTTP proxies `paths.proxies` (`http://host:port` or
   `https://host:port`; an address with credentials, `user:password@`, is
   refused: the configuration is shown in the web UI).

Direct paths always use TLS with SNI and Host `api_host` and normal
certificate verification: a response from someone else's address cannot be
forged. One attempt lasts `attempt_timeout` (5 s); the next path starts
right after the previous one fails or, if it stays silent, after `stagger`
(1 s); at most `parallel` (3) at a time; a round lasts no longer than
`round_timeout` (30 s). The first Telegram 200 ends the round and the other
attempts are cancelled, so there is one message (a duplicate is possible
only if a cancelled attempt had already reached Telegram). A rejection by
the Bot API itself (4xx in JSON: wrong token or chat) also ends the round,
since other paths would get the same answer; the next attempt is after
`retry_max`. If no path worked, the round is repeated with a backoff of
`retry_min` (15 s), doubling up to `retry_max` (5 min), while the outage
lasts.

**Two controller replicas.** There is no shared storage, and the sending
replica is chosen without the Kubernetes API. Replicas find each other
through the DNS of their headless Service (`alert.peers.dns`,
`watari-controller-headless`); the replica with the **lowest address among
those answering `/healthz`** sends (its own address comes from the pod's
interfaces). Before each round a replica polls `/healthz` of the replicas
with lower addresses: if one of them answered 200, it stays silent (but
remembers the outage), otherwise it sends. A DNS error means send. If the
sending replica disappears in the middle of an outage, the other one reports
the outage itself (a duplicate is possible, silence is not).
`peers.dns: ""` means there is a single replica. The same choice
(`leader.go`) decides which replica makes changes on bannin agents (see
[Managed connections](#managed-connections)); the replicas' address can also
be set in `replicas.dns` (it then takes precedence over `alert.peers.dns`).

**The token** is read only from a file (`alert.token_file`, a secret; read
on every send) and never appears in the log, `/status`, metrics or error
texts (the URL with the token is scrubbed from HTTP client errors; tests
check this).

**`/status` → `alert`:** `enabled`; `active`, `active_since`: the outage as
the alerter sees it; `critical_since`: continuous critical (even before
`hold`; an `unknown` verdict ends it); `sender`, `sender_note`: whether this replica sends and why;
`pending` (`alarm` | `repeat` | `recovery` | `""`), `next_attempt_at`;
`last_sent_at`, `last_sent_kind`, `last_path` (`kind`, `address`, without
the token); `last_error`, `last_error_at`. Metrics:
`watari_controller_alert_attempts_total{path,result=ok|error|rejected}`,
`watari_controller_alert_messages_total{kind,result=sent|failed}`,
`watari_controller_alert_active`.

**Test without an outage:** `watari controller -notify-test -config …`
sends a test message through the same sequence of paths, in the alert
language; prints each attempt and the path that worked (the token is not
printed); exit code 0 means sent, 1 means not sent. Example (locally,
without watari instances or tunnels, with a deliberately wrong token:
Telegram answers 401 and the round ends there):

```
  egress_pod     127.0.0.1:18880                          error: Service Unavailable
  egress_service 127.0.0.1:18881                          error: Service Unavailable
  direct_dns     149.154.166.110:443                      error: Bot API response: HTTP 401: Unauthorized: invalid token specified
notification test: direct_dns 149.154.166.110:443: Bot API response: HTTP 401: Unauthorized: invalid token specified
```

`watari controller -check` also checks the `alert` block (without the
network and without reading the token file).

**Limitations.** If Telegram cannot be reached from the cluster at any
address and all tunnels are down, the message goes out only after recovery
(as a single "was unavailable from … to …" message). If both controller
replicas (or the nodes of both) are down, there is nobody to send. A
controller restarted in the middle of an outage reports it once more (after
`hold` from start): the state is kept in memory.

Configuration (defaults):

```yaml
alert:
  enabled: false
  language: ""                   # en | ru; "" = the controller language
  token_file: ""                 # required when enabled
  chat_id: ""                    # required when enabled
  thread_id: 0
  prefix: watari
  hold: 60s
  repeat: 30m                    # 0s = no repeats, otherwise not less than 1m
  attempt_timeout: 5s
  stagger: 1s
  parallel: 3
  round_timeout: 30s
  retry_min: 15s
  retry_max: 5m
  api_host: api.telegram.org
  api_port: 443
  paths:
    egress_pods: true
    proxy_port: 8888
    egress_service: "watari.watari.svc.cluster.local.:8888"   # "" = none
    direct_dns: true
    fallback_addresses: ["149.154.166.110", "149.154.167.220", "2001:67c:4e8:f004::9"]   # address or address:port
    proxies: []                  # http://host:port, no user:password@
  peers:
    dns: ""                      # headless Service of the controller replicas; "" = a single replica
    port: 9090
```

### Web UI

An optional controller page, **read-only**: everything that is in
`/status`, plus the effective configuration without secrets (values of
keys like `password`, `token`, `key` are hidden; an address with
credentials, `scheme://user:password@host`, is shown without them
whatever its key), with live updates over WebSocket. It changes nothing: the UI has no endpoint that
changes the state of egress or of the controller (except the viewer's own
login and logout). Package `internal/webui` (`html/template` templates, its
own CSS and JavaScript without frameworks or a build step, everything
embedded in the binary via `embed`; no external fonts, scripts or styles).

**Enabling.** The `ui` block of the controller config. Without the block or
with `enabled: false` the controller behaves as before and listens on no
extra port. The UI listens on a **separate address** (`ui.listen`, default
`:8080`), not the service port 9090, so it can be exposed to the gateway and
closed by a NetworkPolicy independently of `/status`, `/check`, `/metrics`.
Enabling and disabling, the password, session timeouts, the title and
trusted proxies are applied on the fly; a change of `ui.listen` takes effect
after a restart (a warning in the log). A failure to open the port does not
stop the controller (log, retry every second).

```yaml
ui:
  enabled: false
  listen: ":8080"              # a separate port; the same as listen is an error
  title: cluster-a            # cluster name in the header; "" = watari
  # password: exactly one of three ways:
  password_file: /etc/watari-controller/ui/password   # from a secret: a bcrypt hash or the password (first line); re-read
  password_hash: ""            # a bcrypt hash in the config (requires session_secret_file)
  password: ""                 # a plaintext password in the config: works, but with a warning
  session_secret_file: /etc/watari-controller/ui/session-secret  # shared session signing key of the two replicas, 32+ bytes
  session_secret: ""           # the same in the config: a warning
  session_ttl: 12h             # absolute session lifetime (5m … 168h)
  idle_timeout: 30m            # no open page and no requests: logout (1m … session_ttl)
  trusted_proxies: []          # gateway addresses/CIDRs: trust X-Forwarded-For/-Proto/-Host
  secure_cookies: auto         # Secure on the cookies: auto = HTTPS per a trusted proxy | always | never
  max_connections: 16          # concurrent WebSockets per replica (1 … 256)
```

An empty password with `enabled: true` is a config error (at start the pod
does not start; on reload the new config is not applied). An empty or
unreadable `password_file` (or a `session_secret_file` shorter than 32
bytes) makes login impossible: the login page answers 503 and explains, the
reason is in the log. `watari controller -check` prints whether the UI is
enabled, where the password comes from, and warnings; it checks the files if
they are present, and their absence (CI) is not an error.

**Password.** A single one, without user names. The hash is **bcrypt** (cost
12 by default; below 10 is a warning, above 14 is an error):

```sh
watari controller ui-password            # from a terminal: no echo, asked twice; from a pipe: one line
watari controller ui-password -cost 13 < file
```

Why bcrypt and not argon2id: the controller has a 64 MiB memory limit
(`GOMEMLIMIT` 40 MiB), and argon2id gets its strength precisely from memory:
reasonable parameters (19–64 MiB per check) would eat the whole controller,
and reduced ones lose the point. bcrypt takes ~4 KB and ~0.25 s of CPU per
attempt; at most two passwords are checked at the same time. A plus: a
standard format (`htpasswd -B` works too). A minus: only the first 72 bytes
count (the command will not accept a longer one; the minimum is 12
characters).

`password_file` may hold a hash (recommended) or the password itself: if the
first line is a bcrypt hash, it is a hash, otherwise it is the password. A
password in a secret is acceptable (like the bot token); a plaintext
password in a ConfigMap works, but with a warning in the log and in
`-check`. A plaintext password is compared in constant time (SHA-256 of both
strings and `subtle.ConstantTimeCompare`).

**Login and sessions.** A login page with a single field. Attempt limiting:
per client address (IPv6 per /64) the first 3 failures have no pause, then
the pause doubles (1 s, 2 s, 4 s … up to 15 min); while it lasts, 429 with
`Retry-After`, and the password is not checked; per replica in total, 20
attempts in a row, then one every 3 s; every wrong password is answered no
sooner than after 1 s. Successful and failed logins go to the log (address,
browser; no password).

A session is a **signed token in a cookie**, not an entry in memory: there
are two controller replicas behind one Service, and a request can hit
either. The token carries a random identifier, the login time and the time
of last activity, and is signed with HMAC-SHA256 using a key each replica
derives itself:
`HMAC("watari-webui/session-key/v1" + session_secret, password-or-hash)`.
So a login on one replica is accepted by the other without shared storage,
and changing the password **or** the key invalidates all sessions on both
replicas at once. The cookie is `HttpOnly`, `SameSite=Strict`, and `Secure`
if the request came over HTTPS (or a trusted proxy sent
`X-Forwarded-Proto: https`). Lifetimes: absolute `session_ttl` and
`idle_timeout` (an open page extends the session itself once a minute).
Logout deletes the cookie, revokes the identifier on this replica (in
memory, until expiry) and closes this replica's WebSocket connections of
that session; other tabs go to the login page at once (BroadcastChannel) or
within a minute. The logout is passed to the other replicas (an HMAC-signed
`POST /internal/revoke` on their UI port, three attempts). **Limitation:**
a replica that was unreachable for all the attempts, or started after the
logout, accepts a token copied before it until it expires; if theft is
suspected, change the password or `session-secret`:
that invalidates everything. Under the operator the key is always a random
one: the operator creates the Secret `<name>-controller-ui-session` (48
random bytes) once, unless `spec.ui.sessionSecretRef` names one, and mounts
it as `session_secret_file`. Without `session_secret_file` (a controller
configured by hand) the key is derived from the password alone: a session
can then be forged by anyone who can guess the password, so the key is as
strong as the password, and a change of the password logs everyone out.
That is acceptable for a long random `password_file` in a secret (a
warning at start and in `watari controller -check`), and an error for
`password_hash` in a ConfigMap (anyone who reads the ConfigMap sees the
hash and could forge a session). A key generated by each process at start
would not help: the two replicas would not accept each other's sessions,
and every restart would log everyone out; give the replicas a shared
random key instead (`openssl rand -base64 48` into a Secret, mounted as
`session_secret_file`).

CSRF: the login form uses a token in a cookie and in a field (double
submit) plus an `Origin`/`Sec-Fetch-Site` check; the logout form uses a
token bound to the session (HMAC). Headers: CSP `default-src 'none';
script-src 'self'; style-src 'self'; connect-src 'self' ws(s)://<host>;
frame-ancestors 'none'; form-action 'self'` (no inline scripts, no inline
styles, no external sources), `X-Frame-Options: DENY`, `nosniff`,
`Referrer-Policy: same-origin` (not `no-referrer`: with it the browser sends
`Origin: null` from forms), COOP/CORP `same-origin`. Form body up to 4 KB,
headers up to 16 KB, reading the request up to 10 s, the response up to
15 s (WebSocket has its own timeout per message). Without a session only
`/login`, `style.css` and `favicon.svg` are available.

**Language.** The UI is in English or Russian. The switch in the header
(EN / RU) remembers the choice in the `watari_lang` cookie (not a session
cookie: it survives logout, lasts a year; `SameSite=Lax`, `Path=/`, no secret in it; choosing a language is a plain link with `?lang=` that sets the cookie and redirects back to the same page — it changes nothing in the system).
Without the cookie the language comes from `Accept-Language`, then from the
controller language (`language`); `?lang=en|ru` in the URL overrides
everything for a single request. The login page follows the same rule
(the switch is there too). The page, the WebSocket sections and the
`GET /api/*` answers are rendered in the same language; the switch reloads
the page. Machine values (verdicts, `kind` codes, `blocked_by`, states,
JSON field names, the raw JSON tree) stay as they are in both languages.

**Live data.** `GET /ws?v=1`: only with a session and from our own page
(`Origin` = the page address; behind a trusted proxy, `X-Forwarded-Host`).
The library is `github.com/coder/websocket` (no dependencies, a context per
operation, ping/pong and close codes, compression without context takeover
between messages, so memory per connection does not grow);
`golang.org/x/net/websocket` supports neither ping nor close codes. The
protocol is versioned JSON:

```json
{"v":1,"type":"state","seq":17,"sent_at":"…","generated_at":"…","verdict":"ok","reason":"…",
 "title":"✓ ok · cluster-a · watari","server":{"replica":"<pod>","version":"…","role":"leader","role_text":"leader","role_note":"…","config_hash":"sha256:…","config_split":"","leader_data":"","leader_unknown":false},
 "sections":{"head":"<html>","summary":"…","issues":"…","matrix":"…","scaling":"…","servers":"…","instances":"…","tunnels":"…","ctl":"…","config":"…"},
 "report":{ …the whole /status… }}
{"v":1,"type":"bye","reason":"session|disabled|shutdown"}
```

`state` arrives on connect, after every poll cycle (the same mechanism as
`/check?wait=`; at most once a second, with coalescing) and at least every
15 s (a heartbeat; the snapshot is rebuilt as well, so if the poll loop is
stuck the page shows `unknown`). Section HTML is rendered by the same
templates as the page (a single source of markup); the browser replaces the
changed sections in place, keeping expanded blocks and focus. The snapshot
is built lazily, one per language for all viewers: no open pages, no work.
Close codes: 4001: no session (go to login); 4002: the UI is disabled;
4003: a different protocol version (the page reloads); 4004: the replica is
stopping. The client reconnects by itself (1 s, 2 s … up to 30 s) and shows
"no connection to the controller, data from …" if there have been no
messages for longer than three heartbeats. Connections per replica: at most
`max_connections` (beyond that, 429). A fallback if a proxy cuts WebSocket:
after three failed connections in a row, polling `GET /api/state` (the same
message) every `poll.interval`; WebSocket is retried once a minute.

Endpoints (all with a session): `GET /`: the page, with data right away
(rendered by the server); `GET /api/state`: the `state` message;
`GET /api/report`: the whole `/status` report; `GET /api/config`: the
sanitized configuration; `GET /api/session`: the session lifetime (extends
activity).

**Planned changes and warnings.** Above the verdict: a bar of configuration
warnings (`severity: warning`, its own color: neither "deviation" nor
"outage"; visible without scrolling, also on a phone); clicking expands an
explanation: what is requested, how many fit and why (the "one instance per
node" rule, suitable nodes and why the others are not suitable), that the
service is fine, and what to do to make the warning go away; the expansion
survives live updates. The mechanism is generic: the bar shows all
`warning` entries. In the header next to the verdict: a calm "planned change
in progress" badge with the text of the change; the "Planned changes"
section: those in progress (what, who initiated it, since when, how long it
may still normally take, which problems are not counted yet) and recent
ones; an instance in transition is shown in the table in blue as
"starting" / "updating" / "waiting for a node (maintenance)", not in red or
as "?"; an instance stopped normally is not shown in the table; nodes:
"suitable", "under maintenance", "not for instances", "not in the cluster";
a Pending instance as a readable line, with the raw scheduler text in an
expandable field.

**Rollout and daemonset mode.** The **"Rollout"** section: the phase
("canary updating", "verifying the updated instance", "awaiting promotion",
"progressing", "finished", "stopped"), the version from git and the
previous one, the canary and the selection rule, the next instance, the gate
and how it was passed, the checks of the instance in focus (pod, the
instance's answer, tunnels, connections: passed / not yet), how many are
healthy out of how many required, the time limit, phases with times,
instances with versions, recent rollouts. While the canary is awaiting
promotion: **a bar in the header** (informational, blue: neither a warning
nor an error) "Awaiting promotion: rollout v1.5.0, canary node-c healthy for
9 min; the others run the previous version" with a hint on what to do (the
`promote` job); in "Planned changes", one line per rollout. Promotion from
the UI is not possible, only through git. "Instances and nodes" in daemonset
mode: a DaemonSet card (nodes with an instance, desired / current / ready /
under maintenance: "the instance runs until the node is shut down", excluded
ones, the template, what it would do), a mode switch with its time limit
and a list of new instances that are not healthy yet, a tile "DaemonSet
instances N of nodes M"; in the instances table: the set (StatefulSet /
DaemonSet), the instance name (node), the version.

**What it shows.** The header: the cluster name, the verdict in large type
with its reason, the data and poll time, which controller replica answers
and its role (from the report: `controller.replica`, `controller.role`; for
a report from an older version, the host name and the role derived from the
connection manager / alert), the configuration version of the answering
replica (file hash) with a "replicas differ" warning, a "leader data
unknown" mark, versions; summary tiles (with a `scaling` block, "instances N
of desired M"); the **"Instances and nodes"** section (`scaling` block):
mode, managed or dry run, desired and where it comes from, actual (spec,
pods, ready, longer than minReadySeconds), rolling update, "what it would do
now and why it does not" (`blocked_by` as words and text), history of
changes (on a follower, from the leader with its age or "unknown"), API
access, a table of nodes ("suitable / not suitable and why", the grace
period, which instances are on the node) and of instances from API data;
without the block, "scaling disabled"; the instance × server table (state,
latency, hint, jump to the tunnel); problems and notes with codes; history
while the page is open (tunnel latencies as SVG sparklines, state changes;
only in browser memory, nothing is stored on the server); servers
(description, expected and actual country, the server address and what it
resolves to, the exit address, the bannin agent: reachability, version, agent
verification (by pinned key / by CA / transition), the agent key
fingerprint and the pinned ones, a rejected key, slots, lease and renewal
interval, errors, unused slots; discrepancies); instances (node, version,
uptime, readiness, connections, traffic, config reload, notifications); nine
tunnels with all fields, including the connection (key source, slot,
address in the server's network, lease, public key); the controller
(polling, discovery, controller replicas and their configuration, the
alert, the connection manager: its own pair, the fingerprint file);
parameters (configuration without secrets) and the **raw JSON** as an
expandable tree: new fields and blocks of the report (including future ones)
are visible there without changing the UI. Times as "3 min ago" with the
exact value in a tooltip; states as color plus icon and label; light and
dark themes following the system setting; the table and cards are readable
on a phone.

Sanitized configuration: a value is hidden ("hidden (set)" / "not set") if
the key name contains `password`, `secret`, `token`, `private`,
`credential`, `api_key`, or is `key`/`*_key`/`*_hash`; keys `*_file`,
`*_path`, `*_dir` are shown (a path is not a secret; the content is not
read). The rule goes by name, not by a list of fields, so that a new block
cannot leak. A test walks all pages, files, API answers and the WebSocket
message and checks that they contain no password, hash, signing key (or
derived key), or bot token. There are no private keys in `/status` at all
(the controller tests check this).

**How to publish.** Only **behind a VPN gateway over HTTPS**, like the
other service pages: Service `watari-controller-ui` (port 8080,
`deploy/k8s/controller-ui.yaml`) → a gateway with TLS reachable only from
the VPN. Do not expose it directly (NodePort, LoadBalancer, a public
Ingress). The gateway passes `Host` (or `X-Forwarded-Host`),
`X-Forwarded-Proto: https`, `X-Forwarded-For` and does not strip `Upgrade`
on `/ws`; the gateway addresses **must** go into `ui.trusted_proxies`:
otherwise the cookie has no `Secure`, and the attempt limit treats the
gateway as one client — four wrong passwords from anyone lock everybody out.
The first login that arrives with `X-Forwarded-Proto: https` from an address
outside `ui.trusted_proxies` is logged as a warning with that address.
`ui.secure_cookies: always` sets `Secure` whatever the proxy says (for a
gateway whose addresses are not known in advance; it does not fix the
attempt limit); `never` leaves it out; the default `auto` follows the
trusted proxy. NetworkPolicy: port 8080 only from the gateway pods (a rule in the
controller's common policy). `kubectl port-forward` to the pod on 8080 also
works (a cookie without `Secure` is fine for `localhost`; with
`secure_cookies: always` a login over `http://localhost` works in Chrome and
Firefox, which treat it as secure, and not in Safari).

**Logout on every replica.** A session is a signed cookie both replicas
accept, and a logout is remembered in the memory of the replica that served
it. That replica passes it on: `POST /internal/revoke` on the UI port of
every address behind `replicas.dns`, signed with the session key (whoever
does not hold the key cannot end a session, so the endpoint needs no login).
A cookie copied before the logout is then refused by the other replica too,
and pages open there are closed. Not covered: a replica that could not be
reached in three attempts (a warning in the log) and a replica started after
the logout — there the copied cookie works until `session_ttl`. Changing the
password or the session key ends every session everywhere at once.

**What a logged-in user sees.** Service information: addresses and names of
VPN servers and agents, exit addresses, node names and pod addresses,
versions, public keys of instances (not secret), fingerprints of server
keys, the alert sending path, the controller configuration without secrets
(including `chat_id`). There are no secrets (private keys, tokens, the
password, the signing key). So the password is given only to those who are
entitled to this information.

**Threat model of a single-password login.** No names means no record of
"who looked" (the log knows the address and browser); a shared password
leaks together with any of the people who know it; changing it (a secret,
on the fly) logs everyone out. Brute force: bcrypt + per-address pauses +
the total per-replica limit; with two replicas behind one Service the
limit applies to each separately (twice as many attempts), which does not
matter with 12+ characters. Cookie theft: `HttpOnly` (not available to
scripts), `SameSite=Strict` (not sent from other sites), `Secure` behind
HTTPS, CSP without inline scripts (XSS is harder); a stolen token is valid
until `idle_timeout`/`session_ttl` and is cured by changing the password or
the key. Forging a session requires the signing key (a secret). CSRF and
embedding in other pages are closed (see above). The UI only reads: the
worst outcome of an outsider logging in is that they see the service
information listed above, but change nothing.

**Size.** The binary grew by ~10.8 MB (~3 MB compressed): the
`html/template` package calls methods by name through `reflect`, and the
linker stops discarding unused exported methods of all types (gvisor,
go-redis). That is the price of choosing Go templates; the alternative is
rendering HTML with Go functions without `text/template`.

**Visual check without a cluster.** A stand on an anonymized example
(`internal/webui/testdata/status-ok.json`); the password is `testPassword`
(`correct-password-for-tests-éß`)
from the tests. The stand serves both languages: switch with EN / RU in the
header or open `?lang=ru` / `?lang=en`; the same scenarios are used for
screenshots in either language:

```sh
WATARI_WEBUI_DEV=127.0.0.1:8099 WATARI_WEBUI_SCENARIO=cycle go test -run TestDevServer -timeout 0 ./internal/webui/
# ok | degraded | critical | unknown | empty | scaling-dry | scaling-rollout
# | follower | follower-unknown | planned-down | planned-up | capacity | maint-fixed | maint-wait
# | config-wait | cycle (rotating every 20 s); password: testPassword (helpers_test.go)
# reports of the real controller (fake Kubernetes API, testdata/fleet, written by
# WATARI_DUMP_FLEET=1 go test -run TestDumpFleetScenarios ./internal/controller/):
# fleet-switch-to-daemonset | fleet-switch-blocked | fleet-daemonset-maintenance
# | fleet-rollout-verify | fleet-rollout-waiting | fleet-rollout-promoting | fleet-rollout-stopped
```


### Scaling

With a `scaling` block the controller keeps the **watari instances** by
itself: `fixed` means exactly `count` StatefulSet instances, `daemonset`
means one instance per suitable node (a real DaemonSet that the controller
derives from the StatefulSet template and manages itself), and it runs the
**rollout** (see [Rollout](#rollout)). The mode is a single setting,
`scaling.mode`; switching is a single edit of it, without an egress
interruption (see [Switching modes](#switching-modes)). Without the block
it does not manage instances and does not talk to the Kubernetes API (as
before). Any other `scaling.mode` is a configuration error (`-check`; a
running controller keeps its previous configuration).

**Mechanism.** The source of truth is the pod template of the `watari`
StatefulSet in git (image, configuration, volumes, probes,
securityContext); Flux manages the rest of the manifest. The controller
changes only:

- `spec.replicas` of the StatefulSet, through the `scale` subresource (GET →
  PUT with `resourceVersion`, field manager name `watari-controller`); pods
  are created and deleted, as always, by the Kubernetes StatefulSet
  controller;
- DaemonSet `watari-node` (daemonset mode): creates, updates (template,
  excluded nodes) and deletes it; it is not in git, and Flux does not touch
  it;
- instance pods during a rollout: **evicts** them (Eviction API, respects
  the PDB; since 1.10.0 with the pod's UID as the precondition, so a pod of
  the same name created since the decision is not evicted: 409, decided
  again); Kubernetes itself creates the new pod from the current template
  (both sets have `updateStrategy: OnDelete`).

Observation: list + watch of the StatefulSet, the DaemonSet, their pods and
the nodes; watch reconnects by `resourceVersion`, after `410 Gone` a new
list; the ServiceAccount token is re-read on every request (the kubelet
rotates it). The API client is our own, on `net/http`: `client-go`, for a
few lists and three kinds of changes, would pull in tens of megabytes of
dependencies.

Rejected: **creating pods directly** (our own "DaemonSet"): it needs
create/delete rights on pods (the ability to run anything in the
namespace), our own PDB logic, single-name guarantees. A real DaemonSet
gives "one pod per node", tolerance of cordon and
`drain --ignore-daemonsets` by Kubernetes itself; the controller only has
to decide *when* to recreate instances.

#### Modes: fixed and daemonset

```yaml
scaling:
  mode: fixed          # fixed | daemonset
  count: 3             # fixed: exactly this many
  min: 1               # at least (default 1); fixed: count within min…max; daemonset: fewer suitable nodes = a warning, StatefulSet instances are not removed
  max: 0               # fixed: at most; 0 = no limit (not set in daemonset)
  node_selector: {}    # daemonset: labels of a suitable node (in addition to the pod template; into the DaemonSet's nodeSelector)
  manage: false        # false = dry run: only computes and shows
  statefulset: watari  # = accounts.instance_prefix (instance names <statefulset>-N)
  daemonset: watari-node # daemonset: DaemonSet name (default <statefulset>-node)
  switch_grace: 20m    # time limit for a mode switch; longer = degraded mode_switch_stalled (1m … 24h)
  change_interval: 2m  # at most one change in this period
  node_grace: 2m       # grace period for a change in node suitability
  respect_capacity: true # fixed: no more instances than nodes can take ("one instance per node" from the template)
  start_grace: 3m      # planned operations: instance start and registration (10s … 1h)
  stop_grace: 0s       # normal stop; 0 = the template's terminationGracePeriodSeconds + 30 s
  maintenance_grace: 30m # fixed: how long an instance may wait for a node while the node is under maintenance (1m … 168h)
  recent_keep: 15m     # how long finished planned changes are shown (1m … 24h)
  config_wait: 2m      # wait for the other controller replica to get the new config (10s … 30m)
  setting_names: config # how texts for people name these settings: config = by the keys of this file (scaling.count); egress = by the fields of the Egress object (spec.copies.count), set by the operator
  controller_selector: {} # labels of the controller's own pods; non-empty = the controller lists them too and reports the ConfigMaps they mount (config_mounts), set by the operator
  kubernetes:
    server: ""         # "" = from inside the cluster ($KUBERNETES_SERVICE_HOST/PORT)
    namespace: ""      # "" = the ServiceAccount's namespace (otherwise watari)
    token_file: ""     # "" = /var/run/secrets/kubernetes.io/serviceaccount/token
    ca_file: ""        # "" = …/serviceaccount/ca.crt
    request_timeout: 10s
    stale_after: 90s   # API data not confirmed for longer (watch broken or silent) = "stale"; the watch is reopened every stale_after/2 (at most 60s)
```

- **daemonset**: instances of the `watari-node` DaemonSet, one on each
  suitable node; the StatefulSet has 0 replicas (it stays in git as the
  template source). Details in [Daemonset mode](#daemonset-mode). The desired
  value for `scaling.desired` is 0 (it is about the StatefulSet); the
  DaemonSet instances are in `scaling.daemonset.expected_nodes`.
- A **suitable node** (`scaling.nodes[]`, `eligible_nodes`) is Ready, not
  cordoned, without a `NoSchedule`/`NoExecute` taint that the pod template's
  `tolerations` do not tolerate, and matches `node_selector`, `nodeSelector`
  and the template's required `nodeAffinity` (In, NotIn, Exists,
  DoesNotExist, Gt, Lt, `matchFields metadata.name`). Masters with the
  `control-plane:NoSchedule` taint are not suitable.
- **fixed: capacity** (`respect_capacity`, default `true`). If the pod
  template requires "at most one instance per node" (a required
  `podAntiAffinity` on `kubernetes.io/hostname` with a selector that matches
  the template's own labels; detected from the template, not assumed), the
  effective desired value = `min(count, capacity)`, but not less than `min`.
  Capacity is the nodes able to take an instance: matching the template's
  labels, `nodeSelector`, required `nodeAffinity` and taints; cordon,
  maintenance taints and NotReady do **not** reduce capacity (maintenance is
  no reason to remove an instance), and a vanished node counts until the end
  of `node_grace`. A control-plane node (taint
  `node-role.kubernetes.io/control-plane` or the former `…/master`, not
  tolerated by the template) never counts and is never "under maintenance",
  whenever the taint appeared: it is "not for instances", with the reason
  "control-plane node (taint …, not tolerated by the pod template)". Pods that certainly cannot be placed are not created;
  when a node appears, the number grows by itself. Requesting more than can
  be placed gives the warning `scaling_capacity` (`severity: warning`,
  verdict `ok`), which also names the nodes that do not count and why; the
  report has `scaling.requested`, `capacity`, `capacity_nodes`. No anti-affinity in the template, no right to list
  nodes, or `respect_capacity: false`: as before (desired = `count`), with
  the reason in `scaling.capacity_text`.
- **Node grace period** (`node_grace`): a node vanished, appeared, became
  NotReady, cordoned, tainted: this counts only if it lasts `node_grace`
  (from the moment the controller saw it). A brief NotReady does not cause
  reshuffling. The first node list after the controller starts is accepted
  at once.
- **`expected_instances`** is not set with a `scaling` block (set and not
  equal to `count`, or set with `daemonset`, is a config check error). The
  expected value for the verdict (`summary.instances_expected`) is the
  StatefulSet's `spec.replicas` (how many Kubernetes is currently obliged to
  keep: with `manage: true` it follows the desired value, and in dry run the
  verdict is not spoiled by "wishes"); until the StatefulSet has been read,
  the desired value (`count` / `min`). `scaling.expected_source` says where
  the number comes from. With a DaemonSet (daemonset mode or a switch) the
  DaemonSet instances are added to it (`statefulset+daemonset`).

#### Daemonset mode

**The DaemonSet is derived from the StatefulSet pod template**, the single
source of the image, configuration, volumes, probes and securityContext.
Differences in the derived template:

| What | Why |
|---|---|
| `WATARI_INSTANCE` from `spec.nodeName` | instance name = node name: the slot on the VPN server is `<cluster>/<node>` (`cluster-a/node-c`), the entry in the Amnezia app is "watari · cluster-a · node-c" (the agent's name template is `{cluster}`/`{instance}`; the agent needs no change) |
| no `podAntiAffinity` | a DaemonSet gives one pod per node anyway |
| label `watari.ifzenelse.space/copies: daemonset` | DaemonSet selector = StatefulSet selector + this label: StatefulSet instance pods do not match it. Common labels stay, so the Service, NetworkPolicy and PDB select instances of both sets |
| `updateStrategy: OnDelete` | the controller updates the pods (see [Rollout](#rollout)) |
| `nodeSelector` + `scaling.node_selector`; `matchFields metadata.name NotIn [...]` in the required `nodeAffinity` | suitable nodes; excluded nodes: this is how the set shrinks one instance at a time when switching back |
| annotations `watari.ifzenelse.space/owner: watari-controller`, `source`, `template-hash` (on the DaemonSet and its pods: "which version the instance runs"), `spec-hash`, `excluded` | whose object it is and what state it is in; the state lives in the object itself, so it survives a restart and a leader change |

The template's nodeSelector, required nodeAffinity and tolerations are
kept: instances do not appear on masters with the
`control-plane:NoSchedule` taint, as before. The rest of the template is
unchanged.

- **Ownership.** A DaemonSet with this name without the owner annotation is
  **foreign**: the controller does not touch it, daemonset mode is not
  enabled, `daemonset_foreign` (degraded with `manage: true`). If our own
  one is deleted by hand, it is created again on the next computation. If
  the StatefulSet template in git changes, the DaemonSet is updated at once
  (`spec-hash`), and the pods one at a time by a rollout. Manual edits of
  the DaemonSet itself (`kubectl edit`) are not tracked until the template
  in git changes: make changes in git.
- **Dry run** (`manage: false`): the DaemonSet is not created;
  `scaling.daemonset.plan` says "would create … instances on nodes …".
- **Where an instance must be** (`scaling.daemonset.expected_nodes`): as the
  DaemonSet itself decides: `nodeSelector`, required `nodeAffinity`,
  `NoSchedule`/`NoExecute` taints the template does not tolerate (taints the
  DaemonSet tolerates by itself, such as not-ready, unreachable,
  unschedulable, pressure, do not interfere; a pod on a node with a new
  `NoSchedule` taint stays). Readiness and cordon do not interfere. The node
  list is needed (ClusterRole `nodes`); without it, the DaemonSet pods are
  used, but a mode switch will not start.
- **A node name outside the slot name format** (`[a-z0-9-]{1,63}`, or equal
  to `watari-N`): such a node is excluded from the DaemonSet (there is no
  instance on it: without a slot on the VPN servers it would be useless),
  with the warning `daemonset_node_name` listing the node names. Rename the
  node or exclude it with a label (`node_selector`).
- **A new node**: the DaemonSet places an instance on it by itself; until it
  is ready, a planned change "new DaemonSet instance (node … is suitable for
  an instance)" within `start_grace` (the node was created recently or
  became suitable while the controller was watching). **A node is deleted**
  or is no longer suitable: the instance leaves normally (`planned.recent`
  "DaemonSet instance node-c stopped normally: node node-c was removed from
  the cluster"), and its slots on the VPN servers are released as soon as
  the pod is gone (see [Cleaning up connections on VPN
  servers](#cleaning-up-connections-on-vpn-servers)).
- **Node maintenance**: as is usual for a DaemonSet, the pods tolerate
  cordon, and `kubectl drain --ignore-daemonsets` does not evict them, so
  the instance works while the node is alive: note `node_maintenance` "node
  node-c is under maintenance (cordon): instance node-c works until the node
  is shut down", no degraded; in "Instances and nodes", "under maintenance:
  the instance works until the node is shut down". A node under maintenance
  **and** not responding (shut down, rebooting): planned `maintenance` "the
  node is not responding (under maintenance); the instance will return with
  the node" within `maintenance_grace` (30 min), longer is degraded.
  **NotReady without maintenance** is a fault, as before for an unreachable
  instance (`instance_unreachable`, degraded at once).

#### Switching modes

A single edit of `scaling.mode` (`fixed` ↔ `daemonset`, both ways), without
an egress interruption: the new instances come up first, and only when
**all** of them are ready and healthy (the pod is ready, the instance
answers, all upstreams that are healthy on other instances are healthy on
it, its connections are registered) do the old ones leave, **one at a
time**.

```
fixed → daemonset                              daemonset → fixed
1. create the DaemonSet (instances on all       1. StatefulSet up to count (at once)
   suitable nodes, next to the StatefulSet      2. wait: all instances watari-0…N-1
   instances: two per node for a while)            are healthy
2. wait: all DaemonSet instances are healthy    3. exclude nodes from the DaemonSet one
3. StatefulSet −1, wait, change_interval,          at a time (last by name), wait,
   check the DaemonSet again … down to 0           change_interval … until no instances
                                                4. delete the empty DaemonSet
```

- **A planned operation**: `scaling.switch` (`in_progress`, `from`, `to`,
  `text`, `new_ready`/`new_total`, `old_left`, `not_ready`: which new
  instances are not healthy yet and why, `since`, `deadline`, `overdue`), a
  `planned.changes[]` entry `mode_switch`, verdict `ok`, new instances in
  transition shown as "⇄ mode switch" (their unreadiness does not spoil the
  verdict). Longer than `switch_grace` (20 min): `mode_switch_stalled`
  (degraded) with the reason; the egress keeps working on the old instances
  meanwhile.
- **No state is stored**: each computation sees which instances exist and
  which are healthy, and takes the next step, so a controller restart or a
  leader change continues from the same place (covered by a test: "leader
  change" in the middle of a switch). **Rollback** is the reverse edit of
  the mode at any moment: the switch unwinds in the same order (bring up,
  wait, remove one at a time).
- **Not during a rollout**: if the current set has instances not on the
  version from git, the switch does not start (`blocked_by: rollout`), and
  vice versa, a switch in progress postpones a rollout (`rollout.phase:
  blocked`, `mode_switch`); the new set is created right away from the
  current template.
- **The StatefulSet template's anti-affinity must not select DaemonSet
  instances**: the scheduler checks required anti-affinity of already
  running pods too, so with a rule `app.kubernetes.io/name: watari` without
  an exception, instances of the two sets cannot share a node, and the
  switch gets stuck. The controller checks this before starting
  (`blocked_by: affinity_conflict` with a hint): the template needs the
  condition `watari.ifzenelse.space/copies DoesNotExist` (as in
  `deploy/k8s/statefulset.yaml`). Ports do not conflict: the pods have their
  own network namespaces (there is no hostPort/hostNetwork in the template).
- **Slots on VPN servers**: during a switch there are more instances than
  usual (fixed 3 → daemonset 3: six instances, each with a slot on every
  server). The bannin agent limit is `peers.max_slots` (32 own slots in
  total), and a client may have its own `clients[].max_slots` when several
  clusters share the server: count both sets of instances against it. If a slot is refused (`slot_limit`), the new
  instance does not become healthy and the old ones stay, so there is no
  interruption; after `switch_grace`, `mode_switch_stalled`. Slots of
  departed instances (`watari-N` after switching to daemonset, nodes after
  switching back) are released as soon as the pod is gone.

#### What it does and when

A computation runs after every change in the API (at most once a second)
and every `poll.interval`. The leader controller replica changes the number
if **nothing prevents it**; otherwise `/status` shows what it would do and
why it does not (`scaling.plan`, `blocked_by` codes below), and the log
gets one entry per change of reason.

- **Scale up**: straight to the desired number (new instances start in
  parallel, `podManagementPolicy: Parallel`).
- **Scale down**: **one instance** per change, and only if all remaining
  instances have been ready for longer than `minReadySeconds` (per API
  data); the verdict is neither `critical` nor `unknown`; the data about
  pods is fresh.
- For both: no more often than `change_interval` (the time of the previous
  change is taken from the StatefulSet's `managedFields`, the entry of the
  `watari-controller` manager, `scale` subresource, so the interval is
  shared by both controller replicas and survives a restart). The interval
  damps the changes nobody asks for one by one: the capacity of the nodes
  (`fixed` with `respect_capacity`) and the steps of a scale-down. **A `count` edited by
  a person in `fixed` mode after the previous change is acted on at once**
  (`plan.manual: true`): the person asked for exactly this change, and
  making them wait up to `change_interval` for it only hid it. A
  scale-down still goes one instance at a time, and its further steps wait
  for the interval. A controller replica that has just started does not
  know whether the count was just edited and keeps the interval; so does a
  change limited by the capacity of the nodes. Not during a
  rolling update; not while the previous change has not converged
  (`observedGeneration` < `generation`, `status.replicas` ≠
  `spec.replicas`, extra pods not yet deleted); not above `max`, not below
  `min` (and never 0).
- Only the **leader** controller replica makes changes (the same choice as
  for the alert and connections, `leader.go`). The follower computes the
  same from the same API data and shows it (`blocked_by: follower`). Unlike
  connections, on a DNS error for the controller replicas ("this one is the
  leader" for idempotent agent calls), **nobody** changes the number of
  instances (`leader_unknown`): here silence is safer than a duplicate.
  Concurrent changes by two replicas are also ruled out by
  `resourceVersion` in the PUT (the second gets 409 and recomputes).
- The API is unreachable, no rights (401/403), the StatefulSet is not found
  or the data is stale: **nothing is done**; the reason is in `/status` and
  `issues[]`.
- Each change is a log entry (`before → after`, reason, whether it is a
  replacement) and an entry in `scaling.actions` / `scaling.last_action`.

**The "rollout in progress" criterion** (`scaling.rollout`): instances
not on `status.updateRevision` (with `updateStrategy: OnDelete` Kubernetes
does not move `currentRevision`). While the controller's rollout runs the
number of instances does not change: the desired change waits for its end
(or a revert in git) and is visible as `blocked_by: rollout`. A StatefulSet
with another update strategy (`RollingUpdate`, with or without
`partition`; only a hand-written manifest of an installation without the
operator can have one) is a configuration problem: the controller runs no
rollout there (`rollout.blocked_by: update_strategy`), does not follow
`partition` and does not hold scaling back for it; the warning
`statefulset_update_strategy` says how to fix the manifest (see
[Rollout](#rollout)).

#### Scaling down: stuck and waiting instances

When scaling down, a StatefulSet always removes the instance **with the
highest ordinal**. What the controller does (in terms of the instances
that remain after scaling down):

| Situation | Decision |
|---|---|
| a node is NotReady, the instance on it is still "Terminating" (the StatefulSet will not recreate it until the node returns or the pod is force-deleted) | **do not scale down** (`not_ready`): scaling down would remove a healthy instance, and the stuck one would not go away; `issues[]` `instance_stuck` (degraded) |
| an instance waits for a place (Pending, `Unschedulable`) and the highest-ordinal one is ready | **replacement**: scale down by one (`scaling.plan.replacement: true`; the log says which waits). While the waiting one starts there is one healthy instance fewer |

A Pending instance is visible as `instance_unschedulable` (note); its node
has an empty `scaling.nodes[].instances`.

#### Cleaning up connections on VPN servers

The set of slots protected from cleanup (`accounts`, "Cleanup") is the first
`max(expected, desired)` names: when scaling up, the new names join the set
**before** the number of instances changes, a new instance gets its slot
through the existing mechanism and is not considered extra (the slot of a
visible instance is never touched). An instance outside this set is
**stopped normally** (see [Planned operations](#planned-operations)): its
slots are released **at once**, as soon as fresh API data shows no pod
(deleted, not merely terminating), without `orphan_after` and without
waiting for the handshake to go stale (`active_handshake` protects a live
connection, and there is certainly no live process with this key), and
reconciliation with the agents starts at the same moment. It does not
matter who reduced the number (the controller, a person with
`kubectl scale`); what matters is that the
instance is outside the desired set and there is no pod. In the state:
`upstreams[].agent.orphan_slots[].planned: true`, reason "being removed:
the instance was stopped normally", an `account_cleanup` entry (not
`account_orphan`); after deletion, a line in `planned.recent` ("connections
of watari-2 removed from vpn-1, vpn-2, vpn-3"). The protections for other
cases are unchanged: the slot of an expected instance is not deleted; a
discovery error or stale API data means no deletion; unknown extra slots
are deleted after `orphan_after` with a handshake check (`account_orphan`).

#### Controller permissions

ServiceAccount `watari-controller`, only the `watari` namespace (Role) and
reading nodes (ClusterRole). Each right serves a single purpose:

| Resource | Verbs | Why |
|---|---|---|
| `apps/statefulsets`, `resourceNames: [watari]` (Role) | list, watch | the pod template (source of the DaemonSet and of versions), spec.replicas, revisions and the update strategy, managedFields (time of the previous change). The list uses `fieldSelector=metadata.name=egress`, so the name restriction also applies to list/watch |
| `apps/statefulsets/scale`, `resourceNames: [watari]` (Role) | get, update | change only the StatefulSet's number of replicas (including down to 0 in daemonset mode); `get` gives the `resourceVersion` for optimistic locking. The image, template or strategy cannot be changed through `scale` |
| `apps/daemonsets`, `resourceNames: [watari-node]` (Role) | list, watch, update, delete | daemonset mode: see our own DaemonSet (the list uses a `fieldSelector`), update it from the template and exclude nodes (PUT with `resourceVersion`), delete it after switching back (DELETE with a UID precondition, so a foreign object with the same name is not deleted). `get`/`patch` are not needed |
| `apps/daemonsets` (Role) | create | create the DaemonSet. **It cannot be restricted by name**: at creation the object's name is not yet known to authorization (that is how Kubernetes RBAC works). So a stolen controller token allows creating any DaemonSet in the `watari` namespace, that is, running one's own pod on every node (in the `watari` namespace, without secrets of other namespaces: the instances have none). This is the price of daemonset mode; without it the right need not be granted, as fixed mode does not use it. It can be narrowed by an admission policy (ValidatingAdmissionPolicy: from this ServiceAccount only the name `watari-node`); this has not been done |
| `pods` (Role) | list, watch | readiness and for how long, node, Pending/Terminating, version (StatefulSet revision, DaemonSet `template-hash`), why a container does not start: decisions of scaling and rollout, "the pod is gone" for slot cleanup, `/status`. By the StatefulSet selector (DaemonSet instances match it too) |
| `pods/eviction` (Role) | create | rollout: recreate an instance by eviction. Eviction rather than DELETE: it respects the PDB, so even a controller bug cannot bring down more instances than the budget allows (429 means a retry after 15 s, with the reason in `rollout.blocked_by: pdb`). It cannot be restricted by name (DaemonSet pod names are random); any pod in the namespace can be evicted, including the controller's (the worst case is its restart) |
| `nodes` (ClusterRole) | list, watch | daemonset: where an instance must be, nodes under maintenance; fixed: capacity (`respect_capacity`) and maintenance. In `fixed` everything works as before without the ClusterRole |
| `configmaps`, `resourceNames: [watari-controller-config]` (Role) | list, watch | its own configuration (`WATARI_CONFIGMAP`): a change applies within seconds, not when the kubelet refreshes the mounted file. The list uses `fieldSelector=metadata.name=…`, so the name restriction applies. Without the right (or the variable) the file alone is used |
| `watari.ifzenelse.space/egresses` (Role) | `watari-controller` | a marker, not a right: no API server acts on this verb. The chart's admission policies (`admissionPolicy.enabled`) recognize a controller by its ServiceAccount name (`<object>-controller`) together with this verb, and hold its DaemonSets to the instance rules |

**The instances' PDB uses `minAvailable` as an integer**, not
`maxUnavailable`: the PDB also selects DaemonSet instances, and for
`maxUnavailable` (and percentages) Kubernetes computes the expected number
through the owner's `scale` subresource, which a DaemonSet does not have;
the PDB then allows no evictions at all (`disruptionsAllowed: 0`, condition
"daemonsets.apps does not implement the scale subresource"; found in a
live k3d run), and a rollout in daemonset mode would be stuck on 429. The
value is the number of instances − 1 (`deploy/k8s/pdb.yaml`: 2 with three).

**What the controller still cannot do:** read secrets and ConfigMaps other
than its own;
create, change or delete pods directly (only evict); `exec`, `attach`,
`port-forward`, logs; change the StatefulSet as a whole (image, template,
strategy; only `replicas`); touch a DaemonSet with another name (except
creation, see above), Deployments, Services, NetworkPolicies, PDBs, RBAC;
anything in other namespaces; change nodes (cordon, taint, drain).
`controllerrevisions` are not needed: an instance's version comes from the
pod's revision label (StatefulSet) and the `template-hash` annotation
(DaemonSet). The controller pod has `serviceAccountName: watari-controller`,
`automountServiceAccountToken: true` (without a `scaling` block the token is
not used). Reference: `deploy/k8s/controller.yaml` (a test compares the
rules with this list: nothing beyond it).

#### Failures

| Failure | What happens |
|---|---|
| the controller is down (both replicas) | instances keep working; the number does not change (Kubernetes keeps the last `spec.replicas`); if a node leaves, its instance stays Pending until the controller returns |
| the Kubernetes API is unreachable / watch broken | nothing is done; `issues[]` `scaling_api_error` (degraded with `manage: true`, otherwise a note); data older than `stale_after` means no scaling down; reconnection with a backoff of up to 15 s, then watch by `resourceVersion` or a new list |
| no rights (401/403) | nothing is done; `scaling_forbidden`; a change without the `update` right on `scale` gives `last_action.result: error`, `scaling_failed` |
| two leaders (election failure) | `resourceVersion`: the second gets 409 and recomputes; on a DNS error for the replicas nobody changes anything |

**To disable temporarily**: `manage: false` in the ConfigMap (on the fly):
the controller only shows, and the number of instances stays at the last
value. Completely: remove the `scaling` block.

#### Contract: `/status` → `scaling` (additions only)

Example: a test run against a fake Kubernetes API (`fixed`, `count`
lowered from 3 to 2 a minute after the previous change; nodes node-a,
node-b, node-c, master cp-1 with a taint); one or two elements of `pods`
and `nodes` are shown, `api` is abbreviated. Human-readable fields (`leader_note`,
`desired_text`, `status_text`, `reasons`, `reason`, `blocked_text`) are in
the request language; the example is in English:

```json
{
  "enabled": true,
  "mode": "fixed",
  "manage": true,
  "statefulset": "watari",
  "namespace": "watari",
  "leader": true,
  "leader_note": "single controller replica (replicas.dns is not set)",
  "desired": 2,
  "desired_source": "count",
  "desired_text": "scaling.count 2",
  "min": 1,
  "max": null,
  "clamped": "",
  "eligible_nodes": [],
  "expected_instances": 3,
  "expected_source": "statefulset",
  "actual": {
    "spec": 3,
    "current": 3,
    "ready": 3,
    "available": 3,
    "updated": 3,
    "current_revision": "watari-r1",
    "update_revision": "watari-r1",
    "partition": 0,
    "generation": 1,
    "observed_generation": 1,
    "min_ready_seconds": 60,
    "pod_management_policy": "Parallel"
  },
  "pods": [
    {
      "name": "watari-1",
      "ordinal": 1,
      "node": "node-b",
      "phase": "Running",
      "state": "ready",
      "status_text": "ready",
      "ready": true,
      "available": true,
      "revision": "watari-r1"
    }
  ],
  "nodes": [
    {
      "name": "cp-1",
      "eligible": false,
      "eligible_now": false,
      "change_at": null,
      "reasons": [
        "taint node-role.kubernetes.io/control-plane:NoSchedule (not tolerated by the pod template)"
      ],
      "present": true,
      "ready": true,
      "schedulable": true,
      "instances": []
    },
    {
      "name": "node-b",
      "eligible": true,
      "eligible_now": true,
      "change_at": null,
      "reasons": [],
      "present": true,
      "ready": true,
      "schedulable": true,
      "instances": [
        "watari-1"
      ]
    }
  ],
  "rollout": {
    "in_progress": false,
    "text": ""
  },
  "plan": {
    "action": "scale_down",
    "from": 3,
    "to": 2,
    "reason": "scale down 3 → 2 (desired 2: scaling.count 2)",
    "replacement": false,
    "blocked": true,
    "blocked_by": "interval",
    "blocked_text": "previous change 1m ago, the next one not earlier than in 1m (change_interval 2m)",
    "next_allowed_at": "2026-12-09T12:03:01Z",
    "last_change_at": "2026-12-09T12:01:01Z"
  },
  "last_action": null,
  "actions": [],
  "api": {
    "ok": true,
    "error": "",
    "forbidden": false,
    "statefulset": {
      "used": true,
      "synced": true,
      "fresh": true,
      "watching": true,
      "last_ok_at": "2026-12-09T12:00:00Z",
      "error": "",
      "error_at": null,
      "relists": 0,
      "forbidden": false
    },
    "pods": "…",
    "nodes": "…"
  },
  "evaluated_at": "2026-12-09T12:02:01Z"
}
```

| Field | Type | Meaning |
|---|---|---|
| `enabled`, `mode`, `manage` | bool, string, bool | the block is present; `fixed` / `daemonset`; `false` = dry run |
| `statefulset`, `namespace` | string | what it manages |
| `leader`, `leader_note` | bool, string | this controller replica may change the number of instances (it is the leader and is sure of it); why |
| `desired`, `desired_source`, `desired_text` | number / null, string, string | the desired value (`null` = not computed yet); `count` / `daemonset`; in words |
| `min`, `max` | number, number / null | limits |
| `clamped` | string | **deprecated**, always `""`: it said that the desired value of the removed `per-node` mode hit `min`/`max` (kept because fields are only added) |
| `eligible_nodes` | [string] | daemonset: nodes suitable now (taking the grace period into account); `[]` in `fixed` |
| `expected_instances`, `expected_source` | number, string | the expected value for the verdict (= `summary.instances_expected`): `statefulset` / `desired` / `min` |
| `actual` | object / null | the StatefulSet per API: `spec`, `current` (pods), `ready`, `available`, `updated`, `current_revision`, `update_revision`, `partition`, `generation`, `observed_generation`, `min_ready_seconds`, `pod_management_policy`; `null` = not read |
| `actual.partition` | number | informational: `rollingUpdate.partition` as read from the StatefulSet, `0` without one. The controller does not follow it: it runs rollouts only with `updateStrategy: OnDelete` (another strategy is the warning `statefulset_update_strategy`) |
| `pods[]` | object | instances per API (and missing ones per `spec.replicas`): `name`, `ordinal`, `node`, `phase`, `state` (`ready`, `starting`, `unschedulable`, `pending`, `terminating`, `stuck`, `failed`, `missing`), `status_text`, `ready`, `available` (longer than `minReadySeconds`), `revision`, `scheduler_message` (the raw scheduler text for Pending), `planned` (the instance is in a planned transition) |
| `nodes[]` | object | nodes (in both modes; in `fixed` without the right to list nodes, `[]`): `name`, `eligible` (counted), `eligible_now` (per current data), `change_at` (when `eligible` will catch up with `eligible_now`; `null` = they match), `reasons` (why it is not suitable), `present`, `ready`, `schedulable`, `instances` (instances on the node), `state`/`status_text` ("suitable", "under maintenance" or, with the same `state: maintenance`, "closed by a taint", "not ready", "not for instances", "not in the cluster"), `capable` (will take an instance once maintenance is over) |
| `rollout` | object | `in_progress`, `text`: the controller's rollout is in progress (criterion above) |
| `plan` | object | what it would do now: `action` (`none`, `scale_up`, `scale_down`), `from`, `to`, `reason`, `replacement`, `blocked`, `blocked_by`, `blocked_text`, `next_allowed_at` (`change_interval`; `null` when it does not apply), `last_change_at`, `manual` (the count was edited after the previous change: no `change_interval`), `waiting` (why the change waits, for people: one sentence per `blocked_by` code, the setting named as the person knows it), `not_before` (the earliest time it can be made, when known in advance: `interval`; `null` otherwise) |
| `last_action`, `actions[]` | object / null, [object] | changes made by this controller replica (newest first, up to 20): `at`, `action`, `from`, `to`, `reason`, `replacement`, `by` (controller pod), `result` (`ok`/`error`), `error` |
| `api` | object | `ok`, `error`, `forbidden`, `pending` (since 1.9.3: the lists were just started and are not read yet, none has failed — not an error, see `scaling_lists_pending`); per list `statefulset`, `pods`, `nodes`: `used`, `synced`, `fresh`, `watching`, `last_ok_at`, `error`, `error_at`, `relists` (lists after 410), `forbidden` |
| `evaluated_at` | time / null | the last computation |
| `pods[].set`, `pods[].instance`, `pods[].version`, `pods[].on_target` | string, string, string, bool | the set (`statefulset` / `daemonset`); the instance name (for a StatefulSet, the pod name; for a DaemonSet, the node; `name` of a DaemonSet instance is the pod name, `""` while there is no pod); the version (image tag, if on the version from git) and whether it is on it. DaemonSet instances are in the same list, `ordinal: -1` |
| `daemonset` | object / null | the instances' DaemonSet (`null` = the DaemonSet list is not read): `name`, `known`, `exists`, `managed`, `foreign`, `expected_nodes` (where an instance must be), `excluded`, `bad_names`, `desired_scheduled`, `current_scheduled`, `ready`, `available`, `updated_scheduled`, `misscheduled`, `maintenance` (expected nodes under maintenance), `update_strategy`, `template_hash` (which template it was derived from), `target_hash` (the template in git), `synced`, `created_at`, `error`, `plan` (`action`: `""`/`create`/`update`/`exclude`/`delete`, `node`, `reason`, `blocked`, `blocked_by`, `blocked_text`) |
| `switch` | object | mode switch: `in_progress`, `from`, `to` (`statefulset`/`daemonset`), `text`, `new_ready`, `new_total`, `old_left`, `not_ready`, `since`, `deadline`, `overdue` |
| `deprecated` | string | **deprecated**, always `""`: it named the deprecated `per-node` mode, removed in 1.9.0 (kept because fields are only added) |
| `api.daemonset` | object | the DaemonSet list, like `api.statefulset` |
| `config_mounts` | object | the ConfigMaps that pods mount, by the pod lists (any phase, terminating pods included): `instances_known`, `instances` (StatefulSet and DaemonSet instances), `controllers_known`, `controllers` (pods matching `controller_selector`). `*_known: false` while the list is not read or is stale (a controller that has just started, no right to list pods, no `controller_selector`); the operator deletes a previous configuration only when it is known not to be mounted |

`plan.blocked_by` codes: `dry_run` (manage: false), `follower` (follower),
`leader_unknown` (DNS error for the controller replicas),
`api_unavailable`, `forbidden`, `statefulset_not_found`, `rollout`,
`converging` (the previous change has not converged), `interval`, `verdict`
(critical/unknown: do not scale down), `not_ready` (the remaining instances
are not ready), `config_wait`, `pdb` (in
`rollout.blocked_by`: the PDB refused an eviction), `switch_wait` (mode
switch: waiting for the new instances to become healthy),
`daemonset_foreign`, `daemonset_error` (the DaemonSet cannot be derived from
the template), `affinity_conflict` (the template's anti-affinity selects
DaemonSet instances), `mode_switch` (in `rollout.blocked_by`: a switch is in
progress), `update_strategy` (in `rollout.blocked_by`: the StatefulSet's
update strategy is not `OnDelete`). With `action: none` and `blocked: true`, it cannot be computed
(no data). Each code has its own sentence in `plan.waiting` (and in
`planned.waiting[].text`); on a follower the plan is the leader's, so the
reason shown is the leader's, not `follower`.

`actions[].action`, besides `scale_up`/`scale_down`: `daemonset_create`,
`daemonset_update`, `daemonset_exclude`, `daemonset_delete`, `rollout_evict`
(rollout: an instance was recreated by eviction; `from`/`to` = how many
instances are updated). Metrics: `watari_controller_scaling_switch_in_progress`,
`watari_controller_rollout_phase{phase}`, `watari_controller_rollout_copies{kind=updated|total}`;
`watari_controller_scaling_api_errors_total{resource}` also has `daemonset`, `eviction`.

Text view: the "instances" block: mode, the controller replica's role,
desired, StatefulSet and ready, rolling update; a line of nodes (✅/⛔,
instances on the node, reasons, grace period); unready instances; "would
do: … not doing: …" or "doing: …"; the last change. Example (the same
run):

```
instances (fixed, manage on; this controller replica: leader): desired 2 (scaling.count 2) · StatefulSet 3, 3 ready · rolling update: no
  nodes: ⛔ cp-1 (taint node-role.kubernetes.io/control-plane:NoSchedule (not tolerated by the pod template)) · ✅ node-a — watari-0 · ✅ node-b — watari-1 · ✅ node-c — watari-2
  would do: scale down 3 → 2 (desired 2: scaling.count 2); not doing it: previous change 1m ago, the next one not earlier than in 1m (change_interval 2m)
```

Metrics: `watari_controller_scaling_desired`,
`watari_controller_scaling_replicas{kind=spec|current|ready|available|updated}`,
`watari_controller_scaling_manage`, `watari_controller_scaling_leader`,
`watari_controller_scaling_api_up`, `watari_controller_scaling_pending` (desired ≠
spec.replicas), `watari_controller_scaling_blocked{reason}` (1 for the current reason),
`watari_controller_scaling_nodes{kind=total|eligible}` (daemonset),
`watari_controller_scaling_actions_total{action,result}`,
`watari_controller_scaling_api_errors_total{resource=statefulset|pods|nodes|scale}`.

### Planned operations

Scaling down and up, a rollout and taking a node out for maintenance are
**normal operations**, not failures: the UI and `/status` must not look like
an outage while the operation goes as it should. This needs the `scaling`
block (the controller learns about them from the Kubernetes API); without
it the behavior is as before.

**What counts as planned.** The source of truth is the controller's own
actions (for a follower, the leader's actions via `/v1/replica`) and the
state of the StatefulSet, pods and nodes from the API:

| What | When it is planned | Time limit | How it looks |
|---|---|---|---|
| an instance **is stopping** | the instance ordinal is outside the desired set `max(spec.replicas, desired)` (scaled down by the controller or by hand) | `stop_grace` (default `terminationGracePeriodSeconds` + 30 s) | it leaves `instances[]`, `tunnels[]`, `matrix` and the counters at once; `planned.changes[]` `scale_down` "number of instances 3 → 2 (setting scaling.count: 2 …): watari-2 is stopping normally, 5s"; no `instance_stopping`, `instances_extra` or `instance_gone` |
| an instance **has stopped** | there is no pod | — | a line in `planned.recent` "watari-2 stopped normally: …" for `recent_keep`; its slots on the VPN servers are released at once (see [Cleaning up connections on VPN servers](#cleaning-up-connections-on-vpn-servers)) |
| a new instance **is starting** | after `spec.replicas` grew (by the controller or by hand) | `start_grace` (3 min) from the change | the instance row with a calm "starting"; `instances_missing`, `instance_never_answered`, `instance_not_ready`, `upstream_partial`, `account_pending` are not raised for it; it is not included in the upstream summary; once ready with all tunnels healthy, the transition is over (`planned.recent` "watari-2 started and ready … in 34s") |
| **rollout** (driven by the controller) | the instance was evicted by the controller and is being recreated and verified (see [Rollout](#rollout)) | `rollout.verify_timeout` (10 min) from the eviction | one `rollout` line for the whole rollout, the phase in words: "rollout v1.5.0: canary node-c healthy for 40s of 2m", "… awaiting promotion" (**no time limit**: waiting for a human is not an outage), "progressing, 2 of 3 updated"; an instance in transition shows "updating". Not healthy in time: `overdue`, `rollout_failed` (degraded) |
| **mode switch** (fixed ↔ daemonset) | a switch is in progress (see [Switching modes](#switching-modes)) | `scaling.switch_grace` (20 min) from the start | one `mode_switch` line "switching to daemonset: DaemonSet instances are coming up (2 of 3 healthy), then the StatefulSet shrinks one at a time"; new instances show "⇄ mode switch", departing ones leave the report at once, as when scaling down; beyond the limit, `mode_switch_stalled` (degraded) |
| **DaemonSet instance**: a new node / a node deleted or no longer suitable | the node was created recently (or became suitable while the controller was watching) / a pod on a node outside the expected set | `start_grace` / `stop_grace` | `scale_up` "new DaemonSet instance (node … is suitable for an instance)"; `scale_down` "DaemonSet instance node-c is leaving (node node-c was removed from the cluster)", then `planned.recent` and slot release |
| a node **under maintenance and not responding** (daemonset) | cordon / maintenance taint and NotReady | `maintenance_grace` (30 min) | `maintenance` "the node is not responding (under maintenance); the instance will return with the node"; merely under maintenance (the node is alive) is not a planned change but a note `node_maintenance` "the instance works until the node is shut down" |
| a node **under maintenance**, the instance was evicted and waits for a node (fixed) | the pod is Pending, there is a node under maintenance, no free suitable nodes | `maintenance_grace` (30 min) | `maintenance` "node node-c is under maintenance: watari-2 is waiting for a node: node-c is under maintenance, no free suitable nodes, 4m of 30m" |
| a new **controller configuration** reaches the replicas | the controller replicas have different config hashes | `config_wait` (2 min) | `config` "new configuration is being applied: waiting for the other controller replica"; `controller_config_split` with the same meaning |
| a **server added** to a working egress is being introduced | the server is in the configuration and has never been healthy on all its instances: added while this controller runs, or a managed server at whose agent the cluster has never held a slot (`servers[].held`); it starts only while some other tunnel is healthy, and goes on if the others then go down too (since 1.10.0). Works without the scaling block too | `start_grace` (3 min) from when it was added or when its agent began to let the cluster in; no limit while the agent awaits the registration (`awaiting_registration` tells it) | `server_added` "vpn-3 is being added (40s of 3m): …"; `upstreams[].introducing: true`; `upstream_not_configured`, `upstream_down`, `upstream_partial`, `account_pending` are not raised for it; its `state` reads `down` until its first tunnel is healthy (one to two minutes), shown as "down (being added)" in the text view and the web UI — not an outage (`upstreams[].introducing` says what the verdict still counts). Healthy on every instance — over; once it has been healthy, its loss is a loss. A server that is down when the controller starts is not being introduced. The instances do not report its loss either until it has been healthy once or 3 minutes have passed since it was added to their configuration ([Telegram notifications](#telegram-notifications)); the operator writes one Normal event `ServerAdded` and one `ServerIntroduced` |
| a **server taken out** of the egress: its slots are being released | the server is in `accounts.leaving` (the operator writes it when the server is removed from the object) and its agent may still hold slots of the cluster | none of its own: the release waits for the instances to stop reporting the upstream, at most 3 min from the removal; the operator drops the entry after `spec.deletion.timeout` (5 min) | `server_removed` "vpn-3 is being removed (40s): vpn-3: 3 slots to release once the instances stop using the server (still reported by egress-0; at most 2m20s more)"; `accounts.leaving[]`. The server is no longer in `upstreams` (its tunnel is not judged); released — over (the operator writes `SlotsReleased`) |

**Verdict.** Within the time limit and while the other instances are
healthy: `ok`, `changing: true`, note `planned_change`;
`planned.changes[].suppressed` lists which codes were not raised because of
this change. When the time limit expires, the change is marked
`overdue: true` ("… time limit exceeded, the instance's problems count in
the verdict again"), and the former codes come back with `degraded`. If a
working instance is affected (its tunnels, its reachability), its problems
count in the verdict at once: only the instance that is itself in
transition is covered.

**Why a flag and not a new verdict.** There are four verdicts, and the
dashboard, `/check?level=…`, the `watari_controller_verdict` metric (0…3,
alert on `>= 2`) and the alert depend on them. A new value (`changing`)
would break everyone who compares the string or the number, while the
meaning "the egress works, everything expected is fine" is true within the
time limit. So the verdict stays `ok`, and the information is added next to
it: `changing`, `planned`, `planned_change`, the metric
`watari_controller_planned_changes{overdue}`, `/check?settled=1` for
automation that needs to wait for changes to finish. The contract is
additions only.

**A node under maintenance** is cordoned or has a maintenance taint (a key
or value containing the words maint / drain / upgrade / reboot / cordon).
In `scaling.nodes[]` it has `state: maintenance` "under maintenance", not
"not suitable" / "vanished". Any other taint that appears on a node that was
suitable while the controller was watching is handled the same way (the
node was taken out: `state: maintenance`, the instance stays), but nothing
says it is maintenance, so the words are "closed by a taint" and "node
node-c is closed for new instances (taint …)". The control-plane taint is
not among them: such a node is "not for instances" and gets no note. Note
`node_maintenance`:
- **fixed**, the instance on the node is running: "running on node node-c,
  which is under maintenance (stays until eviction)"; the note says what
  will happen after eviction: "will move to the free node node-b" or "will
  wait until the node returns: no free suitable nodes". The number of
  instances does not change (cordon does not reduce capacity);
- **fixed**, the instance was evicted (drain): if there is a free suitable
  node, the Kubernetes scheduler places the instance there by itself and the
  controller does nothing (checked in k3d); if not, the instance is Pending,
  with `maintenance` "waiting for a node: node-c is under maintenance, no
  free suitable nodes" as a single line (the raw scheduler text is in
  `scaling.pods[].scheduler_message`). Within `maintenance_grace` this is
  planned (`ok`): maintenance (an upgrade, a reboot) usually fits in half an
  hour, and all that time the service runs on the other instances. Longer:
  `degraded` (`instances_missing`): a forgotten cordon leaves the egress
  without headroom, and that must be visible;
- **daemonset**: the instance runs while the node is alive (the DaemonSet
  tolerates cordon, `drain --ignore-daemonsets` does not evict it): note
  "instance … works until the node is shut down", no degraded; a node shut
  down for maintenance is planned within `maintenance_grace` (see
  [Daemonset mode](#daemonset-mode).

**Two controller replicas: configuration arriving at different times.** A
ConfigMap takes up to a minute to reach the replicas. While the answering
replicas have different config hashes **and** their desired numbers of
instances differ, the leader does not apply changes to the number of
instances (`plan.blocked_by: config_wait`, `plan.config_wait` with the
text) until the other one gets the same configuration or `config_wait`
expires (then it acts on its own and writes "the other replica … did not
get the new configuration within 2m; the number of instances changes
according to the leader's configuration"). On a follower the desired-value
answer (`scaling.desired`, `desired_text`, `requested`, `capacity…`) comes
from the leader, so through the shared Service the desired value does not
"flicker" 2 ↔ 3, and a leader change at that moment reverts nothing (the
change has not been made yet). With `config_wait` the leader holds the
DaemonSet (create, update, exclusion of a node, deletion) and the rollout's
eviction as well (`daemonset.plan.blocked_by`, `rollout.blocked_by`). These
two are held also when the desired numbers are equal but the settings they
are decided by differ (since 1.10.2): `mode`, `statefulset`, `daemonset`,
`node_selector`, `manage` and `rollout.*` except `promote_source` and
`promote_hint`. In daemonset mode the desired number is 0 on both replicas
whatever `node_selector` says, and a leader with the old one would write it
back to the DaemonSet, which moves its pods at once. A replica older than
1.10.2 does not report these settings and counts as different until it is
gone. Any other difference holds nothing. `controller_config_split` within
`config_wait` has the text "new configuration is being applied … waiting
for the other replica"; beyond that, as before (also a `note`).

**Who initiated it.** `scaling.plan.cause`/`initiator`,
`actions[].cause`/`initiator`, `planned.changes[].initiator`,
`planned.recent[].initiator`: `config` (a setting in git), `node` (a node:
maintenance, disappearance, a free node), `rollout` (a rollout), `manual`
(`spec.replicas` was changed by someone other than the controller),
`controller`.

**`/status` → `planned`** (additions only):

| Field | Type | Meaning |
|---|---|---|
| `enabled`, `note` | bool, string | planned changes are recognized (a `scaling` block and fresh API data); why not |
| `changing` | bool | = the top-level `changing` |
| `changes[]` | object | in progress: `kind` (`scale_down`, `scale_up`, `rollout`, `maintenance`, `cleanup`, `config`, `mode_switch`, `server_added`, `server_removed`), `initiator`, `cause`, `instances`, `upstreams` (for `cleanup`), `from`/`to` (number of instances), `text`, `since`, `deadline` (`null` = no time limit), `elapsed_seconds`/`elapsed_text`, `overdue`, `suppressed` |
| `waiting[]` | object | accepted, not started yet: a change of the number of instances that waits (at most one; the leader's plan on a follower). The fields of `changes[]` plus `blocked_by` (the code of `scaling.plan.blocked_by`) and `not_before` (when known); `text`: "instance count 2 → 3: waiting, not earlier than 14:02:10 UTC — at least 2m between changes (spec.copies.changeInterval)", "… (on the way to 1)" for a scale-down of several steps, "…: not done — …" for a dry run. It does not make `changing` true and is not a `planned_change` note (the `scaling_pending` note tells it) |
| `recent[]` | object | finished within `recent_keep`, newest first (up to 30): `at`, `kind` (`instance_stopped`, `instance_started`, `instance_updated`, `slots_removed`), `instance`, `upstreams`, `initiator`, `text`. One line per instance: a scale-up or a rollout is listed as its instances' `instance_started` / `instance_updated`, a scale-down as `instance_stopped` (and `slots_removed`). Kept in the memory of the controller replicas: it starts empty after they restart |
| `recent_source` | string | `self` or `leader` (on a follower, the leader's recent entries — the leader releases the slots — completed with the follower's own: a change the leader has not seen, because it restarted or took over after it, is still listed) |
| `start_grace_seconds`, `stop_grace_seconds`, `recent_keep_seconds` | number / null | the effective time limits |

Added to other blocks: `changing`, `warnings` (top level);
`summary.instances_changing`; `instances[].planned`, `planned_text`;
`scaling.requested`, `capacity`, `capacity_nodes`, `capacity_text`,
`one_per_node`, `maintenance_nodes`; `scaling.nodes[].state`
(`eligible`, `maintenance`, `not_ready`, `ineligible`, `absent`),
`status_text`, `capable`; `scaling.pods[].scheduler_message`, `planned`;
`scaling.plan.cause`, `initiator`, `config_wait`; `scaling.actions[].cause`,
`initiator`; `upstreams[].agent.orphan_slots[].planned`; in the `/check`
response, `changing`. New `blocked_by` codes: `config_wait`. Metric
`watari_controller_planned_changes{overdue="0|1"}`;
`watari_controller_issues{severity="warning"}`.

**Which former codes are no longer raised in some cases** (the codes
themselves remain): `instance_gone`, `instance_stopping`, `instances_extra`
for an instance outside the desired set (stopped normally);
`instances_missing`, `instance_never_answered`, `instance_not_ready`,
`instance_unreachable`, `instance_gone`, `upstream_partial`,
`account_pending`, `instance_unschedulable` for an instance in a planned
transition within its time limit (raised again after it);
`account_orphan` for the slot of an instance stopped normally
(`account_cleanup` instead). Manual scaling down (`kubectl scale`) to the
desired number is now planned too, and its slots are released at once
(before: after `orphan_after`); manual scaling down **below** the desired
number is still not planned.

**Configuration warnings** (`severity: warning`). The service is fine,
the verdict and `/check` do not change, but the configuration needs
attention. They appear in `issues[]` (between `degraded` and `note`), in
`warnings`, in the text view as a separate "warnings" block, and in the UI
as a bar above the verdict.

| `kind` | When | What to do |
|---|---|---|
| `scaling_capacity` | fixed: `count` is more than the nodes can take ("requested 5, fits 3: suitable nodes 3 (node-a, node-b, node-c)") | reduce the requested number (`spec.copies.count` of the Egress object; without the operator, `scaling.count`) to the number of nodes or add a worker node |
| `daemonset_node_name` | daemonset: the name of a suitable node cannot be used as an instance name | rename the node or exclude it with a label (`node_selector`) |
| `rollout_single_copy` | a rollout with a single instance: an interruption is unavoidable | add an instance or a node |
| `statefulset_update_strategy` | the StatefulSet's update strategy is not `OnDelete` | in its manifest set `updateStrategy.type: OnDelete` and remove `rollingUpdate` (and `partition`) |

### What's next (not done in this version)

The controller changes only the connections of managed upstreams (the
`accounts` block) and the instances (the `scaling` block: the number of
StatefulSet instances, the instances' DaemonSet), and runs the rollout of
the version declared in git; it does not manage the set of upstreams or the
instances' configuration. Ordinary per-upstream notifications are sent by
the instances themselves; the controller sends only the alert (above).
Possible next steps: unified notifications from the controller ("vpn-2 is
down on all instances" as one message instead of messages from each
instance) and managing the set of upstreams.

## Running locally and tests

```sh
go build -o /tmp/watari ./cmd/watari
/tmp/watari -check-config -config config.yaml   # the config file only: no keys, instance name or network
/tmp/watari -config config.yaml -check   # check the configuration and keys of this instance without bringing tunnels up
/tmp/watari -config config.yaml
curl -x http://127.0.0.1:8888 https://api.ipify.org
curl --socks5-hostname 127.0.0.1:1080 https://api.ipify.org
curl -s 127.0.0.1:9090/status
# controller over local instances (discovery.static)
/tmp/watari controller -config controller.yaml -check
/tmp/watari controller -config controller.yaml
curl -s 127.0.0.1:9190/            # table; /status, /check, /metrics
curl -s '127.0.0.1:9190/status?upstream=vpn-2&format=text'   # selection
curl -s '127.0.0.1:9190/status?lang=ru'                      # the same report in Russian
```

The instance `/status` example was captured like this: three instances on
`127.0.0.1` (service ports 19090–19092, `WATARI_NODE=node-N`); `watari-0`
has key files with generated keys (`Endpoint = localhost:40001`, an address
overridden by `upstreams[].endpoint`, a nonexistent name), the others have
no keys. The controller examples (contract v3, `/check`, the table): three
instances on `127.0.0.1` without key files (`WATARI_INSTANCE=watari-N`,
`WATARI_NODE=node-N`, upstreams vpn-1…3 with server descriptions) and a
controller with `discovery.static`, `poll.interval: 2s`, captured 12 s after
start.

```sh
go test -race ./...                      # unit tests; no VPN network or DNS needed (fake resolver)
# integration test with a real tunnel, local only:
WATARI_IT_CONFIG=/path/client.conf WATARI_IT_EXPECT_IP=<exit address> \
  go test -race -run Integration -v ./internal/app/
scripts/bench.sh /tmp/watari config.yaml # benchmarks
```

Managed connections are covered by full-cycle tests
(`internal/controller/accounts_test.go`): real instances (`app`) on fake
tunnels, a fake bannin agent (`internal/peerstest`: real HTTPS with mTLS,
body types from the peers client package) and the controller: registration
→ handover → bringing the tunnel up with the instance's key, a container
restart with the state directory, pod recreation (key replacement in the
same entry), an unreachable agent, a change of the server's parameters and
key, cleanup (extra, expected, recent handshake, discovery error, fallback
to the file), two controller replicas and two leaders working at the same
time, renewal, and the absence of the private key in all outputs.

Talking to agents without a CA (`accounts_pins_test.go`): CA only,
fingerprint only (the recommended scheme), CA and fingerprint (an agent
moving from a CA certificate to a self-signed key without a single failed
reconciliation), a wrong fingerprint (also together with a CA), a fully
standalone scheme (our own self-signed pair, the agent in pinned mode),
replacing an agent's key through the fingerprint file on the fly and
recovery after a key change made before pinning, an invalid fingerprint
file, reconnecting after a key change without dropping connections, the renewal interval
derived from the lease lifetime, updating the agent version without
changing the fingerprint, live data only when needed; checks of the
configuration, the file format and the `-check` lines;
`keygen`/`fingerprint` (`cmd/watari`).

Scaling is covered by tests against a fake Kubernetes API
(`kubefake_test.go`: HTTPS, a token, list/watch by resourceVersion, 410
Gone, a broken watch, 401/403, the scale subresource with resourceVersion
and managedFields; a test function stands in for the StatefulSet
controller): both modes, dry run, scaling up and down one at a time, limits,
the interval (also after a restart, from managedFields), a rolling update
and the canary, an unconverged change, unready instances, verdict critical,
a node appearing / vanishing / cordon / taint / NotReady with a grace
period, a stuck instance, a replacement, leader and follower, a DNS error
for the replicas, no rights, an unreachable API, token rotation, a
contradictory configuration; slot cleanup after scaling down, with real
instances and a fake bannin agent (`scaling_accounts_test.go`).

Daemonset mode, mode switching and rollout (`fleet_*_test.go`): the fake
Kubernetes API also supports DaemonSets (creation, PUT with
`resourceVersion`, DELETE with a UID precondition, a DaemonSet controller
with OnDelete, node exclusion through `matchFields`, garbage collection of a
deleted node's pods), Eviction (and a 429 refusal by the PDB), StatefulSet
template revisions (the same template gives the same revision, as with a
ControllerRevision) and anti-affinity between the sets; instances answer
only while they have a running pod, and after the pod is recreated they
"restart" with the version of the new template. Covered: deriving the
DaemonSet from `deploy/k8s/statefulset.yaml` (the name variable,
anti-affinity, labels, selector, exclusions, hashes), placing DaemonSet
instances on nodes (taints, cordon, node names); fixed → daemonset → fixed
with the invariant "no fewer healthy instances than before, verdict ok" at
every step, scaling down one at a time in both directions; rollback in the
middle of a switch and a "leader change" (a new controller without memory
continues); a switch blocked by anti-affinity as in a production
installation; a foreign DaemonSet, dry run; a DaemonSet deleted by hand is
recreated; a new and a deleted node, cordon (a note, not degraded), cordon
plus a powered-off node (planned within `maintenance_grace`, then
degraded), NotReady without maintenance (degraded); slots on the VPN
servers by node names and immediate cleanup of the old `watari-N` and of a
departed node (fake bannin agent), an unknown extra slot after
`orphan_after`; a rollout in fixed mode with a manual gate (waiting an
hour is ok, promoting another version has no effect, promotion through the
configuration), with `auto`, in daemonset (the canary is the last by node
name); a canary failure (ImagePullBackOff → `rollout_failed` with the
reason, the others untouched) and a revert without the gate; a failure on
the third instance; a new rollout on top of an unfinished one; a leader
change in the middle of progressing; blocking of the instance count and the
mode during a rollout; a StatefulSet with `RollingUpdate` (a warning, no
rollout, nothing evicted); a PDB
refusal; `/check?rollout=…&release=…`; a follower showing the leader's
rollout; checks of the configuration and of the `-check` lines. The reports
of these runs feed the UI stand (`fleet-*`).

Live (10.12.2026, k3d: k3s v1.36.6, a server with the `control-plane` taint
and three worker nodes; a StatefulSet of `pause` placeholder pods, fake
instance `/status`; the controller outside the cluster with a
ServiceAccount token and the roles from `deploy/k8s`): dry run; `fixed`
3 → 2 → 3 → 2 → 1 (scaling down one at a time, the interval); stopping
the API server gives `scaling_api_error` and the
number does not change, after it returns a new list after 410 and work
continues. The rights were checked with requests using the token (see
[Controller permissions](#controller-permissions)); the handover of
`spec.replicas` ownership is a server-side apply.

A live local run (10.12.2026, a laptop, Docker): a real `peers` binary
(built from `bannin/`) against a `mirror.gcr.io/amneziavpn/amneziawg-go`
container (an awg0 interface with obfuscation, NAT to the internet, two
"human" clients, which are also the file-based accounts of `vpn-2`), two
watari instances (`vpn-1` managed, `vpn-2` from a file) and a controller
with `accounts`. The `vpn-1` tunnels came up with keys born in the
instances (handshake and traffic through the server, HTTPS through the
proxy); after container restarts (same key, no registration) and three pod
recreations (key replacement in the same entry, same address) there was
one entry per instance on the server, and the human entries were not
touched; the extra slot was deleted after `active_handshake` expired. No
private keys in the logs, `/status` or `/metrics`.

Unit tests run on top of a fake "tunnel" (`internal/upstream/upstreamtest`:
the server address is after "@" in the fake file, `SetEndpoint` is
recorded) and a fake system resolver; notifications use a fake Bot API
server and miniredis. Peer address changes and key file parsing run on a
real amneziawg-go device without a network. The integration test brings up
a real tunnel and an upstream with an unreachable server next to it, and
checks the exit address over HTTP and SOCKS5, `/readyz`, `/status`, the
marking of the unreachable upstream, failover and recovery by swapping the
key symlink (as Kubernetes updates a secret), and the absence of the key in
the log and `/status`. The key is not copied: the test refers to the file
through a symlink. Do not run it in parallel with another process using
the same key. In CI the integration test is skipped.

Language tests: the catalogs are complete in both languages and every key
used in the code exists (`go test ./internal/i18n`); the HTTP language
selection (`?lang=`, `Accept-Language`, cookie, server language) and the
cross-process `*_code`/`*_params` fields have their own tests in the
packages that use them.

## Benchmarks

The built service (`scripts/bench.sh`), a laptop (Apple M, darwin/arm64),
one upstream vpn-2, **RTT to the server 241 ms** (the machine is far from
the server), 9.12.2026:

| What | Result |
|---|---|
| time from start to ready | 1.0–1.5 s (handshake ~0.25 s + the first HTTPS probe) |
| memory at rest (RSS) | 9–24 MB (variation between runs, macOS) |
| downloading 20 MB through the HTTP proxy / SOCKS5 | 34–40 Mbit/s / 38 Mbit/s |
| 200 HTTPS requests, 20 at a time | 200 of 200, 7.7–7.9 s; per request p50 0.73 s, p95 0.97 s |
| memory under this load | peak RSS 35–37 MB |
| CPU | at rest ~0.2% of a core; 20 MB = 1.3 s of CPU time (~0.3 core at 38 Mbit/s) |
| binary | 16 MB (`-s -w`) |

The speed of a single connection here is limited by the TCP receive window
of the embedded gVisor stack (~1 MB by default): 1 MB / 0.24 s ≈ 35 Mbit/s,
which is what we see. From the cluster (RTT ~40–50 ms) a sample gave
140–180 Mbit/s: the same limit. Request time is 3 RTT (DNS on the far side,
TCP, TLS) + the response; in the cluster it is many times less. The CPU
and memory figures should be rechecked on the cluster's amd64 nodes.

## Limitations

- TCP only (HTTP CONNECT, HTTP, SOCKS5 CONNECT); no UDP and no SOCKS5 UDP
  ASSOCIATE.
- No client authentication: access by network, as with tinyproxy.
- The speed of a single connection is ≈ 1 MB / RTT (the gVisor receive
  window; it can only be raised by changing amneziawg-go: the stack inside
  the library is not accessible).
- IPv6 through the tunnel only if the config has an IPv6 address.
- A tunnel failure in the middle of a connection: the connection is not
  moved to another tunnel; a stalled one is closed (`health.close_stalled`),
  and the client retries by itself.
- Listen addresses and the notification queue storage change only with a
  restart.
- Redis Cluster is not supported (a single Redis or Sentinel).
- Probe detection of a failure of a working tunnel is covered by fake
  tests; on a real server only a failure by key swapping and an upstream
  with an unreachable server were simulated.
- Changing the server address on the fly (UAPI `endpoint=`) was checked on
  a real amneziawg-go device without a network (the peer address changes,
  the device and counters stay the same) and by fake tests; it was not
  checked with a real server that changed its address.
- The server name is tracked for the first `[Peer]` of the key file
  (AmneziaVPN exports have only one). Other peers, if any, are resolved once
  when the tunnel comes up, as before; `upstreams[].endpoint` with multiple
  `[Peer]` sections is a key file error.
- Information about exit address changes lives in process memory: after an
  instance restart the first detection has no "previous address"; the
  controller sees discrepancies between instances anyway.
- The exit country comes from the geo database of the detection service
  (Cloudflare), not from the hosting contract.
- Managed connections: when the Amnezia container is recreated (a new
  server key), the instances will not accept the new parameters until the
  operator updates `upstreams[].server_public_key` (deliberately, see
  [Threat model of the parameters
  endpoint](#threat-model-of-the-parameters-endpoint)). The cleanup counter
  (`orphan_after`) and the manager's last errors are in the memory of the
  controller replica. A pod recreation makes the upstream `unavailable`
  until the controller's next reconciliation (within a poll cycle of the
  new pod's first answer since 1.9.0, up to `accounts.interval`, 30 s,
  before; the instance's other upstreams keep working). Without renewal for
  longer than `peers.lease_ttl` (24 h) the agent deletes the slots.
- A race in the amneziawg-go `tun/netstack` library (`Close` closes the
  packet channel while gVisor may write to it from `WriteNotify` →
  `panic: send on closed channel` in a foreign goroutine, the process
  crashes) **is fixed on our side** with our own copy of the package: see
  [Our copy of netstack](#our-copy-of-netstack).
- Two languages only (English and Russian); a language is chosen per
  process and per HTTP request, not per user account (there are no
  accounts).

## Rollout

A merge into `main` does not touch production: the `:<short-sha>` image is
built and scanned. A version reaches production only through a `vX.Y.Z`
tag on a `main` commit (`v*` tags are protected; a Maintainer sets them).

**git declares the version, the controller runs the rollout**, the same way
in fixed and daemonset modes. The source of the version is the pod template
of the `watari` StatefulSet in the gitops repository (the image with a
digest); the StatefulSet has `updateStrategy: OnDelete`, so Kubernetes does
not restart pods by itself. The number of instances is not needed in CI.

```
 tag vX.Y.Z ─► deploy (CI, automatic) ─► gitops repo: image in statefulset.yaml ─► Flux ─► pod template changed
                                                                                          │
 controller: instances not on the version from git ◄───────────────────────────────────────┘
   1. canary: evict the pod (Eviction, PDB) → Kubernetes creates a new one from the template
   2. verify: pod ready · instance answers · all upstreams healthy on other instances are healthy ·
      connections registered · holds for rollout.soak (2 min) · time limit rollout.verify_timeout (10 min)
   3. gate: rollout.promote ─ manual: wait (verdict ok, "awaiting promotion" bar)
                            ─ "vX.Y.Z": promoted (written by the manual promote job) ─┐
                            ─ auto: proceed by itself                                 │
   4. the rest one at a time: the same verification, rollout.pause (30 s) between instances ◄─┘
   5. finished: rollout.phase done, history
```

- **Order.** fixed: the canary is `watari-<highest ordinal>`, then by
  descending ordinal; daemonset: the canary is the instance on the last node
  by name, then by descending name. The canary is visible in advance
  (`rollout.canary`, `canary_rule`); to choose another one,
  `rollout.canary: <instance>`.
- **Instance verification** (`rollout.checks`): `pod`: the pod exists, is
  ready, the container is not waiting (image not pulling, CrashLoopBackOff
  with an exit code, a config error); `status`: the instance answers the
  controller and is ready; `tunnels`: all upstreams that are **healthy on
  at least one other instance** are healthy (an upstream that is down
  everywhere is not the new version's fault); `accounts`: managed
  connections are registered and the instance has the parameters. "Holds"
  is counted from the latest of: pod readiness, the start of health of each
  required tunnel (by the instance's clock).
- **Before each instance**: the previously updated one has passed
  verification and has held for `pause` (the canary, for `soak`); healthy
  instances, other than the one being touched, are not fewer than
  `rollout.min_available` (default: all the others, N−1; not less than 0);
  the verdict is not `critical`/`unknown`; pod data is fresh, and so are
  the StatefulSet and, in the daemonset mode, the DaemonSet (since 1.10.0: a
  stale one may hold an old target revision; `blocked_by: api` until it is
  read again); no mode switch is in progress. With a single instance the rollout proceeds, but with the
  warning `rollout_single_copy` (an interruption is unavoidable). An
  eviction refused by the PDB (429) is retried on the next computation.
- **Gate** (`rollout.promote`): without promotion the controller touches
  no instance other than the canary. Instances that got the new version
  some other way (the pod was recreated by a drain, a new node in daemonset
  mode: Kubernetes creates pods from the current template, that is how
  OnDelete works) do not count as promotion. While waiting:
  `rollout.phase: waiting_promotion`, verdict `ok` **with no time limit**
  (waiting for a human is not an outage; a verified canary that turns
  unhealthy meanwhile keeps the phase, with `blocked_by: not_ready` and the
  reason in `phase_text`, since 1.10.0), note `rollout_waiting`, a line in
  "Planned changes" and a bar in the UI header saying what to do
  (`rollout.promote_hint`). Promotion is **only through git** (the UI only
  shows): the value of `rollout.promote` is an image tag, a reference, a
  digest (12+ characters) or a template hash
  (`rollout.target.template_hash`). A template change without an image
  change is promoted by the same value if it is already written (the canary
  is verified anyway); to make such a change wait for a human, set
  `promote: manual` in the same commit and promote with the template hash.
  Under the operator this file is generated from the Egress object, and the
  person promotes on the object: the operator sets `rollout.promote_source`
  (`annotation` when the value came from the `<group>/promote` annotation,
  `spec` when from `spec.rollout.promote`), and the texts for people (the
  phase, the gate, "promoted by", the history, planned changes, the labels
  of the web UI) then name the annotation and the fields of the object
  instead of this file and git ([operator.md](operator.md), "Operations").
- **Failure.** An updated instance (the canary or the next one) has not
  passed verification within `verify_timeout`: the rollout is **stopped**
  (`rollout.phase: stopped`): the other instances keep running the previous
  version and are not touched; verdict `degraded`, `rollout_failed` with the
  exact reason ("node-c on the new version v1.5.1 did not become healthy
  within 10m: image not pulling (ImagePullBackOff): …"); there is no alert,
  since the egress works. There is no automatic image rollback. If the
  instance becomes healthy later, the rollout continues by itself. An
  instance whose pod is not created at all (admission, a quota) counts its
  time from the eviction, or from when the controller process first saw it
  without a pod: it stays stopped (since 1.10.0; it went back to verify an
  hour after the eviction). Fix it
  with a new version (a new tag) or a rollback.
- **Rollback is a `git revert`** of the `deploy` commit in the gitops
  repository: the template is the previous one again, and the already
  updated instances become "not on the version from git"; the controller
  returns them in the same order, **without the gate** (a return to the last
  released version; if the leader has restarted and does not remember it,
  the gate applies as usual, and promotion is the value written by the
  previous rollout, which is usually already in `rollout.promote`).
- **A new rollout on top of an unfinished one** (a new tag while the
  previous one is awaiting promotion or progressing): the target changes at
  once; again a single canary and a gate, now for the new version; in the
  history the previous one is "superseded by a new version".
- **Controller restart, leader change**: the rollout continues from the
  same place: decisions are based on facts (which pods run which version,
  whether instances are healthy, the value of `rollout.promote` in the
  configuration). Only the history (`rollout.history`, up to 10) and the
  phase times live in the leader's memory; a follower shows the leader's
  rollout (`rollout.source: leader`).
- **Blocking.** While a rollout is in progress, the number of instances and
  the mode do not change (`scaling.plan.blocked_by: rollout`; for a
  DaemonSet, `daemonset.plan`), and vice versa, a mode switch postpones a
  rollout (`rollout.phase: blocked`, `blocked_by: mode_switch`). In
  daemonset mode the DaemonSet is first updated to the StatefulSet
  template, then the pods; until the DaemonSet is updated the phase is
  `pending` (`blocked_by: converging`). The leader updates the DaemonSet
  in the evaluation that sees the new template, so the controller's
  `pending` lasts until its next evaluation, about a second; under the
  operator `status.rollout.phase` is `pending` from the moment the operator
  writes the template until the controller reports the new target (since
  1.10.0, also while the controllers replaced by the same upgrade are not
  reachable or have just started; see
  docs/operator.md, "status"). `status.version` stays the version the
  instances run until the canary of the new one has its pod, then changes
  once (since 1.10.0, #92); the new version is `status.rollout.target`.
- **What is not a rollout**: an edit of the watari ConfigMap
  (`config.yaml`): the instances apply it on the fly and the template does
  not change; an edit of the controller configuration (including
  `language`); a change in the number of instances. Any edit of the pod
  **template** (not only the image, but also variables such as
  `WATARI_LANG`, resources, probes, anti-affinity) is a rollout, in the
  same order.
- **Another update strategy** (a hand-written StatefulSet with
  `RollingUpdate`, maybe with `partition`; the operator always renders
  `OnDelete`) is a configuration problem: `rollout.phase: blocked`,
  `blocked_by: update_strategy`, and the warning
  `statefulset_update_strategy` names the StatefulSet, the strategy and the
  partition. The controller evicts nothing and does not follow `partition`;
  Kubernetes updates the instances by itself on every template change,
  without a canary or verification. Fix the manifest:
  `updateStrategy: {type: OnDelete}`, without `rollingUpdate`.

**Controller and instances of different versions.** The controller's
Deployment is updated by Flux/CI as before: the `promote` job writes its
image together with the promotion, that is, the controller is updated after
the canary has been verified. A controller of this version manages
instances of any earlier version (polling `/status`; older instances do not
have the new fields, so they are empty; human-readable fields of older
instances have no `*_code` and are shown as received, see
[Languages](#languages)); a controller restart at the moment of `promote`
is safe: the new controller replica continues from the facts, and the gate
is promoted by the configuration. A controller of the **previous** version
does not understand `OnDelete` (it would not update instances), so the
StatefulSet is switched to `OnDelete` only once a controller of this
version is running.

### `/status` → `rollout` (new block)

| Field | Type | Meaning |
|---|---|---|
| `enabled`, `mode`, `mode_text` | bool, string, string | the rollout is run by the controller (`controller`), not at all (`off`: no scaling block, no StatefulSet) or not known yet (`unknown`: the controller has just started and has not read the StatefulSet from the API, or the API is unavailable). A follower shows its leader's block as received: a leader of 1.8.0 may still say `partition` there |
| `phase`, `phase_text` | string | `off`, `unknown` (as in `mode`: not known yet; never shown as `off`), `idle` (no rollout), `pending` (since 1.10.0: the rollout is about to start, the set is still being brought to the new template: the DaemonSet is being updated, or the StatefulSet controller has not processed the template yet; `blocked_by: converging`; nothing blocks it, and older controllers said `blocked`, which the operator shows as `pending`), `canary` (the canary is being recreated), `verify` (the updated one is being verified), `waiting_promotion`, `promoting` (the rest one at a time), `done`, `stopped`, `blocked` (waiting for a mode switch, or the StatefulSet's update strategy is not `OnDelete`: `blocked_by: update_strategy`); in words. Every controller replica logs a change of the phase at info level (`rollout phase changed`, since 1.10.0) |
| `set` | string | `statefulset` / `daemonset` |
| `target` | object | the version from git: `version` (image tag or the start of the digest; under the operator, when the image has a digest and the pod template carries the annotation `<group>/version` with another release version (`vX.Y.Z`; the tag is a release version too or absent), that version: the operator writes the build it runs into the template when the instances run its own image, so a tag of the previous chart next to the new digest is not shown as the target), `image`, `template_hash`, `revision` |
| `from` | string | the version it started from (from the leader's memory or the instances' build) |
| `updated`, `total`, `step` | number | instances updated out of how many (progressing i of N) |
| `canary`, `canary_rule`, `next`, `focus` | string | the canary (in advance: which one it will be) and the rule; the next one; what is being verified now |
| `checks[]` | object | checks of the `focus` instance: `name` (`pod`, `status`, `tunnels`, `accounts`), `ok`, `text` |
| `healthy_for_seconds`, `need_seconds`, `deadline` | number / null, number / null, time / null | how long the instance has been healthy, how long is needed (`soak`/`pause`), the verification deadline |
| `promote`, `promote_text`, `gate_needed`, `promoted`, `promoted_by`, `promote_hint` | | the value of `rollout.promote` and in words; whether a gate is needed; whether it has been passed and how ("promoted in git: rollout.promote: v1.5.0", "automatically", "return to the last released version"; under the operator "promoted on the Egress object: annotation watari.ifzenelse.space/promote=v1.5.0" or "… spec.rollout.promote: v1.5.0"); what to do while waiting |
| `started_at`, `canary_at`, `proven_at`, `promoted_at`, `waiting_since` | time / null | phases (from the leader's memory) |
| `stopped`, `blocked_by`, `blocked_text` | string | the reason for stopping; what prevents the next step now (codes as in `scaling.plan.blocked_by`) |
| `min_available`, `soak_seconds`, `pause_seconds`, `verify_timeout_seconds` | number | effective settings |
| `copies[]` | object | instances in the rollout: `name`, `set`, `node`, `pod`, `on_target`, `version` (the build the instance reports), `state` (`updated`, `canary`, `outdated`, `updating`), `text` |
| `history[]` | object | recent rollouts (up to 10, newest first): `version`, `from`, `set`, `result` (`done`, `stopped`, `superseded`, `reverted`), `text`, `canary`, `promoted_by`, `started_at`, `finished_at` |
| `source` | string | `self`, `leader` (on a follower, the leader's rollout), `unknown` |

The `*_text` fields and `checks[].text` are in the request language; the
codes (`phase`, `state`, `result`, `blocked_by`) are not translated.

Text view: a "rollout: …" line in the "instances" block; `/check`:
`rollout=canary`, `rollout=done`, `release=` (see
[`GET /check`](#get-check-yesno-for-automation)).

## Languages

watari speaks English and Russian. **English is the default**; Russian is
chosen by a setting. The language affects only human-readable texts:
`/status` and `/check` texts, the text table, the web UI, Telegram
notifications and the alert, Kubernetes conditions, events and
`status.message` of the operator, and command output. **Machine values are
never translated**: verdicts, issue `kind` codes, `blocked_by`, states,
phases, severities, Kubernetes condition and event reasons (CamelCase),
JSON field names, metric names and labels, config keys, CLI flag names.
Automation should rely on these and on HTTP codes, never on texts.

**Settings.**

| Where | Key | Default |
|---|---|---|
| instance config | `language: en\|ru` (top level) | `en` |
| instance config | `notify.telegram.language` | the instance language |
| controller config | `language: en\|ru` | `en` |
| controller config | `alert.language` | the controller language |
| `Egress` object (operator) | `spec.language` (rendered into both configs) | the operator language |
| `Egress` object (operator) | `spec.notifications.language` (instance notifications and the controller alert) | `spec.language` |
| operator chart | `lang` (conditions, events, `status.message`; the default for objects without `spec.language`) | `en` |

An empty value means "not set" (the default applies); any value other than
`en` and `ru` is a config error (`-check` reports it). A language change in
the config file is applied on reload, like other settings.

**Command line and environment.** Every `watari` command and subcommand
accepts `-lang en|ru`; the `WATARI_LANG` variable does the same. The order:

- services (the instance `watari`, `watari controller`, `watari operator`):
  `-lang` → `WATARI_LANG` → `language` in the config file → `en`. The system
  locale is **not** used by services, so a container's environment does not
  change the language by accident;
- one-off commands (`-check`, `-check-config`, `controller -check`,
  `keygen`, `fingerprint`, `ui-password`, `-notify-test`, help): `-lang` →
  `WATARI_LANG` → the config file (for commands that read one) → the locale
  (`LC_ALL`, `LC_MESSAGES`, `LANG`) → `en`.

**HTTP.** `/status`, `/check`, the text table, the web UI and `/v1/*`
choose the language per request: `?lang=en|ru` → `Accept-Language` → the
server language (the process language above). Responses carry
`Content-Language` and `Vary: Accept-Language`. The web UI also remembers
the choice of its EN / RU switch in the `watari_lang` cookie, which comes
after `?lang=` and before `Accept-Language`; the login page follows the same
rule. Only the texts change: the JSON structure, codes and HTTP status
codes are the same in every language.

**Logs and metrics.** Structured logs are always English: `msg` is a stable
string, details are in fields, so log searches and alerts do not depend on
the language. Prometheus metric names, labels and HELP texts are English.

**Texts that cross processes.** Some texts are produced by one process and
shown by another: the instance `/status` is read by the controller (for
example `upstreams[].problem`, `upstreams[].last_error`,
`upstreams[].server.resolve_error`, `upstreams[].exit.error`,
`upstreams[].managed.state_text`, `.managed.last_rejected_error`,
`.managed.persist_error`, `reload.last_error`,
`reload.sources.*.last_error`), and the leader controller replica's
`/v1/replica` is read by the follower. Next to such a text field `X` the
producer also emits `X_code` (the message key) and `X_params` (its
parameters), both omitted when empty. The reader rebuilds the text from the
code and renders it in **its own** output language, so a Russian page
shows Russian texts even when the instance runs in English, and vice versa.
**Older peers: text as received.** If there is no code (an instance or
replica of an earlier version, or a plain low-level error such as a network
or file system error), or the code is unknown to the reader, the text is
shown exactly as received. Errors from bannin agents carry `code` and
`message`: a known code gets our own catalog text, an unknown one keeps the
agent's `message`. These fields are contract additions; nothing existing is
removed or renamed.

**Keeping an installation Russian.** Before this change all texts were
Russian; after an upgrade they are English unless the language is set. To
keep everything Russian:

- file-based installation: `language: ru` in the instance config (`config.yaml`
  of each instance; Telegram notifications follow it unless
  `notify.telegram.language` is set) and `language: ru` in the controller
  config (the alert follows it unless `alert.language` is set); or
  `WATARI_LANG=ru` in the pod templates (a template change is a rollout);
- operator: `spec.language: ru` in the `Egress` object, or chart value
  `lang: ru` (the operator's own language and the default for objects
  without `spec.language`).

Individual users can still switch the web UI to the other language; API
clients can send `Accept-Language` or `?lang=`. Existing configs without a
`language` key keep working unchanged (in English).

## Our copy of netstack

`internal/netstack` is a copy of the `tun/netstack` package of the
amneziawg-go library, of the same version as in `go.mod` (MIT; the license
and headers are kept), with one change: closing is signalled by a separate
channel, `WriteNotify` drops the packet after close, and `incomingPacket` is
not closed. Without it, closing a tunnel under traffic (a key change,
DNS/MTU, removing an upstream, shutdown) could crash the process with all
its tunnels. The tests next to it bring up two real AmneziaWG devices in one
process and close them under load (`go test -race ./internal/netstack`);
they fail on the library's package.

The copy does not need to be remembered by hand: a watchdog test compares
the source package of the library version in `go.mod` with a recorded
fingerprint. If amneziawg-go is updated and the package in it changed,
`go test` fails with the message "check the copy: internal/netstack/UPSTREAM.md".
That file also has the exact diff against the original, the update
procedure and the sign by which the copy can be deleted once the race is
fixed in the library.
