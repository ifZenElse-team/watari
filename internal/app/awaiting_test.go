package app

import (
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/managed"
)

// The awaiting-registration endpoint (PUT /v1/tunnels/{upstream}/awaiting):
// accepted for the instance's current key on a managed upstream and shown
// in /status; refused for another key, a file upstream, an unknown one or
// a malformed body. It changes no tunnel.
func TestManagedAwaitingHandler(t *testing.T) {
	ta := startApp(t)
	waitFor(t, "both tunnels healthy", func() bool { return ta.pool.HealthyCount() == 2 })
	pin := pubKey(t)
	base, _ := readFile(ta.cfg)
	writeFile(t, ta.cfg, managedConfig(base, pin))
	waitFor(t, "upstream a waits", func() bool {
		return strings.Contains(upstreamState(ta.status(t), "a").Problem, i18n.T(i18n.EN, "managed.waiting"))
	})
	ms := managedOf(t, ta, "a")
	if ms.AwaitingRegistrationUntil != nil {
		t.Fatal("awaiting before the controller said so")
	}
	for _, c := range []struct {
		up   string
		body any
		code int
		want string
	}{
		{"a", AwaitingRequest{PublicKey: pubKey(t), ForSeconds: 60}, 409, managed.CodeKeyMismatch},
		{"a", AwaitingRequest{PublicKey: ms.PublicKey}, 400, managed.CodeBadRequest},
		{"a", "{", 400, managed.CodeBadRequest},
		{"b", AwaitingRequest{PublicKey: ms.PublicKey, ForSeconds: 60}, 409, managed.CodeNotManaged},
		{"nope", AwaitingRequest{PublicKey: ms.PublicKey, ForSeconds: 60}, 404, managed.CodeUnknownUpstream},
		{"a", AwaitingRequest{PublicKey: ms.PublicKey, ForSeconds: 300}, 200, `"accepted"`},
	} {
		code, body := ta.put(t, c.up+"/awaiting", c.body)
		if code != c.code || !strings.Contains(body, c.want) {
			t.Errorf("%s %+v: %d %s", c.up, c.body, code, body)
		}
	}
	if ms := managedOf(t, ta, "a"); ms.AwaitingRegistrationUntil == nil || ms.State != managed.StateWaiting {
		t.Fatalf("managed after the word: %+v", ms)
	}
}
