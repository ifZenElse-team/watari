package rejected

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Limits of the certificate names kept for a refused identity: they come
// from a certificate nobody has verified (anyone who can connect from an
// admitted address presents what it likes), so they are bounded.
const (
	// MaxNameLen bounds the CN and each URI SAN kept and printed, in runes.
	MaxNameLen = 256
	// MaxURIs bounds the URI SANs kept for one identity.
	MaxURIs = 8
)

// Printable makes text from an unauthenticated peer safe to print to a
// terminal or write to a log: every rune that is not printable (control
// characters such as ESC, BEL, CR and LF, tabs, bidi overrides and other
// format characters, invalid UTF-8) becomes its Go escape (\x1b, \n,
// \u202e), and the result is cut to max runes, the last one "…" (max <= 0:
// no limit). The result holds printable runes only, so Printable of it is
// the same text: a name cleaned when stored and again when printed reads
// the same.
func Printable(s string, max int) string {
	clean := true
	for _, r := range s {
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			clean = false
			break
		}
	}
	if !clean {
		var b strings.Builder
		for i := 0; i < len(s); {
			r, size := utf8.DecodeRuneInString(s[i:])
			switch {
			case r == utf8.RuneError && size <= 1:
				fmt.Fprintf(&b, `\x%02x`, s[i])
			case unicode.IsPrint(r) && r != utf8.RuneError:
				b.WriteRune(r)
			default:
				q := fmt.Sprintf("%+q", string(r)) // "\x1b", "\n", "\u202e"
				b.WriteString(q[1 : len(q)-1])
			}
			i += size
		}
		s = b.String()
	}
	if max > 0 && utf8.RuneCountInString(s) > max {
		rs := []rune(s)
		s = string(rs[:max-1]) + "…"
	}
	return s
}

// PrintableList is Printable of each of the first MaxURIs strings.
func PrintableList(ss []string) []string {
	if len(ss) == 0 {
		return nil
	}
	if len(ss) > MaxURIs {
		ss = ss[:MaxURIs]
	}
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = Printable(s, MaxNameLen)
	}
	return out
}
