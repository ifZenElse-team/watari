// Package uiconfig is the ui block of the controller configuration: the
// read-only web UI (internal/webui). A separate package so that the
// controller knows the block (parsing, validation, reload) without depending
// on the UI itself.
package uiconfig

import (
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/crypto/bcrypt"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Duration is a duration as a Go string ("12h").
type Duration = config.Duration

// bcrypt cost limits: below MinCost — a warning (guessing is cheaper), above
// MaxCost — an error (one login attempt taking more than a second of a core
// is a gift to whoever wants to keep the controller busy with guessing).
const (
	MinCost     = 10
	MaxCost     = 14
	DefaultCost = 12
)

// Values of secure_cookies.
const (
	SecureCookiesAuto   = "auto"
	SecureCookiesAlways = "always"
	SecureCookiesNever  = "never"
)

// MinSessionSecret is the minimum length of the session signing key (bytes).
const MinSessionSecret = 32

// Config is the ui block. No block or enabled: false — the UI is disabled and
// the port is not opened.
type Config struct {
	Enabled bool `yaml:"enabled"`
	// Listen is the UI's own address (not the controller service port): it can
	// be closed by a NetworkPolicy and published behind a gateway
	// independently of /status, /check and /metrics.
	Listen string `yaml:"listen"`
	// Title is the cluster name in the page header and title.
	Title string `yaml:"title"`

	// The password — exactly one of three ways:
	//   password_file — a file from a secret: a bcrypt hash or the password
	//                   itself (first line); re-read on the fly;
	//   password_hash — a bcrypt hash right in the configuration (`watari controller ui-password`);
	//   password      — a plain password in the configuration: works, but not
	//                   recommended (visible to anyone who reads the ConfigMap).
	PasswordFile string `yaml:"password_file"`
	PasswordHash string `yaml:"password_hash"`
	Password     string `yaml:"password"`

	// SessionSecretFile / SessionSecret is the session signing key shared by
	// the controller replicas (at least 32 bytes). Required with
	// password_hash: otherwise the key would be derived from the hash, which
	// is visible in the ConfigMap.
	SessionSecretFile string `yaml:"session_secret_file"`
	SessionSecret     string `yaml:"session_secret"`

	// SessionTTL is the absolute session lifetime from login.
	SessionTTL Duration `yaml:"session_ttl"`
	// IdleTimeout: a session with no open page and no requests for longer
	// than this expires (an open page extends it by itself).
	IdleTimeout Duration `yaml:"idle_timeout"`
	// TrustedProxies are addresses or networks (CIDR) of proxies whose
	// X-Forwarded-For and X-Forwarded-Proto are trusted (the client address
	// for the attempt limits, HTTPS for the Secure cookie flag). Empty — trust
	// no headers.
	TrustedProxies []string `yaml:"trusted_proxies"`
	// SecureCookies is when the UI cookies get the Secure attribute: auto
	// (the default, also "") — when the request is HTTPS as far as the UI can
	// tell (X-Forwarded-Proto of a trusted proxy); always — on every request
	// (behind a TLS gateway whose address is not known in advance; a login
	// over plain HTTP then works only where the browser treats the address
	// as secure, such as localhost in Chrome and Firefox); never.
	SecureCookies string `yaml:"secure_cookies"`
	// MaxConnections is the number of simultaneous WebSocket connections per replica.
	MaxConnections int `yaml:"max_connections"`
}

// ApplyDefaults sets the defaults of unset fields.
func (c *Config) ApplyDefaults() {
	if c.Listen == "" {
		c.Listen = ":8080"
	}
	if c.SessionTTL == 0 {
		c.SessionTTL = Duration(12 * time.Hour)
	}
	if c.IdleTimeout == 0 {
		c.IdleTimeout = Duration(30 * time.Minute)
	}
	if c.MaxConnections == 0 {
		c.MaxConnections = 16
	}
}

// sources lists the ways the password is set.
func (c *Config) sources() []string {
	var s []string
	if c.PasswordFile != "" {
		s = append(s, "password_file")
	}
	if c.PasswordHash != "" {
		s = append(s, "password_hash")
	}
	if c.Password != "" {
		s = append(s, "password")
	}
	return s
}

// PasswordSource tells where the password comes from: password_file | password_hash | password | "".
func (c *Config) PasswordSource() string {
	if s := c.sources(); len(s) == 1 {
		return s[0]
	}
	return ""
}

// Validate returns all errors of the block at once (localizable: render with
// i18n.Text). serviceListen is the address of the controller service port:
// the UI cannot be on it. Files are not read here (CI does not have them).
func (c *Config) Validate(serviceListen string) []error {
	var errs []error
	add := func(e *i18n.Error) { errs = append(errs, e) }

	if port, err := listenPort(c.Listen); err != nil {
		add(i18n.Errorf("ui.cfg.listen_bad", "value", strconv.Quote(c.Listen)))
	} else if sp, err := listenPort(serviceListen); err == nil && port != 0 && sp == port {
		add(i18n.Errorf("ui.cfg.listen_service", "value", strconv.Quote(c.Listen), "service", serviceListen))
	}
	if len([]rune(c.Title)) > 64 || strings.IndexFunc(c.Title, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		add(i18n.Errorf("ui.cfg.title"))
	}
	src := c.sources()
	switch {
	case len(src) > 1:
		add(i18n.Errorf("ui.cfg.password_many", "sources", strings.Join(src, ", ")))
	case len(src) == 0 && c.Enabled:
		add(i18n.Errorf("ui.cfg.password_none"))
	}
	if c.PasswordHash != "" {
		if err := CheckHash(c.PasswordHash); err != nil {
			add(i18n.Wrap(err, "ui.cfg.password_hash"))
		}
		if c.SessionSecretFile == "" && c.SessionSecret == "" {
			add(i18n.Errorf("ui.cfg.hash_needs_secret"))
		}
	}
	if c.Password != "" && strings.TrimSpace(c.Password) == "" {
		add(i18n.Errorf("ui.cfg.password_spaces"))
	}
	if c.SessionSecretFile != "" && c.SessionSecret != "" {
		add(i18n.Errorf("ui.cfg.secret_both"))
	}
	if c.SessionSecret != "" && len(c.SessionSecret) < MinSessionSecret {
		add(i18n.Errorf("ui.cfg.secret_short", "n", MinSessionSecret))
	}
	if c.SessionTTL.D() < 5*time.Minute || c.SessionTTL.D() > 7*24*time.Hour {
		add(i18n.Errorf("ui.cfg.session_ttl"))
	}
	if c.IdleTimeout.D() < time.Minute || c.IdleTimeout > c.SessionTTL {
		add(i18n.Errorf("ui.cfg.idle_timeout"))
	}
	for _, p := range c.TrustedProxies {
		if _, err := ParsePrefix(p); err != nil {
			add(i18n.Errorf("ui.cfg.trusted_proxy", "value", strconv.Quote(p)))
		}
	}
	switch c.SecureCookies {
	case "", SecureCookiesAuto, SecureCookiesAlways, SecureCookiesNever:
	default:
		add(i18n.Errorf("ui.cfg.secure_cookies", "value", strconv.Quote(c.SecureCookies)))
	}
	if c.MaxConnections < 1 || c.MaxConnections > 256 {
		add(i18n.Errorf("ui.cfg.max_connections"))
	}
	return errs
}

// WarningMessages are things that work but should not be done this way (the
// log at start and on reload, `watari controller -check`), as localizable
// messages.
func (c *Config) WarningMessages() []i18n.Message {
	var w []i18n.Message
	if c.Password != "" {
		w = append(w, i18n.M("ui.cfg.warn.password"))
	}
	if c.PasswordHash != "" {
		if cost, err := bcrypt.Cost([]byte(c.PasswordHash)); err == nil && cost < MinCost {
			w = append(w, i18n.M("ui.cfg.warn.cost", "cost", cost, "min", MinCost))
		}
	}
	if c.SessionSecret != "" {
		w = append(w, i18n.M("ui.cfg.warn.secret_inline"))
	}
	if c.Enabled && c.SessionSecretFile == "" && c.SessionSecret == "" {
		w = append(w, i18n.M("ui.cfg.warn.no_secret"))
	}
	if c.Enabled {
		if h, _, err := net.SplitHostPort(c.Listen); err == nil && h != "" {
			if a, err := netip.ParseAddr(h); err == nil && a.IsLoopback() {
				w = append(w, i18n.M("ui.cfg.warn.loopback"))
			}
		}
	}
	return w
}

// Warnings are WarningMessages rendered in English (logs).
func (c *Config) Warnings() []string {
	ms := c.WarningMessages()
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.String()
	}
	return out
}

// CheckHash checks that a bcrypt hash has an acceptable form and cost.
func CheckHash(h string) error {
	cost, err := bcrypt.Cost([]byte(h))
	if err != nil {
		return i18n.Errorf("ui.cfg.not_hash", "error", err)
	}
	if cost > MaxCost {
		return i18n.Errorf("ui.cfg.cost_high", "cost", cost, "max", MaxCost)
	}
	return nil
}

// IsHash reports whether the string looks like a bcrypt hash (the contents of
// password_file: a hash or the password).
func IsHash(s string) bool {
	if !strings.HasPrefix(s, "$2a$") && !strings.HasPrefix(s, "$2b$") && !strings.HasPrefix(s, "$2y$") {
		return false
	}
	_, err := bcrypt.Cost([]byte(s))
	return err == nil
}

// ParsePrefix parses an address or a CIDR network.
func ParsePrefix(s string) (netip.Prefix, error) {
	if p, err := netip.ParsePrefix(s); err == nil {
		return p.Masked(), nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	a = a.Unmap()
	return netip.PrefixFrom(a, a.BitLen()), nil
}

func listenPort(s string) (int, error) {
	_, port, err := net.SplitHostPort(s)
	if err != nil {
		return 0, err
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 0 || p > 65535 {
		return 0, fmt.Errorf("port %q", port)
	}
	return p, nil
}
