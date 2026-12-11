package i18n

import (
	"sort"
	"strconv"
	"strings"
)

// EnvVar is the environment variable that selects the language
// (overrides the config file; the -lang flag overrides it).
const EnvVar = "BANNIN_LANG"

// Sources is everything the language can come from, in priority order.
type Sources struct {
	Flag   string // -lang flag (highest priority)
	Env    string // value of BANNIN_LANG
	Config string // "language" in the config file
	// Locale is consulted only for one-off commands (not for the service):
	// LC_ALL, then LC_MESSAGES, then LANG, as POSIX defines.
	Locale func(string) string
}

// Resolve picks the language: flag, BANNIN_LANG, config, locale (if given),
// English. Values that are not a supported language are skipped.
func Resolve(s Sources) Lang {
	for _, v := range []string{s.Flag, s.Env, s.Config} {
		if l, ok := Parse(v); ok {
			return l
		}
	}
	if s.Locale != nil {
		if l, ok := FromLocale(s.Locale); ok {
			return l
		}
	}
	return Default
}

// FromLocale reads the POSIX locale variables (LC_ALL, LC_MESSAGES, LANG —
// the first non-empty one wins) and reports its language if supported.
func FromLocale(getenv func(string) string) (Lang, bool) {
	for _, name := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if v := getenv(name); v != "" {
			return Parse(v)
		}
	}
	return "", false
}

// FromAcceptLanguage picks the supported language with the highest q-value
// from an HTTP Accept-Language header (RFC 9110, 12.5.4); ties keep header
// order. "*" means the default def. No acceptable language — def.
func FromAcceptLanguage(header string, def Lang) Lang {
	if strings.TrimSpace(header) == "" {
		return def
	}
	type cand struct {
		lang Lang
		q    float64
		pos  int
	}
	var cands []cand
	for i, part := range strings.Split(header, ",") {
		tag, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		tag = strings.TrimSpace(tag)
		q := 1.0
		for _, p := range strings.Split(params, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
			if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
				f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
				if err != nil || f < 0 || f > 1 {
					f = 0
				}
				q = f
			}
		}
		if q <= 0 {
			continue
		}
		if tag == "*" {
			cands = append(cands, cand{def, q, i})
			continue
		}
		if l, ok := Parse(tag); ok {
			cands = append(cands, cand{l, q, i})
		}
	}
	if len(cands) == 0 {
		return def
	}
	sort.SliceStable(cands, func(a, b int) bool { return cands[a].q > cands[b].q })
	return cands[0].lang
}
