package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// withEnv replaces the environment seen by the command line for one test
// (WATARI_LANG in the process environment is cleared as well: services read
// it directly).
func withEnv(t *testing.T, env map[string]string) {
	t.Helper()
	old := getenv
	getenv = func(k string) string { return env[k] }
	t.Cleanup(func() { getenv = old })
	t.Setenv(i18n.EnvVar, env[i18n.EnvVar])
}

func writeNamed(t *testing.T, dir, name, text string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// Language selection: -lang, WATARI_LANG, the configuration, then the locale
// (one-off commands only), then English.
func TestCommandLang(t *testing.T) {
	dir := t.TempDir()
	ruCfg := writeNamed(t, dir, "ru.yaml", "language: ru\nupstreams: [{name: a}]\n")
	plain := writeNamed(t, dir, "plain.yaml", "upstreams: [{name: a}]\n")
	locale := map[string]string{"LANG": "ru_RU.UTF-8"}
	cases := []struct {
		name    string
		flag    string
		env     map[string]string
		cfg     string
		service bool
		want    i18n.Lang
	}{
		{"default", "", nil, plain, false, i18n.EN},
		{"locale", "", locale, plain, false, i18n.RU},
		{"LC_ALL over LANG", "", map[string]string{"LANG": "ru_RU.UTF-8", "LC_ALL": "en_US.UTF-8"}, "", false, i18n.EN},
		{"config over locale", "", map[string]string{"LANG": "en_US.UTF-8"}, ruCfg, false, i18n.RU},
		{"env over config", "", map[string]string{i18n.EnvVar: "en"}, ruCfg, false, i18n.EN},
		{"flag over env", "ru", map[string]string{i18n.EnvVar: "en"}, plain, false, i18n.RU},
		{"service ignores the locale", "", locale, plain, true, i18n.EN},
		{"service: config", "", locale, ruCfg, true, i18n.RU},
		{"service: env", "", map[string]string{i18n.EnvVar: "ru"}, plain, true, i18n.RU},
		{"service: flag", "en", map[string]string{i18n.EnvVar: "ru"}, ruCfg, true, i18n.EN},
		{"missing config", "", locale, filepath.Join(dir, "missing.yaml"), false, i18n.RU},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withEnv(t, c.env)
			if got := commandLang(c.flag, c.cfg, c.service); got != c.want {
				t.Errorf("got %s, want %s", got, c.want)
			}
		})
	}
}

// A service puts -lang into WATARI_LANG, so that i18n.ServiceLang (used by
// every component, also after a reload) follows the flag.
func TestServiceLangFromFlag(t *testing.T) {
	t.Setenv(i18n.EnvVar, "")
	if l := useServiceLang(""); l != "" || os.Getenv(i18n.EnvVar) != "" {
		t.Fatalf("no flag: %q %q", l, os.Getenv(i18n.EnvVar))
	}
	if l := useServiceLang("RU"); l != i18n.RU || os.Getenv(i18n.EnvVar) != "ru" || i18n.ServiceLang("en") != i18n.RU {
		t.Fatalf("flag: %q %q", l, os.Getenv(i18n.EnvVar))
	}
}

// The global -lang is taken only before a subcommand.
func TestSplitGlobalLang(t *testing.T) {
	for _, c := range []struct {
		args       []string
		lang, rest string
	}{
		{[]string{"-lang", "ru", "controller", "-check"}, "ru", "controller -check"},
		{[]string{"--lang=ru", "operator"}, "ru", "operator"},
		{[]string{"-lang", "ru", "-check"}, "", "-lang ru -check"},
		{[]string{"controller", "-lang", "ru"}, "", "controller -lang ru"},
		{[]string{"-config", "x", "controller"}, "", "-config x controller"},
	} {
		l, rest := splitGlobalLang(c.args)
		if l != c.lang || strings.Join(rest, " ") != c.rest {
			t.Errorf("%v: %q %q", c.args, l, rest)
		}
	}
}

// Flag help and command output are in the command language.
func TestHelpAndOutputLocalized(t *testing.T) {
	dir := t.TempDir()
	run1 := func(env map[string]string, args ...string) (int, string, string) {
		t.Helper()
		withEnv(t, env)
		var out, errOut bytes.Buffer
		code := run(args, os.Stdin, &out, &errOut)
		return code, out.String(), errOut.String()
	}
	for _, c := range []struct {
		name string
		env  map[string]string
		args []string
		want i18n.Lang
	}{
		{"default", nil, []string{"-h"}, i18n.EN},
		{"flag", nil, []string{"-lang", "ru", "-h"}, i18n.RU},
		{"locale", map[string]string{"LANG": "ru_RU.UTF-8"}, []string{"-h"}, i18n.RU},
		{"env over locale", map[string]string{"LANG": "ru_RU.UTF-8", i18n.EnvVar: "en"}, []string{"-h"}, i18n.EN},
	} {
		code, _, errOut := run1(c.env, c.args...)
		if code != 0 || !strings.Contains(errOut, i18n.T(c.want, "cli.flags_usage", "cmd", "watari")) ||
			!strings.Contains(errOut, i18n.T(c.want, "flag.check_config")) || !strings.Contains(errOut, "-lang") {
			t.Errorf("%s: %d\n%s", c.name, code, errOut)
		}
	}

	// -check-config: errors of a broken file in the file's language; the flag wins.
	broken := writeNamed(t, dir, "broken.yaml", "language: ru\nupstreams: []\n")
	code, _, errOut := run1(nil, "-check-config", "-config", broken)
	if code != 1 || !strings.HasPrefix(errOut, i18n.T(i18n.RU, "cli.check_config.invalid", "path", broken)) ||
		!strings.Contains(errOut, i18n.T(i18n.RU, "config.upstreams_empty")) {
		t.Errorf("check-config in Russian: %d %q", code, errOut)
	}
	code, _, errOut = run1(nil, "-check-config", "-lang", "en", "-config", broken)
	if code != 1 || !strings.Contains(errOut, "upstreams: at least one upstream is required") {
		t.Errorf("check-config -lang en: %d %q", code, errOut)
	}
	// An unsupported -lang is a usage error (reported in the language the
	// command falls back to: here the configuration's).
	if code, _, errOut = run1(nil, "-lang", "de", "-check-config", "-config", broken); code != 2 ||
		errOut != "-lang: "+i18n.T(i18n.RU, "lang.unsupported", "lang", `"de"`, "supported", "en, ru")+"\n" {
		t.Errorf("-lang de: %d %q", code, errOut)
	}

	// controller -check, with the global and the local -lang.
	ctl := writeNamed(t, dir, "controller.yaml", "discovery: {static: [\"127.0.0.1:1\"]}\n")
	code, out, _ := run1(nil, "-lang", "ru", "controller", "-check", "-config", ctl)
	if code != 0 || !strings.Contains(out, i18n.T(i18n.RU, "cli.ctl.alert_off")) || !strings.Contains(out, i18n.T(i18n.RU, "cli.ui.off")) {
		t.Errorf("controller -check in Russian: %d %q", code, out)
	}
	code, out, _ = run1(map[string]string{"LANG": "ru_RU.UTF-8"}, "controller", "-check", "-lang", "en", "-config", ctl)
	if code != 0 || !strings.Contains(out, "alert is off") {
		t.Errorf("controller -check -lang en: %d %q", code, out)
	}
	if code, _, errOut = run1(nil, "controller", "-lang", "ru", "-h"); code != 2 || !strings.Contains(errOut, i18n.T(i18n.RU, "flag.notify_test")) {
		t.Errorf("controller -h: %d %q", code, errOut)
	}

	// Subcommands without a configuration: flag (local or global), locale.
	if code, _, errOut = run1(nil, "controller", "keygen", "-lang", "ru"); code != 2 || !strings.Contains(errOut, i18n.T(i18n.RU, "cli.keygen.usage")) {
		t.Errorf("keygen: %d %q", code, errOut)
	}
	if code, _, errOut = run1(nil, "-lang", "ru", "controller", "fingerprint"); code != 2 || !strings.Contains(errOut, i18n.T(i18n.RU, "cli.fingerprint.usage")) {
		t.Errorf("fingerprint: %d %q", code, errOut)
	}
	if code, _, errOut = run1(map[string]string{"LC_MESSAGES": "ru_RU.UTF-8"}, "controller", "fingerprint"); code != 2 || !strings.Contains(errOut, i18n.T(i18n.RU, "cli.fingerprint.usage")) {
		t.Errorf("fingerprint by locale: %d %q", code, errOut)
	}
	withEnv(t, nil)
	var o, e bytes.Buffer
	if code := runUIPassword([]string{"-lang", "ru"}, "", stdinWith(t, "\n"), &o, &e); code != 1 ||
		e.String() != i18n.T(i18n.RU, "cli.ui.password_error", "error", i18n.T(i18n.RU, "cli.ui.empty"))+"\n" {
		t.Errorf("ui-password: %d %q", code, e.String())
	}
}
