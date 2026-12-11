package managed

import (
	"strings"
	"testing"
)

// A production AmneziaWG 2.x server hands out more parameters than Jc/S/H/I: the
// instance must not reject them by name (the device checks the values), but it does not
// accept the names it sets itself or that run commands.
func TestObfuscationKeysOfRealServer(t *testing.T) {
	for _, k := range []string{"Jc", "Jmin", "Jmax", "S1", "S4", "H1", "H4", "I1", "HeaderProtectionKey", "RandomTrailers",
		"DisableCookies", "MaxHandshakeAttempts", "RejectAfterTime", "RekeyAfterTime", "RekeyTimeout", "KeepaliveTimeout", "ContentPaddingAddition"} {
		if !obfKeyRe.MatchString(k) || reservedObfKey[strings.ToLower(k)] {
			t.Errorf("parameter %q must be accepted", k)
		}
	}
	for _, k := range []string{"PrivateKey", "privatekey", "Address", "DNS", "MTU", "ListenPort", "PostUp", "PreDown", "Table", "PublicKey", "Endpoint", "AllowedIPs"} {
		if !reservedObfKey[strings.ToLower(k)] {
			t.Errorf("parameter %q must be rejected", k)
		}
	}
	for _, k := range []string{"", "J c", "Jc\nPostUp", "[Peer]", "Jc=1", "1Jc", strings.Repeat("a", 65)} {
		if obfKeyRe.MatchString(k) {
			t.Errorf("name %q must not pass", k)
		}
	}
}
