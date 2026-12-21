package notify

import (
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/ifZenElse-team/watari/internal/oneline"
)

// A text longer than the Bot API limit is sent cut (with a marker) instead
// of being refused (#121).
func TestLongTextIsCut(t *testing.T) {
	h := setup(t, nil)
	long := strings.Repeat("watari \u00e9 \U0001F600 ", 1000)
	if _, permanent, err := h.n.send(t.Context(), outMsg{text: long}); err != nil || permanent {
		t.Fatalf("send: permanent %v, %v", permanent, err)
	}
	msgs := h.api.messages()
	if len(msgs) != 1 {
		t.Fatalf("messages: %d", len(msgs))
	}
	got := msgs[0].Text
	if n := len(utf16.Encode([]rune(got))); n > oneline.TelegramLimit || !strings.HasSuffix(got, oneline.CutMarker) {
		t.Fatalf("sent %d UTF-16 units, marker %v", n, strings.HasSuffix(got, oneline.CutMarker))
	}
}
