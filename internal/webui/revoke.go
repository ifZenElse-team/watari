package webui

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/ifZenElse-team/watari/internal/webui/uiconfig"
)

// Sharing logouts between the controller replicas.
//
// A session is a signed cookie that every replica accepts, and a logout is
// remembered in the memory of the replica that served it. Without more, a
// copied cookie would stay valid on the other replica until session_ttl. So
// the replica that served the logout tells the others: POST /internal/revoke
// on the UI port of every address behind the replicas' headless Service
// (replicas.dns), with the session id, the time until which to remember it,
// and an HMAC over both made with the session signing key — the key the
// replicas already share. Whoever does not hold the key cannot revoke
// anything, so the endpoint needs no session and may be reachable through
// the gateway; a replayed message only repeats a logout that has happened.
//
// What this does not cover: a replica that was unreachable for all the
// attempts, and a replica started after the logout (revocations live in
// memory). A copied cookie works there until session_ttl; changing the
// password or the session key ends every session at once.

const (
	revokePath = "/internal/revoke"
	// revoke payload: id(16) | until(8, unix)
	revokeLen = 16 + 8
	// maxRevokeBody bounds the request body of the endpoint.
	maxRevokeBody = 256
)

// revokeAttempts are the pauses before each delivery attempt to a replica.
var revokeAttempts = []time.Duration{0, time.Second, 5 * time.Second}

func encodeRevocation(key []byte, id [16]byte, until time.Time) string {
	p := make([]byte, revokeLen)
	copy(p[:16], id[:])
	binary.BigEndian.PutUint64(p[16:], uint64(until.Unix())) //nolint:gosec // times after 1970
	return base64.RawURLEncoding.EncodeToString(p) + "." + base64.RawURLEncoding.EncodeToString(sign(key, "revoke", p))
}

func decodeRevocation(key []byte, msg string) (id [16]byte, until time.Time, ok bool) {
	a, b, cut := strings.Cut(msg, ".")
	if !cut || len(key) == 0 {
		return id, until, false
	}
	p, err1 := base64.RawURLEncoding.DecodeString(a)
	mac, err2 := base64.RawURLEncoding.DecodeString(b)
	if err1 != nil || err2 != nil || len(p) != revokeLen || !hmac.Equal(mac, sign(key, "revoke", p)) {
		return id, until, false
	}
	copy(id[:], p[:16])
	return id, time.Unix(int64(binary.BigEndian.Uint64(p[16:])), 0), true //nolint:gosec // signed by a replica
}

// handleRevoke accepts a logout from another replica. The signature is the
// authentication; nothing is said about why a message was refused.
func (s *Server) handleRevoke(w http.ResponseWriter, r *http.Request) {
	ui := s.ui(r)
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRevokeBody+1))
	c, _ := s.creds.get(ui, s.now())
	if err != nil || len(body) > maxRevokeBody || !c.usable() {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	id, until, ok := decodeRevocation(c.key, strings.TrimSpace(string(body)))
	now := s.now()
	if !ok || until.After(now.Add(ui.SessionTTL.D()+clockSkew)) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if until.After(now) && !s.revoked.has(id) {
		s.revoked.add(id, until, now)
		s.closeConns(&id, "session")
		s.log.Info("web UI: logout received from another replica", "session", base64.RawURLEncoding.EncodeToString(id[:])[:8])
	}
	w.WriteHeader(http.StatusNoContent)
}

// replicaURLs returns the UI base URLs of the controller replicas (this one
// included: it cannot tell its own address apart, and a logout delivered to
// itself changes nothing). Empty: a single replica.
func (s *Server) replicaURLs(ctx context.Context, ui *uiconfig.Config) ([]string, error) {
	if s.opt.Replicas != nil {
		return s.opt.Replicas(ctx)
	}
	cfg := s.src.CurrentConfig()
	if cfg == nil {
		return nil, nil
	}
	name := cfg.ReplicasDNS()
	_, port, err := net.SplitHostPort(ui.Listen)
	if name == "" || err != nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupHost(ctx, name)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		out = append(out, "http://"+net.JoinHostPort(a, port))
	}
	return out, nil
}

// announceRevocation delivers a logout to the other replicas in the
// background, with a few attempts per replica.
func (s *Server) announceRevocation(ui *uiconfig.Config, key []byte, id [16]byte, until time.Time) {
	msg := encodeRevocation(key, id, until)
	short := base64.RawURLEncoding.EncodeToString(id[:])[:8]
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		urls, err := s.replicaURLs(s.bgCtx, ui)
		if err != nil {
			s.log.Warn("web UI: logout not shared with the other replicas: they could not be found; the session stays valid there until it expires",
				"session", short, "error", err)
			return
		}
		for _, u := range urls {
			s.bg.Add(1)
			go func() {
				defer s.bg.Done()
				var last error
				for _, pause := range revokeAttempts {
					select {
					case <-s.bgCtx.Done():
						return
					case <-time.After(pause):
					}
					if last = s.postRevocation(u, msg); last == nil {
						return
					}
				}
				s.log.Warn("web UI: logout not delivered to a replica; the session stays valid there until it expires",
					"session", short, "replica", u, "error", last)
			}()
		}
	}()
}

type revokeStatusError int

func (e revokeStatusError) Error() string { return "HTTP " + http.StatusText(int(e)) }

func (s *Server) postRevocation(base, msg string) error {
	ctx, cancel := context.WithTimeout(s.bgCtx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+revokePath, bytes.NewReader([]byte(msg)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "text/plain")
	resp, err := s.peerHTTP.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<10))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return revokeStatusError(resp.StatusCode)
	}
	return nil
}
