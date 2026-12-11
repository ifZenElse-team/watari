package i18n

import (
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
)

// EnvVar is the environment variable that selects the language (overrides
// the config file; the -lang flag overrides it).
const EnvVar = "EGRESS_LANG"

// QueryParam is the HTTP query parameter that selects the response language
// (overrides Accept-Language).
const QueryParam = "lang"

// CookieName is the web UI cookie that remembers the language chosen with
// the switch in the page header.
const CookieName = "egress_lang"

// Sources is everything the language can come from, in priority order.
type Sources struct {
	Flag   string // -lang flag (highest priority)
	Env    string // value of EGRESS_LANG
	Config string // "language" in the config file (or spec.language)
	// Locale is consulted only for one-off commands, never for services
	// (instance, controller, operator): LC_ALL, then LC_MESSAGES, then LANG,
	// as POSIX defines.
	Locale func(string) string
}

// Resolve picks the language: flag, EGRESS_LANG, config, locale (if given),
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
// order. "*" means def. No acceptable language — def.
func FromAcceptLanguage(header string, def Lang) Lang {
	l, ok := fromAcceptLanguage(header, def)
	if !ok {
		return def
	}
	return l
}

func fromAcceptLanguage(header string, def Lang) (Lang, bool) {
	if strings.TrimSpace(header) == "" {
		return def, false
	}
	type cand struct {
		lang Lang
		q    float64
	}
	var cands []cand
	for _, part := range strings.Split(header, ",") {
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
			cands = append(cands, cand{def, q})
			continue
		}
		if l, ok := Parse(tag); ok {
			cands = append(cands, cand{l, q})
		}
	}
	if len(cands) == 0 {
		return def, false
	}
	sort.SliceStable(cands, func(a, b int) bool { return cands[a].q > cands[b].q })
	return cands[0].lang, true
}

// FromRequest picks the response language of an HTTP request: the ?lang=
// query parameter, then Accept-Language, then def (the server language).
func FromRequest(r *http.Request, def Lang) Lang {
	if r == nil {
		return def
	}
	if l, ok := Parse(r.URL.Query().Get(QueryParam)); ok {
		return l
	}
	return FromAcceptLanguage(r.Header.Get("Accept-Language"), def)
}

// FromUIRequest picks the language of a web UI page: ?lang=, then the
// language cookie, then Accept-Language, then def (the server language).
func FromUIRequest(r *http.Request, def Lang) Lang {
	if r == nil {
		return def
	}
	if l, ok := Parse(r.URL.Query().Get(QueryParam)); ok {
		return l
	}
	if c, err := r.Cookie(CookieName); err == nil {
		if l, ok := Parse(c.Value); ok {
			return l
		}
	}
	return FromAcceptLanguage(r.Header.Get("Accept-Language"), def)
}

// SetHeaders marks a response as being in language l and as varying by
// Accept-Language (and by Cookie when cookie is true): caches must not
// serve one language's response to a reader of the other.
func SetHeaders(w http.ResponseWriter, l Lang, cookie bool) {
	h := w.Header()
	h.Set("Content-Language", string(l))
	h.Add("Vary", "Accept-Language")
	if cookie {
		h.Add("Vary", "Cookie")
	}
}

// ServiceLang is the language of a service (instance, controller, operator)
// given the "language" value of its config: EGRESS_LANG, then the config,
// then English. The -lang flag reaches it through the environment: the
// command line sets EGRESS_LANG from -lang before starting the service, so
// every component resolves the same way, also after a config reload. The
// locale is deliberately not consulted for services.
func ServiceLang(config string) Lang {
	return Resolve(Sources{Env: os.Getenv(EnvVar), Config: config})
}
