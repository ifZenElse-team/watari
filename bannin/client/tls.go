package client

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// TLSOptions say where the client takes its own key pair from and what it
// trusts on the agent side.
//
// Mode ca: CAFile (and ServerName) — the agent certificate is verified against
// the CA and the name, as in v0.1.0. Mode pinned: ServerPins and/or
// ServerPinsFile — the agent's public key must match one of the pins; chain,
// validity and name are not checked. If both a CA and pins are set, either is
// accepted (zero-downtime migration ca → pinned; see the README).
//
// All files are reloaded when they change (checked at most every CheckEvery,
// 2 s by default, on new connections); an invalid new file is not applied —
// the previous one stays in effect and the error is passed to OnError.
type TLSOptions struct {
	// CertFile, KeyFile are the client's own pair: a CA-issued certificate
	// (ca) or a self-signed one from WriteKeyPair (pinned). Required.
	CertFile, KeyFile string
	// CAFile is the CA that issued the agent certificate (mode ca).
	CAFile string
	// ServerName is the expected agent name in its certificate (mode ca);
	// empty means the host name from the agent address.
	ServerName string
	// ServerPins are pins of the agent's public key (mode pinned), "sha256:…"
	// from `bannin keygen`/`bannin fingerprint`. Several during key rotation.
	ServerPins []string
	// ServerPinsFile is a file with agent key pins: one per line, "#" starts a
	// comment. Added to ServerPins; reloaded on the fly.
	ServerPinsFile string
	// OnError is optional: errors reloading files (the previous ones stay in effect).
	OnError func(error)
	// CheckEvery is optional: how often, at most, the files are looked at for
	// changes (on new connections). Zero — 2 s.
	CheckEvery time.Duration
}

// defaultCheckEvery — how often files are looked at when TLSOptions.CheckEvery is not set.
const defaultCheckEvery = 2 * time.Second

func (o TLSOptions) checkEvery() time.Duration {
	if o.CheckEvery > 0 {
		return o.CheckEvery
	}
	return defaultCheckEvery
}

// TLSConfigFromFiles returns a client TLS config in mode ca: the client
// certificate and key, the CA trusted for the agent certificate, and the
// expected agent name in its certificate (serverName; empty means the name
// from the address). All three files are reloaded when they change
// (short-lived certificates, CA change). Compatible with v0.1.0.
func TLSConfigFromFiles(certFile, keyFile, caFile, serverName string) (*tls.Config, error) {
	return NewTLSConfig(TLSOptions{CertFile: certFile, KeyFile: keyFile, CAFile: caFile, ServerName: serverName})
}

// PinnedTLSConfig returns a client TLS config in mode pinned: the client's own
// pair (self-signed, from WriteKeyPair) and pins of the agent key.
func PinnedTLSConfig(certFile, keyFile string, serverPins ...string) (*tls.Config, error) {
	return NewTLSConfig(TLSOptions{CertFile: certFile, KeyFile: keyFile, ServerPins: serverPins})
}

// NewTLSConfig returns a client TLS config (TLS 1.3) for TLSOptions.
func NewTLSConfig(o TLSOptions) (*tls.Config, error) {
	if o.CertFile == "" || o.KeyFile == "" {
		return nil, errors.New("client certificate and key files are required")
	}
	if o.CAFile == "" && len(o.ServerPins) == 0 && o.ServerPinsFile == "" {
		return nil, errors.New("nothing to verify the agent with: set a CA (CAFile) or pins (ServerPins, ServerPinsFile)")
	}
	t := &trust{opts: o}
	var err error
	if t.static, err = ParsePins(o.ServerPins); err != nil {
		return nil, fmt.Errorf("agent pins: %w", err)
	}
	if err := t.reload(true); err != nil {
		return nil, err
	}
	r := &certReloader{certFile: o.CertFile, keyFile: o.KeyFile, onError: o.OnError, every: o.checkEvery()}
	if _, err := r.get(); err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		ServerName: o.ServerName,
		// Standard verification is disabled only because VerifyConnection
		// replaces it: the CA is reloaded from a file (tls.Config has no way
		// to change RootCAs on the fly), and pins are checked there too.
		// VerifyConnection is called on every handshake, including session
		// resumption.
		InsecureSkipVerify: true, // #nosec G402 -- verified in VerifyConnection (CA+name or pin)
		VerifyConnection:   t.verify,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return r.get()
		},
	}, nil
}

// trust verifies the agent certificate: a CA (reloaded) and/or pins.
type trust struct {
	opts   TLSOptions
	static []Pin

	mu      sync.Mutex
	pool    *x509.CertPool
	pins    []Pin // static + from the file
	stamp   string
	checked time.Time
}

func (t *trust) onError(err error) {
	if t.opts.OnError != nil {
		t.opts.OnError(err)
	}
}

// reload re-reads the CA and the pins file if they changed.
func (t *trust) reload(force bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !force && time.Since(t.checked) < t.opts.checkEvery() {
		return nil
	}
	t.checked = time.Now()
	stamp := ""
	if t.opts.CAFile != "" {
		stamp += fileStamp(t.opts.CAFile)
	}
	stamp += "|"
	if t.opts.ServerPinsFile != "" {
		stamp += fileStamp(t.opts.ServerPinsFile)
	}
	if !force && stamp == t.stamp {
		return nil
	}
	var pool *x509.CertPool
	if t.opts.CAFile != "" {
		caPEM, err := os.ReadFile(t.opts.CAFile)
		if err != nil {
			return t.keep(force, stamp, fmt.Errorf("CA: %w", err))
		}
		pool = x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return t.keep(force, stamp, fmt.Errorf("CA %s: no PEM certificates", t.opts.CAFile))
		}
	}
	pins := append([]Pin{}, t.static...)
	if t.opts.ServerPinsFile != "" {
		fp, err := ReadPinsFile(t.opts.ServerPinsFile)
		if err != nil {
			return t.keep(force, stamp, err)
		}
		pins = append(pins, fp...)
		if t.opts.CAFile == "" && len(pins) == 0 {
			return t.keep(force, stamp, fmt.Errorf("%s: no pins", t.opts.ServerPinsFile))
		}
	}
	t.pool, t.pins, t.stamp = pool, pins, stamp
	return nil
}

// keep handles an invalid new file: on the first load it is an error; later
// the previous trust stays in effect and the error is not repeated until the
// file changes again.
func (t *trust) keep(force bool, stamp string, err error) error {
	if force && t.stamp == "" {
		return err
	}
	t.stamp = stamp
	t.onError(fmt.Errorf("bannin: new trust file not applied, keeping the previous one: %w", err))
	return err
}

func (t *trust) current() (*x509.CertPool, []Pin) {
	_ = t.reload(false)
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.pool, t.pins
}

// verify is the VerifyConnection hook: the agent's public key is among the
// pins OR the chain leads to the CA with the agent name (like Go's standard
// verification).
func (t *trust) verify(cs tls.ConnectionState) error {
	if len(cs.PeerCertificates) == 0 {
		return errors.New("bannin: the agent sent no certificate")
	}
	leaf := cs.PeerCertificates[0]
	pool, pins := t.current()
	if len(pins) > 0 && MatchPin(PinOf(leaf), pins) {
		return nil
	}
	if pool == nil {
		return fmt.Errorf("bannin: agent key %s is not pinned by the client", PinOf(leaf).Short())
	}
	name := t.opts.ServerName
	if name == "" {
		name = cs.ServerName
	}
	if name == "" {
		return errors.New("bannin: agent name unknown, set ServerName (the agent address is an IP)")
	}
	inter := x509.NewCertPool()
	for _, c := range cs.PeerCertificates[1:] {
		inter.AddCert(c)
	}
	_, err := leaf.Verify(x509.VerifyOptions{Roots: pool, Intermediates: inter, DNSName: name,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	if err != nil {
		if len(pins) > 0 {
			return fmt.Errorf("bannin: agent key %s is not pinned and the certificate does not verify against the CA: %w", PinOf(leaf).Short(), err)
		}
		return fmt.Errorf("bannin: agent certificate: %w", err)
	}
	return nil
}

// ReadPinsFile reads a pins file: one pin per line; empty lines and "#…" are
// skipped (including a comment at the end of a line).
func ReadPinsFile(path string) ([]Pin, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- the path is set by the operator
	if err != nil {
		return nil, fmt.Errorf("pins file: %w", err)
	}
	var vs []string
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		line, _, _ := strings.Cut(sc.Text(), "#")
		if line = strings.TrimSpace(line); line != "" {
			vs = append(vs, line)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("pins file %s: %w", path, err)
	}
	pins, err := ParsePins(vs)
	if err != nil {
		return nil, fmt.Errorf("pins file %s: %w", path, err)
	}
	return pins, nil
}

type certReloader struct {
	certFile, keyFile string
	onError           func(error)
	every             time.Duration
	mu                sync.Mutex
	cert              *tls.Certificate
	stamp             string
	checked           time.Time
}

func (r *certReloader) get() (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cert != nil && time.Since(r.checked) < r.every {
		return r.cert, nil
	}
	r.checked = time.Now()
	stamp := fileStamp(r.certFile) + "|" + fileStamp(r.keyFile)
	if r.cert != nil && stamp == r.stamp {
		return r.cert, nil
	}
	c, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		if r.cert != nil {
			// the new file is not fully written yet or the pair does not match:
			// keep the previous pair (the error is not repeated until the files
			// change again)
			r.stamp = stamp
			if r.onError != nil {
				r.onError(fmt.Errorf("bannin: new client certificate not applied: %w", err))
			}
			return r.cert, nil
		}
		return nil, fmt.Errorf("client certificate: %w", err)
	}
	r.cert, r.stamp = &c, stamp
	return r.cert, nil
}

func fileStamp(p string) string {
	st, err := os.Stat(p)
	if err != nil {
		return "-"
	}
	return fmt.Sprintf("%d:%d", st.Size(), st.ModTime().UnixNano())
}
