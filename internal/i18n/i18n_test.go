package i18n

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Test-only entries (prefix "test.", ignored by TestKeysUsed).
func init() {
	register(EN, "test", map[string]string{
		"test.slots":    "{n} {n:slot|slots} left on {server}",
		"test.outer":    "server {server}: {inner}",
		"test.inner":    "slot limit reached ({max})",
		"test.literal":  "pattern [a-z]{1,40} for {name}",
		"test.colon":    "write {name: vpn-1} for {name}",
		"test.duration": "for {d}",
	})
	register(RU, "test", map[string]string{
		"test.slots":    "на {server} осталось {n} {n:место|места|мест}",
		"test.outer":    "сервер {server}: {inner}",
		"test.inner":    "достигнут предел мест ({max})",
		"test.literal":  "шаблон [a-z]{1,40} для {name}",
		"test.colon":    "напишите {name: vpn-1} для {name}",
		"test.duration": "уже {d}",
	})
}

func TestParse(t *testing.T) {
	for in, want := range map[string]Lang{"en": EN, "ru": RU, "RU": RU, "ru-RU": RU, "ru_RU.UTF-8": RU, "en_US@euro": EN, " en ": EN} {
		if got, ok := Parse(in); !ok || got != want {
			t.Errorf("%q: %q %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "C", "POSIX", "de", "C.UTF-8", "english"} {
		if got, ok := Parse(in); ok {
			t.Errorf("%q: unexpectedly %q", in, got)
		}
	}
	if l, err := ParseStrict(""); err != nil || l != EN {
		t.Fatal(l, err)
	}
	if _, err := ParseStrict("de"); err == nil || !strings.Contains(err.Error(), `"de"`) || !hasCyrillic(Text(RU, err)) {
		t.Fatal(err)
	}
	if !Valid("") || !Valid("ru") || Valid("fr") {
		t.Fatal("Valid")
	}
}

func TestRenderAndPlural(t *testing.T) {
	cases := []struct {
		n      int
		en, ru string
	}{
		{1, "1 slot left on a", "на a осталось 1 место"},
		{2, "2 slots left on a", "на a осталось 2 места"},
		{5, "5 slots left on a", "на a осталось 5 мест"},
		{11, "11 slots left on a", "на a осталось 11 мест"},
		{21, "21 slots left on a", "на a осталось 21 место"},
		{0, "0 slots left on a", "на a осталось 0 мест"},
	}
	for _, c := range cases {
		m := M("test.slots", "n", c.n, "server", "a")
		if got := m.In(EN); got != c.en {
			t.Errorf("en %d: %q", c.n, got)
		}
		if got := m.In(RU); got != c.ru {
			t.Errorf("ru %d: %q", c.n, got)
		}
	}
	// Plural over a float that came from JSON.
	if got := M("test.slots", "n", 3.0, "server", "a").In(RU); got != "на a осталось 3 места" {
		t.Fatal(got)
	}
	// Unknown language → English; unknown key → key and parameters.
	if got := M("test.inner", "max", 3).In("de"); got != "slot limit reached (3)" {
		t.Fatal(got)
	}
	if got := M("no.such.key", "a", 1).In(RU); got != "no.such.key a=1" {
		t.Fatal(got)
	}
	// Literal braces that are not parameter names stay as they are.
	if got := M("test.literal", "name", "x").In(EN); got != "pattern [a-z]{1,40} for x" {
		t.Fatal(got)
	}
	// Nested messages render in the same language.
	m := M("test.outer", "server", "s1", "inner", M("test.inner", "max", 32))
	if m.In(RU) != "сервер s1: достигнут предел мест (32)" || m.String() != "server s1: slot limit reached (32)" {
		t.Fatal(m.In(RU), m.String())
	}
	if !(Message{}).IsZero() || (Message{}).In(EN) != "" || Plain("x").In(RU) != "x" || Plain("x").IsZero() {
		t.Fatal("zero / plain message")
	}
	if got := Join(RU, []Message{M("test.inner", "max", 1), {}, Plain("p")}, "; "); got != "достигнут предел мест (1); p" {
		t.Fatal(got)
	}
	if m.Arg("server") != "s1" || m.Arg("nope") != nil {
		t.Fatal("Arg")
	}
	if got := Params("{a} {b:x|y} {a} {Bad} {c-d}"); fmt.Sprint(got) != "[a b]" {
		t.Fatal(got)
	}
	// A ':' without '|' is not a plural selector: "{name: vpn-1}" is a
	// literal, rendered as is and not counted as a use of "name".
	if got := M("test.colon", "name", "x").In(EN); got != "write {name: vpn-1} for x" {
		t.Fatal(got)
	}
	if got := Params("{name: vpn-1} {k:v}"); len(got) != 0 {
		t.Fatal(got)
	}
	if got := Params("{name: vpn-1} for {name}"); fmt.Sprint(got) != "[name]" {
		t.Fatal(got)
	}
}

func TestDuration(t *testing.T) {
	cases := []struct {
		d      time.Duration
		s      DurationStyle
		en, ru string
	}{
		{45 * time.Second, StyleAge, "45s", "45 с"},
		{3 * time.Minute, StyleAge, "3m", "3 мин"},
		{3*time.Minute + 5*time.Second, StyleAge, "3m 5s", "3 мин 5 с"},
		{2 * time.Hour, StyleAge, "2h 0m", "2 ч 0 мин"},
		{27 * time.Hour, StyleAge, "1d 3h", "1 д 3 ч"},
		{27 * time.Hour, StyleHM, "27h 0m", "27 ч 0 мин"},
		{12*time.Minute + 30*time.Second, StyleCompact, "12m", "12 мин"},
		{3*time.Minute + 12*time.Second, StyleCompact, "3m 12s", "3 мин 12 с"},
		{2 * time.Hour, StyleCompact, "2h", "2 ч"},
		{72 * time.Hour, StyleCompact, "3d", "3 д"},
		{-time.Second, StyleAge, "0s", "0 с"},
	}
	for _, c := range cases {
		if got := FormatDuration(EN, c.d, c.s); got != c.en {
			t.Errorf("en %v/%d: %q", c.d, c.s, got)
		}
		if got := FormatDuration(RU, c.d, c.s); got != c.ru {
			t.Errorf("ru %v/%d: %q", c.d, c.s, got)
		}
	}
	if got := M("test.duration", "d", Age(65*time.Second)).In(RU); got != "уже 1 мин 5 с" {
		t.Fatal(got)
	}
}

func TestNumbers(t *testing.T) {
	if FormatInt(EN, 1234567) != "1,234,567" || FormatInt(RU, 1234567) != "1 234 567" || FormatInt(EN, -1234) != "-1,234" || FormatInt(RU, 999) != "999" {
		t.Fatal(FormatInt(EN, 1234567), FormatInt(RU, 1234567))
	}
	if FormatFloat(EN, 1.25, 1) != "1.2" && FormatFloat(EN, 1.25, 1) != "1.3" {
		t.Fatal(FormatFloat(EN, 1.25, 1))
	}
	if FormatFloat(RU, 2.5, 1) != "2,5" {
		t.Fatal(FormatFloat(RU, 2.5, 1))
	}
	if got := (List{"a", M("test.inner", "max", 2)}).Localize(RU); got != "a, достигнут предел мест (2)" {
		t.Fatal(got)
	}
}

func TestErrors(t *testing.T) {
	cause := errors.New("open /x: permission denied")
	e := Wrap(cause, "test.inner", "max", 1)
	if e.Error() != "slot limit reached (1): open /x: permission denied" {
		t.Fatal(e.Error())
	}
	if !errors.Is(e, cause) {
		t.Fatal("Unwrap")
	}
	if got := Text(RU, e); got != "достигнут предел мест (1): open /x: permission denied" {
		t.Fatal(got)
	}
	// A plain wrapper around a localizable error keeps its prefix.
	w := fmt.Errorf("prefix: %w", Errorf("test.inner", "max", 2))
	if got := Text(RU, w); got != "prefix: достигнут предел мест (2)" {
		t.Fatal(got)
	}
	if Text(RU, cause) != cause.Error() || Text(RU, nil) != "" {
		t.Fatal("plain errors")
	}
	// ErrMessage renders like Text, as a message.
	for _, err := range []error{e, w, cause, Errorf("test.inner", "max", 3)} {
		if got, want := ErrMessage(err).In(RU), Text(RU, err); got != want {
			t.Errorf("ErrMessage(%v): %q, Text %q", err, got, want)
		}
	}
	if !ErrMessage(nil).IsZero() {
		t.Fatal("nil error")
	}
	// An error as a parameter is localized.
	if got := M("test.outer", "server", "s", "inner", e).In(RU); got != "сервер s: достигнут предел мест (1): open /x: permission denied" {
		t.Fatal(got)
	}
}

// TestWire: a message travels as code + parameters through JSON and is
// rendered by the reader in its own language; missing or unknown codes fall
// back to the text sent alongside.
func TestWire(t *testing.T) {
	src := M("test.outer", "server", "s1", "inner", M("test.inner", "max", 32))
	code, params := Encode(src)
	b, err := json.Marshal(map[string]any{"text": src.In(RU), "text_code": code, "text_params": params})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Text   string         `json:"text"`
		Code   string         `json:"text_code"`
		Params map[string]any `json:"text_params"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	m := Decode(got.Code, got.Params, got.Text)
	if m.In(EN) != src.In(EN) || m.In(RU) != src.In(RU) {
		t.Fatalf("%q / %q", m.In(EN), m.In(RU))
	}
	// Durations and numbers keep their meaning.
	code, params = Encode(M("test.duration", "d", Age(65*time.Second)))
	b, _ = json.Marshal(params)
	var p map[string]any
	_ = json.Unmarshal(b, &p)
	if got := Decode(code, p, "").In(RU); got != "уже 1 мин 5 с" {
		t.Fatal(got)
	}
	// Errors keep their cause.
	code, params = EncodeErr(Wrap(errors.New("dial tcp: timeout"), "test.inner", "max", 4))
	b, _ = json.Marshal(params)
	p = nil
	_ = json.Unmarshal(b, &p)
	de := DecodeErr(code, p, "fallback")
	if Text(RU, de) != "достигнут предел мест (4): dial tcp: timeout" || de.Error() != "slot limit reached (4): dial tcp: timeout" {
		t.Fatal(Text(RU, de), de.Error())
	}
	if c, _ := EncodeErr(errors.New("plain")); c != "" {
		t.Fatal("plain errors have no code")
	}
	if DecodeErr("", nil, "") != nil || DecodeErr("", nil, "old text").Error() != "old text" {
		t.Fatal("DecodeErr without a code")
	}
	// No code (an older producer), an unknown code (a newer producer), or
	// parameters that do not fit the template: the text as sent.
	for _, c := range []struct {
		code   string
		params map[string]any
	}{{"", nil}, {"test.from_the_future", nil}, {"test.inner", map[string]any{"other": 1}},
		// A nested message whose code this binary does not have (a producer
		// of another version), in a parameter, in a list, as the cause, or
		// one whose parameters do not fit: the whole text as sent, not a
		// text with an empty piece.
		{"test.outer", map[string]any{"server": "vpn-1", "inner": map[string]any{"code": "test.removed", "params": map[string]any{}}}},
		{"test.outer", map[string]any{"server": "vpn-1", "inner": []any{"a", WireMessage{Code: "test.removed"}}}},
		{"test.outer", map[string]any{"server": "vpn-1", "inner": &WireMessage{Code: "test.inner"}}},
		{"test.inner", map[string]any{"max": 4, causeParam: map[string]any{"code": "test.removed"}}}} {
		if got := Decode(c.code, c.params, "как прислали").In(EN); got != "как прислали" {
			t.Errorf("%q: %q", c.code, got)
		}
	}
	if c, _ := Encode(Plain("x")); c != "" {
		t.Fatal("Plain has no code")
	}
}

func TestResolve(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	cases := []struct {
		name string
		s    Sources
		want Lang
	}{
		{"default", Sources{}, EN},
		{"config", Sources{Config: "ru"}, RU},
		{"env over config", Sources{Env: "en", Config: "ru"}, EN},
		{"flag over env", Sources{Flag: "ru", Env: "en", Config: "en"}, RU},
		{"invalid skipped", Sources{Flag: "de", Env: "xx", Config: "ru"}, RU},
		{"locale", Sources{Locale: env(map[string]string{"LANG": "ru_RU.UTF-8"})}, RU},
		{"LC_ALL first", Sources{Locale: env(map[string]string{"LC_ALL": "en_US.UTF-8", "LANG": "ru_RU.UTF-8"})}, EN},
		{"C locale", Sources{Locale: env(map[string]string{"LANG": "C.UTF-8"})}, EN},
		{"config over locale", Sources{Config: "en", Locale: env(map[string]string{"LANG": "ru_RU"})}, EN},
	}
	for _, c := range cases {
		if got := Resolve(c.s); got != c.want {
			t.Errorf("%s: %s", c.name, got)
		}
	}
}

func TestHTTP(t *testing.T) {
	for h, want := range map[string]Lang{
		"":                         RU,
		"ru":                       RU,
		"en-US,en;q=0.9":           EN,
		"de-DE,de;q=0.9,en;q=0.5":  EN,
		"de, fr":                   RU,
		"en;q=0.3, ru;q=0.8":       RU,
		"ru;q=0, en":               EN,
		"*":                        RU,
		"fr;q=0.9, *;q=0.1":        RU,
		"en;q=bad, ru;q=0.5":       RU,
		"ru-RU, en;q=0.9, *;q=0.1": RU,
	} {
		if got := FromAcceptLanguage(h, RU); got != want {
			t.Errorf("%q: %s", h, got)
		}
	}
	r := httptest.NewRequest("GET", "/status?lang=ru", nil)
	r.Header.Set("Accept-Language", "en")
	if FromRequest(r, EN) != RU {
		t.Fatal("?lang= over Accept-Language")
	}
	r = httptest.NewRequest("GET", "/status?lang=xx", nil)
	r.Header.Set("Accept-Language", "ru")
	if FromRequest(r, EN) != RU {
		t.Fatal("bad ?lang= is ignored")
	}
	if FromRequest(httptest.NewRequest("GET", "/status", nil), RU) != RU || FromRequest(nil, RU) != RU {
		t.Fatal("server language")
	}
	r = httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Accept-Language", "en")
	r.AddCookie(&http.Cookie{Name: CookieName, Value: "ru"})
	if FromUIRequest(r, EN) != RU || FromRequest(r, RU) != EN {
		t.Fatal("cookie: UI only")
	}
	w := httptest.NewRecorder()
	SetHeaders(w, RU, true)
	if w.Header().Get("Content-Language") != "ru" || strings.Join(w.Header().Values("Vary"), ",") != "Accept-Language,Cookie" {
		t.Fatal(w.Header())
	}
}

func TestContext(t *testing.T) {
	if FromContext(context.Background()) != EN || FromContext(WithLang(context.Background(), RU)) != RU {
		t.Fatal("context")
	}
}

// Codes and parameters are also decoded in the process that encoded them,
// without a trip through JSON: a nested message is then still a WireMessage
// and durations and numbers still hold integers. They must render exactly as
// after JSON, never as a printed Go value.
func TestWireWithoutJSON(t *testing.T) {
	src := M("test.outer", "server", "s1", "inner", M("test.duration", "d", Age(65*time.Second)))
	code, params := Encode(src)
	if _, ok := params["inner"].(WireMessage); !ok {
		t.Fatalf("the nested message is encoded as %T", params["inner"])
	}
	m := Decode(code, params, "fallback")
	for _, l := range []Lang{EN, RU} {
		got := m.In(l)
		if got != src.In(l) {
			t.Errorf("%s: %q, want %q", l, got, src.In(l))
		}
		if strings.Contains(got, "map[") || strings.Contains(got, "{test.") || strings.Contains(got, "duration_ms") {
			t.Errorf("%s: a raw value in the text: %q", l, got)
		}
	}
	// Twice: what a follower relays further.
	code2, params2 := Encode(m)
	if got := Decode(code2, params2, "").In(RU); got != src.In(RU) {
		t.Errorf("encoded again: %q, want %q", got, src.In(RU))
	}
	// A number and a list.
	code, params = Encode(M("test.inner", "max", Number(1200)))
	if got, want := Decode(code, params, "").In(EN), M("test.inner", "max", Number(1200)).In(EN); got != want {
		t.Errorf("number: %q, want %q", got, want)
	}
	// An error with a message as its cause.
	code, params = EncodeErr(Wrap(Errorf("test.duration", "d", Age(3*time.Second)), "test.inner", "max", 4))
	de := DecodeErr(code, params, "fallback")
	want := Wrap(Errorf("test.duration", "d", Age(3*time.Second)), "test.inner", "max", 4)
	if Text(RU, de) != Text(RU, want) || strings.Contains(Text(RU, de), "map[") {
		t.Errorf("error: %q, want %q", Text(RU, de), Text(RU, want))
	}
}
