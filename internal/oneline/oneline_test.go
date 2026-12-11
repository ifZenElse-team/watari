package oneline

import (
	"testing"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

func TestSummaryJoin(t *testing.T) {
	for _, c := range []struct{ in, sum, join string }{
		{"", "", ""},
		{"  ", "", ""},
		{"one error", "one error", "one error"},
		{" one error \n", "one error", "one error"},
		{"instance: a\nb\nc", "instance: a … and 2 more", "instance: a; b; c"},
		{"a\r\n\r\nb\n", "a … and 1 more", "a; b"},
	} {
		if got := SummaryIn(i18n.EN, c.in); got != c.sum {
			t.Errorf("SummaryIn(en, %q) = %q, want %q", c.in, got, c.sum)
		}
		if got := Join(c.in); got != c.join {
			t.Errorf("Join(%q) = %q, want %q", c.in, got, c.join)
		}
	}
}

// The "… and N more" tail follows the reader's language; the lines
// themselves stay as they are.
func TestSummaryIn(t *testing.T) {
	in := "instance: a\nb\nc"
	want := i18n.T(i18n.RU, "oneline.more", "first", "instance: a", "n", 2)
	if got := SummaryIn(i18n.RU, in); got != want || got == SummaryIn(i18n.EN, in) {
		t.Errorf("SummaryIn(ru) = %q, want %q (and different from %q)", got, want, SummaryIn(i18n.EN, in))
	}
	if got := SummaryIn(i18n.RU, "single"); got != "single" {
		t.Errorf("SummaryIn(ru, single) = %q", got)
	}
	if m := SummaryMsg(" \n "); !m.IsZero() {
		t.Errorf("SummaryMsg of an empty text = %+v, want zero", m)
	}
}
