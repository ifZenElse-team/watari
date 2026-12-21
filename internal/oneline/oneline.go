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

// TelegramLimit is the most a Telegram message text may have, in the units
// the Bot API counts (UTF-16 code units): a longer text is refused with 400
// "message is too long".
const TelegramLimit = 4096

// CutMarker ends a text that was cut (language-neutral).
const CutMarker = "\n[…]"

// CutUTF16 returns s if it has at most limit UTF-16 code units; otherwise
// its longest prefix of whole characters that, with CutMarker, fits in
// limit (a character is never split, so the text stays valid UTF-8).
func CutUTF16(s string, limit int) string {
	if utf16Len(s) <= limit {
		return s
	}
	room := limit - utf16Len(CutMarker)
	n := 0
	for i, r := range s {
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if n+w > room {
			return s[:i] + CutMarker
		}
		n += w
	}
	return s + CutMarker
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n++
		if r >= 0x10000 {
			n++
		}
	}
	return n
}
