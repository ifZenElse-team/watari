package main

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/host"
	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
)

// `bannin egress` prints the entry of spec.servers[] of a watari Egress
// object for this server: the AmneziaWG address (server.endpoint with the
// detected listen port), the server public key from the live server, the
// agent URL (the host of server.endpoint, the port of listen.api) and the
// agent fingerprint. It reads the config and the server and changes nothing,
// so it works in read_only, without clients, as root or as the service user.
// The name is not "server": one letter away from "serve", which starts the
// service.

// egressAgent is spec.servers[].agent of the Egress object.
type egressAgent struct {
	URL  string   `json:"url"`
	Pins []string `json:"pins,omitempty"`
}

// egressServer is one entry of spec.servers[] of the Egress object (the
// JSON field names are those of the object).
type egressServer struct {
	Name            string      `json:"name"`
	Endpoint        string      `json:"endpoint"`
	ServerPublicKey string      `json:"serverPublicKey"`
	Agent           egressAgent `json:"agent"`
}

func (c *cli) egress(args []string) int {
	fs := c.flags("egress")
	path := c.configFlag(fs)
	asJSON := fs.Bool("json", false, i18n.T(c.lang, "flag.json"))
	if fs.Parse(args) != nil {
		return 2
	}
	if fs.NArg() != 0 {
		c.say(c.stderr, "egress.usage")
		return 2
	}
	e, err := setup(*path, true, io.Discard)
	if err != nil {
		fmt.Fprintln(c.stderr, c.errText(err))
		if p := unreadablePath(err); p != "" {
			c.say(c.stderr, "check.config_unreadable", "path", p, "user", serviceAccount)
		}
		return 1
	}
	if e.cfg.Server.Endpoint == "" {
		c.say(c.stderr, "egress.no_endpoint", "path", *path)
		return 1
	}
	pin, err := client.FingerprintFile(e.cfg.TLS.CertFile)
	var cert *x509.Certificate
	if err == nil {
		cert, err = readCert(e.cfg.TLS.CertFile)
	}
	if err != nil {
		c.say(c.stderr, "egress.no_cert", "path", e.cfg.TLS.CertFile, "error", c.errText(err))
		return 1
	}
	url, err := agentURL(e.cfg)
	if err != nil {
		fmt.Fprintln(c.stderr, c.errText(err))
		return 1
	}

	// JSON is for automation: machine-stable English in the problems.
	lang := c.lang
	if *asJSON {
		lang = i18n.Default
	}
	ctx, cancel := context.WithTimeout(i18n.WithLang(context.Background(), lang), time.Minute)
	defer cancel()
	// The container first, with an error that says what to do: the agent's
	// own read only says "server unavailable".
	tg, err := e.res.Resolve(ctx)
	if err == nil {
		err = tg.Host.Check(ctx)
	}
	if err != nil {
		switch {
		case errors.Is(err, host.ErrUnavailable) && tg == nil && e.cfg.Amnezia.Container == "":
			c.say(c.stderr, "egress.no_container", "pattern", e.cfg.Amnezia.ContainerPattern, "error", c.errText(err))
		case errors.Is(err, host.ErrUnavailable):
			name := e.cfg.Amnezia.Container
			if tg != nil {
				if d, ok := tg.Host.(*host.Docker); ok {
					name = d.Container
				}
			}
			c.say(c.stderr, "egress.container_down", "container", name, "error", c.errText(err))
		default:
			c.say(c.stderr, "egress.server_failed", "error", c.errText(err))
		}
		return 1
	}
	info, err := e.ag.Server(ctx)
	if err != nil {
		cause := c.errText(err)
		if u := errors.Unwrap(err); u != nil {
			cause += ": " + u.Error()
		}
		c.say(c.stderr, "egress.server_failed", "error", cause)
		return 1
	}
	for _, p := range info.Problems {
		c.say(c.stderr, "egress.problem", "problem", p)
	}
	out := egressServer{
		Name:            egressName(e.cfg.Server.Name),
		Endpoint:        info.Endpoint,
		ServerPublicKey: info.PublicKey,
		Agent:           egressAgent{URL: url},
	}
	// The certificate decides (see certkind.go): a self-signed one is pinned
	// whatever tls.mode is (the recommended setup: a client certificate
	// from a CA, tls.mode ca, the agent's own key from bannin keygen); one
	// issued by a CA is trusted through the CA (spec.peers.caSecretRef) — a
	// pin would break with its next reissue — except in pinned mode, where
	// it is pinned as before.
	own := selfSigned(cert)
	if own || e.cfg.TLS.Mode == config.ModePinned {
		out.Agent.Pins = []string{pin.String()}
	}
	if *asJSON {
		enc := json.NewEncoder(c.stdout)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		_ = enc.Encode(out)
		return 0
	}
	fmt.Fprint(c.stdout, out.yaml())
	switch {
	case !own && out.Agent.Pins == nil:
		c.say(c.stderr, "egress.ca_issued", "issuer", cert.Issuer.String())
	case !own:
		c.say(c.stderr, "egress.ca_issued_pinned", "issuer", cert.Issuer.String())
	}
	return 0
}

// yaml renders the entry as an item of spec.servers, indented to sit under
// `servers:` of the example objects (four spaces before the dash). Every
// value is a quoted JSON string, which is also a YAML string.
func (s egressServer) yaml() string {
	q := func(v string) string { b, _ := json.Marshal(v); return string(b) }
	var b strings.Builder
	fmt.Fprintf(&b, "    - name: %s\n", s.Name)
	fmt.Fprintf(&b, "      endpoint: %s\n", q(s.Endpoint))
	fmt.Fprintf(&b, "      serverPublicKey: %s\n", q(s.ServerPublicKey))
	b.WriteString("      agent:\n")
	fmt.Fprintf(&b, "        url: %s\n", q(s.Agent.URL))
	if len(s.Agent.Pins) > 0 {
		pins := make([]string, len(s.Agent.Pins))
		for i, p := range s.Agent.Pins {
			pins[i] = q(p)
		}
		fmt.Fprintf(&b, "        pins: [%s]\n", strings.Join(pins, ", "))
	}
	return b.String()
}

// agentURL is the address the controller reaches the agent at: the host of
// server.endpoint and the port of listen.api.
func agentURL(cfg *config.Config) (string, error) {
	h := cfg.Server.Endpoint
	if hh, _, err := net.SplitHostPort(h); err == nil {
		h = hh
	}
	_, port, err := net.SplitHostPort(cfg.Listen.API)
	if err != nil {
		return "", i18n.Errorf("egress.bad_listen", "value", cfg.Listen.API)
	}
	if _, err := strconv.Atoi(port); err != nil {
		return "", i18n.Errorf("egress.bad_listen", "value", cfg.Listen.API)
	}
	return "https://" + net.JoinHostPort(strings.Trim(h, "[]"), port), nil
}

// egressName turns server.name ([a-zA-Z0-9._-], up to 63) into a name the
// Egress object accepts for spec.servers[].name: lowercase letters, digits
// and inner dashes, up to 32.
func egressName(n string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(n) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := b.String()
	if len(out) > 32 {
		out = out[:32]
	}
	out = strings.Trim(out, "-")
	if out == "" {
		return "vpn"
	}
	return out
}
