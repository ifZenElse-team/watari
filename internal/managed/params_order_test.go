package managed

import (
	"strings"
	"testing"
)

// TestValidateStableOrder: all validation errors at once, in the same order
// (by parameter name) rather than in map iteration order: the text is the
// same on different instances and from one time to the next.
func TestValidateStableOrder(t *testing.T) {
	p := Params{Server: Server{Obfuscation: map[string]string{
		"Table": "off", "PostUp": "x", "1bad": "1", "Jc": "4\n", "Address": "10.0.0.1/32", "Zz-bad": "1",
	}}}
	first := p.Validate()
	if first == nil {
		t.Fatal("no errors")
	}
	for range 50 {
		if got := p.Validate().Error(); got != first.Error() {
			t.Fatalf("the error order changes:\n%s\n---\n%s", first, got)
		}
	}
	// Obfuscation errors come in parameter name order.
	text, prev := first.Error(), -1
	for _, k := range []string{`"1bad"`, `"Address"`, `obfuscation.Jc:`, `"PostUp"`, `"Table"`, `"Zz-bad"`} {
		i := strings.Index(text, k)
		if i <= prev {
			t.Fatalf("obfuscation errors not in parameter name order (%s):\n%s", k, text)
		}
		prev = i
	}
}
