package i18n

func init() {
	register(RU, "core", map[string]string{
		"core.with_cause": "{message}: {cause}",
		"core.value":      "{value}",

		"dur.s": "{n} с",
		"dur.m": "{n} мин",
		"dur.h": "{n} ч",
		"dur.d": "{n} д",

		"lang.name.en":     "английский",
		"lang.name.ru":     "русский",
		"lang.unsupported": "язык {lang} не поддерживается (есть: {supported})",
	})
}
