package i18n

// Core entries: duration units, language names and the internal entries
// used by ErrMessage. Other areas register their own files
// (messages_<area>_en.go).
func init() {
	register(EN, "core", map[string]string{
		"core.with_cause": "{message}: {cause}",
		"core.value":      "{value}",

		"dur.s": "{n}s",
		"dur.m": "{n}m",
		"dur.h": "{n}h",
		"dur.d": "{n}d",

		"lang.name.en":     "English",
		"lang.name.ru":     "Russian",
		"lang.unsupported": "unsupported language {lang} (supported: {supported})",
	})
}
