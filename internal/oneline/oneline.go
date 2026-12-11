// Package oneline turns multi-line texts (the instance and configuration
// checks return all errors at once, separated by newlines) into one line.
//
// Summary texts (issues[], problems, notes, reason, status_text, the text
// view, notifications) use SummaryIn: the first error and "… and N more".
// Detailed fields (last_error etc.) use Join: all errors separated by "; ".
package oneline

import (
	"strings"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Lines returns the non-empty lines of a text, trimmed.
func Lines(s string) []string {
	if !strings.ContainsAny(s, "\r\n") {
		if t := strings.TrimSpace(s); t != "" {
			return []string{t}
		}
		return nil
	}
	var out []string
	for _, l := range strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if t := strings.TrimSpace(l); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// SummaryIn is the first line and "… and N more" (N is how many lines were
// dropped) in language l: only the "… and N more" part is translated, the
// lines themselves are kept as they are. See SummaryMsg.
func SummaryIn(l i18n.Lang, s string) string { return SummaryMsg(s).In(l) }

// SummaryMsg is SummaryIn as a message, for texts rendered later in the
// reader's language (zero for an empty text).
func SummaryMsg(s string) i18n.Message {
	ls := Lines(s)
	switch len(ls) {
	case 0:
		return i18n.Message{}
	case 1:
		return i18n.Plain(ls[0])
	}
	return i18n.M("oneline.more", "first", ls[0], "n", len(ls)-1)
}

// Join is all lines separated by "; ".
func Join(s string) string {
	ls := Lines(s)
	if len(ls) == 1 {
		return ls[0]
	}
	return strings.Join(ls, "; ")
}
