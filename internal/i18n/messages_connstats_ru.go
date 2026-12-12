package i18n

func init() {
	register(RU, "connstats", map[string]string{
		"connstats.note.abnormal_others":   "сервер {upstream} выделяется: {share} его соединений за последний час оборвались после установления ({abnormal} из {total}), медиана остальных серверов — {baseline}",
		"connstats.note.abnormal_previous": "сервер {upstream} выделяется: {share} его соединений за последний час оборвались после установления ({abnormal} из {total}), часом раньше — {baseline}",
		"connstats.note.slow_others":       "сервер {upstream} выделяется: 95% первых байтов от адресатов за последний час пришли в пределах {p95}, медиана остальных серверов — {baseline}",
		"connstats.note.slow_previous":     "сервер {upstream} выделяется: 95% первых байтов от адресатов за последний час пришли в пределах {p95}, часом раньше — {baseline}",
		"connstats.seconds":                "{n} с",

		"connstats.summary":          "{established} {n:соединение|соединения|соединений}, оборвались {abnormal} ({share}){causes}; первый байт p95 {first_byte}, позже 8 с — {slow}; соединение p95 {connect}",
		"connstats.summary.causes":   ": {list}",
		"connstats.summary.http":     "; заголовки ответов HTTP p95 {p95}, позже 8 с — {slow}",
		"connstats.cause.reset":      "сброс {n}",
		"connstats.cause.timeout":    "тайм-аут {n}",
		"connstats.cause.no_data":    "без ответа {n}",
		"connstats.cause.idle":       "простой {n}",
		"connstats.text.last_hour":   "соединения за последний час: {summary}",
		"connstats.text.total":       "соединения с запуска экземпляров: {summary}",
		"connstats.text.no_data":     "нет статистики соединений от {instances} (старая версия)",
		"connstats.ui.last_hour":     "Соединения за час",
		"connstats.ui.last_5m":       "Соединения за 5 мин",
		"connstats.ui.total":         "Соединения с запуска",
		"connstats.ui.no_data":       "Нет статистики соединений",
		"connstats.ui.no_data_from":  "не сообщают {instances} (старая версия)",
		"connstats.ui.stands_out":    "выделяется",
		"connstats.ui.cell_hint":     "за час: соединений {established}, оборвались {abnormal}, первый байт позже 8 с — {slow}",
		"connstats.ui.cell_abnormal": "оборвались за час: {n}",
		"connstats.ui.cell_slow":     "первый байт позже 8 с за час: {n}",
	})
}
