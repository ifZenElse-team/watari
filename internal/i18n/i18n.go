// Package i18n renders human-readable text in the reader's language.
//
// A message is a stable key plus named parameters (Message); its text is
// looked up in a per-language catalog only when the message is rendered.
// Code never builds human text with fmt.Sprintf directly: it builds a
// Message (or an *Error), and the boundary that knows the audience renders
// it:
//
//   - command output, configuration errors: the language of the command
//     (Resolve with the locale);
//   - HTTP responses (/status, /check, the web UI, /v1/*): the language of
//     the request (FromRequest), falling back to the server language;
//   - Kubernetes conditions and events, Telegram notifications: the server
//     language (or the notification language, when configured);
//   - structured logs: never translated. Log "msg" values are stable English
//     strings written directly in code (not catalog entries), so logs look
//     the same on every installation and can be searched by the same rules.
//
// Catalogs are split by area (messages_<area>_en.go, messages_<area>_ru.go);
// each file registers its map in init. A key lives in exactly one area
// (registration panics on a duplicate). Every language has the same keys and
// every translation of a key uses the same parameters (TestCatalogComplete).
//
// Templates reference parameters by name: "slot limit reached ({max})". A
// parameter may select a plural form of a word: "{n} {n:instance|instances}"
// in English; Russian lists three forms (one|few|many). A missing
// translation falls back to English; an unknown key renders as the key and
// its parameters and never panics.
//
// Kubernetes condition and event reasons, verdicts, issue kinds, states and
// phases are machine values: they are CamelCase or lowercase constants in
// code, never catalog keys, and never translated.
package i18n

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Lang is a supported language.
type Lang string

// Supported languages. English is the default everywhere.
const (
	EN Lang = "en"
	RU Lang = "ru"

	Default = EN
)

// Supported lists the supported languages in display order.
var Supported = []Lang{EN, RU}

// catalogs: language → key → template. Filled by register from the init
// functions of the messages_<area>_<lang>.go files.
var catalogs = map[Lang]map[string]string{EN: {}, RU: {}}

// areas: key → area that registered it (to report duplicates and for tests).
var areas = map[string]string{}

// register adds an area's templates to a language catalog. A key registered
// twice in the same language is a programming error.
func register(l Lang, area string, m map[string]string) {
	c, ok := catalogs[l]
	if !ok {
		panic("i18n: unsupported language " + string(l))
	}
	for k, v := range m {
		if _, dup := c[k]; dup {
			panic(fmt.Sprintf("i18n: key %q registered twice (%s, %s)", k, areas[k+"/"+string(l)], area))
		}
		c[k] = v
		areas[k+"/"+string(l)] = area
	}
}

// Parse recognises a language tag or locale name: "en", "ru", "RU",
// "ru-RU", "ru_RU.UTF-8", "en_US@euro". It reports false for anything else
// (including "C" and "POSIX").
func Parse(s string) (Lang, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	if i := strings.IndexAny(s, "-_.@"); i >= 0 {
		s = s[:i]
	}
	for _, l := range Supported {
		if s == string(l) {
			return l, true
		}
	}
	return "", false
}

// Valid reports whether s is empty or a supported language (for config
// validation: "" means "not set").
func Valid(s string) bool {
	if strings.TrimSpace(s) == "" {
		return true
	}
	_, ok := Parse(s)
	return ok
}

// Message is a catalog key with named parameters. The zero Message means
// "no message". A Message with Raw set and no Key is a text that is not in
// the catalog (for example, a text received from an older peer that sends no
// code); it renders as is in every language.
type Message struct {
	Key  string
	Args []any // alternating name, value: "max", 32, "slot", "a/b"
	Raw  string
}

// M builds a Message. kv alternates parameter names (strings) and values.
func M(key string, kv ...any) Message { return Message{Key: key, Args: kv} }

// Plain wraps a text that has no catalog key; it renders the same in every
// language.
func Plain(s string) Message { return Message{Raw: s} }

// IsZero reports whether m carries no message.
func (m Message) IsZero() bool { return m.Key == "" && m.Raw == "" }

// In renders m in language l.
func (m Message) In(l Lang) string {
	if m.Key == "" {
		return m.Raw
	}
	tpl, ok := catalogs[l][m.Key]
	if !ok {
		tpl, ok = catalogs[Default][m.Key]
	}
	if !ok {
		if m.Raw != "" {
			return m.Raw
		}
		return m.fallback()
	}
	return render(l, tpl, m.Args)
}

// String renders m in English (logs, error strings).
func (m Message) String() string { return m.In(Default) }

// Localize implements Localizer.
func (m Message) Localize(l Lang) string { return m.In(l) }

// Arg returns the value of parameter name (nil if absent).
func (m Message) Arg(name string) any {
	for i := 0; i+1 < len(m.Args); i += 2 {
		if fmt.Sprint(m.Args[i]) == name {
			return m.Args[i+1]
		}
	}
	return nil
}

func (m Message) fallback() string {
	var b strings.Builder
	b.WriteString(m.Key)
	for i := 0; i+1 < len(m.Args); i += 2 {
		fmt.Fprintf(&b, " %v=%v", m.Args[i], renderValue(Default, m.Args[i+1]))
	}
	return b.String()
}

// T renders key with parameters in language l (shorthand for M(...).In(l)).
func T(l Lang, key string, kv ...any) string { return M(key, kv...).In(l) }

// Join renders messages in l and joins them with sep.
func Join(l Lang, ms []Message, sep string) string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		if s := m.In(l); s != "" {
			out = append(out, s)
		}
	}
	return strings.Join(out, sep)
}

func render(l Lang, tpl string, kv []any) string {
	if !strings.Contains(tpl, "{") {
		return tpl
	}
	vals := make(map[string]any, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		vals[fmt.Sprint(kv[i])] = kv[i+1]
	}
	var b strings.Builder
	for {
		i := strings.IndexByte(tpl, '{')
		if i < 0 {
			b.WriteString(tpl)
			return b.String()
		}
		j := strings.IndexByte(tpl[i:], '}')
		if j < 0 {
			b.WriteString(tpl)
			return b.String()
		}
		inner := tpl[i+1 : i+j]
		b.WriteString(tpl[:i])
		name, forms, plural := placeholder(inner)
		v, ok := vals[name]
		switch {
		case !ok || !isParamName(name):
			b.WriteString(tpl[i : i+j+1])
		case plural:
			b.WriteString(pluralForm(l, v, strings.Split(forms, "|")))
		default:
			b.WriteString(renderValue(l, v))
		}
		tpl = tpl[i+j+1:]
	}
}

// renderValue formats a parameter value in language l: a nested Message, a
// Localizer and a localizable error are rendered in l too; other values with
// fmt.Sprint.
func renderValue(l Lang, v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case Message:
		return x.In(l)
	case Localizer:
		return x.Localize(l)
	case error:
		return Text(l, x)
	default:
		return fmt.Sprint(x)
	}
}

// placeholder splits the inside of a "{...}" into a parameter name and, for a
// plural selector, its word forms. A part after ':' is a plural selector only
// when it lists forms separated by '|'; otherwise the whole placeholder is not
// a parameter (an empty name), so a literal such as "{name: vpn-1}" in a
// catalog text renders as is and does not count as a use of "name".
func placeholder(inner string) (name, forms string, plural bool) {
	name, forms, colon := strings.Cut(inner, ":")
	if !colon {
		return name, "", false
	}
	if !strings.Contains(forms, "|") {
		return "", "", false
	}
	return name, forms, true
}

func isParamName(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return true
}

// Params returns the sorted, de-duplicated parameter names used by a
// template (plural selectors count as uses of their parameter).
func Params(tpl string) []string {
	seen := map[string]bool{}
	for {
		i := strings.IndexByte(tpl, '{')
		if i < 0 {
			break
		}
		j := strings.IndexByte(tpl[i:], '}')
		if j < 0 {
			break
		}
		if name, _, _ := placeholder(tpl[i+1 : i+j]); isParamName(name) {
			seen[name] = true
		}
		tpl = tpl[i+j+1:]
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Keys returns the sorted keys of a language catalog.
func Keys(l Lang) []string {
	out := make([]string, 0, len(catalogs[l]))
	for k := range catalogs[l] {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Template returns the raw template of key in language l.
func Template(l Lang, key string) (string, bool) {
	t, ok := catalogs[l][key]
	return t, ok
}

// Has reports whether key is in the catalog.
func Has(key string) bool {
	_, ok := catalogs[Default][key]
	return ok
}

// Localizer is implemented by values and errors that can describe
// themselves in a given language.
type Localizer interface {
	Localize(Lang) string
}

// Error is an error with a localizable message and an optional cause.
// Error() is English: "<message>: <cause>".
type Error struct {
	Msg Message
	Err error
}

// Errorf returns a localizable error (no cause).
func Errorf(key string, kv ...any) *Error { return &Error{Msg: M(key, kv...)} }

// Wrap returns a localizable error with a cause; the cause is appended to
// the message as is (causes are low-level diagnostics: os, net, yaml errors
// stay in English) or localized when it is itself a Localizer.
func Wrap(err error, key string, kv ...any) *Error {
	return &Error{Msg: M(key, kv...), Err: err}
}

// AsError turns a Message into an error.
func AsError(m Message) *Error { return &Error{Msg: m} }

func (e *Error) Error() string { return e.Localize(Default) }

// Localize renders the message in l and appends the cause, localizing it too
// when the cause is itself a Localizer.
func (e *Error) Localize(l Lang) string {
	s := e.Msg.In(l)
	if e.Err != nil {
		if s == "" {
			return Text(l, e.Err)
		}
		s += ": " + Text(l, e.Err)
	}
	return s
}

func (e *Error) Unwrap() error { return e.Err }

// Text renders err in language l: the outermost Localizer in the chain
// decides; plain errors (os, net, yaml…) are returned as is.
func Text(l Lang, err error) string {
	if err == nil {
		return ""
	}
	if lz, ok := err.(Localizer); ok {
		return lz.Localize(l)
	}
	var lz Localizer
	if errors.As(err, &lz) {
		// A plain wrapper (fmt.Errorf("%w")) around a localizable error: keep
		// the wrapper's prefix, localize the rest.
		if inner, ok := lz.(error); ok {
			outer := err.Error()
			if suffix := inner.Error(); strings.HasSuffix(outer, suffix) {
				return outer[:len(outer)-len(suffix)] + lz.Localize(l)
			}
		}
		return err.Error()
	}
	return err.Error()
}

// ErrMessage turns an error into a Message that renders like Text: an
// *Error keeps its key and cause, anything else becomes Plain(err.Error()).
// The zero Message for nil.
func ErrMessage(err error) Message {
	if err == nil {
		return Message{}
	}
	var e *Error
	if errors.As(err, &e) && e == err {
		if e.Err == nil {
			return e.Msg
		}
		return M(keyWithCause, "message", e.Msg, "cause", ErrMessage(e.Err))
	}
	if _, ok := err.(Localizer); ok {
		return Message{Key: keyLocalizer, Args: []any{"value", err}}
	}
	if errors.As(err, &e) {
		// A plain wrapper around a localizable error: render through Text.
		return Message{Key: keyLocalizer, Args: []any{"value", textErr{err}}}
	}
	return Plain(err.Error())
}

// keyWithCause and keyLocalizer are internal catalog entries ("{message}:
// {cause}" and "{value}") used by ErrMessage.
const (
	keyWithCause = "core.with_cause"
	keyLocalizer = "core.value"
)

type textErr struct{ err error }

func (t textErr) Localize(l Lang) string { return Text(l, t.err) }

type ctxKey struct{}

// WithLang returns a context that carries the language of the current
// request or command.
func WithLang(ctx context.Context, l Lang) context.Context {
	return context.WithValue(ctx, ctxKey{}, l)
}

// FromContext returns the language carried by ctx (Default if none).
func FromContext(ctx context.Context) Lang {
	if ctx != nil {
		if l, ok := ctx.Value(ctxKey{}).(Lang); ok {
			return l
		}
	}
	return Default
}

// ParseStrict is Parse for configuration values: "" is (Default, nil), an
// unsupported value is a localizable error.
func ParseStrict(s string) (Lang, error) {
	if strings.TrimSpace(s) == "" {
		return Default, nil
	}
	if l, ok := Parse(s); ok {
		return l, nil
	}
	names := make([]string, len(Supported))
	for i, l := range Supported {
		names[i] = string(l)
	}
	return "", Errorf("lang.unsupported", "lang", strconv.Quote(s), "supported", strings.Join(names, ", "))
}
