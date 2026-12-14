package api_test

import (
	"net"
	"net/netip"
	"testing"

	"github.com/ifZenElse-team/watari/bannin/internal/rejected"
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
