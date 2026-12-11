package api_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/internal/compat/testdata/clientv020"
	"github.com/ifZenElse-team/watari/bannin/internal/host/fake"
)

// The v0.2.0 client (a frozen copy of the package — what the watari operator
// is built against today) against the current agent: pinned mode with the
// whole protocol, ?live=0 and lease_ttl_seconds, then ca mode.
func TestCompatClientV020(t *testing.T) {
	e := newPinnedEnv(t)
	tc, err := clientv020.PinnedTLSConfig(e.ctlPinned[0], e.ctlPinned[1], e.agentPin.String())
	if err != nil {
		t.Fatal(err)
	}
	c, err := clientv020.New("https://"+e.addr, tc)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	si, err := c.Server(ctx)
	if err != nil || si.PublicKey != e.fk.PubOf() || si.LeaseTTLSeconds != 86400 || si.Fingerprint == "" {
		t.Fatalf("%+v %v", si, err)
	}
	_, k := fake.GenKey()
	s, _ := clientv020.MakeSlot("demo", "egress-1")
	r, err := c.Put(ctx, s, clientv020.PutRequest{PublicKey: k, PresharedKey: fake.GenPSK(), Label: "v020"})
	if err != nil || r.Result != clientv020.ResultCreated || !r.Applied || r.Problem != "" || r.Server.Fingerprint != si.Fingerprint {
		t.Fatalf("%+v %v", r, err)
	}
	ls, err := c.List(ctx, clientv020.WithoutLive())
	if err != nil || len(ls.Peers) != 1 || ls.Peers[0].Live != nil {
		t.Fatalf("?live=0: %+v %v", ls, err)
	}
	p, err := c.Get(ctx, s)
	if err != nil || p.PublicKey != k || !p.PresharedKey || p.Live == nil {
		t.Fatalf("%+v %v", p, err)
	}
	other, _ := clientv020.MakeSlot("other", "egress-1")
	rn, err := c.Renew(ctx, s, other)
	if err != nil || rn.Results[0].Result != clientv020.ResultRenewed || rn.Results[1].Result != clientv020.ResultForbidden ||
		rn.ServerFingerprint != si.Fingerprint {
		t.Fatalf("%+v %v", rn, err)
	}
	if _, err := c.Put(ctx, other, clientv020.PutRequest{PublicKey: k}); !clientv020.IsCode(err, clientv020.CodeForbiddenCluster) {
		t.Fatalf("foreign cluster: %v", err)
	}
	// Error messages are English by default; the code is what clients match on.
	if _, err := c.Put(ctx, s, clientv020.PutRequest{PublicKey: "bad"}); !clientv020.IsCode(err, clientv020.CodeInvalidPublicKey) ||
		!strings.Contains(err.Error(), "public key") {
		t.Fatalf("invalid key: %v", err)
	}
	d, err := c.Delete(ctx, s)
	if err != nil || d.Result != clientv020.ResultDeleted || !d.Applied {
		t.Fatalf("%+v %v", d, err)
	}

	// ca mode: certificate from the client CA, agent checked by the server CA.
	if err := e.reload(tlsCA, clientsCA, ""); err != nil {
		t.Fatal(err)
	}
	l := e.clientCA.issue(t, "watari-controller", []string{ctlURI}, false, time.Now().Add(time.Hour))
	e.write("v020.crt", l.certPEM)
	e.write("v020.key", l.keyPEM)
	e.write("server-ca.crt", e.serverCA.pem)
	tc2, err := clientv020.TLSConfigFromFiles(e.path("v020.crt"), e.path("v020.key"), e.path("server-ca.crt"), "vpn1.example.com")
	if err != nil {
		t.Fatal(err)
	}
	c2, _ := clientv020.New("https://"+e.addr, tc2)
	if _, err := c2.List(ctx); err != nil {
		t.Fatalf("v0.2.0 client in ca mode: %v", err)
	}
}
