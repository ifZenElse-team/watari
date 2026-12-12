package webui

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// sections are the page sections updated in place: template sec-<name>,
// element id="s-<name>". The order is the order on the page.
var sections = []string{"warnings", "head", "summary", "planned", "issues", "matrix", "scaling", "rollout", "servers", "instances", "tunnels", "ctl", "config"}

// templateSet is the page templates parsed once per language: the template
// functions (t, ago, ms, …) are bound to the language, so one render never
// mixes languages and nothing is re-parsed per request.
type templateSet map[i18n.Lang]*template.Template

// in returns the templates of language l (English if l is unknown).
func (ts templateSet) in(l i18n.Lang) *template.Template {
	if t, ok := ts[l]; ok {
		return t
	}
	return ts[i18n.Default]
}

func parseTemplates(now func() time.Time) templateSet {
	ts := templateSet{}
	for _, l := range i18n.Supported {
		ts[l] = parseTemplatesIn(l, now)
	}
	return ts
}

func parseTemplatesIn(l i18n.Lang, now func() time.Time) *template.Template {
	funcs := template.FuncMap{
		"t":   func(key string, kv ...any) template.HTML { return tHTML(l, key, kv...) },
		"ago": func(v any) template.HTML { return timeHTML(l, v, now(), true) },
		"at":  func(v any) template.HTML { return timeHTML(l, v, now(), false) },
		// future — the time is still ahead (a missing one is not).
		"future": func(v any) bool { t, ok := toTime(v); return ok && t.After(now()) },
		"bytes":  func(v any) template.HTML { return bytesHTML(l, v) },
		"ms":     func(p *float64) string { return fmtMs(l, p) },
		"secs":   func(p *float64) string { return fmtSecs(l, p) },
		"num":    func(v any) string { return fmtNum(l, v) },
		// connsum — one line about connection counters (connstats).
		"connsum": func(v any) string { return connSummary(l, v) },
		"dash": func(s string) string {
			if strings.TrimSpace(s) == "" {
				return "—"
			}
			return s
		},
		"initiator": func(egress bool, code string) string { return initiatorLabel(l, code, egress) },
		"join": func(l []string) string {
			if len(l) == 0 {
				return "—"
			}
			return strings.Join(l, ", ")
		},
		"yes":   func(b bool) string { return yesNo(l, b) },
		"st":    func(kind, code string) stateView { return stateOf(l, kind, code) },
		"trust": func(a *controller.UpstreamAgent) stateView { return trustLabel(l, a) },
		"short": shortFP,
		"src":   func(src string, ls controller.LeaderState) string { return sourceText(l, src, ls) },
		"upper": strings.ToUpper,
		"opt":   func(p *int) string { return optInt(p) },
		"bp": func(p *bool) string {
			if p == nil {
				return i18n.T(l, "ui.common.unknown")
			}
			return yesNo(l, *p)
		},
		"pct": func(a, b int) string {
			if b == 0 {
				return "—"
			}
			return i18n.T(l, "ui.common.n_of", "a", a, "b", b)
		},
		"canaryLink": func(name string) template.HTML {
			e := template.HTMLEscapeString(name)
			return template.HTML(`<a href="#i-` + e + `">` + e + `</a>`) //nolint:gosec // escaped above
		},
	}
	return template.Must(template.New("").Funcs(funcs).ParseFS(templateFS, "templates/*.html"))
}

// tHTML renders catalog key in language l for a template. The catalog text
// is trusted (it is ours and may carry simple markup such as <code>); every
// parameter is HTML-escaped unless it is already template.HTML (the output
// of ago, at, bytes): report texts and names never become markup.
func tHTML(l i18n.Lang, key string, kv ...any) template.HTML {
	args := make([]any, len(kv))
	for i, v := range kv {
		if i%2 == 0 {
			args[i] = v
			continue
		}
		switch x := v.(type) {
		case template.HTML:
			args[i] = string(x)
		case string:
			args[i] = template.HTMLEscapeString(x)
		case i18n.Localizer:
			args[i] = template.HTMLEscapeString(x.Localize(l))
		default:
			args[i] = template.HTMLEscapeString(fmt.Sprint(x))
		}
	}
	// Templates pass literal keys ({{t "ui.x"}}); the catalog test scans the
	// templates for them.
	return template.HTML(i18n.T(l, key, args...)) //nolint:gosec // i18n:dynamic; catalog text is trusted, parameters are escaped above
}

func yesNo(l i18n.Lang, b bool) string {
	if b {
		return i18n.T(l, "ui.common.yes")
	}
	return i18n.T(l, "ui.common.no")
}

// shortFP is "sha256:" and the first 12 characters of a fingerprint or hash
// (the full value goes into the tooltip).
func shortFP(s string) string {
	if len(s) > len("sha256:")+12 {
		return s[:len("sha256:")+12] + "…"
	}
	if s == "" {
		return "—"
	}
	return s
}

// toTime extracts a time from a template value (time.Time, *time.Time);
// ok=false means there is none.
func toTime(v any) (time.Time, bool) {
	switch t := v.(type) {
	case time.Time:
		return t, !t.IsZero()
	case *time.Time:
		if t == nil || t.IsZero() {
			return time.Time{}, false
		}
		return *t, true
	}
	return time.Time{}, false
}

// timeHTML is a <time> element with the exact time in the tooltip; rel —
// "3m ago" (app.js keeps it current), otherwise the UTC time of day (with
// the date when it is not today).
func timeHTML(l i18n.Lang, v any, now time.Time, rel bool) template.HTML {
	t, ok := toTime(v)
	if !ok {
		return "—"
	}
	t = t.UTC()
	exact := t.Format(i18n.T(l, "ui.time.exact"))
	text := t.Format("15:04:05")
	if rel {
		text = relText(l, now.Sub(t))
	} else if now.UTC().Format("20060102") != t.Format("20060102") {
		text = t.Format(i18n.T(l, "ui.time.day"))
	}
	attr := ""
	if rel {
		attr = " data-rel"
	}
	return template.HTML(fmt.Sprintf(`<time datetime="%s" title="%s"%s>%s</time>`, //nolint:gosec // everything is escaped
		t.Format(time.RFC3339Nano), template.HTMLEscapeString(exact), attr, template.HTMLEscapeString(text)))
}

// relText is "3m ago", "in 2h" (app.js applies the same rule).
func relText(l i18n.Lang, d time.Duration) string {
	future := d < 0
	if future {
		d = -d
	}
	if d < 5*time.Second {
		return i18n.T(l, "ui.js.rel_now")
	}
	if future {
		return i18n.T(l, "ui.js.rel_future", "d", i18n.Compact(d))
	}
	return i18n.T(l, "ui.js.rel_past", "d", i18n.Compact(d))
}

func fmtSecs(l i18n.Lang, p *float64) string {
	if p == nil {
		return "—"
	}
	return i18n.FormatDuration(l, time.Duration(*p*float64(time.Second)), i18n.StyleCompact)
}

// fmtMs is a latency: one decimal below 10 ms, whole milliseconds above.
func fmtMs(l i18n.Lang, p *float64) string {
	if p == nil {
		return "—"
	}
	v := *p
	if v < 10 {
		return i18n.T(l, "ui.js.ms", "v", i18n.FormatFloat(l, v, 1))
	}
	return i18n.T(l, "ui.js.ms", "v", i18n.FormatFloat(l, math.Round(v), 0))
}

// connSummary is one line about connection counters (a ConnCounts or a
// pointer to one; "—": none).
func connSummary(l i18n.Lang, v any) string {
	switch c := v.(type) {
	case *controller.ConnCounts:
		return controller.ConnSummary(l, c)
	case controller.ConnCounts:
		return controller.ConnSummary(l, &c)
	}
	return "—"
}

// fmtNum is an integer with the language's digit grouping.
func fmtNum(l i18n.Lang, v any) string {
	var n int64
	switch x := v.(type) {
	case int:
		n = int64(x)
	case int64:
		n = x
	case uint64:
		if x > math.MaxInt64 {
			return strconv.FormatUint(x, 10)
		}
		n = int64(x)
	case float64:
		n = int64(math.Round(x))
	default:
		return fmt.Sprint(v)
	}
	return i18n.FormatInt(l, n)
}

func optInt(p *int) string {
	if p == nil {
		return "—"
	}
	return strconv.Itoa(*p)
}

// bytesHTML is "1.3 MB" with the exact number in the tooltip.
func bytesHTML(l i18n.Lang, v any) template.HTML {
	var n float64
	switch x := v.(type) {
	case uint64:
		n = float64(x)
	case int64:
		n = float64(x)
	case int:
		n = float64(x)
	}
	return template.HTML(fmt.Sprintf(`<span title="%s">%s</span>`, //nolint:gosec // numbers and catalog text
		template.HTMLEscapeString(i18n.T(l, "ui.bytes.title", "n", fmtNum(l, v))), template.HTMLEscapeString(fmtBytes(l, n))))
}

func fmtBytes(l i18n.Lang, n float64) string {
	// i18n:keys ui.bytes.b ui.bytes.kb ui.bytes.mb ui.bytes.gb ui.bytes.tb
	units := []string{"ui.bytes.b", "ui.bytes.kb", "ui.bytes.mb", "ui.bytes.gb", "ui.bytes.tb"}
	i := 0
	for n >= 1024 && i < len(units)-1 {
		n /= 1024
		i++
	}
	if i == 0 {
		return i18n.T(l, units[i], "v", strconv.FormatFloat(n, 'f', 0, 64)) // i18n:dynamic
	}
	prec := 1
	if n >= 100 {
		prec = 0
	}
	return i18n.T(l, units[i], "v", i18n.FormatFloat(l, n, prec)) // i18n:dynamic
}

// renderSections renders the HTML of every section updated in place.
func renderSections(t *template.Template, v *pageView) (map[string]string, error) {
	out := make(map[string]string, len(sections))
	var b bytes.Buffer
	for _, s := range sections {
		b.Reset()
		if err := t.ExecuteTemplate(&b, "sec-"+s, v); err != nil {
			return nil, fmt.Errorf("section %s: %w", s, err)
		}
		out[s] = b.String()
	}
	return out, nil
}

// jsDict is the part of the catalog the page script needs (keys ui.js.*)
// in language l, as JSON for the page; built once per language.
func jsDict(l i18n.Lang) json.RawMessage {
	m := map[string]string{}
	for _, k := range i18n.Keys(l) {
		if strings.HasPrefix(k, "ui.js.") {
			tpl, _ := i18n.Template(l, k)
			m[k] = tpl
		}
	}
	b, _ := json.Marshal(struct {
		Lang string            `json:"lang"`
		T    map[string]string `json:"t"`
	}{string(l), m})
	return b
}

// langLink is one entry of the language switch in the page header.
type langLink struct {
	Code    string
	Short   string
	Name    string
	Current bool
}

// langLinks is the language switch for a page in language cur. The link
// only sets the viewer's preference (cookie watari_lang): it changes nothing
// in the system.
func langLinks(cur i18n.Lang) []langLink {
	names := map[i18n.Lang]string{
		i18n.EN: i18n.T(cur, "lang.name.en"),
		i18n.RU: i18n.T(cur, "lang.name.ru"),
	}
	out := make([]langLink, 0, len(i18n.Supported))
	for _, l := range i18n.Supported {
		out = append(out, langLink{Code: string(l), Short: strings.ToUpper(string(l)), Name: names[l], Current: l == cur})
	}
	return out
}
