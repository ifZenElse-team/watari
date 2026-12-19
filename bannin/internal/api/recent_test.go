package api_test

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/rejected"
	"github.com/ifZenElse-team/watari/bannin/internal/seen"
	"github.com/ifZenElse-team/watari/internal/testwait"
)

// A connection from an address that is not admitted is closed before TLS
// and its address lands in the list of recently refused sources
// (<state dir>/rejected.json, for `bannin rejected`); nothing is admitted.
func TestRefusedSourceIsRemembered(t *testing.T) {
	e := newModeEnvSources(t, "allowed_sources: [192.0.2.0/24]\n", tlsPinned, "clients: []\n")
	e.srv.RecordRejected(rejected.NewRecorder(e.dir, nil))
	c, err := net.Dial("tcp", e.addr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = c.Read(make([]byte, 1)) // closed by the agent
	_ = c.Close()
	testwait.For(t, "the refused address in rejected.json", func() bool {
		f, _, _ := rejected.Read(e.dir)
		return len(f.Sources) == 1 && f.Sources[0].Address == netip.MustParseAddr("127.0.0.1") &&
			f.Sources[0].Reason == rejected.ReasonSource
	})
}

// Round 3 of 1.9.0-rc.4: an admitted address whose key is not registered (a
// cluster not registered yet, or recreated with a new key) was refused in
// the handshake and seen only in the log; `bannin rejected` showed the
// address as admitted. The refused identity is now in the list too: the
// address, the key fingerprint, the certificate names, the times and the
// number of connections. The source list stays as it was.
func TestRefusedIdentityIsRemembered(t *testing.T) {
	e := newPinnedEnv(t)
	e.srv.RecordRejected(rejected.NewRecorder(e.dir, nil))
	pair, p := selfSignedPair(t, "watari-controller")
	for range 3 {
		e.handshakeFails(&pair)
	}
	testwait.For(t, "the refused key in rejected.json", func() bool {
		f, _, _ := rejected.Read(e.dir)
		if len(f.Identities) != 1 {
			return false
		}
		id := f.Identities[0]
		return id.Address == netip.MustParseAddr("127.0.0.1") && id.Reason == rejected.ReasonIdentity &&
			id.Mode == "pinned" && id.PublicKeySHA256 == p.String() && id.CN == "watari-controller" &&
			id.Connections == 3 && !id.FirstSeen.IsZero() && !id.LastSeen.Before(id.FirstSeen)
	})
	f, _, _ := rejected.Read(e.dir)
	if len(f.Sources) != 0 {
		t.Errorf("an admitted address is not a refused source: %+v", f.Sources)
	}
}

// #52: a read of a registered client is not logged, but the service
// remembers when the client last reached it and from where
// (<state dir>/clients-seen.json, for `bannin client list`); a refused
// client is not recorded.
func TestClientSeenIsRemembered(t *testing.T) {
	e := newPinnedEnv(t)
	e.srv.RecordSeen(seen.NewRecorder(e.dir, nil))
	pair, _ := selfSignedPair(t, "watari-controller")
	e.handshakeFails(&pair)
	before := len(e.logs.String())
	c := e.pinnedClient(e.ctlPinned[0], e.ctlPinned[1], e.agentPin)
	for range 3 {
		if _, err := c.Server(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	testwait.For(t, "the client in clients-seen.json", func() bool {
		f, _, _ := seen.Read(e.dir)
		cl, ok := f.Find("name=demo-ctl") // config.Client.Identity of a pinned client
		return ok && len(f.Clients) == 1 && cl.Name == "demo-ctl" && cl.Source == netip.MustParseAddr("127.0.0.1") &&
			!cl.LastSeen.IsZero() && !f.Since.IsZero()
	})
	if after := e.logs.String()[before:]; strings.Contains(after, "GET") || strings.Contains(after, "/v1/server") {
		t.Errorf("a read is logged:\n%s", after)
	}
}

// #104: the names of a refused certificate are whatever the peer put there.
// A CN with ESC, BEL, a newline and a bidi override reached rejected.json
// and the log as it came (and from there root's terminal); they are kept
// and logged cleaned now. And in mixed mode a self-signed certificate
// carrying a registered client's URI is recorded as not verified, so
// `bannin rejected` does not take its names for that client; one from the
// client CA is recorded as verified.
func TestRefusedIdentityNamesAreCleaned(t *testing.T) {
	e := newModeEnv(t, tlsMixedCA, clientsMixed(client.Pin{}))
	e.srv.RecordRejected(rejected.NewRecorder(e.dir, nil))
	evil := "evil\x1b]0;owned\x07\nFAKE LINE\u202eexe.txt" + strings.Repeat("x", 400)
	forger := newCA(t, "forger")
	forged := forger.issue(t, evil, []string{ctlURI}, false, time.Now().Add(time.Hour)).tls(t)
	e.handshakeFails(&forged)
	issued := e.clientCA.issue(t, "watari-other", []string{"spiffe://example/demo/other"}, false, time.Now().Add(time.Hour)).tls(t)
	e.handshakeFails(&issued)
	var f rejected.File
	testwait.For(t, "both refused certificates in rejected.json", func() bool {
		f, _, _ = rejected.Read(e.dir)
		return len(f.Identities) == 2
	})
	for _, id := range f.Identities {
		switch id.CN {
		case "watari-other":
			if !id.ChainVerified {
				t.Errorf("a certificate of the client CA is recorded as not verified: %+v", id)
			}
		default:
			if id.ChainVerified || len(id.URIs) != 1 || id.URIs[0] != ctlURI {
				t.Errorf("the forged certificate: %+v", id)
			}
			if strings.ContainsAny(id.CN, "\x1b\x07\n\u202e") || !strings.HasPrefix(id.CN, `evil\x1b]0;owned\a\nFAKE LINE\u202eexe.txt`) ||
				utf8.RuneCountInString(id.CN) != rejected.MaxNameLen || !strings.HasSuffix(id.CN, "…") {
				t.Errorf("the CN is not cleaned (%d runes): %q", utf8.RuneCountInString(id.CN), id.CN)
			}
		}
	}
	logs := e.logs.String()
	if strings.Contains(logs, `\u001b`) || strings.Contains(logs, `\u0007`) || strings.Contains(logs, "\u202e") ||
		strings.Contains(logs, `\nFAKE LINE`) && !strings.Contains(logs, `\\nFAKE LINE`) {
		t.Errorf("the log has the CN as it came:\n%s", logs)
	}
	if !strings.Contains(logs, `evil\\x1b]0;owned\\a\\nFAKE LINE\\u202eexe.txt`) {
		t.Errorf("no cleaned CN in the log:\n%s", logs)
	}
}
