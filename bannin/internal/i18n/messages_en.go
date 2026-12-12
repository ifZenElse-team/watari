package i18n

// messagesEN is the English catalog (the default and the fallback).
//
// Keys are grouped by where the text is shown: cli.* and flag.* (command
// help), check.*, list.*, reconcile.*, delete.*, keygen.*, fingerprint.*
// (command output), config.* (configuration errors), api.* and agent.* (API
// error messages and "problem" fields), server.* ("problems" of
// GET /v1/server), action.* (reconciliation actions), tls.* (certificate
// errors). Parameters are written {name}; every language must use the same
// set of parameters for a key.
var messagesEN = map[string]string{ // #nosec G101 -- message texts (some about join tokens), no credentials
	// Command line.
	"cli.usage": `bannin — slot agent of watari on an AmneziaWG server

  bannin serve     [-config F] [-read-only]   service (mTLS API, reconciliation, leases)
  bannin check     [-config F]                check the config and the environment
  bannin egress    [-config F] [-json]        this server as an entry of spec.servers of a watari Egress object
  bannin list      [-config F] [-json] [-no-live] [-cluster C]
  bannin reconcile [-config F] [-dry-run] [-json]
  bannin delete    [-config F] (-all -yes | -cluster C -yes | cluster/instance …)
  bannin client add    [-config F] -name N -key sha256:… -cluster C [-max-slots N] [-source CIDR] [-update]
                  register a client (the controller of a cluster): writes clients.d/N.yaml
  bannin client list   [-config F] [-json]    clients of the effective config
  bannin client remove [-config F] [-delete-slots -yes] N
  bannin token create  [-config F] -cluster C -source CIDR [-name N] [-max-slots N] [-ttl 1h]
                  one-time join token: the cluster's controller registers itself with it
  bannin token list    [-config F] [-json]    join tokens: active, used, expired
  bannin token revoke  [-config F] ID
  bannin keygen    [-client] -cert F -key F [-name N] [-host H …] [-alg ed25519|ecdsa-p256] [-force]
                  key and self-signed certificate for pinned mode; prints the fingerprint
  bannin fingerprint FILE …                   public key fingerprint (certificate, PEM key)
  bannin version

Every command accepts -lang en|ru (also: bannin -lang ru <command>; env BANNIN_LANG).
Default config: {config}`,
	"cli.unknown_command": "unknown command {cmd}",
	"cli.flags_usage":     "Usage of bannin {cmd}:",
	"cli.flag_default":    "(default {value})",

	"flag.lang":      "output language: en | ru (default: ${env}, the config, the locale, en)",
	"flag.config":    "config file",
	"flag.read_only": "read-only: the server is not changed, leases are not enforced, PUT/DELETE return 503",
	"flag.json":      "JSON output",
	"flag.no_live":   "do not read the live interface",
	"flag.dry_run":   "only show drift and actions",
	"flag.all":       "delete all own slots",
	"flag.yes":       "confirmation for -all and -cluster",
	"flag.cluster":   "only the slots of this cluster",
	"flag.cert":      "where to write the certificate (PEM, 0644)",
	"flag.key":       "where to write the private key (PEM PKCS#8, 0600)",
	"flag.client":    "client (controller) pair: extKeyUsage clientAuth; without the flag — an agent pair (serverAuth)",
	"flag.name":      "certificate CN (default: the host name, or watari-controller with -client)",
	"flag.alg":       "key algorithm: ed25519 | ecdsa-p256",
	"flag.force":     "overwrite existing files (key rotation — see README)",
	"flag.host":      "DNS name or address for the agent certificate SAN (repeatable; optional)",

	"flag.client_name":         "client name, also the file name: [a-z0-9][a-z0-9-]{0,39}",
	"flag.client_key":          "public key fingerprint of the controller, sha256:… (repeatable: two while a key is rotated)",
	"flag.client_uri":          "URI SAN of the client certificate instead of -key (ca and mixed modes)",
	"flag.client_cn":           "Common Name of the client certificate instead of -key (ca and mixed modes)",
	"flag.client_cluster":      "cluster whose slots the client manages (repeatable)",
	"flag.client_max_slots":    "limit of slots in the clusters of the client (0: only peers.max_slots)",
	"flag.client_source":       "CIDR the client connects from: its own allowed_sources, its key is accepted only from them (repeatable)",
	"flag.client_update":       "replace the existing file of the client",
	"flag.client_delete_slots": "also delete the slots of the client's clusters from the server (after the client is removed)",
	"flag.client_yes":          "confirmation for -delete-slots",
	"flag.token_name":          "name of the client the token registers, also the file name (default: the first -cluster)",
	"flag.token_source":        "CIDR or address the controller connects from (required, repeatable): the token is accepted only from there",
	"flag.token_ttl":           "how long the token is valid (at most {max})",

	// bannin check.
	"check.config_failed":       "config {path}: {error}",
	"check.config_ok":           "config {path}",
	"check.config_included":     "included files: {n} ({files})",
	"check.join_tokens":         "active join tokens: {n}; until they are used or expire, connections from {sources} complete TLS with an unknown key and may call POST /v1/join (bannin token list)",
	"check.config_not_included": "{dir} has client files ({n}) but the config does not read them; add the line: {line}",
	"check.clients_unlimited":   "{n} clients share this server and some have no max_slots ({clients}): one of them can take all {max} slots of peers.max_slots; set clients[].max_slots (bannin client add -max-slots N -update)",
	"check.read_only":           "read_only: true — the service does not change the server",
	"check.no_clients":          "no clients yet: register a cluster with `bannin client add` or a join token (`bannin token create`); until then every API request is refused",
	"check.config_unreadable":   "{path} must be readable by the service user {user}: chown root:{user} {path} && chmod 0640 {path} (a new file: install -o root -g {user} -m 0640 SOURCE {path})",
	"check.service_cannot_read": "the service user {user} cannot read {path} (owner {owner}, mode {mode}): chown root:{user} {path} && chmod 0640 {path}",
	"check.tls_mode":            "TLS mode: {mode}",
	"check.tls_error":           "TLS: {error}",
	"check.cert_expired":        "server certificate expired ({at})",
	"check.cert_expiring":       "server certificate expires in {left} — make sure it is being renewed",
	"check.cert_ok":             "server certificate valid until {until}, names {dns} {ips}",
	"check.cert_no_server_auth": "server certificate has no extKeyUsage serverAuth",
	"check.agent_key":           "agent key: {pin}",
	"check.cert_self_signed":    "the server certificate is self-signed (bannin keygen): its expiry does not matter, a controller verifies the agent by its key fingerprint {pin} (servers[].agent.pins of the Egress object, see bannin egress)",
	"check.cert_ca_issued":      "the server certificate is issued by a CA ({issuer}): a controller verifies the agent through that CA (spec.peers.caSecretRef of the Egress object); keep the certificate renewed",
	"check.client_ca":           "client CA {path}",
	"check.pinned_count":        "pinned client keys: {n}",
	"check.key_world_readable":  "agent key {path} is accessible to everyone (mode {mode}) — use 0640 root:bannin or 0600",
	"check.state_dir_missing":   "state directory {path}: {error} (the service will create it)",
	"check.state_dir_perms":     "state directory {path}: mode {mode} — should be 0700",
	"check.state_dir_ok":        "state directory {path}",
	"check.state_error":         "state: {error}",
	"check.state_ok":            "state: own slots {slots}, retired keys to clean up {retired}",
	"check.server_error":        "Amnezia server: {error}",
	"check.server_ok":           "Amnezia server: {target}",
	"check.container_error":     "container: {error}",
	"check.container_ok":        "container is running",
	"check.conf_error":          "interface config {path}: {error}",
	"check.conf_ok":             "interface config {path}: subnet {subnet}, port {port}, [Peer] sections {peers}, obfuscation parameters {params}",
	"check.table_missing":       "clients table {path} does not exist — it will be created on the first write",
	"check.table_error":         "clients table {path}: {error}",
	"check.table_ok":            "clients table {path}: entries {entries}",
	"check.live_error":          "live interface: {error}",
	"check.live_ok":             "live interface: peers {peers}, port {port}",
	"check.live_key_mismatch":   "the live interface key differs from the key in the config",
	"check.dry_skipped":         "trial reconciliation skipped: the state directory does not exist yet",
	"check.dry_error":           "trial reconciliation: {error}",
	"check.dry_ok":              "trial reconciliation: no drift",
	"check.dry_actions":         "trial reconciliation: would perform {n} actions (bannin reconcile -dry-run)",

	// bannin list.
	"list.header":           "SLOT\tADDRESS\tKEY\tPSK\tCONFIRMED\tEXPIRES\tHANDSHAKE\tRX/TX",
	"list.not_in_interface": "not in interface",
	"list.ago":              "{duration} ago",
	"list.never":            "never",
	"list.yes":              "yes",
	"list.no":               "no",
	"list.live_error":       "live interface: {error}",

	// bannin reconcile.
	"reconcile.dry_run":      "Reconciliation without changes (dry run).",
	"reconcile.no_drift":     "No drift.",
	"reconcile.drift_header": "Drift:",
	"reconcile.server_wide":  "(server-wide)",
	"reconcile.would_do":     "Would do:",
	"reconcile.done":         "Done:",
	"reconcile.failed":       "reconciliation: {error}",

	// bannin delete.
	"delete.all_needs_yes":     "bannin delete -all removes all own entries from the server; add -yes",
	"delete.need_slots":        "specify slots (cluster/instance), -cluster NAME -yes or -all -yes",
	"delete.cluster_needs_yes": "bannin delete -cluster {cluster} removes every slot of the cluster from the server ({n}); add -yes",
	"delete.one_selector":      "-all, -cluster and slot names do not go together: choose one",
	"delete.invalid_cluster":   "cluster {cluster}: expected [a-z0-9-]{1,40}",
	"delete.cluster_empty":     "cluster {cluster}: no slots",
	"delete.invalid_slot":      "slot {slot}: expected cluster/instance, [a-z0-9-]{1,40}/[a-z0-9-]{1,63}",
	"delete.error":             "{slot}: error: {error}",

	// bannin client.
	"client.usage": `bannin client add    [-config F] -name N (-key sha256:… | -uri U | -cn CN) -cluster C [-cluster C2 …] [-max-slots N] [-source CIDR …] [-update]
bannin client list   [-config F] [-json]
bannin client remove [-config F] [-delete-slots -yes] N`,
	"client.add.usage":             "bannin client add: -name, -cluster and one of -key, -uri, -cn are required (bannin client add -h)",
	"client.remove.usage":          "bannin client remove [-config F] [-delete-slots -yes] NAME",
	"client.invalid_name":          "client name {name}: expected [a-z0-9][a-z0-9-]{0,39} (it is also the file name)",
	"client.add.exists":            "{path} already exists; add -update to replace it",
	"client.nothing_changed":       "nothing was changed",
	"client.add.not_included":      "the config {config} does not read {path}: nothing was written. Add this line to the config and run the command again:\n  {line}",
	"client.add.written":           "written {path}:",
	"client.add.updated":           "replaced {path}:",
	"client.applies":               "the service applies the change by itself within {interval} (at once: systemctl reload bannin)",
	"client.permission":            "{path}: permission denied — run the command as a user who may write the config directory (root)",
	"client.list.header":           "NAME\tCLUSTERS\tSLOTS\tMAX\tFILE\tIDENTITY",
	"client.list.state_unreadable": "the number of slots is unknown: {error}",
	"client.remove.needs_yes":      "bannin client remove {name} -delete-slots removes every slot of the client's clusters from the server; add -yes",
	"client.remove.not_managed":    "client {name} is defined in {file}, not in a file of its own: edit that file",
	"client.remove.not_found":      "no client {name}: {path} does not exist",
	"client.remove.not_included":   "{path} is not read by the config {config} (no include matches it), so it has no effect; delete the file by hand",
	"client.remove.would_break":    "without {path} the config is not valid (see above): nothing was removed",
	"client.remove.slots_failed":   "{path} is removed, but not every slot of its clusters ({clusters}) was deleted; fix the cause and delete them: bannin delete -cluster CLUSTER -yes",
	"client.remove.waiting":        "waiting for the service to drop the client before its slots are deleted (up to {timeout})",
	"client.remove.not_dropped":    "the service did not apply the config without the client within {timeout} (see its log); deleting the slots anyway — a controller that is still running may register them again",
	"client.remove.removed":        "removed {path}",
	"client.remove.slots_unknown":  "the slots of cluster {cluster}, if any, stay until their lease expires; delete them now: bannin delete -cluster {cluster} -yes",
	"client.remove.slots_stay":     "cluster {cluster}: {n} slot(s) stay on the server until their lease expires ({ttl} without renewal); delete them now: bannin delete -cluster {cluster} -yes",

	// bannin keygen, bannin fingerprint.
	"keygen.need_files":       "-cert and -key are required",
	"keygen.failed":           "keygen: {error}",
	"keygen.done":             "key: {key} (secret, 0600), certificate: {cert} (no expiry); the fingerprint follows on standard output: hand it to the other side",
	"keygen.done_service":     "key: {key} (secret, root:{group} 0640: readable by the service), certificate: {cert} (root:{group}, no expiry); the fingerprint follows on standard output: hand it to the other side",
	"egress.usage":            "bannin egress [-config F] [-json] (no arguments)",
	"egress.no_endpoint":      "server.endpoint is not set in {path}: set it to the public name or address of this server (the cluster connects to it), then run the command again",
	"egress.no_cert":          "the agent certificate {path}: {error} (create the agent pair with bannin keygen first)",
	"egress.bad_listen":       "listen.api {value}: not host:port",
	"egress.no_container":     "no running AmneziaWG container matches {pattern} ({error}). Start it (docker ps -a lists stopped containers; the Amnezia app restarts it), or set amnezia.container",
	"egress.container_down":   "the AmneziaWG container {container} is not running ({error}). Start it: docker start {container}",
	"egress.server_failed":    "cannot read the AmneziaWG server: {error} (bannin check says more)",
	"egress.problem":          "WARN  {problem}",
	"egress.ca_issued":        "the agent certificate is issued by a CA ({issuer}): the cluster trusts the agent through that CA (spec.peers.caSecretRef with the CA certificate), so the entry has no pins (a pin would break at the next reissue)",
	"egress.ca_issued_pinned": "the agent certificate is issued by a CA ({issuer}) and pinned here (tls.mode pinned): the pin breaks at its next reissue unless the key stays the same; with the CA in spec.peers.caSecretRef the pins may be left out",
	"fingerprint.usage":       "bannin fingerprint FILE … (certificate, public or private PEM key)",

	// Configuration errors.
	"config.error":                       "config: {problems}",
	"config.empty":                       "the file is empty",
	"config.multiple_documents":          "only one YAML document is allowed",
	"config.in_file":                     "{file}: {problem}",
	"config.include.pattern":             "include: {value} is not a file pattern",
	"config.include.invalid":             "{file}: an included file may hold only clients and allowed_sources",
	"config.clients.ref":                 "clients[{i}]",
	"config.clients.ref_in":              "clients[{i}] of {file}",
	"config.server.name":                 "server.name: required, [a-zA-Z0-9._-], up to 63 characters",
	"config.server.endpoint":             "server.endpoint: host[:port]",
	"config.server.dns":                  "server.dns: {value} is not an address",
	"config.server.mtu":                  "server.mtu: 0 or 576…9000",
	"config.server.client_allowed_ips":   "server.client_allowed_ips: {value} is not a prefix",
	"config.server.persistent_keepalive": "server.persistent_keepalive: seconds or a range like 25-35",
	"config.amnezia.docker":              "amnezia.docker: path to docker",
	"config.amnezia.container_pattern":   "amnezia.container_pattern: a regular expression",
	"config.amnezia.awg":                 "amnezia.awg: a command name",
	"config.invalid_name":                "{field}: invalid name",
	"config.absolute_path":               "{field}: an absolute path",
	"config.range":                       "{field}: {range}",
	"config.one_of":                      "{field}: {values}",
	"config.host_port":                   "{field}: host:port",
	"config.peers.lease_ttl":             "peers.lease_ttl: at least 10m",
	"config.peers.name_template":         "peers.name_template: must contain {cluster} and {instance}",
	"config.peers.exclude":               "peers.exclude: {value} is not an IPv4 address",
	"config.listen.local_loopback":       "listen.local: loopback address only (127.0.0.1 or ::1) — the port has no authentication",
	"config.tls.mode_required":           "tls.mode is required: pinned (clients are identified by their key fingerprint, no CA) or ca (client certificates issued by a CA); mixed accepts both while switching",
	"config.tls.cert_key":                "tls: cert_file and key_file are required",
	"config.tls.client_ca_required":      "tls.client_ca_file: required in {mode} mode",
	"config.tls.client_ca_pinned":        "tls.client_ca_file: not used in pinned mode — remove it (or use mixed mode)",
	"config.clients.uri_or_cn":           "clients[{i}]: set exactly one of uri or cn",
	"config.clients.pins_not_in_ca":      "clients[{i}].public_key_sha256: only in pinned or mixed mode",
	"config.clients.cert_in_pinned":      "clients[{i}]: uri and cn are not used in pinned mode — public_key_sha256 is required",
	"config.clients.pins_required":       "clients[{i}].public_key_sha256: at least one fingerprint",
	"config.clients.mixed_any":           "clients[{i}]: set uri, cn or public_key_sha256",
	"config.clients.uri":                 "clients[{i}].uri: a URI like spiffe://…",
	"config.clients.name":                "clients[{i}].name: [a-zA-Z0-9._-], up to 63 characters",
	"config.clients.name_required":       "clients[{i}].name: required with public_key_sha256 (client name in the log)",
	"config.clients.duplicate_name":      "clients[{i}]: duplicate name {name}",
	"config.clients.duplicate":           "clients[{i}]: duplicate {identity}",
	"config.clients.pins_invalid":        "clients[{i}].public_key_sha256: {error}",
	"config.clients.pin_shared":          "clients[{i}].public_key_sha256: {pin} is already in {other} — one key, one rule",
	"config.clients.clusters_none":       "clients[{i}].clusters: at least one cluster",
	"config.clients.cluster":             "clients[{i}].clusters: {value} — [a-z0-9-]{1,40}",
	"config.clients.cluster_shared":      "clients[{i}].clusters: {value} is already in {other} — one cluster, one client (two controllers of one cluster delete each other's slots)",
	"config.allowed_sources.none":        "allowed_sources: at least one CIDR is required (the controller's egress addresses), unless every client has allowed_sources of its own",
	"config.clients.source":              "clients[{i}].allowed_sources: {value} is not a CIDR",
	"config.allowed_sources.cidr":        "allowed_sources: {value} is not a CIDR",

	// TLS files.
	"tls.server_cert":      "server certificate",
	"tls.client_ca":        "client CA",
	"tls.client_ca_no_pem": "client CA: no PEM certificates",
	"certkind.no_pem":      "{path}: no PEM certificate",

	// API errors (the machine "code" is separate and never translated).
	"api.forbidden_source":   "source address not allowed",
	"api.no_certificate":     "a client certificate is required",
	"api.client_not_allowed": "client not allowed",
	"api.rate_limited":       "too many requests",
	"api.no_route":           "no such endpoint",
	"api.method_not_allowed": "method not allowed",
	"api.invalid_slot":       "slot: expected cluster/instance, [a-z0-9-]{1,40}/[a-z0-9-]{1,63}",
	"api.forbidden_cluster":  "this client is not allowed to manage slots of cluster {cluster}",
	"api.live_param":         "live: 0 or 1",
	"api.slot_not_found":     "no such slot",
	"api.renew_slots":        "slots: from 1 to {max} slots",
	"api.content_type":       "application/json is required",
	"api.body_too_large":     "body is larger than {max} bytes",
	"api.body_unreadable":    "body could not be read",
	"api.body_schema":        "body: a JSON object matching the schema is required",
	"api.body_invalid_json":  "body: invalid JSON",
	"api.body_unknown_field": "body: unknown field",
	"api.body_trailing":      "body: extra data after the object",

	// POST /v1/join.
	"api.join.already_registered": "this key is already registered as a client of the agent; there is nothing to join",
	"api.join.read_only":          "the agent is in read-only mode and registers no clients",
	"api.join.cluster":            "cluster: expected [a-z0-9-]{1,40}",
	"api.join.invalid_token":      "the join token is not accepted: wrong, expired, already used, or presented from an address it was not issued for",
	"api.join.forbidden_cluster":  "the join token does not cover cluster {cluster}",
	"api.join.conflict":           "the registration conflicts with the agent's configuration (the cluster or the client name is already taken); the token is not used up — see the agent's log",
	"api.join.unavailable":        "the agent cannot register clients by itself (its config does not include clients.d, or the directory is not writable for the service); the token is not used up — see the agent's log",

	// bannin token.
	"token.usage": `bannin token create [-config F] -cluster C [-cluster C2 …] -source CIDR [-source …] [-name N] [-max-slots N] [-ttl 1h]
bannin token list   [-config F] [-json]
bannin token revoke [-config F] ID`,
	"token.create.usage":             "bannin token create: -cluster and -source are required (bannin token create -h)",
	"token.create.source_required":   "bannin token create: -source is required — the address or CIDR the cluster's controller connects from; the token is accepted only from there, the API stays closed to everyone else",
	"token.create.invalid_source":    "source {value}: expected a CIDR or an address",
	"token.create.invalid_ttl":       "ttl: from 1s to {max}",
	"token.create.invalid_max_slots": "max-slots: 0…250",
	"token.create.ca_mode":           "tls.mode is {mode}: join tokens register a client by its key fingerprint, which needs tls.mode pinned or mixed; in ca mode register the client with bannin client add -uri",
	"token.create.dir_writable":      "{dir}: group write permission added — the service writes the client file there when the token is used",
	"token.create.done":              "join token {id} (shown once; store it as a secret): client {name}, clusters {clusters}, max slots {max}, accepted from {sources} until {expires} ({ttl}); see: bannin token list",
	"token.list.header":              "ID\tNAME\tCLUSTERS\tSOURCES\tEXPIRES\tSTATE\tUSED BY",
	"token.revoke.usage":             "bannin token revoke [-config F] ID",
	"token.revoke.not_found":         "no join token {id} (bannin token list)",
	"token.revoke.revoked":           "revoked join token {id}",
	"token.permission":               "{path}: permission denied — run the command as root or as the service user",

	// Agent operations.
	"agent.internal":                   "internal error",
	"agent.state_locked":               "the state is locked by another bannin process",
	"agent.state_unreadable":           "the agent state cannot be read",
	"agent.state_save_failed":          "failed to save the state",
	"agent.invalid_slot":               "invalid slot",
	"agent.invalid_public_key":         "public key: canonical base64 of 32 bytes (44 characters), not all zeros",
	"agent.invalid_preshared_key":      "preshared key: canonical base64 of 32 bytes (44 characters), not all zeros",
	"agent.invalid_label":              "label: up to {max} printable characters, without control characters or leading/trailing spaces",
	"agent.read_only":                  "the agent is in read-only mode",
	"agent.key_in_use_slot":            "the key is already used by another slot",
	"agent.key_in_use_retired":         "the key is still being removed from the server after another slot — retry later",
	"agent.key_in_use_foreign":         "the key already belongs to a foreign entry on the server",
	"agent.slot_limit":                 "the limit of own slots is reached ({max})",
	"agent.slot_limit_client":          "the slot limit of this client is reached ({max}, clients[].max_slots)",
	"agent.address_exhausted":          "no free addresses in subnet {subnet} (rule {rule})",
	"agent.server_unavailable":         "Amnezia server unavailable",
	"agent.conf_unreadable":            "the interface config cannot be read",
	"agent.conf_invalid":               "the interface config does not parse",
	"agent.dump_invalid":               "awg show output does not parse",
	"agent.busy":                       "the server files keep changing concurrently with the agent — retry later",
	"agent.plan_touches_foreign_conf":  "the plan would change foreign entries of the interface config — refused",
	"agent.plan_breaks_interface":      "the plan would break the [Interface] section — refused",
	"agent.plan_touches_foreign_table": "the plan would change foreign entries of the clients table — refused",
	"agent.table_encode":               "clients table",
	"agent.op.write_conf":              "writing the interface config",
	"agent.op.write_table":             "writing the clients table",
	"agent.op.live":                    "changing the live interface",
	"agent.op_unavailable":             "{op}: Amnezia server unavailable",
	"agent.op_failed":                  "{op} failed",
	"agent.problem.error":              "{error}; reconciliation will bring the server in line",
	"agent.problem.not_applied":        "not applied",
	"agent.problem.drift":              "drift remains: {drift}",
	"agent.problem.interface_down":     "live interface unavailable: written to the config, the peer will appear when the interface comes up",
	"agent.problem.not_removed_yet":    "the entry is not removed from the server yet — reconciliation will remove it",

	// GET /v1/server "problems".
	"server.problem.key_mismatch":   "the live interface key differs from the key in the config: the key will change after the container restarts",
	"server.problem.interface_down": "live interface unavailable",
	"server.problem.stale":          "data as of {at}: the server is unavailable now",

	// Reconciliation actions.
	"action.conf_remove_duplicate":  "config: remove duplicate section of {slot}",
	"action.conf_fix":               "config: fix section of {slot}",
	"action.conf_replace_key":       "config: replace key of slot {slot} ({old} → {new})",
	"action.conf_add":               "config: add section {slot} ({address})",
	"action.conf_remove_retired":    "config: remove retired key {key}",
	"action.live_remove":            "interface: remove peer {key} ({slot})",
	"action.live_set":               "interface: peer {key} → {address} ({slot})",
	"action.table_remove_duplicate": "table: remove duplicate entry of {slot}",
	"action.table_fix_name":         "table: fix entry name of {slot}",
	"action.table_replace_key":      "table: replace key of entry {slot}",
	"action.table_remove_retired":   "table: remove entry of retired key {key}",
	"action.table_add":              "table: add entry {slot}",
	"action.realloc":                "slot {slot}: new address {address} (the previous one is taken or outside the subnet)",
	"action.realloc_failed":         "slot {slot}: own address is taken and no new one is available ({error})",
}
