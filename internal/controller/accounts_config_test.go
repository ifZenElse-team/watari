package controller

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// hasCyrillic — the text contains Cyrillic letters (it was rendered from the
// Russian catalog).
func hasCyrillic(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Cyrillic, r) {
			return true
		}
	}
	return false
}

func TestAccountsConfig(t *testing.T) {
	base := "expected_instances: 3\ndiscovery: {static: [\"127.0.0.1:9090\"]}\n"
	c, err := ParseConfig([]byte(base))
	if err != nil || c.Accounts != nil {
		t.Fatalf("without an accounts block — an observer: %v %+v", err, c.Accounts)
	}
	ok := base + `accounts:
  cluster: cluster-a
  tls: {cert_file: /tls/tls.crt, key_file: /tls/tls.key, ca_file: /tls/ca.crt}
  servers:
    - {upstream: vpn-1, agent: "https://vpn-1.example.net:7443"}
`
	c, err = ParseConfig([]byte(ok))
	if err != nil {
		t.Fatal(err)
	}
	a := c.Accounts
	if a.InstancePrefix != "watari" || a.Interval.D() != 30*time.Second || a.RenewInterval.D() != time.Hour ||
		a.OrphanAfter.D() != 30*time.Minute || a.ActiveHandshake.D() != 3*time.Minute || a.PendingGrace.D() != 2*time.Minute {
		t.Fatalf("defaults: %+v", a)
	}
	bad := map[string]string{
		"no cluster":       strings.Replace(ok, "cluster: cluster-a", "cluster: \"\"", 1),
		"no tls":           strings.Replace(ok, "tls: {cert_file: /tls/tls.crt, key_file: /tls/tls.key, ca_file: /tls/ca.crt}", "tls: {}", 1),
		"http agent":       strings.Replace(ok, "https://vpn-1", "http://vpn-1", 1),
		"agent with path":  strings.Replace(ok, ":7443\"", ":7443/v1\"", 1),
		"no servers":       base + "accounts: {cluster: cluster-a, tls: {cert_file: a, key_file: b, ca_file: c}}\n",
		"rare renewal":     ok + "  renew_interval: 12h\n",
		"repeated server":  ok + "    - {upstream: vpn-1, agent: \"https://x.example:7443\"}\n",
		"unknown key":      ok + "  psk: yes\n",
		"unknown language": ok + "language: de\n",
	}
	for name, text := range bad {
		if _, err := ParseConfig([]byte(text)); err == nil {
			t.Errorf("%s: no error found", name)
		}
	}
	// replicas: alert.peers by default; when set — replicas.
	c, _ = ParseConfig([]byte(base + "alert: {peers: {dns: old-headless, port: 9090}}\n"))
	if r := c.replicas(); r.DNS != "old-headless" {
		t.Fatalf("replicas from alert.peers: %+v", r)
	}
	c, _ = ParseConfig([]byte(base + "alert: {peers: {dns: old-headless}}\nreplicas: {dns: new-headless, port: 9191}\n"))
	if r := c.replicas(); r.DNS != "new-headless" || r.Port != 9191 {
		t.Fatalf("replicas: %+v", r)
	}
}

// TestConfigLanguage — language and alert.language: en, ru, empty (not set)
// and spelling variants are accepted, anything else is an error that names
// the field; existing configurations without these fields load unchanged.
func TestConfigLanguage(t *testing.T) {
	base := "discovery: {static: [\"127.0.0.1:9090\"]}\n"
	for _, text := range []string{
		base,
		base + "language: en\n",
		base + "language: ru\nalert: {language: en}\n",
		base + "language: \"\"\nalert: {language: RU}\n",
	} {
		if _, err := ParseConfig([]byte(text)); err != nil {
			t.Errorf("%q: %v", text, err)
		}
	}
	for field, text := range map[string]string{
		"language":       base + "language: de\n",
		"alert.language": base + "alert: {language: klingon}\n",
	} {
		_, err := ParseConfig([]byte(text))
		if err == nil || !strings.HasPrefix(err.Error(), field+": ") || !strings.Contains(err.Error(), "en, ru") {
			t.Errorf("%s: %v", field, err)
		}
	}
}

// TestConfigErrorsLocalized — validation errors are rendered in the reader's
// language, every one on its own line; errors.As still finds every error.
func TestConfigErrorsLocalized(t *testing.T) {
	text := "discovery: {static: [\"127.0.0.1:9090\"]}\nlisten: \"\"\npoll: {interval: 1ms}\n"
	_, err := ParseConfig([]byte(text))
	if err == nil {
		t.Fatal("no error")
	}
	en, ru := i18n.Text(i18n.EN, err), i18n.Text(i18n.RU, err)
	if en != err.Error() || hasCyrillic(en) || !strings.Contains(en, "listen: required") {
		t.Fatalf("English: %q", en)
	}
	if !hasCyrillic(ru) || !strings.Contains(ru, i18n.T(i18n.RU, "ctlconfig.listen")) ||
		len(strings.Split(ru, "\n")) != len(strings.Split(en, "\n")) || len(strings.Split(en, "\n")) < 2 {
		t.Fatalf("Russian:\n%s\nEnglish:\n%s", ru, en)
	}
	var ie *i18n.Error
	if !errors.As(err, &ie) {
		t.Fatal("errors.As does not see the individual errors")
	}
	// A parse error (unknown key) is localizable too.
	_, err = ParseConfig([]byte("discovery: {static: [\"127.0.0.1:9090\"]}\nupstreams: [{name: vpn-1, color: red}]\n"))
	if err == nil || !strings.Contains(err.Error(), `unknown key "color"`) || !hasCyrillic(i18n.Text(i18n.RU, err)) {
		t.Fatalf("parse error: %v", err)
	}
}
