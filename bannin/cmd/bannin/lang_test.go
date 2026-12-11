package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
)

// withEnv replaces the environment seen by the command for one test.
func withEnv(t *testing.T, env map[string]string) {
	t.Helper()
	old := getenv
	getenv = func(k string) string { return env[k] }
	t.Cleanup(func() { getenv = old })
}

func usageHead(l i18n.Lang) string {
	return strings.SplitN(i18n.T(l, "cli.usage", "config", defaultConfig), "\n", 2)[0]
}

func TestCLILanguageSelection(t *testing.T) {
	dir := t.TempDir()
	ruConfig := filepath.Join(dir, "ru.yaml")
	if err := os.WriteFile(ruConfig, []byte("language: ru\nserver: {name: \"\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		env  map[string]string
		args []string
		want i18n.Lang
	}{
		{"default", nil, []string{"help"}, i18n.EN},
		{"locale", map[string]string{"LANG": "ru_RU.UTF-8"}, []string{"help"}, i18n.RU},
		{"BANNIN_LANG over locale", map[string]string{"LANG": "ru_RU.UTF-8", "BANNIN_LANG": "en"}, []string{"help"}, i18n.EN},
		{"global flag", map[string]string{"BANNIN_LANG": "en"}, []string{"-lang", "ru", "help"}, i18n.RU},
		{"global flag =", nil, []string{"--lang=ru", "help"}, i18n.RU},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withEnv(t, c.env)
			var out, errb bytes.Buffer
			if code := run(c.args, &out, &errb); code != 0 {
				t.Fatalf("%d %s", code, errb.String())
			}
			if !strings.HasPrefix(out.String(), usageHead(c.want)) {
				t.Fatalf("want %s usage, got %q", c.want, out.String())
			}
		})
	}

	// Config errors in the language of the (broken) config; the flag wins.
	withEnv(t, nil)
	var out, errb bytes.Buffer
	if code := run([]string{"check", "-config", ruConfig}, &out, &errb); code != 1 ||
		!strings.Contains(out.String(), i18n.T(i18n.RU, "config.server.name")) {
		t.Fatalf("check in Russian: %d %q", code, out.String())
	}
	out.Reset()
	if code := run([]string{"check", "-lang", "en", "-config", ruConfig}, &out, &errb); code != 1 ||
		!strings.Contains(out.String(), i18n.T(i18n.EN, "config.server.name")) {
		t.Fatalf("check -lang en: %d %q", code, out.String())
	}
	// serve ignores the locale (it only uses flag, BANNIN_LANG and the config).
	if got := langFor("serve", nil); got != i18n.EN {
		t.Fatalf("serve: %s", got)
	}
	withEnv(t, map[string]string{"LANG": "ru_RU.UTF-8"})
	if got := langFor("serve", []string{"-config", filepath.Join(dir, "missing.yaml")}); got != i18n.EN {
		t.Fatalf("serve with Russian locale: %s", got)
	}
	if got := langFor("list", []string{"-config", filepath.Join(dir, "missing.yaml")}); got != i18n.RU {
		t.Fatalf("list with Russian locale: %s", got)
	}
}

func TestCLIFlagHelpLocalized(t *testing.T) {
	withEnv(t, nil)
	var out, errb bytes.Buffer
	if code := run([]string{"list", "-lang", "ru", "-h"}, &out, &errb); code != 2 {
		t.Fatalf("code %d", code)
	}
	for _, want := range []string{
		i18n.T(i18n.RU, "cli.flags_usage", "cmd", "list"),
		i18n.T(i18n.RU, "flag.no_live"),
		i18n.T(i18n.RU, "cli.flag_default", "value", defaultConfig),
	} {
		if !strings.Contains(errb.String(), want) {
			t.Fatalf("missing %q in:\n%s", want, errb.String())
		}
	}
	errb.Reset()
	if code := run([]string{"nope"}, &out, &errb); code != 2 || !strings.HasPrefix(errb.String(), i18n.T(i18n.EN, "cli.unknown_command", "cmd", `"nope"`)) {
		t.Fatalf("%d %q", code, errb.String())
	}
	errb.Reset()
	if code := run([]string{"fingerprint", "-lang", "ru"}, &out, &errb); code != 2 || !strings.Contains(errb.String(), i18n.T(i18n.RU, "fingerprint.usage")) {
		t.Fatalf("%d %q", code, errb.String())
	}
}
