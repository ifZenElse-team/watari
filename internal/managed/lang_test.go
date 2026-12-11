package managed

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// The human-readable texts of Status are rendered in the requested language
// and carry codes from which a reader (the controller) rebuilds the same
// text in its own language, also after a JSON round trip.
func TestStatusLanguageAndCodes(t *testing.T) {
	s := New(Options{Dir: filepath.Join(t.TempDir(), "no-such-dir")})
	pin := genPub(t)
	_ = s.Ensure("vpn-1")
	bad := testParams(t, s.PublicKey("vpn-1"), pin)
	bad.Address = "10.8.1.0/24"
	bad.Server.ListenPort = 0
	if _, err := s.Offer("vpn-1", bad, pin, "", "", nil); err == nil {
		t.Fatal("bad parameters accepted")
	}
	en, ru := s.Status("vpn-1", i18n.EN), s.Status("vpn-1", i18n.RU)
	if en.State != StateRejected || ru.State != StateRejected {
		t.Fatalf("state: %s / %s", en.State, ru.State)
	}
	wantEN := "waiting for registration with the controller; the last parameters were rejected: " +
		"address: 10.8.1.0/24: a single address is required (/32 or /128) … and 1 more"
	if en.StateText != wantEN {
		t.Errorf("state_text:\n got %q\nwant %q", en.StateText, wantEN)
	}
	if ru.StateText == en.StateText || !strings.HasPrefix(ru.StateText, i18n.T(i18n.RU, "managed.waiting")) {
		t.Errorf("Russian state_text: %q", ru.StateText)
	}
	if lines := strings.Split(en.LastRejectedError, "\n"); len(lines) != 2 || !strings.HasPrefix(lines[1], "server.listen_port: 0") {
		t.Errorf("last_rejected_error: %q", en.LastRejectedError)
	}
	if en.PersistError == "" || en.PersistErrorCode != "managed.state_dir" || !strings.HasPrefix(ru.PersistError, i18n.T(i18n.RU, "managed.state_dir")+": ") {
		t.Errorf("persist_error: %q %q / %q", en.PersistError, en.PersistErrorCode, ru.PersistError)
	}
	// The controller receives the English JSON and renders it in Russian.
	b, _ := json.Marshal(en)
	var got Status
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, code, text, want string }{
		{"state_text", got.StateTextCode, got.StateText, ru.StateText},
		{"last_rejected_error", got.LastRejectedErrorCode, got.LastRejectedError, ru.LastRejectedError},
	} {
		var params map[string]any
		switch c.name {
		case "state_text":
			params = got.StateTextParams
		default:
			params = got.LastRejectedErrorParams
		}
		if c.code == "" {
			t.Errorf("%s: no code", c.name)
		}
		if r := i18n.Decode(c.code, params, c.text).In(i18n.RU); r != c.want {
			t.Errorf("%s decoded:\n got %q\nwant %q", c.name, r, c.want)
		}
	}
	if r := i18n.DecodeErr(got.PersistErrorCode, got.PersistErrorParams, got.PersistError); i18n.Text(i18n.RU, r) != ru.PersistError {
		t.Errorf("persist_error decoded: %q", i18n.Text(i18n.RU, r))
	}
}

// A refusal carries its message, rendered by the endpoint in the request
// language; Error() is English.
func TestOfferErrorLanguage(t *testing.T) {
	s := New(Options{})
	_ = s.Ensure("vpn-1")
	_, err := s.Offer("vpn-1", testParams(t, s.PublicKey("vpn-1"), genPub(t)), genPub(t), "", "", nil)
	oe := offerErr(t, err)
	if oe.Code != CodeServerKeyMismatch || oe.Error() != "server_key_mismatch: "+i18n.T(i18n.EN, "managed.offer.server_key") {
		t.Errorf("error: %v", oe)
	}
	if oe.Msg.In(i18n.RU) == oe.Msg.In(i18n.EN) {
		t.Error("the message is not translated")
	}
}
