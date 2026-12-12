package main

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"

	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
)

// How a controller verifies this agent depends on the agent's own
// certificate, not on tls.mode (which says how the agent verifies its
// clients): a self-signed certificate (`bannin keygen`) can only be pinned by
// its fingerprint (servers[].agent.pins of the Egress object); a certificate
// issued by a CA is verified through that CA (spec.peers.caSecretRef), and a
// pin would break at its next reissue.

// selfSigned reports whether c is self-signed: the issuer is the subject
// and the signature verifies with its own key (CheckSignatureFrom does not
// fit: a leaf certificate has no right to sign).
func selfSigned(c *x509.Certificate) bool {
	return bytes.Equal(c.RawIssuer, c.RawSubject) && c.CheckSignature(c.SignatureAlgorithm, c.RawTBSCertificate, c.Signature) == nil
}

// readCert reads the first certificate of a PEM file.
func readCert(path string) (*x509.Certificate, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- the path is set by the operator
	if err != nil {
		return nil, err
	}
	for {
		var blk *pem.Block
		blk, b = pem.Decode(b)
		if blk == nil {
			return nil, i18n.Errorf("certkind.no_pem", "path", path)
		}
		if blk.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		return c, nil
	}
}
