// Package i18n renders human-readable messages in the operator's language.
//
// A message is a stable key plus named parameters (Message); the text is
// looked up in a per-language catalog (messages_en.go, messages_ru.go) only
// when the message is rendered. Code never builds human text with
// fmt.Sprintf directly — it builds a Message, and the caller that knows the
// audience (CLI output, API response, log) renders it:
//
//   - CLI output and API "message"/"problem" fields: rendered in the selected
//     language (see Resolve and FromAcceptLanguage);
//   - structured logs: messages are stable English strings written directly
//     in code (not catalog entries), so logs look the same on every
//     installation and can be searched and parsed by the same rules.
//
// Templates reference parameters by name: "slot limit reached ({max})".
// Every translation of a key must use exactly the same set of parameters
// (checked by TestCatalogComplete). A missing translation falls back to
// English; a missing key renders as the key and its parameters, never panics.
package i18n

import (
	"context"
	"errors"
	"fmt"
	"sort"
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

var catalogs = map[Lang]map[string]string{
	EN: messagesEN,
	RU: messagesRU,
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

// Message is a catalog key with named parameters. The zero Message means
// "no message".
type Message struct {
	Key  string
	Args []any // alternating name, value: "max", 32, "slot", "a/b"
}

// M builds a Message. kv alternates parameter names (strings) and values.
func M(key string, kv ...any) Message { return Message{Key: key, Args: kv} }

// IsZero reports whether m carries no message.
func (m Message) IsZero() bool { return m.Key == "" }

// In renders m in language l.
func (m Message) In(l Lang) string {
	if m.Key == "" {
		return ""
	}
	tpl, ok := catalogs[l][m.Key]
	if !ok {
		tpl, ok = catalogs[Default][m.Key]
	}
	if !ok {
		return m.fallback()
	}
	return render(l, tpl, m.Args)
}

// String renders m in English (logs, error strings).
func (m Message) String() string { return m.In(Default) }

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

func render(l Lang, tpl string, kv []any) string {
	if !strings.Contains(tpl, "{") {
		return tpl
	}
	vals := make(map[string]string, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		vals[fmt.Sprint(kv[i])] = renderValue(l, kv[i+1])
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
		name := tpl[i+1 : i+j]
		b.WriteString(tpl[:i])
		if v, ok := vals[name]; ok && isParamName(name) {
			b.WriteString(v)
		} else {
			b.WriteString(tpl[i : i+j+1])
		}
		tpl = tpl[i+j+1:]
	}
}

// renderValue formats a parameter value in language l: a nested Message and
// a localizable error are rendered in l too; other values with fmt.Sprint.
func renderValue(l Lang, v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case Message:
		return x.In(l)
	case error:
		return Text(l, x)
	default:
		return fmt.Sprint(x)
	}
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

// Params returns the sorted, de-duplicated parameter names used by a template.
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
		if name := tpl[i+1 : i+j]; isParamName(name) {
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

// Localizer is implemented by errors that can describe themselves in a
// given language.
type Localizer interface {
	Localize(Lang) string
}

// Error is an error with a localizable message and an optional cause. Error()
// is English: "<message>: <cause>".
type Error struct {
	Msg Message
	Err error
}

// Errorf returns a localizable error (no cause).
func Errorf(key string, kv ...any) *Error { return &Error{Msg: M(key, kv...)} }

// Wrap returns a localizable error with a cause; the cause is appended to
// the message as is (causes are low-level diagnostics and stay in English).
func Wrap(err error, key string, kv ...any) *Error { return &Error{Msg: M(key, kv...), Err: err} }

func (e *Error) Error() string { return e.Localize(Default) }

// Localize renders the message in l and appends the cause, localizing it too
// when the cause is itself a Localizer.
func (e *Error) Localize(l Lang) string {
	s := e.Msg.In(l)
	if e.Err != nil {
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
		// the wrapper's English prefix, localize the rest.
		inner := lz.(error)
		outer := err.Error()
		if suffix := inner.Error(); strings.HasSuffix(outer, suffix) {
			return outer[:len(outer)-len(suffix)] + lz.Localize(l)
		}
		return outer
	}
	return err.Error()
}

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
