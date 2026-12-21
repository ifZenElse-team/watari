package operator

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// truncate keeps the byte bound of an event message and never splits a
// multi-byte character (#121).
func TestTruncateRuneBoundary(t *testing.T) {
	if got := truncate("short", 10); got != "short" {
		t.Fatalf("short: %q", got)
	}
	ru := strings.Repeat("é", 600) // 1200 bytes, 2 bytes a character
	for _, n := range []int{1024, 1023, 10, 9, 4} {
		got := truncate(ru, n)
		if !utf8.ValidString(got) || len(got) > n || !strings.HasSuffix(got, "...") {
			t.Fatalf("n=%d: %d bytes, valid %v: %q", n, len(got), utf8.ValidString(got), got)
		}
	}
	if got := truncate("ab€€€€", 8); got != "ab€..." { // € is 3 bytes: the cut moves back to its start
		t.Fatalf("euro: %q", got)
	}
	if got := truncate(strings.Repeat("a", 20), 10); got != "aaaaaaa..." {
		t.Fatalf("ascii: %q", got)
	}
}
