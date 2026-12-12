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
