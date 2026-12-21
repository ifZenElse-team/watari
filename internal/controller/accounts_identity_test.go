package controller

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/peerstest"
)

// writeCert writes a client certificate to a file: self-signed (ca nil) or
// issued by ca, with the given URI SAN and CN.
func writeCert(t *testing.T, dir, name string, ca *x509.Certificate, caKey *ecdsa.PrivateKey, uri, cn string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	if uri != "" {
		u, err := url.Parse(uri)
		if err != nil {
			t.Fatal(err)
		}
		tpl.URIs = []*url.URL{u}
	}
	parent, signer := tpl, key
	if ca != nil {
		parent, signer = ca, caKey
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, parent, &key.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func testCA(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return ca, key
}

// TestIdentityOfCertificate — the certificate decides how the agents
// recognise the controller: a self-signed one (the operator's pair, a
// pinned pair of the user's, even with a URI SAN or CN) by its key; one
// issued by a CA by its URI SAN, else its CN, else (neither) by its key.
func TestIdentityOfCertificate(t *testing.T) {
	dir := t.TempDir()
	ca, caKey := testCA(t)
	_, _, opPin := peerstest.SelfSignedClient(t, dir) // like the operator's pair
	for _, c := range []struct {
		name       string
		path       string
		kind, want string
	}{
		{"operator pair", filepath.Join(dir, "ctl.crt"), IdentityKey, ""},
		{"self-signed with a URI SAN", writeCert(t, dir, "ss-uri.crt", nil, nil, "spiffe://example.com/ns/egress/watari", "watari"), IdentityKey, ""},
		{"CA with a URI SAN", writeCert(t, dir, "ca-uri.crt", ca, caKey, "spiffe://example.com/ns/egress/watari", "watari"), IdentityURI, "spiffe://example.com/ns/egress/watari"},
		{"CA with a CN only", writeCert(t, dir, "ca-cn.crt", ca, caKey, "", "watari.example.com"), IdentityCN, "watari.example.com"},
		{"CA with neither", writeCert(t, dir, "ca-none.crt", ca, caKey, "", ""), IdentityKey, ""},
	} {
		ci := readClientCert(c.path)
		id := identityOf(ci)
		if ci.err != nil || id.Kind != c.kind || id.Value != c.want || id.Pin != ci.pin || ci.pin == "" {
			t.Errorf("%s: %+v (err %v)", c.name, id, ci.err)
		}
		if c.name == "operator pair" && ci.pin != opPin {
			t.Errorf("operator pair: pin %s, want %s", ci.pin, opPin)
		}
	}
	if id := identityOf(clientCertInfo{}); id.Kind != IdentityKey || id.Value != "" {
		t.Errorf("no certificate: %+v", id)
	}
}

// TestRegisterCommandIdentity — the register command identifies the
// cluster as the certificate says; a value that is not a plain word is
// quoted for the shell.
func TestRegisterCommandIdentity(t *testing.T) {
	for _, c := range []struct {
		id   ClientIdentity
		want string
	}{
		{ClientIdentity{Kind: IdentityKey, Pin: "sha256:p"}, "bannin client add -name c -key sha256:p -cluster c -max-slots 8 -source <address>"},
		{ClientIdentity{Kind: IdentityKey}, "bannin client add -name c -key sha256:… -cluster c -max-slots 8 -source <address>"},
		{ClientIdentity{Kind: IdentityURI, Value: "spiffe://example.com/ns/egress/watari", Pin: "sha256:p"},
			"bannin client add -name c -uri spiffe://example.com/ns/egress/watari -cluster c -max-slots 8 -source <address>"},
		{ClientIdentity{Kind: IdentityCN, Value: "watari controller", Pin: "sha256:p"},
			"bannin client add -name c -cn 'watari controller' -cluster c -max-slots 8 -source <address>"},
		{ClientIdentity{Kind: IdentityCN, Value: "it's", Pin: "sha256:p"},
			`bannin client add -name c -cn 'it'\''s' -cluster c -max-slots 8 -source <address>`},
	} {
		if got := RegisterCommandFor(c.id, "c", 8); got != c.want {
			t.Errorf("%+v:\n%q\nwant\n%q", c.id, got, c.want)
		}
	}
}

// TestUpdateCommandKeepsIdentification — an -update command repeats how the
// client entry identifies the cluster, as the agent tells it (1.9.0+): a
// client registered by its URI SAN stays so, even while the controller's
// key changes daily, and a client pinned by keys keeps all its keys. From an
// agent that does not tell it (1.8.0) the controller's own identity is
// used: by a CA-issued certificate's URI SAN, else the key.
func TestUpdateCommandKeepsIdentification(t *testing.T) {
	uriID := ClientIdentity{Kind: IdentityURI, Value: "spiffe://example.com/w", Pin: "sha256:today"}
	keyID := ClientIdentity{Kind: IdentityKey, Pin: "sha256:p"}
	base := client.ClientLimits{Client: "east", Clusters: []string{"c"}, Sources: []string{"198.51.100.7/32"}}
	with := func(f func(l *client.ClientLimits)) *client.ClientLimits { l := base; f(&l); return &l }
	for _, c := range []struct {
		id   ClientIdentity
		lim  *client.ClientLimits
		want string
	}{
		{uriID, with(func(l *client.ClientLimits) { l.URI = "spiffe://example.com/w" }),
			"bannin client add -update -name east -uri spiffe://example.com/w -cluster c -max-slots 8 -source 198.51.100.7/32"},
		// Registered by key although the certificate has a URI SAN: the keys stay.
		{uriID, with(func(l *client.ClientLimits) { l.Keys = []string{"sha256:a", "sha256:b"} }),
			"bannin client add -update -name east -key sha256:a -key sha256:b -cluster c -max-slots 8 -source 198.51.100.7/32"},
		{keyID, with(func(l *client.ClientLimits) { l.CN = "watari controller" }),
			"bannin client add -update -name east -cn 'watari controller' -cluster c -max-slots 8 -source 198.51.100.7/32"},
		// Mixed: an entry with a URI and keys keeps both.
		{keyID, with(func(l *client.ClientLimits) { l.URI = "spiffe://example.com/w"; l.Keys = []string{"sha256:p"} }),
			"bannin client add -update -name east -uri spiffe://example.com/w -key sha256:p -cluster c -max-slots 8 -source 198.51.100.7/32"},
		// An agent of 1.8.0: the controller's own identity.
		{uriID, &base, "bannin client add -update -name east -uri spiffe://example.com/w -cluster c -max-slots 8 -source 198.51.100.7/32"},
		{keyID, &base, "bannin client add -update -name east -key sha256:p -cluster c -max-slots 8 -source 198.51.100.7/32"},
		{uriID, nil, "bannin client add -update -name c -uri spiffe://example.com/w -cluster c -max-slots 8 -source <address>"},
		// Values of a client file written by hand are quoted for the shell
		// (a space, a quote, a metacharacter); plain words stay as they are (#121).
		{keyID, with(func(l *client.ClientLimits) {
			l.Clusters = []string{"east cluster", "it's"}
			l.Sources = []string{"198.51.100.7/32", "10.0.0.0/8;reboot"}
		}), `bannin client add -update -name east -key sha256:p -cluster 'east cluster' -cluster 'it'\''s' -cluster c -max-slots 8 -source 198.51.100.7/32 -source '10.0.0.0/8;reboot'`},
	} {
		if got := UpdateCommandFor(c.id, "c", 8, c.lim); got != c.want {
			t.Errorf("%+v %+v:\n%q\nwant\n%q", c.id, c.lim, got, c.want)
		}
	}
}

// TestSelfSignedRegistersByKey — a controller with a self-signed pair (the
// operator's) reports identity kind key and registers by the fingerprint;
// `watari controller -check` says so.
func TestSelfSignedRegistersByKey(t *testing.T) {
	var ctlPin string
	e := newPinEnv(t, func(e *pinEnv) (string, string) {
		cert, key, pin := peerstest.SelfSignedClient(t, e.dir)
		ctlPin = pin
		e.agent.SetClientMode(peerstest.ModePinned, pin)
		srvPin := e.agent.UseSelfSigned()
		return fmt.Sprintf("{cert_file: %q, key_file: %q}", cert, key), fmt.Sprintf(", pins: [%q]", srvPin)
	})
	e.waitActiveAfterRound(t)
	rep := e.tc.Report()
	want := "bannin client add -name cluster-a -key " + ctlPin + " -cluster cluster-a -max-slots "
	if rep.Accounts.ClientIdentityKind != IdentityKey || rep.Accounts.ClientIdentity != "" || !strings.HasPrefix(rep.Accounts.RegisterCommand, want) {
		t.Fatalf("accounts: kind %q identity %q command %q", rep.Accounts.ClientIdentityKind, rep.Accounts.ClientIdentity, rep.Accounts.RegisterCommand)
	}
	lines, _ := AccountsCheckLinesIn(e.tc.cfg.Load(), i18n.EN)
	if !strings.Contains(strings.Join(lines, "\n"), "agents recognise this controller by the fingerprint of its key "+ctlPin) {
		t.Fatalf("check lines: %q", lines)
	}
}

// TestCAIdentityAgainstAgents — the controller's certificate is issued by a
// CA with a URI SAN (the fake agent's own CA). Against an agent that tells
// how the client is identified (1.9.0) the -update command of a slot limit
// repeats the URI the client was registered with; against one that does
// not (1.8.0, the default of the fake) it uses the certificate's URI SAN,
// never the fingerprint of the key.
func TestCAIdentityAgainstAgents(t *testing.T) {
	e := newEnv(t, 2)
	e.agent.SetClientLimit(1)
	e.tc.round(t)
	e.waitActive(t, e.copies[0])
	rep := e.tc.round(t)
	is := hasIssue(rep, IssueAgentSlotLimit)
	if is == nil || !strings.Contains(is.Text, "-uri "+peerstest.ClientURI) || strings.Contains(is.Text, "-key") {
		t.Fatalf("1.8.0 agent: %v", issuesView(rep))
	}
	if rep.Accounts.ClientIdentityKind != IdentityURI || rep.Accounts.ClientIdentity != peerstest.ClientURI {
		t.Fatalf("identity: %q %q", rep.Accounts.ClientIdentityKind, rep.Accounts.ClientIdentity)
	}
	// 1.9.0: the entry was registered with this URI and an older key too
	// (mixed mode): both are kept.
	e.agent.SetIdentity(peerstest.ClientURI, "", "sha256:"+strings.Repeat("A", 43)+"=")
	rep = e.tc.round(t)
	is = hasIssue(rep, IssueAgentSlotLimit)
	if is == nil || !strings.Contains(is.Text, "-uri "+peerstest.ClientURI+" -key sha256:"+strings.Repeat("A", 43)+"= -cluster cluster-a") {
		t.Fatalf("1.9.0 agent: %v", issuesView(rep))
	}
}
