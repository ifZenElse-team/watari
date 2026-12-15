// Package peerstest is a fake bannin agent for tests: a real HTTPS server that
// requires a client certificate (mTLS, TLS 1.3) and has the same contract as
// the bannin agent (body types come from its client package; ?live=0,
// lease_ttl_seconds). Slots are kept in memory; failures, changes of
// the server parameters and handshakes are set by the test.
//
// The server key is a certificate from a CA shared with the client (the
// default) or a self-signed pinned one (UseSelfSigned, like `bannin keygen`);
// the client is verified in the modes ca (the default), pinned and mixed
// (SetClientMode). Certificates and keys are generated here and are good for
// tests only.
package peerstest

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
)

// ClientURI — the client name (URI SAN) in the controller's certificate.
const ClientURI = "spiffe://example/cluster-a/watari-controller"

// Cluster — the cluster allowed for the client.
const Cluster = "cluster-a"

// Place — a slot at the fake agent.
type Place struct {
	Slot      client.Slot
	PublicKey string
	Address   string
	Created   time.Time
	Confirmed time.Time
	Expires   time.Time
	Handshake *time.Time
}

// Agent — the fake agent.
type Agent struct {
	t   testing.TB
	srv *httptest.Server
	dir string

	caKey  *ecdsa.PrivateKey
	caCert *x509.Certificate

	CertFile, KeyFile, CAFile string

	// The server key pair (replaced on the fly) and client verification.
	certMu     sync.Mutex
	keys       map[client.Pin]tls.Certificate // every key pair the agent has had
	srvCert    tls.Certificate
	serverPin  client.Pin
	caPool     *x509.CertPool
	clientMode string // ca | pinned | mixed
	clientPins []client.Pin
	handshakes int

	mu     sync.Mutex
	places map[string]*Place
	next   int // the next address .N
	info   client.ServerInfo
	lease  time.Duration
	down   bool   // answer 503 server_unavailable to everything
	putErr string // the PUT error code (if set)
	// Join tokens: unknown — the agent does not know the client (every path
	// but POST /v1/join answers unknownCode); joinToken — the token it
	// accepts; noJoin — an older agent without the endpoint; joinErr — the
	// error code join answers with (if set).
	unknown     bool
	unknownCode string
	joinToken   string
	noJoin      bool
	joinErr     string
	calls       map[string]int
	clusters    []string
	now         func() time.Time
	// The registration of the controller as the agent tells it (GET
	// /v1/peers, limits) and the slot limits a new slot is checked against:
	// clientMax — clients[].max_slots (0: none), serverMax —
	// peers.max_slots; readOnly — PUT answers 503 read_only; noLimits — an
	// agent older than 1.8.0-rc.17 (no limits in the list, no error.limit).
	clientName string
	sources    []string
	clientMax  int
	serverMax  int
	readOnly   bool
	noLimits   bool
	// idURI, idCN, idKeys — how the client entry identifies the caller, as
	// an agent of 1.9.0 or later tells it in the list (all empty: as 1.8.0).
	idURI, idCN string
	idKeys      []string
	// refuseSource — close every new connection right after accepting it,
	// before TLS: what an agent does to an address it does not admit.
	refuseSource atomic.Bool
	// metrics — the answer of GET /v1/metrics (agents of 1.10.0 and newer);
	// "" — an older agent without the endpoint (404).
	metrics string
}

// New starts a fake agent. The controller's certificate files are in
// CertFile/KeyFile/CAFile (the CA is shared by the client and the server).
func New(t testing.TB) *Agent {
	t.Helper()
	a := &Agent{t: t, dir: t.TempDir(), places: map[string]*Place{}, next: 2, lease: 24 * time.Hour,
		calls: map[string]int{}, clusters: []string{Cluster}, now: time.Now, clientName: Cluster, sources: []string{}, serverMax: 32}
	caKey, caCert, caPEM := newCA(t)
	srvCert := leaf(t, caKey, caCert, false)
	cliCert, cliKey := leafPEM(t, caKey, caCert)
	a.CertFile = filepath.Join(a.dir, "tls.crt")
	a.KeyFile = filepath.Join(a.dir, "tls.key")
	a.CAFile = filepath.Join(a.dir, "ca.crt")
	for p, data := range map[string][]byte{a.CertFile: cliCert, a.KeyFile: cliKey, a.CAFile: caPEM} {
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	a.caPool, a.clientMode = pool, ModeCA
	a.caKey, a.caCert = caKey, caCert
	a.setServerCert(srvCert)
	_, spub := GenKey(t)
	a.info = client.ServerInfo{
		Name: "vpn-test", AgentVersion: "0.1.0-test", Endpoint: "", PublicKey: spub, ListenPort: 40001,
		Subnet: "10.8.1.0/24",
		Obfuscation: map[string]string{"Jc": "4", "Jmin": "10", "Jmax": "50", "S1": "15", "S2": "22",
			"H1": "1000000001", "H2": "1000000002", "H3": "1000000003", "H4": "1000000004"},
		Client: client.ClientDefaults{DNS: []string{"1.1.1.1", "1.0.0.1"}, AllowedIPs: "0.0.0.0/0, ::/0", PersistentKeepalive: "25"},
	}
	a.info.Fingerprint = fingerprint(a.info)
	a.srv = httptest.NewUnstartedServer(http.HandlerFunc(a.serve))
	base := &tls.Config{
		MinVersion: tls.VersionTLS13,
		ClientAuth: tls.RequireAnyClientCert,
		// As in the agent: the decision about the client follows the mode (CA
		// and URI SAN, key fingerprint, or either), not the standard TLS
		// verification.
		VerifyConnection: a.verifyClient,
	}
	a.srv.TLS = base.Clone()
	a.srv.TLS.Certificates = []tls.Certificate{srvCert}
	// The server key pair is taken on every handshake, so it can be changed
	// on the fly (GetCertificate is not called without SNI — the client
	// connects by address).
	a.srv.TLS.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
		c := base.Clone()
		a.certMu.Lock()
		c.Certificates = []tls.Certificate{a.srvCert}
		a.handshakes++
		a.certMu.Unlock()
		return c, nil
	}
	// Rejected handshakes (tests of wrong keys) stay out of the test output.
	a.srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	a.srv.Listener = sourceListener{Listener: a.srv.Listener, a: a}
	// HTTP/2 as the agent offers it (h2, http/1.1): a refusal after the
	// handshake then reaches the client through the HTTP/2 transport.
	a.srv.EnableHTTP2 = true
	a.srv.StartTLS()
	t.Cleanup(a.srv.Close)
	return a
}

// sourceListener closes the connections of a "not admitted" address before
// TLS, as the agent's source filter does (see RefuseSource).
type sourceListener struct {
	net.Listener
	a *Agent
}

func (l sourceListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil || !l.a.refuseSource.Load() {
			return c, err
		}
		_ = c.Close()
	}
}

// RefuseSource — the agent does not admit the address the controller
// connects from: new connections are closed before TLS. Open connections are
// kept (DropConnections closes them).
func (a *Agent) RefuseSource(v bool) { a.refuseSource.Store(v) }

// URL — the agent's address https://127.0.0.1:port.
func (a *Agent) URL() string { return a.srv.URL }

// Client verification modes (the agent's tls.mode).
const (
	ModeCA     = "ca"
	ModePinned = "pinned"
	ModeMixed  = "mixed"
)

func (a *Agent) setServerCert(c tls.Certificate) {
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		a.t.Fatal(err)
	}
	a.certMu.Lock()
	a.srvCert, a.serverPin = c, client.PinOf(leaf)
	if a.keys == nil {
		a.keys = map[client.Pin]tls.Certificate{}
	}
	a.keys[a.serverPin] = c
	a.certMu.Unlock()
}

// UseKey — the agent goes back to one of its previous key pairs (by
// fingerprint): this way a test separates "create a key" (bannin keygen) from
// "switch to it".
func (a *Agent) UseKey(pin string) bool {
	p, err := client.ParsePin(pin)
	if err != nil {
		return false
	}
	a.certMu.Lock()
	defer a.certMu.Unlock()
	c, ok := a.keys[p]
	if ok {
		a.srvCert, a.serverPin = c, p
	}
	return ok
}

// RandomPin — a fingerprint of a key nobody has (a wrong fingerprint).
func RandomPin(t testing.TB) string {
	t.Helper()
	_, _, pin, err := client.GenerateKeyPair(client.KeygenOptions{Name: "nobody"})
	if err != nil {
		t.Fatal(err)
	}
	return pin.String()
}

// ServerPin — the fingerprint of the agent's current key ("sha256:…").
func (a *Agent) ServerPin() string {
	a.certMu.Lock()
	defer a.certMu.Unlock()
	return a.serverPin.String()
}

// UseSelfSigned — the agent switches to a new self-signed key pair without
// expiry (like `bannin keygen`); returns its fingerprint. Applies to new
// connections (open ones keep the old key — as with the real agent).
func (a *Agent) UseSelfSigned() string {
	certPEM, keyPEM, pin, err := client.GenerateKeyPair(client.KeygenOptions{Name: "vpn-test", Usage: client.UsageServer,
		Hosts: []string{"127.0.0.1", "localhost"}})
	if err != nil {
		a.t.Fatal(err)
	}
	c, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		a.t.Fatal(err)
	}
	a.setServerCert(c)
	return pin.String()
}

// UseCACert — the agent is back on a certificate from the CA (a new key).
func (a *Agent) UseCACert() string {
	a.setServerCert(leaf(a.t, a.caKey, a.caCert, false))
	return a.ServerPin()
}

// SetClientMode — how the agent verifies the client: ModeCA (CA and URI SAN),
// ModePinned (the client key's fingerprint is among pins), ModeMixed (either
// of the two).
func (a *Agent) SetClientMode(mode string, pins ...string) {
	ps, err := client.ParsePins(pins)
	if err != nil {
		a.t.Fatal(err)
	}
	a.certMu.Lock()
	a.clientMode, a.clientPins = mode, ps
	a.certMu.Unlock()
}

// Handshakes — how many TLS handshakes (new connections) there were.
func (a *Agent) Handshakes() int {
	a.certMu.Lock()
	defer a.certMu.Unlock()
	return a.handshakes
}

// DropConnections closes the open connections (like an agent restart).
func (a *Agent) DropConnections() { a.srv.CloseClientConnections() }

func (a *Agent) verifyClient(cs tls.ConnectionState) error {
	if len(cs.PeerCertificates) == 0 {
		return fmt.Errorf("no client certificate")
	}
	leaf := cs.PeerCertificates[0]
	a.certMu.Lock()
	mode, pins, pool := a.clientMode, a.clientPins, a.caPool
	a.certMu.Unlock()
	if mode != ModeCA && client.MatchPin(client.PinOf(leaf), pins) {
		return nil
	}
	if mode == ModePinned {
		return fmt.Errorf("client not allowed: key %s", client.PinOf(leaf).Short())
	}
	inter := x509.NewCertPool()
	for _, c := range cs.PeerCertificates[1:] {
		inter.AddCert(c)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, Intermediates: inter,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return fmt.Errorf("client certificate: %w", err)
	}
	for _, u := range leaf.URIs {
		if u.String() == ClientURI {
			return nil
		}
	}
	return fmt.Errorf("client name not allowed")
}

// SelfSignedClient — a self-signed client key pair (like `watari controller
// keygen`) in the directory dir; returns the paths and the fingerprint.
func SelfSignedClient(t testing.TB, dir string) (certFile, keyFile, pin string) {
	t.Helper()
	certFile, keyFile = filepath.Join(dir, "ctl.crt"), filepath.Join(dir, "ctl.key")
	p, err := client.WriteKeyPair(certFile, keyFile, client.KeygenOptions{Name: "cluster-a-controller"}, false)
	if err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile, p.String()
}

// SetVersion — the agent version in GET /v1/server (as after an agent update).
func (a *Agent) SetVersion(v string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.info.AgentVersion = v
}

// serverInfoLocked — GET /v1/server: the lease term comes from the current setting.
func (a *Agent) serverInfoLocked() client.ServerInfo {
	info := a.info
	info.LeaseTTLSeconds = int64(a.lease / time.Second)
	return info
}

// GenKey — an X25519 key pair (private, public) in base64.
func GenKey(t testing.TB) (string, string) {
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(k.Bytes()), base64.StdEncoding.EncodeToString(k.PublicKey().Bytes())
}

func fingerprint(s client.ServerInfo) string {
	keys := make([]string, 0, len(s.Obfuscation))
	for k := range s.Obfuscation {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	fmt.Fprintf(&b, "%s|%s|%d|%s|%v|%s|%d|%s", s.PublicKey, s.Endpoint, s.ListenPort, s.Subnet, s.Client.DNS, s.Client.AllowedIPs, s.Client.MTU, s.Client.PersistentKeepalive)
	for _, k := range keys {
		b.WriteString("|" + k + "=" + s.Obfuscation[k])
	}
	h := sha256.Sum256([]byte(b.String()))
	return "sha256:" + hex.EncodeToString(h[:8])
}

// ServerInfo — the current server parameters.
func (a *Agent) ServerInfo() client.ServerInfo {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.info
}

// SetServer changes the server parameters (the fingerprint is recomputed).
func (a *Agent) SetServer(f func(*client.ServerInfo)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f(&a.info)
	a.info.Fingerprint = fingerprint(a.info)
}

// SetDown — the agent answers 503 server_unavailable to everything (the Amnezia server is unavailable).
func (a *Agent) SetDown(v bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.down = v
}

// SetClientLimit sets clients[].max_slots of the controller's client (0:
// none): a new slot beyond it is refused with 409 slot_limit, scope client.
func (a *Agent) SetClientLimit(n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.clientMax = n
}

// SetServerLimit sets peers.max_slots: a new slot beyond it is refused with
// 409 slot_limit, scope server. The places of AddPlace count as other
// clients' when their cluster is not the controller's.
func (a *Agent) SetServerLimit(n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.serverMax = n
}

// SetClusters sets the clusters the controller's client may use (others:
// 403 forbidden_cluster), as `bannin client add -update -cluster …` does.
func (a *Agent) SetClusters(clusters ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.clusters = slices.Clone(clusters)
}

// SetClient sets the client's name and its own sources, as the list tells
// them.
func (a *Agent) SetClient(name string, sources ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.clientName, a.sources = name, append([]string{}, sources...)
}

// SetIdentity — the list tells how the client entry identifies the caller
// (limits uri, cn, public_key_sha256), as an agent of 1.9.0 or later does;
// by default it does not (as 1.8.0).
func (a *Agent) SetIdentity(uri, cn string, keys ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.idURI, a.idCN, a.idKeys = uri, cn, slices.Clone(keys)
}

// SetReadOnly — the agent is read-only: PUT answers 503 read_only.
func (a *Agent) SetReadOnly(v bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.readOnly = v
}

// SetNoLimits — an agent older than 1.8.0-rc.17: the list has no limits and
// slot_limit no error.limit.
func (a *Agent) SetNoLimits(v bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.noLimits = v
}

// limitsLocked is what the list tells about the registration and the limits.
func (a *Agent) limitsLocked() *client.ClientLimits {
	if a.noLimits {
		return nil
	}
	own := a.ownLocked()
	return &client.ClientLimits{Client: a.clientName, Clusters: slices.Clone(a.clusters), Sources: slices.Clone(a.sources),
		MaxSlots: a.clientMax, Slots: own, ServerMaxSlots: a.serverMax, ServerSlots: len(a.places),
		URI: a.idURI, CN: a.idCN, Keys: slices.Clone(a.idKeys)}
}

// ownLocked is the number of slots in the clusters of the controller's client.
func (a *Agent) ownLocked() int {
	own := 0
	for _, p := range a.places {
		if slices.Contains(a.clusters, p.Slot.Cluster) {
			own++
		}
	}
	return own
}

// SetPutError — PUT answers with an error with this code ("" — as usual).
func (a *Agent) SetPutError(code string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.putErr = code
}

// RequireJoin — the agent does not know the controller until it presents
// token to POST /v1/join; until then every other path answers 403 code
// (forbidden_source, as an agent does to a key let in only by a join token,
// or unauthenticated).
func (a *Agent) RequireJoin(token, code string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.unknown, a.unknownCode, a.joinToken = true, code, token
}

// SetMetrics — the answer of GET /v1/metrics in the Prometheus text format,
// as an agent of 1.10.0 or newer gives it; "" (the default) — an older agent
// without the endpoint (404 not_found).
func (a *Agent) SetMetrics(text string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.metrics = text
}

// SetNoJoin — an older agent: no POST /v1/join (404).
func (a *Agent) SetNoJoin(v bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.noJoin = v
}

// SetJoinError — POST /v1/join answers 409 with this code ("" — as usual).
func (a *Agent) SetJoinError(code string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.joinErr = code
}

// SetLease — the lease term of new and renewed slots.
func (a *Agent) SetLease(d time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lease = d
}

// Places — the slots by name "cluster/instance" (copies).
func (a *Agent) Places() map[string]Place {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[string]Place{}
	for k, p := range a.places {
		out[k] = *p
	}
	return out
}

// AddPlace creates a slot directly (as if it had been registered earlier).
func (a *Agent) AddPlace(slot, pub string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, err := client.ParseSlot(slot)
	if err != nil {
		a.t.Fatal(err)
	}
	now := a.now()
	a.places[slot] = &Place{Slot: s, PublicKey: pub, Address: a.allocLocked(), Created: now, Confirmed: now, Expires: now.Add(a.lease)}
}

// SetHandshake sets the slot's last handshake (nil — none).
func (a *Agent) SetHandshake(slot string, at *time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if p := a.places[slot]; p != nil {
		p.Handshake = at
	}
}

// Calls — how many calls there were: "GET /v1/peers", "PUT", "DELETE",
// "RENEW", "GET /v1/server", "GET /v1/metrics"; "LIVE" — reads of slots with live data (awg show
// at the agent).
func (a *Agent) Calls(op string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls[op]
}

func (a *Agent) allocLocked() string {
	used := map[string]bool{}
	for _, p := range a.places {
		used[p.Address] = true
	}
	for {
		addr := fmt.Sprintf("10.8.1.%d/32", a.next)
		a.next++
		if !used[addr] {
			return addr
		}
	}
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(client.ErrorBody{Error: client.ErrorInfo{Code: code, Message: msg}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (a *Agent) peerLocked(p *Place, live bool) client.Peer {
	out := client.Peer{Slot: p.Slot, PublicKey: p.PublicKey, Address: p.Address,
		Name: "watari · " + p.Slot.Cluster + " · " + p.Slot.Instance, CreatedAt: p.Created, ConfirmedAt: p.Confirmed,
		ExpiresAt: p.Expires, Drift: []string{}}
	if !live {
		return out
	}
	out.Live = &client.PeerLive{Present: true}
	if p.Handshake != nil {
		hs := *p.Handshake
		out.Live.LatestHandshake = &hs
	}
	return out
}

func (a *Agent) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.down {
		writeErr(w, http.StatusServiceUnavailable, client.CodeServerUnavailable, "Amnezia container unavailable")
		return
	}
	now := a.now()
	// An expired lease — the slot is deleted (as in the agent).
	for k, p := range a.places {
		if now.After(p.Expires) {
			delete(a.places, k)
		}
	}
	path := r.URL.Path
	if path == "/v1/join" {
		a.calls["JOIN"]++
		if !a.noJoin {
			a.joinLocked(w, r)
			return
		}
	}
	if path == "/v1/join" {
		writeErr(w, http.StatusNotFound, client.CodeNotFound, "no such path")
		return
	}
	if a.unknown {
		writeErr(w, http.StatusForbidden, a.unknownCode, "client not allowed")
		return
	}
	// ?live=0 — without data of the running interface.
	live := r.URL.Query().Get("live") != "0"
	if r.Method == http.MethodGet && live && strings.HasPrefix(path, "/v1/peers") {
		a.calls["LIVE"]++
	}
	switch {
	case r.Method == http.MethodGet && path == "/v1/metrics":
		a.calls["GET /v1/metrics"]++
		if a.metrics == "" {
			writeErr(w, http.StatusNotFound, client.CodeNotFound, "no such path")
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = io.WriteString(w, a.metrics)
	case r.Method == http.MethodGet && path == "/v1/server":
		a.calls["GET /v1/server"]++
		writeJSON(w, http.StatusOK, a.serverInfoLocked())
	case r.Method == http.MethodGet && path == "/v1/peers":
		a.calls["GET /v1/peers"]++
		list := client.PeerList{Server: a.info.Name, ServerFingerprint: a.info.Fingerprint, Peers: []client.Peer{},
			ReadOnly: a.readOnly, Limits: a.limitsLocked()}
		keys := make([]string, 0, len(a.places))
		for k := range a.places {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if slices.Contains(a.clusters, a.places[k].Slot.Cluster) {
				list.Peers = append(list.Peers, a.peerLocked(a.places[k], live))
			}
		}
		lr := now
		list.LastReconcileAt = &lr
		writeJSON(w, http.StatusOK, list)
	case r.Method == http.MethodPost && path == "/v1/renew":
		a.calls["RENEW"]++
		var req client.RenewRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, client.CodeBadRequest, err.Error())
			return
		}
		out := client.RenewResponse{ServerFingerprint: a.info.Fingerprint}
		for _, s := range req.Slots {
			it := client.RenewItem{Slot: s}
			switch p := a.places[s.String()]; {
			case !slices.Contains(a.clusters, s.Cluster):
				it.Result = client.ResultForbidden
			case p == nil:
				it.Result = client.ResultNotFound
			default:
				p.Confirmed, p.Expires = now, now.Add(a.lease)
				exp := p.Expires
				it.Result, it.ExpiresAt, it.PublicKey, it.Address = client.ResultRenewed, &exp, p.PublicKey, p.Address
			}
			out.Results = append(out.Results, it)
		}
		writeJSON(w, http.StatusOK, out)
	case strings.HasPrefix(path, "/v1/peers/"):
		s, err := client.ParseSlot(strings.TrimPrefix(path, "/v1/peers/"))
		if err != nil {
			writeErr(w, http.StatusBadRequest, client.CodeInvalidSlot, err.Error())
			return
		}
		if !slices.Contains(a.clusters, s.Cluster) {
			writeErr(w, http.StatusForbidden, client.CodeForbiddenCluster, "cluster not allowed")
			return
		}
		switch r.Method {
		case http.MethodPut:
			a.calls["PUT"]++
			if a.putErr != "" {
				writeErr(w, http.StatusConflict, a.putErr, "fake error")
				return
			}
			var req client.PutRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeErr(w, http.StatusBadRequest, client.CodeBadRequest, err.Error())
				return
			}
			if _, err := client.ParseKey(req.PublicKey); err != nil {
				writeErr(w, http.StatusBadRequest, client.CodeInvalidPublicKey, err.Error())
				return
			}
			for k, p := range a.places {
				if k != s.String() && p.PublicKey == req.PublicKey {
					writeErr(w, http.StatusConflict, client.CodePublicKeyInUse, "the key already belongs to another slot")
					return
				}
			}
			p := a.places[s.String()]
			if a.readOnly {
				writeErr(w, http.StatusServiceUnavailable, client.CodeReadOnly, "the agent is in read-only mode")
				return
			}
			if p == nil {
				var lim *client.SlotLimit
				switch own := a.ownLocked(); {
				case len(a.places) >= a.serverMax:
					lim = &client.SlotLimit{Scope: client.LimitScopeServer, Max: a.serverMax, Used: len(a.places)}
				case a.clientMax > 0 && own >= a.clientMax:
					lim = &client.SlotLimit{Scope: client.LimitScopeClient, Max: a.clientMax, Used: own}
				}
				if lim != nil {
					if a.noLimits {
						lim = nil
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(w).Encode(client.ErrorBody{Error: client.ErrorInfo{Code: client.CodeSlotLimit,
						Message: "slot limit reached", Limit: lim}})
					return
				}
			}
			res, status := client.ResultUnchanged, http.StatusOK
			switch {
			case p == nil:
				p = &Place{Slot: s, PublicKey: req.PublicKey, Address: a.allocLocked(), Created: now}
				a.places[s.String()] = p
				res, status = client.ResultCreated, http.StatusCreated
			case p.PublicKey != req.PublicKey:
				p.PublicKey, p.Handshake = req.PublicKey, nil
				res = client.ResultReplaced
			}
			p.Confirmed, p.Expires = now, now.Add(a.lease)
			writeJSON(w, status, client.PutResponse{Result: res, Peer: a.peerLocked(p, true), Applied: true, Server: a.serverInfoLocked()})
		case http.MethodDelete:
			a.calls["DELETE"]++
			res := client.ResultAbsent
			if _, ok := a.places[s.String()]; ok {
				delete(a.places, s.String())
				res = client.ResultDeleted
			}
			writeJSON(w, http.StatusOK, client.DeleteResponse{Slot: s, Result: res, Applied: true})
		case http.MethodGet:
			p := a.places[s.String()]
			if p == nil {
				writeErr(w, http.StatusNotFound, client.CodeNotFound, "no such slot")
				return
			}
			writeJSON(w, http.StatusOK, a.peerLocked(p, live))
		default:
			writeErr(w, http.StatusMethodNotAllowed, client.CodeMethodNotAllowed, "method")
		}
	default:
		writeErr(w, http.StatusNotFound, client.CodeNotFound, "no such path")
	}
}

// joinLocked is POST /v1/join of the fake agent.
func (a *Agent) joinLocked(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, client.CodeMethodNotAllowed, "method")
		return
	}
	if !a.unknown {
		writeErr(w, http.StatusConflict, client.CodeAlreadyRegistered, "already registered")
		return
	}
	var req client.JoinRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, client.CodeBadRequest, err.Error())
		return
	}
	switch {
	case a.joinErr != "":
		writeErr(w, http.StatusConflict, a.joinErr, "fake error")
	case a.joinToken == "" || req.Token != a.joinToken:
		writeErr(w, http.StatusForbidden, client.CodeInvalidJoinToken, "join token not accepted")
	case req.Cluster != "" && !slices.Contains(a.clusters, req.Cluster):
		writeErr(w, http.StatusForbidden, client.CodeForbiddenCluster, "cluster not in the token")
	default:
		a.unknown, a.joinToken = false, ""
		writeJSON(w, http.StatusOK, client.JoinResponse{Name: "joined", Clusters: a.clusters, MaxSlots: 4})
	}
}

func newCA(t testing.TB) (*ecdsa.PrivateKey, *x509.Certificate, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "peerstest CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return key, cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

var serial = big.NewInt(100)
var serialMu sync.Mutex

func nextSerial() *big.Int {
	serialMu.Lock()
	defer serialMu.Unlock()
	serial = new(big.Int).Add(serial, big.NewInt(1))
	return serial
}

func leafTemplate(isClient bool) *x509.Certificate {
	tpl := &x509.Certificate{SerialNumber: nextSerial(), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature}
	if isClient {
		u, _ := url.Parse(ClientURI)
		tpl.URIs = []*url.URL{u}
		tpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	} else {
		tpl.Subject = pkix.Name{CommonName: "127.0.0.1"}
		tpl.IPAddresses = []net.IP{net.ParseIP("127.0.0.1"), net.IPv6loopback}
		tpl.DNSNames = []string{"localhost"}
		tpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	}
	return tpl
}

func leaf(t testing.TB, caKey *ecdsa.PrivateKey, ca *x509.Certificate, isClient bool) tls.Certificate {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, err := x509.CreateCertificate(rand.Reader, leafTemplate(isClient), ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func leafPEM(t testing.TB, caKey *ecdsa.PrivateKey, ca *x509.Certificate) ([]byte, []byte) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, err := x509.CreateCertificate(rand.Reader, leafTemplate(true), ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb})
}
