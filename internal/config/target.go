package config

import (
	"net/url"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Target is a parsed tunnel probe address. A probe is a real HTTP(S) GET
// request through the tunnel; the tunnel passes it if an HTTP response
// arrived (with an expected code, if codes are configured).
type Target struct {
	URL  string // the full address as in the configuration
	Host string // the name without the port (for TLS, also the SNI)
	Port string
}

// String returns the probe address as in the configuration.
func (t Target) String() string { return t.URL }

// Display returns the address without query parameters and fragment: the
// parameters may hold tokens (for example, of address detection services),
// and they must not reach /status or the log.
func (t Target) Display() string {
	u, err := url.Parse(t.URL)
	if err != nil {
		return t.Host
	}
	u.RawQuery, u.Fragment, u.RawFragment = "", "", ""
	return u.String()
}

// ParseTarget parses a probe address: https://host[:port]/path or http://….
func ParseTarget(s string) (Target, error) {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return Target{}, i18n.Errorf("config.target.form", "value", q(s))
	}
	if u.User != nil {
		return Target{}, i18n.Errorf("config.target.userinfo", "value", q(s))
	}
	port := u.Port()
	switch u.Scheme {
	case "https":
		if port == "" {
			port = "443"
		}
	case "http":
		if port == "" {
			port = "80"
		}
	default:
		return Target{}, i18n.Errorf("config.target.scheme", "value", q(s), "scheme", q(u.Scheme))
	}
	return Target{URL: s, Host: u.Hostname(), Port: port}, nil
}
