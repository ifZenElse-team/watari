package main

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"

	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
	"github.com/ifZenElse-team/watari/bannin/internal/state"
)

// `bannin keygen … -client-ca FILE` installs the CA of the controller
// certificates for tls.mode ca (the recommended setup: a client certificate
// from a CA, the agent's own key from bannin keygen) without hand work: the
// file is checked (PEM CA certificates and nothing else — a private key by
// mistake is refused), copied next to the agent pair as client-ca.crt with
// the owner and mode the service needs, and the config lines are printed.

// defaultTLSDir is where install.sh puts the agent pair.
const defaultTLSDir = "/etc/bannin/tls"

// clientCAName is the file name of the installed client CA.
const clientCAName = "client-ca.crt"

// commentedCA matches the commented client_ca_file line of the shipped
// example configs ("  # client_ca_file: /etc/bannin/tls/client-ca.crt").
var commentedCA = regexp.MustCompile(`(?m)^\s*#\s*client_ca_file:\s*(\S+)`)

// unusedClientCA is the client CA a pinned agent does not use although it
// is installed: client-ca.crt next to the agent pair (bannin keygen
// -client-ca), or the file the commented client_ca_file line of the config
// names, when it exists. "" — none, or the mode uses the CA.
func unusedClientCA(configPath string, cfg *config.Config) string {
	if cfg.TLS.UsesCA() {
		return ""
	}
	cands := []string{filepath.Join(filepath.Dir(cfg.TLS.CertFile), clientCAName)}
	if b, err := os.ReadFile(configPath); err == nil { // #nosec G304 -- the config given to the command
		if m := commentedCA.FindSubmatch(b); m != nil {
			cands = append(cands, string(m[1]))
		}
	}
	for _, p := range cands {
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() { // #nosec G703 -- paths from the config the administrator gave
			return p
		}
	}
	return ""
}

// readClientCA reads FILE and returns its certificates as PEM: every block
// must be a CA certificate.
func readClientCA(path string) ([]byte, int, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- the path is given by the administrator
	if err != nil {
		return nil, 0, err
	}
	var out bytes.Buffer
	n := 0
	for rest := b; ; {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			break
		}
		if blk.Type != "CERTIFICATE" {
			return nil, 0, i18n.Errorf("keygen.client_ca_not_cert", "path", path, "type", blk.Type)
		}
		c, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			return nil, 0, i18n.Errorf("keygen.client_ca_bad", "path", path, "error", err.Error())
		}
		if !c.IsCA {
			return nil, 0, i18n.Errorf("keygen.client_ca_not_ca", "path", path, "subject", c.Subject.String())
		}
		_ = pem.Encode(&out, &pem.Block{Type: "CERTIFICATE", Bytes: blk.Bytes})
		n++
	}
	if n == 0 {
		return nil, 0, i18n.Errorf("keygen.client_ca_empty", "path", path)
	}
	return out.Bytes(), n, nil
}

// installClientCA copies the client CA into dir/client-ca.crt (public:
// 0644, root:bannin when run as root on a server with the service account)
// and says which config lines use it. An existing different file is
// replaced only with -force.
func (c *cli) installClientCA(src, dir string, force bool) int {
	data, n, err := readClientCA(src)
	if err != nil {
		c.say(c.stderr, "keygen.failed", "error", c.errText(err))
		return 1
	}
	dst := filepath.Join(dir, clientCAName)
	old, err := os.ReadFile(dst) // #nosec G304 -- next to the agent pair
	switch {
	case err == nil && bytes.Equal(old, data):
		c.say(c.stderr, "keygen.client_ca_same", "path", dst)
		c.say(c.stderr, "keygen.client_ca_config", "path", dst)
		return 0
	case err == nil && !force:
		c.say(c.stderr, "keygen.client_ca_exists", "path", dst)
		return 1
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		c.say(c.stderr, "keygen.failed", "error", c.errText(err))
		return 1
	}
	if err := state.WriteFileAtomic(dst, data, 0o644); err != nil { // #nosec G306 -- a CA certificate is public
		c.say(c.stderr, "keygen.failed", "error", c.errText(err))
		return 1
	}
	if geteuid() == 0 {
		if _, gid, found := lookupService(); found {
			if err := chown(dst, 0, gid); err != nil {
				c.say(c.stderr, "keygen.failed", "error", c.errText(err))
				return 1
			}
		}
	}
	c.say(c.stderr, "keygen.client_ca_done", "path", dst, "n", n)
	absSrc, err1 := filepath.Abs(src)
	absDst, err2 := filepath.Abs(dst)
	if err1 != nil || err2 != nil || absSrc != absDst {
		c.say(c.stderr, "keygen.client_ca_source", "src", src, "path", dst)
	}
	c.say(c.stderr, "keygen.client_ca_config", "path", dst)
	return 0
}
