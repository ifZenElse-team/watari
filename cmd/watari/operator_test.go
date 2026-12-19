package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

func TestLangArg(t *testing.T) {
	cases := map[string][]string{
		"ru": {"-image", "x", "-lang", "ru"},
		"en": {"--lang=en"},
		"":   {"-image", "lang"},
	}
	for want, args := range cases {
		if got := langArg(args); got != want {
			t.Errorf("langArg(%q) = %q, want %q", args, got, want)
		}
	}
}

// The operator language comes from -lang, then WATARI_LANG; startup errors
// are printed in it, and an unsupported language is rejected.
func TestRunOperatorLanguage(t *testing.T) {
	t.Setenv("WATARI_IMAGE", "")
	t.Setenv("WATARI_LANG", "ru")
	var out bytes.Buffer
	if code := runOperator([]string{"-watch-namespace", "ns"}, &out); code != 2 || !strings.Contains(out.String(), i18n.T(i18n.RU, "op.cli.no_image")) {
		t.Fatalf("WATARI_LANG=ru: %d %q", code, out.String())
	}
	out.Reset()
	if code := runOperator([]string{"-watch-namespace", "ns", "-lang", "en"}, &out); code != 2 || !strings.Contains(out.String(), "-image (WATARI_IMAGE) is not set") {
		t.Fatalf("-lang en: %d %q", code, out.String())
	}
	out.Reset()
	if code := runOperator([]string{"-lang", "de"}, &out); code != 2 || !strings.Contains(out.String(), `"de"`) {
		t.Fatalf("-lang de: %d %q", code, out.String())
	}
}

// The watched namespaces are a comma-separated list (empty: all); the
// controller role is required, and a Role only works with a list of
// namespaces.
func TestRunOperatorWatchAndRole(t *testing.T) {
	if got := splitNamespaces(" a, b,,a "); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("splitNamespaces: %q", got)
	}
	if got := splitNamespaces(""); got != nil {
		t.Fatalf("empty: %q", got)
	}
	t.Setenv("WATARI_IMAGE", "example.com/watari:v1")
	t.Setenv("WATARI_LANG", "en")
	t.Setenv("WATARI_CONTROLLER_ROLE", "")
	var out bytes.Buffer
	if code := runOperator(nil, &out); code != 2 || !strings.Contains(out.String(), "-controller-role (WATARI_CONTROLLER_ROLE) is not set") {
		t.Fatalf("no role: %d %q", code, out.String())
	}
	for _, args := range [][]string{
		{"-controller-role", "r", "-controller-role-kind", "Role"},
		{"-controller-role", "r", "-controller-role-kind", "Group", "-watch-namespace", "a"},
	} {
		out.Reset()
		if code := runOperator(args, &out); code != 2 || !strings.Contains(out.String(), "-controller-role-kind") {
			t.Fatalf("%q: %d %q", args, code, out.String())
		}
	}
}

// The security context check is lifted only by a readable true: unset, empty
// or a typo keeps it on.
func TestEnvBool(t *testing.T) {
	const k = "WATARI_ALLOW_UNSAFE_SECURITY_CONTEXT"
	for v, want := range map[string]bool{"": false, "true": true, " TRUE ": true, "1": true, "false": false, "0": false, "yes": false, "ture": false} {
		t.Setenv(k, v)
		if got := envBool(k); got != want {
			t.Errorf("%q: %v, want %v", v, got, want)
		}
	}
}

// A negative -resync (time.NewTicker would panic) and a log level that is
// not one are refused with exit code 2; -resync 0 is the default.
func TestRunOperatorResyncAndLogLevel(t *testing.T) {
	t.Setenv("WATARI_IMAGE", "example.com/watari:v1")
	t.Setenv("WATARI_LANG", "en")
	t.Setenv("WATARI_CONTROLLER_ROLE", "r")
	t.Setenv("WATARI_LOG_LEVEL", "")
	var out bytes.Buffer
	if code := runOperator([]string{"-resync", "-1s"}, &out); code != 2 || !strings.Contains(out.String(), "-resync -1s") {
		t.Fatalf("-resync -1s: %d %q", code, out.String())
	}
	out.Reset()
	if code := runOperator([]string{"-log-level", "verbose"}, &out); code != 2 || !strings.Contains(out.String(), `-log-level (WATARI_LOG_LEVEL) "verbose"`) {
		t.Fatalf("-log-level verbose: %d %q", code, out.String())
	}
	out.Reset()
	t.Setenv("WATARI_LOG_LEVEL", "loud")
	if code := runOperator(nil, &out); code != 2 || !strings.Contains(out.String(), `"loud"`) {
		t.Fatalf("WATARI_LOG_LEVEL=loud: %d %q", code, out.String())
	}
	out.Reset()
	t.Setenv("WATARI_LANG", "ru")
	if code := runOperator([]string{"-resync", "-1s"}, &out); code != 2 || !strings.Contains(out.String(), i18n.T(i18n.RU, "op.cli.resync", "value", "-1s")) {
		t.Fatalf("ru: %d %q", code, out.String())
	}
}
