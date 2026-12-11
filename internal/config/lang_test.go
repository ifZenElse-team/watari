package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// language and notify.telegram.language: empty or a supported language;
// anything else is a configuration error that names the field.
func TestLanguageValidation(t *testing.T) {
	for _, ok := range []string{"", "en", "ru", "RU", "ru_RU.UTF-8"} {
		src := "upstreams: [{name: a}]\nlanguage: \"" + ok + "\"\nnotify: {telegram: {language: \"" + ok + "\"}}\n"
		if _, err := Parse([]byte(src)); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	_, err := Parse([]byte("upstreams: [{name: a}]\nlanguage: de\nnotify: {telegram: {language: fr}}\n"))
	if err == nil {
		t.Fatal("unsupported languages accepted")
	}
	for _, want := range []string{`language: unsupported language "de"`, `notify.telegram.language: unsupported language "fr"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("no %q in %v", want, err)
		}
	}
}

// Configuration errors are localizable: Error() is English, i18n.Text
// renders every collected error in the requested language, and errors.As
// still finds the individual errors.
func TestValidateErrorsLocalized(t *testing.T) {
	_, err := Parse([]byte("upstreams: [{name: a}, {name: a}]\nhealth: {fall: 0}\n"))
	if err == nil {
		t.Fatal("an error is required")
	}
	en, ru := i18n.Text(i18n.EN, err), i18n.Text(i18n.RU, err)
	if en != err.Error() {
		t.Errorf("English text differs from Error():\n%s\n%s", en, err.Error())
	}
	for _, want := range []string{
		i18n.T(i18n.RU, "config.name_repeated", "field", "upstreams[1].name", "value", `"a"`),
		i18n.T(i18n.RU, "config.at_least", "field", "health.fall", "min", "1"),
	} {
		if !strings.Contains(ru, want) {
			t.Errorf("no %q in the Russian text:\n%s", want, ru)
		}
	}
	if ru == en || len(strings.Split(ru, "\n")) != 2 {
		t.Errorf("Russian text:\n%s", ru)
	}
	var ie *i18n.Error
	if !errors.As(err, &ie) {
		t.Error("errors.As does not see the individual errors")
	}
	// A wrapped parse error (unknown key) keeps the YAML details as is.
	_, err = Parse([]byte("upstreams: [{name: a}]\nproxi: {}\n"))
	if got := i18n.Text(i18n.RU, err); !strings.HasPrefix(got, i18n.T(i18n.RU, "config.parse")+": ") || !strings.Contains(got, "proxi") {
		t.Errorf("parse error in Russian: %q", got)
	}
}

func TestPeekLanguage(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// A broken configuration still tells its language (its errors are then
	// printed in that language).
	if got := PeekLanguage(write("ru.yaml", "language: ru\nupstreams: []\nproxi: 1\n")); got != "ru" {
		t.Errorf("ru: %q", got)
	}
	if got := PeekLanguage(write("none.yaml", "upstreams: [{name: a}]\n")); got != "" {
		t.Errorf("no language: %q", got)
	}
	if got := PeekLanguage(write("bad.yaml", "language: [\n")); got != "" {
		t.Errorf("unparsable: %q", got)
	}
	if got := PeekLanguage(filepath.Join(dir, "missing.yaml")); got != "" {
		t.Errorf("missing: %q", got)
	}
}

// Config.Lang: WATARI_LANG wins over the file, then the file, then English.
func TestConfigLang(t *testing.T) {
	t.Setenv(i18n.EnvVar, "")
	c := &Config{Language: "ru"}
	if c.Lang() != i18n.RU {
		t.Errorf("config: %s", c.Lang())
	}
	if (&Config{}).Lang() != i18n.EN {
		t.Error("default is not English")
	}
	t.Setenv(i18n.EnvVar, "en")
	if c.Lang() != i18n.EN {
		t.Errorf("WATARI_LANG: %s", c.Lang())
	}
}
