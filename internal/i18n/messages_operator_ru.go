package i18n

// Operator area (Russian).
func init() {
	register(RU, "operator", map[string]string{
		// Reconciliation result (Reconciled condition).
		"op.reconciled":         "объекты созданы и приведены к spec (generation {generation})",
		"op.reconciled.copies":  "объекты созданы и приведены к spec (generation {generation}); копии, которые ещё не на целевой версии, работают с конфигурацией, написанной для их версии: изменения spec дойдут до них, когда выпуск версии их заменит (см. status.rollout)",
		"op.reconciled.ctl":     "объекты созданы и приведены к spec (generation {generation}); копии контроллера предыдущей версии работают с конфигурацией, написанной для их версии, пока Deployment их не заменит",
		"op.invalid_spec":       "spec не принят: {error}",
		"op.apply_failed":       "{kind} {name} не применён: {error}",
		"op.owned_by_other":     "{kind} {name} уже принадлежит другому объекту ({owner}) — не трогаю; переименуйте Egress или удалите объект",
		"op.not_owned":          "{kind} {name} уже есть и не принадлежит этому объекту — не трогаю; переименуйте Egress или удалите объект",
		"op.waiting_previous":   "{kind} {name} ещё принадлежит удалённому прежнему Egress с этим именем — жду, пока Kubernetes его уберёт (секунды)",
		"op.previous_stuck":     "{kind} {name} всё ещё принадлежит удалённому прежнему Egress с этим именем спустя {age}: Kubernetes его не убрал (finalizer или не работает сборщик мусора) — не трогаю; удалите объект",
		"op.rbac.role_mismatch": "RoleBinding {name} ссылается на {have}, а не на роль контроллера {want} (оператор не меняет и не удаляет RoleBinding) — удалите его, оператор создаст заново",
		"op.peers_conflict":     "кластер мест peers {cluster} уже занят объектом Egress {other} через общий агент {agent}: контроллеры удаляли бы места друг друга, поэтому этот объект не применяется. Задайте здесь другой spec.peers.cluster (и разрешите его агенту) или уберите общий сервер",

		// Rendering the configs.
		"op.render.instance_config":   "конфигурация копий",
		"op.render.controller_config": "конфигурация контроллера",

		// Spec checks beyond the CRD schema.
		"op.spec.agent_unverified":        "servers[{server}]: агент не проверяется ничем — нужны agent.pins или peers.caSecretRef",
		"op.spec.unsafe_security_context": "{field}: {value} не допускается: это дало бы подам копий больше, чем нужно прокси (администратор кластера может разрешить настройкой оператора {option})",
		"op.spec.security_context_object": "{field}: должен быть объектом",
		"op.spec.cluster_too_long":        "нужен spec.peers.cluster: кластер peers по умолчанию {cluster} ({length} символов, «<namespace>-<name>» с идентификатором или именем кластера) длиннее, чем допускает агент ({max}); задайте spec.peers.cluster — имя не длиннее {max} символов (a-z, 0-9, «-»), которое не занято другим Egress на тех же агентах",
		"op.spec.language":                "{field}: язык {lang} не поддерживается (есть: en, ru)",

		// Events.
		"op.secret_created":       "создан Secret {name}: {what}",
		"op.secret.ui_session":    "ui session",
		"op.agent_joined":         "сервер {server}: агент bannin зарегистрировал этот кластер по токену регистрации",
		"op.server_added":         "сервер {server} добавлен: он вводится в работу (регистрация у агента, туннели на всех копиях); его неполадки считаются, когда он побывает здоров на всех копиях или выйдет время на запуск",
		"op.server_introduced":    "сервер {server} здоров на всех копиях",
		"op.agent_join_failed":    "сервер {server}: агент bannin не принял токен регистрации: {error}",
		"op.client_key_generated": "создана клиентская пара для агентов bannin (Secret {name}); отпечаток {pin}, кластер {cluster}: зарегистрируйте их у каждого агента, на VPN-сервере от root (команда — в status.peers.registerCommand)",

		// Ready, Degraded and Progressing conditions, status.message.
		"op.controller_unreachable":   "состояние контроллера копий не получено: {error}",
		"op.controller_starting":      "контроллер копий запускается",
		"op.all_healthy":              "выход работает: копий готово {ready} из {desired}, все выходы исправны",
		"op.all_healthy_requested":    "выход работает: копий готово {ready} из {desired} (запрошено {requested}), все выходы исправны",
		"op.rollout_in_progress":      "выпуск версии {version}: {phase}",
		"op.rollout_template_pending": "шаблон экземпляров изменён, контроллер его ещё не принял",
		"op.rollout_waiting":          "выпуск версии {version}: пробная копия {canary} проверена и ждёт подтверждения — {hint}",
		"op.change_in_progress":       "идёт плановое изменение: {text}",
		"op.scaling_postponed":        "принято, ещё не сделано: {text}",
		"op.with_pending":             "{message}; {pending}",
		"op.stable":                   "изменений нет",
		"op.capacity_fits":            "запрошенное число копий помещается на нодах",

		// Deletion (finalizer).
		"op.slots_releasing":              "объект удаляется: места копий снимаются у агентов bannin ({text})",
		"op.slots_released":               "места копий у агентов bannin сняты ({text}) — объект удаляется",
		"op.slots_release_timeout":        "места у агентов не сняты за {timeout} ({text}) — объект удаляется всё равно, оставшиеся снимет аренда агента; {left}",
		"op.slots_left":                   "места могли остаться на {servers}: чтобы снять их сразу, выполните на каждом из этих серверов от root: {command}",
		"op.slots_left_none":              "контроллер не сообщал о местах ни у одного агента",
		"op.slots_release_skipped":        "места у агентов не снимаются (spec.deletion.releaseSlots: false, связи с агентами нет или кластер мест ещё не применялся)",
		"op.slots_release_abandoned":      "Deployment контроллера копий удалён (удаляется namespace или удаление с foreground), места у агентов не сняты за {timeout} ({text}) — объект удаляется всё равно, оставшиеся снимет аренда агента; {left}",
		"op.slots_release_waiting":        "контроллер копий получает команду снять места",
		"op.server_slots_releasing":       "сервер {server} убран: контроллер снимет места {cluster} у его агента bannin, когда копии перестанут им пользоваться (ждать до {timeout})",
		"op.server_slots_released":        "сервер {server} убран: {text}",
		"op.server_slots_release_timeout": "сервер {server} убран: снятие его мест у агента bannin не подтвердилось за {timeout} ({text}); оставшиеся снимет аренда агента; чтобы снять места {cluster} там сразу, выполните на этом сервере от root: {command}",
		"op.server_slots_release_skipped": "сервер {server} убран: его места {cluster} у агента bannin не снимаются (spec.deletion.releaseSlots: false); их снимет аренда агента; чтобы снять сразу, выполните на этом сервере от root: {command}",
		"op.server_slots_no_agents":       "сервер {server} убран: кластер peers ни разу не применялся (status.peers.cluster), поэтому у контроллера нет мест у его агента bannin",
		"op.server_slots_no_report":       "контроллер ещё не сообщил о нём",
		"op.server_slots_old_controller":  "контроллер (старше 1.9.0) не снимает места убранного сервера",

		// `watari operator` command line.
		"op.cli.no_image":                       "не задан -image (WATARI_IMAGE): образ оператора нужен для контроллера копий",
		"op.cli.controller_role_required":       "не задан -controller-role (WATARI_CONTROLLER_ROLE): роль, к которой привязываются контроллеры копий",
		"op.cli.controller_role_kind":           "-controller-role-kind {kind}: ClusterRole или Role; для наблюдения за всеми namespace нужна ClusterRole",
		"op.cli.kube_api":                       "API Kubernetes",
		"op.cli.cluster_name":                   "-cluster-name (WATARI_CLUSTER_NAME) {value}: нужен формат [a-z0-9-]{1,20} — имя этого кластера Kubernetes в кластере мест по умолчанию",
		"op.cli.resync":                         "-resync {value}: не может быть отрицательным (0 — значение по умолчанию, 15s)",
		"op.cli.log_level":                      "-log-level (WATARI_LOG_LEVEL) {value}: допустимые значения — debug, info, warn, error",
		"op.flag.watch_namespace":               "namespace объектов Egress через запятую; пусто — все namespace",
		"op.flag.namespace":                     "свой namespace (Lease ведущей копии)",
		"op.flag.image":                         "свой образ: образ контроллера копий и копий по умолчанию (обязателен)",
		"op.flag.controller_role":               "роль, к которой привязывается контроллер копий каждого Egress (RoleBinding в namespace объекта; обязателен)",
		"op.flag.controller_role_kind":          "вид -controller-role: ClusterRole | Role (Role должна быть в каждом наблюдаемом namespace)",
		"op.flag.nodes_binding":                 "ClusterRoleBinding чтения нод, список субъектов которого ведёт оператор; пусто — контроллеры нод не читают",
		"op.flag.allow_unsafe_security_context": "применять spec.copies.securityContext и podSecurityContext как написано, включая privileged, allowPrivilegeEscalation, добавленные capabilities, procMount, профили seccomp/AppArmor Unconfined (по умолчанию такой Egress отклоняется)",
		"op.flag.cluster_name":                  "имя этого кластера Kubernetes, [a-z0-9-]{1,20}: кластер мест по умолчанию — <имя>-<объект> (<имя>-<namespace>-<объект>, если namespace назван не так, как объект); пусто — <объект>-<id> или <namespace>-<объект>-<id>, где <id> — 6 шестнадцатеричных знаков UID namespace kube-system",
		"op.flag.lease":                         "имя Lease ведущей копии",
		"op.flag.listen":                        "служебный порт: /healthz /readyz /metrics",
		"op.flag.resync":                        "период сверки каждого объекта (status)",
		"op.flag.kube_server":                   "адрес API-сервера; пусто — изнутри кластера",
		"op.flag.kube_token_file":               "файл токена; пусто — ServiceAccount пода",
		"op.flag.kube_ca_file":                  "центр API-сервера; пусто — ServiceAccount пода",
		"op.flag.lang":                          "язык условий, событий и status.message и spec.language по умолчанию: en | ru",
		"op.flag.log_level":                     "debug | info | warn | error",

		// /readyz копии, которая ещё не готова.
		"op.readyz.not_listed": "не готов: {scope}: список объектов Egress пока не получен: {error}",
		"op.readyz.not_tried":  "не готов: {scope}: список объектов Egress ещё не получен (идёт первая попытка)",
		"op.readyz.scope_all":  "все namespace",
		"op.readyz.scope_ns":   "namespace {namespace}",
	})
}
