package api

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"net/netip"
	"os"
	"sync"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
	"github.com/ifZenElse-team/watari/bannin/internal/metrics"
	"github.com/ifZenElse-team/watari/bannin/internal/rejected"
	"github.com/ifZenElse-team/watari/internal/filestamp"
)

// certStore holds the server certificate, key and (in ca and mixed modes) the
// client CA from files; they are re-read when changed (polled at most once
// per checkEvery on handshakes). A broken new file is not applied: the
// previous one keeps working, the error goes to the log and a metric.
type certStore struct {
	cfg        config.TLS
	log        *slog.Logger
	m          *metrics.Metrics
	checkEvery time.Duration

	mu      sync.Mutex
	cert    *tls.Certificate
	pool    *x509.CertPool
	stamp   string
	checked time.Time
}

// certCheckEvery — how often, at most, the certificate files are looked at
// for changes (on handshakes). A variable for the tests only.
var certCheckEvery = 5 * time.Second

func newCertStore(cfg config.TLS, log *slog.Logger, m *metrics.Metrics) (*certStore, error) {
	s := &certStore{cfg: cfg, log: log, m: m, checkEvery: certCheckEvery}
	if err := s.reload(true); err != nil {
		return nil, err
	}
	return s, nil
}

func stampOf(paths ...string) string {
	out := ""
	for _, p := range paths {
		if p == "" {
			out += "|"
			continue
		}
		out += "|" + filestamp.Of(p)
	}
	return out
}

// LoadServerTLS reads the certificate, key and CA (also for `bannin check`).
// In pinned mode there is no CA — pool is nil.
func LoadServerTLS(cfg config.TLS) (*tls.Certificate, *x509.CertPool, error) {
	cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, nil, i18n.Wrap(err, "tls.server_cert")
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, nil, i18n.Wrap(err, "tls.server_cert")
	}
	cert.Leaf = leaf
	if !cfg.UsesCA() {
		return &cert, nil, nil
	}
	caPEM, err := os.ReadFile(cfg.ClientCAFile)
	if err != nil {
		return nil, nil, i18n.Wrap(err, "tls.client_ca")
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, nil, i18n.Errorf("tls.client_ca_no_pem")
	}
	return &cert, pool, nil
}

func (s *certStore) reload(force bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !force && time.Since(s.checked) < s.checkEvery {
		return nil
	}
	s.checked = time.Now()
	ca := ""
	if s.cfg.UsesCA() {
		ca = s.cfg.ClientCAFile
	}
	stamp := stampOf(s.cfg.CertFile, s.cfg.KeyFile, ca)
	if !force && stamp == s.stamp {
		return nil
	}
	cert, pool, err := LoadServerTLS(s.cfg)
	if err != nil {
		if s.cert == nil {
			return err
		}
		if s.m != nil {
			s.m.SetCert(time.Time{}, "error")
		}
		s.log.Error("new certificate files not applied; keeping the previous ones", "error", err.Error())
		s.stamp = stamp // do not repeat the error on every handshake until the next change
		return err
	}
	changed := s.cert != nil
	s.cert, s.pool, s.stamp = cert, pool, stamp
	if s.m != nil {
		s.m.SetCert(cert.Leaf.NotAfter, "ok")
	}
	if changed {
		s.log.Info("certificates reloaded", "not_after", cert.Leaf.NotAfter.UTC().Format(time.RFC3339),
			"public_key_sha256", client.PinOf(cert.Leaf).String())
	}
	if s.cfg.UsesCA() && time.Now().After(cert.Leaf.NotAfter) {
		// in pinned mode neither side checks validity
		s.log.Error("server certificate expired", "not_after", cert.Leaf.NotAfter.UTC().Format(time.RFC3339))
	}
	return nil
}

func (s *certStore) current() (*tls.Certificate, *x509.CertPool) {
	_ = s.reload(false)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cert, s.pool
}

// tlsConfig is TLS 1.3 with a mandatory client certificate. ca mode: TLS
// verifies the chain against the CA, the client name comes
// from the clients list. pinned and mixed modes: TLS accepts any certificate
// (the TLS 1.3 handshake itself proves possession of the key) and the
// decision is made in authenticate: the key fingerprint among the pinned
// ones or (mixed) the chain to the CA and the name. A client that is not
// allowed does not complete the handshake — with one exception: while a join
// token is active, a connection from that token's sources completes the
// handshake with a certificate the agent does not know (pinned and mixed
// modes), so that the client can present the token to POST /v1/join. Such a
// client is still nobody: every request is authenticated again in ServeHTTP,
// and an unknown client gets nothing but the join endpoint.
func (srv *Server) tlsConfig() *tls.Config {
	base := &tls.Config{
		MinVersion: tls.VersionTLS13,
		MaxVersion: tls.VersionTLS13,
		NextProtos: []string{"h2", "http/1.1"},
	}
	base.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		var remote netip.Addr
		if hello.Conn != nil {
			if ap, err := netip.ParseAddrPort(hello.Conn.RemoteAddr().String()); err == nil {
				remote = ap.Addr()
			}
		}
		cfg := srv.conf()
		cert, pool := srv.certs.Load().current()
		c := base.Clone()
		c.GetConfigForClient = nil
		c.Certificates = []tls.Certificate{*cert}
		if cfg.TLS.Mode == config.ModeCA {
			c.ClientCAs = pool
			c.ClientAuth = tls.RequireAndVerifyClientCert
		} else {
			// No ClientCAs: the server sends no CA list, so a client with a
			// self-signed certificate does not drop it as "wrong CA".
			c.ClientAuth = tls.RequireAnyClientCert
		}
		c.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				srv.m.Rejected("no_certificate")
				return errors.New("no client certificate")
			}
			// The client is judged by the config and CA of this moment, not
			// those of the ClientHello: the clients may have changed in
			// between, and the client may already present a key that was
			// added meanwhile (key rotation: "add the new fingerprint, then
			// switch the key" must not fail a handshake in flight).
			cfg := srv.conf()
			_, pool := srv.certs.Load().current()
			if _, _, reason, chainOK := authenticate(cfg, pool, cs, time.Now()); reason != "" {
				if remote.IsValid() && srv.joinAdmits(remote) {
					return nil // may only present a join token (see ServeHTTP)
				}
				srv.reject(reason, cs.PeerCertificates[0], remote, chainOK)
				return errClientNotAllowed
			}
			return nil
		}
		return c, nil
	}
	return base
}

// errClientNotAllowed fails a handshake refused for the client's identity.
// http.Server logs it once more as "http: TLS handshake error from …:
// client not allowed"; that line duplicates the record of reject and is
// dropped (httpErrorLog).
var errClientNotAllowed = errors.New("client not allowed")

// reject records a handshake rejection: metric, log and, for an identity
// refusal from a known address, the list of `bannin rejected`. The client
// key fingerprint is not a secret (a hash of the public key): it tells the
// operator which key was presented.
//
// The certificate was not accepted, so its names (CN, URI SANs) are
// whatever the peer put there: they are logged and kept cleaned
// (rejected.Printable), never as they came — the log is read in a terminal.
//
// The same key refused again (a controller asks a refusing agent every few
// seconds while it awaits its registration) is logged once a minute, with
// the number of refusals left out since (lograte). The key is the peer's
// choice (a fresh self-signed key on every handshake is a new one), so the
// records are also bounded per source address: lograte.PerSource a minute,
// then one summary record for the rest of that minute; the next record of
// the address carries how many were left out (not_logged_before).
func (srv *Server) reject(reason string, leaf *x509.Certificate, remote netip.Addr, chainOK bool) {
	srv.m.Rejected(reason)
	pin := client.PinOf(leaf).String()
	mode := srv.conf().TLS.Mode
	cn, uris := rejected.Printable(leaf.Subject.CommonName, rejected.MaxNameLen), rejected.PrintableList(uriStrings(leaf))
	if reason == "identity" {
		srv.recent.Load().AddIdentity(remote, mode, pin, cn, uris, chainOK)
	}
	ok, skipped := srv.repeats.Allow("handshake|" + reason + "|" + pin)
	if !ok {
		return
	}
	src := ""
	if remote.IsValid() {
		src = remote.Unmap().String()
	}
	v := srv.handshakes.Take(src)
	if v.Summary {
		args := []any{"reason", reason, "mode", mode}
		if src != "" {
			args = append(args, "remote", src)
		}
		srv.log.Warn("rejected: client not allowed: more refused handshakes from this address, not logged one by one", args...)
		return
	}
	if !v.Write {
		return
	}
	args := []any{"reason", reason, "mode", mode,
		"public_key_sha256", pin, "cn", cn, "uris", uris}
	if src != "" {
		args = append(args, "remote", src)
	}
	if skipped > 0 {
		args = append(args, "repeated", skipped)
	}
	if v.Left > 0 {
		args = append(args, "not_logged_before", v.Left)
	}
	srv.log.Warn("rejected: client not allowed", args...)
}

// authenticate decides who the client is. It returns the rule, the name for
// the log and, on rejection, the reason (label of bannin_rejected_total);
// chainOK: the certificate chains to the client CA (so its URI SAN and CN
// were issued by that CA; false when the chain was not checked: pinned
// mode, or a key pinned in mixed mode).
//
//   - pinned, mixed: the public key fingerprint (SHA-256 of SPKI) among
//     clients[].public_key_sha256 — constant-time comparison; certificate
//     validity and chain do not matter;
//   - ca, mixed: chain to the CA tls.client_ca_file (extKeyUsage clientAuth,
//     validity at time at) and URI SAN/CN from clients. If TLS has already
//     verified the chain (ca mode, VerifiedChains: the handshake), it is not
//     re-verified; requests pass the state without VerifiedChains, so that
//     the chain is verified against the CA and the time of the request
//     (ServeHTTP).
func authenticate(cfg *config.Config, pool *x509.CertPool, cs tls.ConnectionState, at time.Time) (cl config.Client, actor, reason string, chainOK bool) {
	if len(cs.PeerCertificates) == 0 {
		return config.Client{}, "", "no_certificate", false
	}
	leaf := cs.PeerCertificates[0]
	if cfg.TLS.UsesPins() {
		p := client.PinOf(leaf)
		if cl, ok := cfg.ClientByPin(p); ok {
			return cl, cl.PinIdentity(p), "", false
		}
		if !cfg.TLS.UsesCA() {
			return config.Client{}, "", "identity", false
		}
	}
	if len(cs.VerifiedChains) == 0 {
		if pool == nil {
			return config.Client{}, "", "identity", false
		}
		inter := x509.NewCertPool()
		for _, c := range cs.PeerCertificates[1:] {
			inter.AddCert(c)
		}
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, Intermediates: inter, CurrentTime: at,
			KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
			return config.Client{}, "", "identity", false
		}
	}
	cl, ok := cfg.ClientByIdentity(uriStrings(leaf), leaf.Subject.CommonName)
	if !ok {
		return config.Client{}, "", "identity", true
	}
	return cl, cl.Identity(), "", true
}

func uriStrings(c *x509.Certificate) []string {
	out := make([]string, 0, len(c.URIs))
	for _, u := range c.URIs {
		out = append(out, u.String())
	}
	return out
}
