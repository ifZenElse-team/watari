package i18n

// Rollout and planned changes of the controller (internal/controller:
// rollout.go, rollout_config.go, planned.go, planned_ds.go).
func init() {
	register(RU, "rollout", map[string]string{
		// Rollout mode (rollout.mode_text).
		"rollout.mode.unknown":          "пока неизвестно: контроллер ещё не прочитал StatefulSet копий из Kubernetes API (только что запущен или API недоступен)",
		"rollout.mode.no_statefulset":   "StatefulSet не прочитан — выпуск не ведётся",
		"rollout.mode.controller_short": "выпуск ведёт контроллер",
		"rollout.mode.controller":       "выпуск ведёт контроллер: пробная копия, проверка, ворота, остальные по одной",

		// Rollout phase (rollout.phase_text).
		"rollout.phase.mode_switch":     "идёт переключение режима — выпуск версии начнётся после него",
		"rollout.phase.update_strategy": "у StatefulSet updateStrategy {type}: контроллер ведёт выпуск версии только при OnDelete — задайте в его манифесте updateStrategy.type: OnDelete",
		// Стратегия обновления StatefulSet не OnDelete (issues[] statefulset_update_strategy).
		"rollout.issue.update_strategy":           "StatefulSet {name}: updateStrategy {type} не поддерживается — контроллер ведёт выпуск версии (пробная копия, проверка, подтверждение) только при OnDelete и сейчас его не начинает, а Kubernetes сам обновляет копии при каждом изменении шаблона; задайте в манифесте updateStrategy.type: OnDelete и уберите rollingUpdate",
		"rollout.issue.update_strategy_partition": "StatefulSet {name}: updateStrategy {type} с partition {partition} не поддерживается — прежняя схема выпуска удалена, контроллер не следует partition и ведёт выпуск версии (пробная копия, проверка, подтверждение) только при OnDelete; задайте в манифесте updateStrategy.type: OnDelete и уберите rollingUpdate.partition",
		"rollout.phase.sts_converging":            "контроллер StatefulSet ещё не обработал новый шаблон",
		"rollout.phase.ds_converging":             "DaemonSet обновляется до шаблона StatefulSet",
		"rollout.phase.stopped":                   "выпуск {version} остановлен: {reason}. Остальные копии работают на прежней версии; исправить — новой версией или revert в git",
		"rollout.phase.stopped_egress":            "выпуск {version} остановлен: {reason}. Остальные копии работают на прежней версии; исправить — новой версией или возвратом прежней",
		"rollout.phase.verify_canary":             "выпуск {version}: пробная копия {instance} — {check}",
		"rollout.phase.verify_promoting":          "выпуск {version}: продвижение, обновлено {updated} из {total}; проверка {instance} — {check}",
		"rollout.phase.verify":                    "выпуск {version}: проверка {instance} — {check}",
		"rollout.phase.blocked":                   "выпуск {version}: обновлено {updated} из {total}; ждёт: {why}",
		"rollout.phase.waiting":                   "выпуск {version}: пробная копия {canary} исправна {for}, ждёт подтверждения — rollout.promote: {promote} в конфигурации контроллера",
		"rollout.phase.waiting_egress":            "выпуск {version}: пробная копия {canary} исправна {for}, ждёт подтверждения: поставьте объекту Egress аннотацию {annotation}={tag} (или задайте spec.rollout.promote: {promote})",
		"rollout.phase.waiting_egress_annotation": "выпуск {version}: пробная копия {canary} исправна {for}, ждёт подтверждения: задайте объекту Egress аннотацию {annotation}={tag} (сейчас она {current} и перекрывает spec.rollout.promote)",
		"rollout.phase.canary":                    "выпуск {version}: пробная копия {instance}",
		"rollout.phase.promoting":                 "выпуск {version}: продвижение, обновлено {updated} из {total}, следующая {instance}",
		"rollout.phase.with_wait":                 "{phase} — ждёт: {why}",

		// Verification of an updated instance.
		"rollout.verify.waiting":   "ждём: {check} (срок до {deadline})",
		"rollout.verify.healthy":   "исправна {for} из {need}",
		"rollout.verify.only":      "исправна только {for} из {need}",
		"rollout.verify.holds":     "держится {for} из {need}",
		"rollout.stopped":          "{instance} на новой версии {version} не стала исправной за {timeout}: {why}",
		"rollout.proven_unhealthy": "{instance} (уже на новой версии) сейчас неисправна: {why}",

		// Canary selection rule (rollout.canary_rule).
		"rollout.canary_rule.highest":           "копия с наибольшим номером",
		"rollout.canary_rule.last_node":         "последняя по имени ноды",
		"rollout.canary_rule.configured":        "rollout.canary: {canary} (если её нет — {fallback})",
		"rollout.canary_rule.configured_egress": "spec.rollout.canary: {canary} (если её нет — {fallback})",

		// Who promoted the rollout (rollout.promoted_by).
		"rollout.promoted_by.auto":          "автоматически (rollout.promote: auto)",
		"rollout.promoted_by.git":           "подтверждено в git: rollout.promote: {promote}",
		"rollout.promoted_by.revert":        "возврат к последней выпущенной версии (revert в git) — без ворот",
		"rollout.promoted_by.auto_egress":   "автоматически ({source})",
		"rollout.promoted_by.egress":        "подтверждено в объекте Egress: {source}",
		"rollout.promoted_by.revert_egress": "возврат к последней выпущенной версии — без ворот",
		"rollout.promote_source.spec":       "spec.rollout.promote: {value}",
		"rollout.promote_source.annotation": "аннотация {annotation}={value}",

		// What the next step waits for (rollout.blocked_text).
		"rollout.block.recreating":           "{instance} уже пересоздаётся",
		"rollout.block.verdict":              "вердикт {verdict} — копии не трогаю",
		"rollout.block.api":                  "состояние подов из API неизвестно или устарело",
		"rollout.block.api_error":            "состояние подов из API неизвестно или устарело: {error}",
		"rollout.block.set_stale":            "данные {kind} из API неизвестны или устарели: целевая ревизия может быть старой{err}",
		"rollout.block.min_available":        "исправных копий кроме {instance} — {healthy}, нужно не меньше {need} (rollout.min_available)",
		"rollout.block.min_available_egress": "исправных копий кроме {instance} — {healthy}, нужно не меньше {need} (spec.rollout.minAvailable)",
		"rollout.block.pdb": "PodDisruptionBudget не разрешил выселить под {pod} ({ago} назад, повтор через {retry}): {error} — " +
			"проверьте PDB копий: у DaemonSet нужен minAvailable целым числом (README, «Права контроллера», PDB)",
		"rollout.block.dry_run": "сухой режим ({setting}: false): только показываю",

		// Next action (scaling action reason).
		"rollout.reason.canary":  "пробная копия {instance} → {version}",
		"rollout.reason.promote": "обновить {instance} → {version} ({n} из {total})",

		// Rollout history (rollout.history[].text).
		"rollout.history.superseded":      "прерван новой версией {version}",
		"rollout.history.reverted":        "отменён: в git возвращена версия {version}",
		"rollout.history.reverted_egress": "отменён: возвращена версия {version}",
		"rollout.history.done":            "выпуск {version} завершён: обновлено {updated} из {total} за {took}",

		// Instance in a rollout (rollout.copies[].text).
		"rollout.copy.updating": "пересоздаётся",
		"rollout.copy.canary":   "пробная, на новой версии",
		"rollout.copy.updated":  "на новой версии",
		"rollout.copy.stopping": "останавливается для обновления",
		"rollout.copy.outdated": "на прежней версии",

		"rollout.from_build":          "сборка {build}",
		"rollout.promote_hint":        "проверьте пробную копию {canary} и подтвердите выпуск: rollout.promote: \"{version}\" в конфигурации контроллера; остальные копии работают на прежней версии",
		"rollout.promote_hint_egress": "проверьте пробную копию {canary} и подтвердите выпуск: поставьте объекту Egress аннотацию {annotation}={version}; остальные копии работают на прежней версии",

		// Status line of the text view.
		"rollout.status.idle":  "выпуск: все копии на {version}",
		"rollout.status.phase": "выпуск: {text}",
		"rollout.status.trim":  "выпуск ",

		// Promotion gate in words (rollout.promote_text).
		"rollout.promote.manual":        "после пробной копии — ждать подтверждения (rollout.promote: <версия> в git)",
		"rollout.promote.manual_egress": "после пробной копии — ждать подтверждения (аннотация {annotation}=<версия> у объекта Egress или spec.rollout.promote)",
		"rollout.promote.auto":          "после пробной копии — дальше сам, когда она исправна {soak}",
		"rollout.promote.version":       "подтверждена версия {version}; другая версия — ждёт подтверждения",

		// Configuration errors.
		"rollout.config.need_scaling":   "rollout: нужен блок scaling — выпуск версии идёт через API Kubernetes",
		"rollout.config.promote":        "rollout.promote: {value} — manual, auto или версия (тег образа, digest)",
		"rollout.config.promote_source": "rollout.promote_source: {value}: допустимы spec и annotation",
		"rollout.config.range":          "rollout.{name}: от {min} до {max}",
		"rollout.config.min_available":  "rollout.min_available: 0 (все остальные копии) или больше",
		"rollout.config.canary":         "rollout.canary: {value} — имя копии",

		// controller -check.
		"rollout.check.daemonset": "режим daemonset: копии — DaemonSet {daemonset} (создаёт и ведёт контроллер; " +
			"нужны права на daemonsets и list nodes, README «Права контроллера»), StatefulSet {statefulset} — 0 копий",
		"rollout.check.rollout": "выпуск версии: ведёт контроллер, если у StatefulSet updateStrategy OnDelete (у DaemonSet — всегда); " +
			"{promote}; soak {soak}, pause {pause}, verify_timeout {verify_timeout}",
		"rollout.check.auto_warning": "rollout.promote: auto — после пробной копии выпуск идёт дальше без человека",

		// Capacity (fixed, respect_capacity).
		"planned.capacity.ignored":          "ёмкость нод не учитывается ({setting}: false)",
		"planned.capacity.no_anti_affinity": "в шаблоне пода нет правила «одна копия на ноду» (обязательной podAntiAffinity по kubernetes.io/hostname) — ёмкость не ограничивает",
		"planned.capacity.no_nodes":         "список нод не получен — ёмкость неизвестна, желаемое = count",
		"planned.capacity.no_nodes_error":   "список нод не получен: {error} — ёмкость неизвестна, желаемое = count",
		"planned.capacity.desired":          "запрошено {requested}, размещается {fits}: {nodes}",
		"planned.capacity.nodes_none":       "подходящих нод нет",
		"planned.capacity.nodes":            "подходящих нод {n} ({list})",

		// Causes of a planned change (planned.changes[].cause).
		"planned.cause.mode_switch_from_ds": "переключение режима с daemonset на {mode} ({setting})",
		"planned.cause.node_fits":           "нода может принять копию: {capacity} (запрошено {requested})",
		"planned.cause.fewer_nodes":         "нод меньше, чем копий: {capacity} (запрошено {requested})",
		"planned.cause.count":               "настройка {setting}: {count} (конфигурация контроллера)",
		"planned.cause.count_egress":        "настройка {setting}: {count} (объект Egress)",
		"planned.cause.manual_replicas":     "spec.replicas StatefulSet изменено не контроллером: {replicas}",
		"planned.cause.replicas":            "spec.replicas StatefulSet: {replicas}",
		"planned.cause.rollout_detail":      "выпуск версии: {detail}",
		"planned.cause.rollout_version":     "выпуск версии {version}",
		"planned.cause.rollout_git":         "версия {version} в git",
		"planned.cause.rollout_egress":      "версия {version} объекта Egress",
		"planned.cause.stopped":             "{instance} остановлена штатно",
		"planned.cause.config":              "конфигурация контроллера изменена",
		"planned.cause.ds_switch_away":      "переключение режима на {mode} ({setting}): копии DaemonSet уходят по одной",
		"planned.cause.ds_switch_to":        "переключение режима на daemonset ({setting})",
		"planned.cause.ds_excluded":         "нода {node} исключена из DaemonSet",
		"planned.cause.ds_node_removed":     "нода {node} удалена из кластера",
		"planned.cause.ds_node_unsuitable":  "нода {node} больше не подходит для копий",
		"planned.cause.ds_node_fits":        "нода {node} подходит для копии",

		// A node in words.
		"planned.node.maintenance": "нода {node} на обслуживании",

		"planned.note.stale_api": "данные StatefulSet или подов из API Kubernetes устарели или не получены — плановые изменения не различаются, состояния показываются как есть",
		"planned.note.disabled":  "управление копиями выключено (нет блока scaling): плановые изменения не различаются",

		// Phase of an instance in a planned transition.
		"planned.phase.creating":         "создаётся",
		"planned.phase.recreating":       "пересоздаётся",
		"planned.phase.stopping_update":  "останавливается для обновления",
		"planned.phase.evicting":         "выселяется с ноды {node} (на обслуживании)",
		"planned.phase.stopping":         "останавливается",
		"planned.phase.waiting_node":     "ждёт ноду: {nodes} на обслуживании, свободных подходящих нод нет",
		"planned.phase.pending":          "ждёт размещения",
		"planned.phase.checking":         "запустилась, проверяет туннели",
		"planned.phase.starting":         "запускается",
		"planned.phase.refused":          "агент на {upstream} отказывает в месте: {why}",
		"planned.phase.starting_updated": "запускается после обновления",
		"planned.phase.node_down":        "нода не отвечает (на обслуживании) — копия вернётся вместе с нодой",

		// Kind of a planned change in words (instances[].planned_text).
		"planned.kind.count":       "число копий",
		"planned.kind.rollout":     "выпуск версии",
		"planned.kind.maintenance": "обслуживание ноды",
		"planned.instance_text":    "{kind}: {phase} ({cause}), {elapsed} из {limit}",

		// Completed planned changes (planned.recent[].text).
		"planned.event.stopped":          "{instance} остановлена штатно: число копий {from} → {to} ({cause}), остановка заняла {took}",
		"planned.event.started":          "{instance} запущена и готова: число копий {from} → {to} ({cause}), за {took}",
		"planned.event.updated":          "{instance} обновлена ({cause}), за {took}",
		"planned.event.back":             "{instance} снова работает (было: {cause}), ожидание заняло {took}",
		"planned.event.slots_removed":    "подключения {instance} сняты с {upstreams}",
		"planned.event.ds_stopped":       "копия DaemonSet {instance} остановлена штатно: {cause}, остановка заняла {took}",
		"planned.event.ds_stopped_no_ds": "копия DaemonSet {instance} остановлена штатно ({cause}), остановка заняла {took}",
		"planned.event.ds_updated":       "копия DaemonSet {instance} обновлена ({cause}), за {took}",
		"planned.event.ds_started":       "копия DaemonSet {instance} запущена и готова ({cause}), за {took}",
		"planned.event.ds_node_back":     "нода {node} вернулась, копия снова работает (ожидание {took})",

		// Planned changes in progress (planned.changes[].text).
		"planned.elapsed_limit":         "{elapsed} из {limit}",
		"planned.change.ds_down":        "копия DaemonSet {instances} уходит ({cause}), {elapsed}",
		"planned.change.scale_down":     "число копий {from} → {to} ({cause}): {instances} останавливается штатно, {elapsed}",
		"planned.change.scale_up":       "число копий {from} → {to} ({cause}): {instances} {phases}, {elapsed}",
		"planned.change.ds_up":          "новая копия DaemonSet ({cause}): {instances} {phases}, {elapsed}",
		"planned.change.rollout":        "выпуск версии: {instances} {phases}, {elapsed}",
		"planned.change.maintenance":    "{cause}: {instances} {phases}, {elapsed}",
		"planned.change.cleanup":        "подключения {instances} снимаются с {upstreams}: копия остановлена штатно",
		"planned.change.overdue":        "{text} — срок вышел ({limit}), проблемы копии снова учитываются в вердикте",
		"planned.change.config_wait":    "новая конфигурация применяется: ждём вторую копию контроллера, {elapsed} из {wait}",
		"planned.waiting.text":          "число копий {from} → {to}{target}: ждёт — {why}",
		"planned.waiting.until":         "число копий {from} → {to}{target}: ждёт, не раньше {at} — {why}",
		"planned.waiting.not_done":      "число копий {from} → {to}{target}: не делается — {why}",
		"planned.waiting.target":        " (на пути к {desired})",
		"planned.change.config_overdue": "новая конфигурация доехала не до всех копий контроллера за {wait} — изменения числа копий применены по конфигурации ведущей",
		"planned.issue":                 "плановое изменение — {text}",
	})
}
