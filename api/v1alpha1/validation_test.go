package v1alpha1

import (
	"regexp"
	"strings"
	"testing"
)

// The CEL rules on the object name. CEL matches() is RE2, the syntax of Go
// regexp, so the pattern the rule carries is checked here directly.
func TestNameRules(t *testing.T) {
	var pattern string
	var length bool
	for _, r := range Rules["Egress"] {
		length = length || r.Rule == "self.metadata.name.size() <= 40"
		if p, ok := strings.CutPrefix(r.Rule, "self.metadata.name.matches('"); ok {
			pattern = strings.TrimSuffix(p, "')")
			if !strings.Contains(r.Message, "names of Services and instances are derived from it") {
				t.Errorf("message without the reason: %q", r.Message)
			}
		}
	}
	if !length {
		t.Error("the length rule is gone")
	}
	if pattern != NamePattern {
		t.Fatalf("name pattern in the rule %q, want %q", pattern, NamePattern)
	}
	re := regexp.MustCompile(pattern)
	for _, n := range []string{"nl", "exit-1", "a", "a1-b2"} {
		if !re.MatchString(n) {
			t.Errorf("%q rejected", n)
		}
	}
	for _, n := range []string{"a.b", "1x", "x-", "X", "-x", "a_b", ""} {
		if re.MatchString(n) {
			t.Errorf("%q accepted", n)
		}
	}
}
