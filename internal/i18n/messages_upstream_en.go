package i18n

// Area "upstream": the tunnel pool (internal/upstream), AmneziaWG config
// parsing and tunnel start (internal/awg), proxy responses to clients
// (internal/proxy), the service port (internal/admin) and one-line summaries
// (internal/oneline).
func init() {
	register(EN, "upstream", map[string]string{
		// upstream: connection errors (sentinels)
		"upstream.err.no_healthy":      "no healthy tunnels",
		"upstream.err.forbidden":       "destination forbidden",
		"upstream.err.bad_destination": "invalid destination address",
		"upstream.err.unavailable":     "tunnel is not up",

		// upstream: errors returned to the reload (reload.last_error)
		"upstream.err.upstream":               "upstream {name}",
		"upstream.err.key_rejected_by_device": "upstream {name}: new key file rejected by the device",
		"upstream.err.new_key_failed":         "upstream {name}: new key did not start",
		"upstream.err.no_server_address":      "server address unknown",

		// upstream: problem (why there is no tunnel)
		"upstream.problem.key_invalid":       "invalid key file: {error}",
		"upstream.problem.key_unreadable":    "key file cannot be read: {error}",
		"upstream.problem.no_server_address": "server address unknown: {error}",
		"upstream.problem.start_failed":      "tunnel did not start: {error}",

		// upstream: notes (a new file was not accepted, the previous one is in use)
		"upstream.note.key_rejected":           "new key file rejected, the previous one is in use: {error}",
		"upstream.note.key_rejected_by_device": "new key file rejected by the device, the previous one is in use: {error}",
		"upstream.note.new_key_failed":         "new key did not start, the previous one is in use: {error}",
		"upstream.note.new_key_failed_both":    "new key did not start, neither did the previous one: {error}",
		"upstream.note.key_unreadable_grace":   "{reason}; the previous key is in use (the tunnel stops if the file is still missing after {n} more {n:reload|reloads})",
		"upstream.note.waiting_previous_key":   "{reason}; the previous key is in use",

		// upstream: last_error by kind
		"upstream.last_error.probe":        "probe: {error}",
		"upstream.last_error.connect":      "connection: {error}",
		"upstream.last_error.resolve":      "server name resolution: {error}",
		"upstream.last_error.config":       "configuration: {error}",
		"upstream.last_error.start":        "start: {error}",
		"upstream.last_error.set_endpoint": "server address change: {error}",

		// upstream: key file
		"upstream.key.no_file":            "no such file",
		"upstream.key.endpoint_ambiguous": "upstreams[].endpoint is set, but the key file has {n} [Peer] sections: it is unclear which one the address belongs to",
		"upstream.event.key_changed":      "key file changed, the tunnel is restarting",

		// upstream: server address and its resolution
		"upstream.endpoint.key_file":               "server address (Endpoint) in the key file",
		"upstream.endpoint.key_no_port":            "the key file has no Endpoint with a port",
		"upstream.endpoint.override":               "upstreams[].endpoint",
		"upstream.endpoint.no_port":                "upstreams[].endpoint has no port, and the key file has no Endpoint with a port",
		"upstream.endpoint.not_set":                "server address is not set",
		"upstream.endpoint.changed_during_resolve": "server address changed while the name was being resolved",
		"upstream.resolve.not_found":               "name {host} does not exist",
		"upstream.resolve.timeout":                 "name {host}: DNS did not answer",
		"upstream.resolve.timeout_after":           "name {host}: DNS did not answer within {timeout}",
		"upstream.resolve.failed":                  "name {host} did not resolve",
		"upstream.resolve.no_addresses":            "name {host}: no addresses in the DNS answer",

		// upstream: probe
		"upstream.probe.target":            "{target}",
		"upstream.probe.no_targets":        "no probe targets",
		"upstream.probe.unexpected_status": "HTTP response {code}, expected {expected}",
		"upstream.probe.no_addresses":      "{host}: no addresses",
		"upstream.probe.forbidden":         "destination forbidden: {host} → {addr}",

		// upstream: exit detection
		"upstream.exit.service":     "{service}",
		"upstream.exit.http_status": "HTTP response {code}",
		"upstream.exit.not_json":    "the response is not a JSON object",
		"upstream.exit.bad_format":  "format {format} is not supported",
		"upstream.exit.no_ip":       "no exit address in the response",

		// awg: config parsing (shown by -check-config and in /status)
		"awg.parse.unknown_section":         "line {line}: unknown section {section}",
		"awg.parse.expected_kv":             `line {line}: expected "Key = value"`,
		"awg.parse.outside_section":         "parameter outside the [Interface] or [Peer] section",
		"awg.parse.line":                    "line {line} ({key})",
		"awg.parse.read":                    "read",
		"awg.parse.no_private_key":          "no PrivateKey in [Interface]",
		"awg.parse.no_address":              "no Address in [Interface]",
		"awg.parse.no_peer":                 "no [Peer] section",
		"awg.parse.peer_no_public_key":      "[Peer] #{n}: no PublicKey",
		"awg.parse.peer_no_endpoint":        "[Peer] #{n}: no Endpoint",
		"awg.parse.bad_address":             "address {value}",
		"awg.parse.bad_mtu":                 "MTU {value} is outside 576…9000",
		"awg.parse.bad_port":                "port {value}",
		"awg.parse.newline":                 "line break in the value",
		"awg.parse.bad_endpoint":            "server address {value}: host:port required",
		"awg.parse.bad_network":             "network {value}",
		"awg.parse.unknown_peer_param":      "unknown [Peer] parameter",
		"awg.parse.unknown_interface_param": "unknown [Interface] parameter",
		"awg.parse.bad_bool":                "expected on/off, got {value}",
		"awg.uapi.server_address":           "server address {endpoint}",
		"awg.key.not_base64":                "key is not base64",
		"awg.key.bad_length":                "key is {n} {n:byte|bytes} long, 32 expected",
		"awg.key.empty":                     "empty key",

		// awg: tunnel start
		"awg.err.netstack":              "network stack",
		"awg.err.device_rejected":       "device configuration rejected",
		"awg.err.device_up":             "device start",
		"awg.err.no_server_address":     "server address is not set",
		"awg.err.set_endpoint_rejected": "server address change rejected",
		"awg.err.unresolved":            "name {host} did not resolve",

		// proxy: error responses to HTTP clients (request language)
		"proxy.http.shutting_down":         "proxy is shutting down",
		"proxy.http.connect_need_hostport": "CONNECT: a host:port address is required",
		"proxy.http.connect_port_denied":   "CONNECT to this port is forbidden",
		"proxy.http.cannot_hijack":         "the connection cannot be taken over",
		"proxy.http.forbidden":             "destination is in a forbidden network",
		"proxy.http.no_upstream":           "no healthy tunnels",
		"proxy.http.timeout":               "destination did not answer in time",
		"proxy.http.upstream_error":        "could not connect to the destination",
		"proxy.http.not_proxy_request":     "this is a proxy: an absolute http://… URL or the CONNECT method is required",
		"proxy.http.client_limit":          "too many simultaneous connections from this client address (proxy.max_connections_per_client)",
		"proxy.http.bad_address":           "invalid address",
		// proxy: readiness reason
		"proxy.listener_stopped": "{proxy}: listener stopped: {error}",

		// oneline: summary of a multi-line text
		"oneline.more": "{first} … and {n} more",
	})
}
