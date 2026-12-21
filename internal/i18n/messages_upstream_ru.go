package i18n

// Area "upstream" in Russian (see messages_upstream_en.go).
func init() {
	register(RU, "upstream", map[string]string{
		// upstream: connection errors (sentinels)
		"upstream.err.no_healthy":      "нет исправных туннелей",
		"upstream.err.forbidden":       "назначение запрещено",
		"upstream.err.bad_destination": "недопустимый адрес назначения",
		"upstream.err.unavailable":     "туннель не поднят",

		// upstream: errors returned to the reload (reload.last_error)
		"upstream.err.upstream":               "выход {name}",
		"upstream.err.key_rejected_by_device": "выход {name}: новый файл ключа отклонён устройством",
		"upstream.err.new_key_failed":         "выход {name}: новый ключ не поднялся",
		"upstream.err.no_server_address":      "адрес сервера не определён",

		// upstream: problem (why there is no tunnel)
		"upstream.problem.key_invalid":       "файл ключа ошибочен: {error}",
		"upstream.problem.key_unreadable":    "файл ключа не читается: {error}",
		"upstream.problem.no_server_address": "адрес сервера не определён: {error}",
		"upstream.problem.start_failed":      "туннель не поднялся: {error}",

		// upstream: notes (a new file was not accepted, the previous one is in use)
		"upstream.note.key_rejected":           "новый файл ключа отклонён, работает прежний: {error}",
		"upstream.note.key_rejected_by_device": "новый файл ключа отклонён устройством, работает прежний: {error}",
		"upstream.note.new_key_failed":         "новый ключ не поднялся, работает прежний: {error}",
		"upstream.note.new_key_failed_both":    "новый ключ не поднялся, прежний тоже: {error}",
		"upstream.note.key_unreadable_grace":   "{reason}, работает прежний (остановится, если файла не будет ещё {n} перечитываний)",
		"upstream.note.waiting_previous_key":   "{reason}; работает прежний ключ",

		// upstream: last_error by kind
		"upstream.last_error.probe":        "проверка: {error}",
		"upstream.last_error.connect":      "соединение: {error}",
		"upstream.last_error.resolve":      "разрешение имени сервера: {error}",
		"upstream.last_error.config":       "конфигурация: {error}",
		"upstream.last_error.start":        "подъём: {error}",
		"upstream.last_error.set_endpoint": "смена адреса сервера: {error}",

		// upstream: key file
		"upstream.key.no_file":            "файла нет",
		"upstream.key.endpoint_ambiguous": "задан upstreams[].endpoint, а в файле ключа разделов [Peer] {n} — к какому относится адрес, неясно",
		"upstream.event.key_changed":      "файл ключа изменился, туннель поднимается заново",

		// upstream: server address and its resolution
		"upstream.endpoint.key_file":               "адрес сервера (Endpoint) в файле ключа",
		"upstream.endpoint.key_no_port":            "в файле ключа нет Endpoint с портом",
		"upstream.endpoint.override":               "upstreams[].endpoint",
		"upstream.endpoint.no_port":                "в upstreams[].endpoint нет порта, а в файле ключа нет Endpoint с портом",
		"upstream.endpoint.not_set":                "адрес сервера не задан",
		"upstream.endpoint.changed_during_resolve": "адрес сервера изменился во время разрешения имени",
		"upstream.resolve.not_found":               "имя {host} не существует",
		"upstream.resolve.timeout":                 "имя {host}: DNS не ответил",
		"upstream.resolve.timeout_after":           "имя {host}: DNS не ответил за {timeout}",
		"upstream.resolve.failed":                  "имя {host} не разрешилось",
		"upstream.resolve.no_addresses":            "имя {host}: в ответе DNS нет адресов",

		// upstream: probe
		"upstream.probe.target":            "{target}",
		"upstream.probe.no_targets":        "нет адресов для пробы",
		"upstream.probe.unexpected_status": "ответ HTTP {code}, ожидались {expected}",
		"upstream.probe.no_addresses":      "{host}: нет адресов",
		"upstream.probe.forbidden":         "назначение запрещено: {host} → {addr}",

		// upstream: exit detection
		"upstream.exit.service":     "{service}",
		"upstream.exit.http_status": "ответ HTTP {code}",
		"upstream.exit.not_json":    "ответ — не объект JSON",
		"upstream.exit.bad_format":  "формат {format} не поддерживается",
		"upstream.exit.no_ip":       "в ответе нет адреса выхода",

		// awg: config parsing (shown by -check-config and in /status)
		"awg.parse.unknown_section":         "строка {line}: неизвестный раздел {section}",
		"awg.parse.expected_kv":             "строка {line}: ожидается «Ключ = значение»",
		"awg.parse.outside_section":         "параметр вне раздела [Interface] или [Peer]",
		"awg.parse.line":                    "строка {line} ({key})",
		"awg.parse.read":                    "чтение",
		"awg.parse.no_private_key":          "нет PrivateKey в [Interface]",
		"awg.parse.no_address":              "нет Address в [Interface]",
		"awg.parse.no_peer":                 "нет раздела [Peer]",
		"awg.parse.peer_no_public_key":      "[Peer] №{n}: нет PublicKey",
		"awg.parse.peer_no_endpoint":        "[Peer] №{n}: нет Endpoint",
		"awg.parse.bad_address":             "адрес {value}",
		"awg.parse.bad_mtu":                 "MTU {value} вне 576…9000",
		"awg.parse.bad_port":                "порт {value}",
		"awg.parse.newline":                 "перевод строки в значении",
		"awg.parse.bad_endpoint":            "адрес сервера {value}: нужен host:port",
		"awg.parse.bad_network":             "сеть {value}",
		"awg.parse.unknown_peer_param":      "неизвестный параметр [Peer]",
		"awg.parse.unknown_interface_param": "неизвестный параметр [Interface]",
		"awg.parse.bad_bool":                "ожидается on/off, получено {value}",
		"awg.uapi.server_address":           "адрес сервера {endpoint}",
		"awg.key.not_base64":                "ключ не в base64",
		"awg.key.bad_length":                "ключ длиной {n} байт, ожидается 32",
		"awg.key.empty":                     "пустой ключ",

		// awg: tunnel start
		"awg.err.netstack":              "сетевой стек",
		"awg.err.device_rejected":       "настройка устройства отклонена",
		"awg.err.device_up":             "подъём устройства",
		"awg.err.no_server_address":     "адрес сервера не задан",
		"awg.err.set_endpoint_rejected": "смена адреса сервера отклонена",
		"awg.err.unresolved":            "имя {host} не разрешилось",

		// proxy: error responses to HTTP clients (request language)
		"proxy.http.shutting_down":         "прокси завершается",
		"proxy.http.connect_need_hostport": "CONNECT: нужен адрес host:port",
		"proxy.http.connect_port_denied":   "CONNECT на этот порт запрещён",
		"proxy.http.cannot_hijack":         "соединение нельзя перехватить",
		"proxy.http.forbidden":             "назначение в запрещённой сети",
		"proxy.http.no_upstream":           "нет исправных туннелей",
		"proxy.http.timeout":               "назначение не ответило вовремя",
		"proxy.http.upstream_error":        "не удалось соединиться с назначением",
		"proxy.http.not_proxy_request":     "это прокси: нужен абсолютный адрес http://… или метод CONNECT",
		"proxy.http.bad_address":           "неверный адрес",
		"proxy.http.client_limit":          "слишком много одновременных соединений с этого адреса клиента (proxy.max_connections_per_client)",
		// proxy: readiness reason
		"proxy.listener_stopped": "{proxy}: слушатель остановился: {error}",

		// oneline: summary of a multi-line text
		"oneline.more": "{first} … и ещё {n}",
	})
}
