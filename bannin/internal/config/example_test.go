package config

import (
	"os"
	"reflect"
	"testing"

	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
)

// TestExampleTranslationsInSync: the Russian example differs from the
// English one only in comments and in `language`.
func TestExampleTranslationsInSync(t *testing.T) {
	parse := func(path string) *Config {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		c, err := Parse(b)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		return c
	}
	en := parse("../../deploy/config.example.yaml")
	ru := parse("../../deploy/config.example.ru.yaml")
	if en.Lang() != i18n.EN || ru.Lang() != i18n.RU {
		t.Fatalf("languages: %s, %s", en.Lang(), ru.Lang())
	}
	ru.Language = en.Language
	if !reflect.DeepEqual(en, ru) {
		t.Fatalf("config.example.ru.yaml differs from config.example.yaml in values:\nen: %+v\nru: %+v", en, ru)
	}
}

// TestLanguage: the language key is optional, accepts en and ru only, and
// errors are localized.
func TestLanguage(t *testing.T) {
	base, err := os.ReadFile("../../deploy/config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	strip := func(b []byte) []byte {
		// the example ends with "language: en …"; drop that line
		out := []byte{}
		for _, line := range splitKeep(b) {
			if len(line) >= 9 && string(line[:9]) == "language:" {
				continue
			}
			out = append(out, line...)
		}
		return out
	}
	c, err := Parse(strip(base))
	if err != nil {
		t.Fatal(err)
	}
	if c.Language != "" || c.Lang() != i18n.EN {
		t.Fatalf("no language: %q %s", c.Language, c.Lang())
	}
	_, err = Parse(append(strip(base), []byte("language: de\n")...))
	var ce *Error
	if err == nil || !errorAs(err, &ce) {
		t.Fatalf("language: de must be rejected: %v", err)
	}
	if got := err.Error(); got != "config: language: en | ru" {
		t.Fatalf("English error: %q", got)
	}
	if got := ce.Localize(i18n.RU); got != i18n.T(i18n.RU, "config.error", "problems", "language: en | ru") {
		t.Fatalf("Russian error: %q", got)
	}
	// PeekLanguage reads the value without validating the rest.
	dir := t.TempDir()
	p := dir + "/c.yaml"
	if err := os.WriteFile(p, []byte("language: ru\nbroken: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := PeekLanguage(p); got != "" {
		t.Fatalf("broken YAML: %q", got)
	}
	if err := os.WriteFile(p, []byte("language: ru\nunknown_key: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := PeekLanguage(p); got != "ru" {
		t.Fatalf("PeekLanguage: %q", got)
	}
	if got := PeekLanguage(dir + "/missing.yaml"); got != "" {
		t.Fatalf("missing file: %q", got)
	}
}

func splitKeep(b []byte) [][]byte {
	var out [][]byte
	start := 0
	for i, c := range b {
		if c == '\n' {
			out = append(out, b[start:i+1])
			start = i + 1
		}
	}
	if start < len(b) {
		out = append(out, b[start:])
	}
	return out
}

func errorAs(err error, target **Error) bool {
	e, ok := err.(*Error)
	if ok {
		*target = e
	}
	return ok
}
