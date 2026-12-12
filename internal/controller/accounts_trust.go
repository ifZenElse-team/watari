package controller

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/ifZenElse-team/watari/bannin/client"

	"github.com/ifZenElse-team/watari/internal/filestamp"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Verification of bannin agents: a CA and/or pinned keys.
//
// Each server has its own: fingerprints of the agent's key from
// servers[].pins and from the server's entry in tls.server_pins_file, and the
// CA is the shared tls.ca_file. With fingerprints the agent is accepted by
// fingerprint; with a CA as well — by either of the two. The verification is
// done by the peers client (client.NewTLSConfig); here we assemble its
// settings, read the fingerprint file and record how the agent was actually
// verified (by the CA or by the key) and which key it presented — for
// /status.

// Agent verification modes (upstreams[].agent.trust_mode).
const (
	TrustCA    = "ca"     // CA only
	TrustPin   = "pin"    // fingerprints only
	TrustCAPin = "ca+pin" // either of the two (transition)
	TrustNone  = "none"   // nothing to verify with — no connection
)

// What the agent was verified by in the last handshake (upstreams[].agent.verified_by).
const (
	VerifiedCA  = "ca"
	VerifiedPin = "pin"
)

// parsePinList — fingerprints from the configuration (a duplicate is an
// error, as in peers).
func parsePinList(vs []string) ([]client.Pin, error) {
	return client.ParsePins(vs)
}

// parsePinsFile — the fingerprint file: a YAML map "upstream → fingerprint or
// list of fingerprints". An unknown format, an invalid upstream name or
// fingerprint is an error (the file is not applied at all).
//
//	vpn-1: [sha256:…]
//	vpn-2:
//	  - sha256:…   # the previous key, until the rotation is complete
//	  - sha256:…
func parsePinsFile(data []byte) (map[string][]client.Pin, error) {
	var raw map[string]yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&raw); err != nil {
		if errors.Is(err, io.EOF) {
			return map[string][]client.Pin{}, nil // an empty file — no fingerprints
		}
		return nil, i18n.Errorf("accounts.pins_file.parse", "error", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, i18n.Errorf("accounts.pins_file.multiple_documents")
	}
	out := make(map[string][]client.Pin, len(raw))
	var errs []error
	for _, up := range sortedKeysOf(raw) {
		n := raw[up]
		if !nameRe.MatchString(up) {
			errs = append(errs, i18n.Errorf("accounts.pins_file.bad_upstream", "upstream", strconv.Quote(up)))
			continue
		}
		var vs []string
		switch n.Kind {
		case yaml.ScalarNode:
			if n.Tag != "!!null" {
				vs = []string{n.Value}
			}
		case yaml.SequenceNode:
			if err := n.Decode(&vs); err != nil {
				errs = append(errs, i18n.Errorf("accounts.pins_file.want_list", "upstream", up))
				continue
			}
		default:
			errs = append(errs, i18n.Errorf("accounts.pins_file.want_pin", "upstream", up))
			continue
		}
		pins, err := parsePinList(vs)
		if err != nil {
			errs = append(errs, i18n.Wrap(err, "accounts.pins_file.upstream", "upstream", up))
			continue
		}
		out[up] = pins
	}
	if len(errs) > 0 {
		return nil, joinErrors(errs)
	}
	return out, nil
}

// pinsFileState — the state of the fingerprint file at a controller replica.
type pinsFileState struct {
	path     string
	stamp    string
	byUp     map[string][]client.Pin // effective (last successful) content
	loaded   bool                    // read successfully at least once
	loadedAt time.Time               // when the effective content was read
	err      error                   // error of the last read (nil — succeeded)
	errAt    time.Time
}

// reload re-reads the file if it changed (or the path changed). An invalid
// new file is not applied: the previous fingerprints stay in effect (as in
// peers). Returns true if the effective content changed.
func (p *pinsFileState) reload(path string, now time.Time) (changed bool, logErr error) {
	if path != p.path {
		*p = pinsFileState{path: path}
		changed = true
	}
	if path == "" {
		return changed, nil
	}
	stamp := filestamp.Of(path)
	if p.stamp == stamp && (p.loaded || p.err != nil) {
		return changed, nil
	}
	p.stamp = stamp
	data, err := os.ReadFile(path) // #nosec G304 -- the path is set by the operator
	var byUp map[string][]client.Pin
	if err == nil {
		byUp, err = parsePinsFile(data)
	}
	if err != nil {
		e := i18n.Wrap(err, "accounts.pins_file.error", "path", path)
		p.err, p.errAt = e, now
		return changed, e
	}
	if !p.loaded || !pinsMapEqual(p.byUp, byUp) {
		changed = true
	}
	p.byUp, p.loaded, p.loadedAt, p.err, p.errAt = byUp, true, now, nil, time.Time{}
	return changed, nil
}

// flatText — err in language l on one line ("" for nil).
func flatText(l i18n.Lang, err error) string {
	if err == nil {
		return ""
	}
	return strings.ReplaceAll(i18n.Text(l, err), "\n", "; ")
}

func pinsMapEqual(a, b map[string][]client.Pin) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if !slices.Equal(v, b[k]) {
			return false
		}
	}
	return true
}

// trustSpec — what the agent of one server is verified with.
type trustSpec struct {
	ca   bool
	pins []client.Pin // from the configuration and the file, without duplicates
}

func (t trustSpec) mode() string {
	switch {
	case t.ca && len(t.pins) > 0:
		return TrustCAPin
	case t.ca:
		return TrustCA
	case len(t.pins) > 0:
		return TrustPin
	}
	return TrustNone
}

func (t trustSpec) strings() []string {
	out := make([]string, 0, len(t.pins))
	for _, p := range t.pins {
		out = append(out, p.String())
	}
	return out
}

// serverTrust — the server's fingerprints: servers[].pins and the entry in the fingerprint file.
func serverTrust(acc *Accounts, srv AgentServer, file map[string][]client.Pin) trustSpec {
	t := trustSpec{ca: acc.TLS.CAFile != ""}
	inline, _ := parsePinList(srv.Pins) // validated when the configuration was read
	for _, p := range append(inline, file[srv.Upstream]...) {
		if !slices.Contains(t.pins, p) {
			t.pins = append(t.pins, p)
		}
	}
	return t
}

// agentTrust — how the agent was actually verified, according to the
// client's handshakes (a VerifyConnection wrapper). It outlives the client
// (which is recreated when the settings change), so the handshake counter is
// continuous.
type agentTrust struct {
	mu         sync.Mutex
	handshakes uint64    // successful verifications of the agent (new connections) since start
	keyPin     string    // fingerprint of the key the agent presented in the last successful handshake
	verifiedBy string    // ca | pin
	okAt       time.Time // last successful handshake
	failPin    string    // the agent's key in the last rejected handshake
	failAt     time.Time
	failedLast bool // the last handshake was rejected
}

type agentTrustView struct {
	handshakes         uint64
	keyPin, verifiedBy string
	okAt               time.Time
	failPin            string
	failAt             time.Time
	failedLast         bool
}

func (a *agentTrust) view() agentTrustView {
	a.mu.Lock()
	defer a.mu.Unlock()
	return agentTrustView{handshakes: a.handshakes, keyPin: a.keyPin, verifiedBy: a.verifiedBy, okAt: a.okAt,
		failPin: a.failPin, failAt: a.failAt, failedLast: a.failedLast}
}

// wrap — a VerifyConnection that calls the peers client's verification and
// records which key the agent presented and what it was accepted by.
func (a *agentTrust) wrap(tc *tls.Config, pins []client.Pin, now func() time.Time) {
	inner := tc.VerifyConnection
	tc.VerifyConnection = func(cs tls.ConnectionState) error {
		err := inner(cs)
		if len(cs.PeerCertificates) == 0 {
			return err
		}
		pin := client.PinOf(cs.PeerCertificates[0])
		a.mu.Lock()
		defer a.mu.Unlock()
		if err != nil {
			a.failPin, a.failAt, a.failedLast = pin.String(), now(), true
			return err
		}
		a.handshakes++
		a.failedLast = false
		a.keyPin, a.okAt = pin.String(), now()
		a.verifiedBy = VerifiedCA
		if len(pins) > 0 && client.MatchPin(pin, pins) {
			a.verifiedBy = VerifiedPin
		}
		return nil
	}
}

// buildAgentTLS — TLS settings of the agent client: the own key pair, the CA
// (if set) and this server's fingerprints; handshakes are recorded in tr.
func buildAgentTLS(acc *Accounts, srv AgentServer, spec trustSpec, tr *agentTrust, now func() time.Time,
	onErr func(error)) (*tls.Config, error) {
	if spec.mode() == TrustNone {
		return nil, i18n.Errorf("accounts.trust.none", "upstream", srv.Upstream, "entry", strconv.Quote(srv.Upstream))
	}
	tc, err := client.NewTLSConfig(client.TLSOptions{
		CertFile: acc.TLS.CertFile, KeyFile: acc.TLS.KeyFile, CAFile: acc.TLS.CAFile,
		ServerName: srv.ServerName, ServerPins: spec.strings(), OnError: onErr,
	})
	if err != nil {
		return nil, err
	}
	tr.wrap(tc, spec.pins, now)
	return tc, nil
}

// clientCertInfo — information about the controller's own key pair for the
// report and -check: the key fingerprint (agents in pinned/mixed mode pin it)
// and the certificate's expiry. The private key is not read.
type clientCertInfo struct {
	stamp    string
	pin      string
	notAfter *time.Time
	selfSign bool
	uri, cn  string // the first URI SAN and the Common Name (identityOf)
	err      error
}

func readClientCert(path string) clientCertInfo {
	ci := clientCertInfo{stamp: filestamp.Of(path)}
	data, err := os.ReadFile(path) // #nosec G304 -- the path is set by the operator
	if err != nil {
		ci.err = err
		return ci
	}
	b, _ := pem.Decode(data)
	if b == nil || b.Type != "CERTIFICATE" {
		ci.err = i18n.Errorf("accounts.cert.no_pem", "path", path)
		return ci
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		ci.err = fmt.Errorf("%s: %w", path, err)
		return ci
	}
	ci.pin = client.PinOf(c).String()
	na := c.NotAfter.UTC()
	ci.notAfter = &na
	// Self-signed: the issuer is itself and the signature verifies with its own
	// key (CheckSignatureFrom does not fit: a leaf certificate has no right to
	// sign).
	ci.selfSign = bytes.Equal(c.RawIssuer, c.RawSubject) && c.CheckSignature(c.SignatureAlgorithm, c.RawTBSCertificate, c.Signature) == nil
	if len(c.URIs) > 0 {
		ci.uri = c.URIs[0].String()
	}
	ci.cn = c.Subject.CommonName
	return ci
}

// AccountsCheckLinesIn — the lines of `watari controller -check` about the
// accounts block in language l: what each agent is verified with, the
// fingerprint of the own key pair, and warnings (servers without a
// fingerprint and without a CA). The files (own key pair, fingerprint file)
// are read if they are present here; if not (CI), it is not an error but a
// note.
func AccountsCheckLinesIn(cfg *Config, l i18n.Lang) (lines, warnings []string) {
	acc := cfg.Accounts
	if acc == nil {
		return []string{i18n.T(l, "accounts.check.disabled")}, nil
	}
	lines = append(lines, i18n.T(l, "accounts.check.enabled", "cluster", acc.Cluster, "agents", len(acc.Servers)))
	ci := readClientCert(acc.TLS.CertFile)
	switch {
	case ci.pin != "":
		kind := i18n.M("accounts.check.cert_ca")
		if ci.selfSign {
			kind = i18n.M("accounts.check.cert_self_signed")
		}
		lines = append(lines, i18n.T(l, "accounts.check.own_pair", "file", acc.TLS.CertFile, "kind", kind,
			"not_after", ci.notAfter.Format("2006-01-02 15:04 UTC"), "pin", ci.pin))
		lines = append(lines, i18n.T(l, "accounts.check.identity", "how", identityText(identityOf(ci)),
			"command", RegisterCommandFor(identityOf(ci), acc.Cluster, 0)))
	case filestamp.Of(acc.TLS.CertFile) == filestamp.Missing:
		lines = append(lines, i18n.T(l, "accounts.check.own_pair_absent", "file", acc.TLS.CertFile))
	default:
		warnings = append(warnings, i18n.T(l, "accounts.check.own_pair_error", "error", flatText(l, ci.err)))
	}
	var file map[string][]client.Pin
	fileKnown := true
	if p := acc.TLS.ServerPinsFile; p != "" {
		var st pinsFileState
		_, err := st.reload(p, time.Time{})
		switch {
		case err == nil:
			file = st.byUp
			lines = append(lines, i18n.T(l, "accounts.check.pins_file", "file", p, "upstreams", len(file)))
			for _, up := range sortedKeysOf(file) {
				if !slices.ContainsFunc(acc.Servers, func(s AgentServer) bool { return s.Upstream == up }) {
					warnings = append(warnings, i18n.T(l, "accounts.check.pins_file_unused", "upstream", up))
				}
			}
		case errors.Is(err, os.ErrNotExist):
			fileKnown = false
			lines = append(lines, i18n.T(l, "accounts.check.pins_file_absent", "file", p))
		default:
			warnings = append(warnings, i18n.T(l, "accounts.check.pins_file_error", "error", flatText(l, err)))
			fileKnown = false
		}
	}
	for _, srv := range acc.Servers {
		spec := serverTrust(acc, srv, file)
		var how i18n.Message
		switch spec.mode() {
		case TrustCAPin:
			how = i18n.M("accounts.check.how_ca_pin", "pins", len(spec.pins))
		case TrustPin:
			how = i18n.M("accounts.check.how_pin", "pins", len(spec.pins))
		case TrustCA:
			how = i18n.M("accounts.check.how_ca", "file", acc.TLS.CAFile)
		case TrustNone:
			how = i18n.M("accounts.check.how_none")
			if !fileKnown {
				how = i18n.M("accounts.check.how_file_only")
			}
		}
		lines = append(lines, i18n.T(l, "accounts.check.server", "upstream", srv.Upstream, "agent", srv.Agent, "how", how))
		if spec.mode() == TrustNone {
			if fileKnown {
				warnings = append(warnings, i18n.T(l, "accounts.check.no_trust", "upstream", srv.Upstream))
			} else {
				warnings = append(warnings, i18n.T(l, "accounts.check.no_trust_file", "upstream", srv.Upstream,
					"file", acc.TLS.ServerPinsFile))
			}
		}
	}
	return lines, warnings
}
