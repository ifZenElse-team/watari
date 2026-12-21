package oneline

import (
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"
)

// CutUTF16 keeps a text within the Bot API limit in UTF-16 code units,
// never splits a character, and marks the cut (#121).
func TestCutUTF16(t *testing.T) {
	if got := CutUTF16("short", TelegramLimit); got != "short" {
		t.Fatalf("short: %q", got)
	}
	exact := strings.Repeat("a", TelegramLimit)
	if got := CutUTF16(exact, TelegramLimit); got != exact {
		t.Fatal("a text of exactly the limit is cut")
	}
	for name, unit := range map[string]string{"ascii": "a", "latin": "\u00e9", "emoji": "\U0001F600", "mixed": "a\u00e9\U0001F600"} {
		s := strings.Repeat(unit, TelegramLimit+1)
		got := CutUTF16(s, TelegramLimit)
		if n := len(utf16.Encode([]rune(got))); n > TelegramLimit || !utf8.ValidString(got) || !strings.HasSuffix(got, CutMarker) ||
			!strings.HasPrefix(s, strings.TrimSuffix(got, CutMarker)) {
			t.Fatalf("%s: %d units, valid %v, suffix %v", name, n, utf8.ValidString(got), strings.HasSuffix(got, CutMarker))
		}
		if n := len(utf16.Encode([]rune(got))); n < TelegramLimit-2 {
			t.Fatalf("%s: cut too short: %d units", name, n)
		}
	}
}
