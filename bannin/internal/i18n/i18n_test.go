package i18n

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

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
}

func TestRender(t *testing.T) {
	m := M("agent.slot_limit", "max", 32)
	if got := m.In(EN); got != "the limit of own slots is reached (32)" {
		t.Fatal(got)
	}
	if got := m.In(RU); !hasCyrillic(got) || !strings.HasSuffix(got, "(32)") {
		t.Fatal(got)
	}
	if m.String() != m.In(EN) {
		t.Fatal("String is English")
	}
	// Unknown language → English; unknown key → key and parameters.
	if got := m.In("de"); got != m.In(EN) {
		t.Fatal(got)
	}
	if got := M("no.such.key", "a", 1).In(RU); got != "no.such.key a=1" {
		t.Fatal(got)
	}
	// Literal braces that are not parameter names stay as they are; a
	// parameter without a value stays as {name}.
	if got := M("config.peers.name_template").In(EN); got != "peers.name_template: must contain {cluster} and {instance}" {
		t.Fatal(got)
	}
	if got := M("api.invalid_slot").In(EN); got != "slot: expected cluster/instance, [a-z0-9-]{1,40}/[a-z0-9-]{1,63}" {
		t.Fatal(got)
	}
	// A nested message renders in the same language.
	nested := M("agent.problem.error", "error", M("agent.server_unavailable"))
	if got := nested.In(EN); got != "Amnezia server unavailable; reconciliation will bring the server in line" {
		t.Fatal(got)
	}
	if got, inner := nested.In(RU), T(RU, "agent.server_unavailable"); !strings.HasPrefix(got, inner+"; ") || !hasCyrillic(got[len(inner):]) {
		t.Fatal(got)
	}
	if !(Message{}).IsZero() || (Message{}).In(EN) != "" {
		t.Fatal("zero message")
	}
}

func TestErrors(t *testing.T) {
	cause := errors.New("open /x: permission denied")
	e := Wrap(cause, "tls.server_cert")
	if e.Error() != "server certificate: open /x: permission denied" {
		t.Fatal(e.Error())
	}
	if !errors.Is(e, cause) {
		t.Fatal("Unwrap")
	}
	if got := Text(RU, e); got != T(RU, "tls.server_cert")+": open /x: permission denied" {
		t.Fatal(got)
	}
	// A plain wrapper around a localizable error keeps its prefix.
	w := fmt.Errorf("prefix: %w", Errorf("agent.read_only"))
	if got := Text(RU, w); got != "prefix: "+T(RU, "agent.read_only") {
		t.Fatal(got)
	}
	if Text(RU, cause) != cause.Error() || Text(RU, nil) != "" {
		t.Fatal("plain errors are returned as is")
	}
}

func TestAcceptLanguage(t *testing.T) {
	for h, want := range map[string]Lang{
		"":                        EN,
		"ru":                      RU,
		"ru-RU,ru;q=0.9,en;q=0.8": RU,
		"en-US,en;q=0.9,ru;q=0.8": EN,
		"de, ru;q=0.5":            RU,
		"de":                      EN,
		"ru;q=0, en":              EN,
		"en;q=0.2, ru;q=0.7":      RU,
		"*":                       EN,
		"fr;q=1, *;q=0.5":         EN,
		"ru;q=bogus, en":          EN,
		" RU ;  Q=1 ":             RU,
	} {
		if got := FromAcceptLanguage(h, EN); got != want {
			t.Errorf("%q: %s, want %s", h, got, want)
		}
	}
	if got := FromAcceptLanguage("", RU); got != RU {
		t.Fatal("empty header → default")
	}
	if got := FromAcceptLanguage("*", RU); got != RU {
		t.Fatal("* → default")
	}
}

func TestResolve(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	cases := []struct {
		s    Sources
		want Lang
	}{
		{Sources{}, EN},
		{Sources{Flag: "ru"}, RU},
		{Sources{Flag: "en", Env: "ru", Config: "ru"}, EN},
		{Sources{Env: "ru", Config: "en"}, RU},
		{Sources{Config: "ru"}, RU},
		{Sources{Flag: "xx", Env: "ru"}, RU},
		{Sources{Locale: env(map[string]string{"LANG": "ru_RU.UTF-8"})}, RU},
		{Sources{Config: "en", Locale: env(map[string]string{"LANG": "ru_RU.UTF-8"})}, EN},
		{Sources{Locale: env(map[string]string{"LC_ALL": "C", "LANG": "ru_RU.UTF-8"})}, EN}, // LC_ALL wins
		{Sources{Locale: env(map[string]string{"LC_MESSAGES": "ru_RU.UTF-8", "LANG": "en_US.UTF-8"})}, RU},
	}
	for i, c := range cases {
		if got := Resolve(c.s); got != c.want {
			t.Errorf("%d: %s, want %s", i, got, c.want)
		}
	}
}

func TestContext(t *testing.T) {
	if FromContext(context.Background()) != Default {
		t.Fatal("default")
	}
	if FromContext(WithLang(context.Background(), RU)) != RU {
		t.Fatal("ru")
	}
}
