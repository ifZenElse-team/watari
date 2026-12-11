package amnezia

import "strings"

// SameContent reports whether two sections are equal up to trailing blank
// lines and the final newline (that is the only way the config changes when a
// new section is appended after a foreign one).
func SameContent(a, b *Section) bool {
	return a.Name == b.Name && canonicalBody(a) == canonicalBody(b)
}

func canonicalBody(s *Section) string {
	lines := append([]string(nil), s.Lines...)
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(strings.TrimSuffix(l, "\n"))
		b.WriteByte('\n')
	}
	return b.String()
}

// ForeignSections returns all sections except [Peer] sections with keys from
// own, in order. Used to check that nothing foreign changed before each write.
func (c *Conf) ForeignSections(own func(pub string) bool) []Section {
	var out []Section
	for i := range c.Sections {
		s := &c.Sections[i]
		if s.IsPeer() && own(s.PublicKey()) {
			continue
		}
		out = append(out, *s)
	}
	return out
}

// SameForeign reports whether the foreign sections of two configs match in order and content.
func SameForeign(before, after *Conf, own func(pub string) bool) bool {
	a, b := before.ForeignSections(own), after.ForeignSections(own)
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !SameContent(&a[i], &b[i]) {
			return false
		}
	}
	return true
}
