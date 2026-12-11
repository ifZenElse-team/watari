package webui

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/ifZenElse-team/watari/internal/webui/uiconfig"
)

// Login by a single password, and sessions.
//
// A session is a signed token in a cookie, not a record in memory: there are
// two controller replicas behind one Service, and a request may reach either.
// The token carries a random id, the login time and the time of the last
// activity, and is signed with HMAC-SHA256 by a key each replica derives on
// its own from the same data: the shared session_secret_file key (a secret)
// and the password (its hash or the password itself). So a login on one
// replica is accepted by the other, and a change of the password (or the key)
// invalidates all sessions on both replicas at once — without shared storage.
// A replica keeps in memory only the ids revoked by logout (until they
// expire) and the open WebSocket connections.

const (
	sessionCookie = "egress_ui_session"
	csrfCookie    = "egress_ui_csrf"

	tokenVersion = 1
	// payload: version(1) | id(16) | login(8, unix) | activity(8, unix)
	payloadLen = 1 + 16 + 8 + 8

	// touchEvery — update the activity time in the cookie at most this often.
	touchEvery = time.Minute
	// clockSkew is the tolerated clock difference between replicas.
	clockSkew = time.Minute
	// maxPassword — longer passwords are not checked (bcrypt uses the first 72 bytes).
	maxPassword = 72
	// credsRecheck is how often password_file and session_secret_file are re-read.
	credsRecheck = 2 * time.Second
)

// creds are the effective password and signing key.
type creds struct {
	hash     []byte   // bcrypt; nil — a plain password
	plainSum [32]byte // sha256 of the plain password
	key      []byte   // signing key of sessions and CSRF tokens
	source   string   // where the password comes from (for the log)
	err      error    // the password is not set or not readable: login impossible (English, for the log)
}

func (c *creds) usable() bool { return c != nil && c.err == nil }

// verify reports whether the password is right. The comparison time does not
// depend on how similar the entered password is to the real one.
func (c *creds) verify(pw string) bool {
	if !c.usable() {
		return false
	}
	if c.hash != nil {
		if len(pw) > maxPassword {
			return false
		}
		return bcrypt.CompareHashAndPassword(c.hash, []byte(pw)) == nil
	}
	sum := sha256.Sum256([]byte(pw))
	return subtle.ConstantTimeCompare(sum[:], c.plainSum[:]) == 1
}

// credCache holds the password and key from the configuration and files;
// files are re-read at most every credsRecheck, and at once on a
// configuration change.
type credCache struct {
	mu      sync.Mutex
	cfg     *uiconfig.Config
	checked time.Time
	stamp   [32]byte // fingerprint of the source data
	cur     *creds
}

func (cc *credCache) get(cfg *uiconfig.Config, now time.Time) (cur *creds, changed bool) {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	if cc.cur != nil && cc.cfg == cfg && now.Sub(cc.checked) < credsRecheck {
		return cc.cur, false
	}
	cc.cfg, cc.checked = cfg, now
	material, secret, source, err := readMaterial(cfg)
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s\x00%q\x00", source, errString(err))
	h.Write(material)
	h.Write([]byte{0})
	h.Write(secret)
	var stamp [32]byte
	copy(stamp[:], h.Sum(nil))
	if cc.cur != nil && stamp == cc.stamp {
		return cc.cur, false
	}
	cc.stamp = stamp
	cc.cur = buildCreds(material, secret, source, err)
	return cc.cur, true
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// readMaterial reads the password (a bcrypt hash or plain) and the signing
// key. Errors go to the log only (English).
func readMaterial(cfg *uiconfig.Config) (material, secret []byte, source string, err error) {
	source = cfg.PasswordSource()
	switch source {
	case "password_file":
		data, rerr := os.ReadFile(cfg.PasswordFile)
		if rerr != nil {
			return nil, nil, source, fmt.Errorf("ui.password_file is not readable: %w", pathless(rerr))
		}
		line, _, _ := strings.Cut(string(data), "\n")
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			return nil, nil, source, errors.New("ui.password_file is empty: the UI does not start without a password")
		}
		material = []byte(line)
	case "password_hash":
		material = []byte(cfg.PasswordHash)
	case "password":
		material = []byte(cfg.Password)
	default:
		return nil, nil, source, errors.New("the UI password is not set")
	}
	switch {
	case cfg.SessionSecretFile != "":
		data, rerr := os.ReadFile(cfg.SessionSecretFile)
		if rerr != nil {
			return nil, nil, source, fmt.Errorf("ui.session_secret_file is not readable: %w", pathless(rerr))
		}
		secret = bytes.TrimRight(data, "\r\n")
		if len(secret) < uiconfig.MinSessionSecret {
			return nil, nil, source, fmt.Errorf("ui.session_secret_file: the key is shorter than %d bytes", uiconfig.MinSessionSecret)
		}
	case cfg.SessionSecret != "":
		secret = []byte(cfg.SessionSecret)
	}
	return material, secret, source, nil
}

// pathless is a file error without repeating the path (the message already has it).
func pathless(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

func buildCreds(material, secret []byte, source string, err error) *creds {
	c := &creds{source: source, err: err}
	if err != nil {
		return c
	}
	s := string(material)
	if source == "password_hash" || (source == "password_file" && uiconfig.IsHash(s)) {
		if herr := uiconfig.CheckHash(s); herr != nil {
			c.err = fmt.Errorf("ui.%s: %w", source, herr)
			return c
		}
		c.hash = []byte(s)
	} else {
		c.plainSum = sha256.Sum256(material)
	}
	mac := hmac.New(sha256.New, append([]byte("egress-webui/session-key/v1\x00"), secret...))
	mac.Write(material)
	c.key = mac.Sum(nil)
	return c
}

// session is a parsed token.
type session struct {
	id     [16]byte
	issued time.Time
	seen   time.Time
}

func (s session) idString() string { return base64.RawURLEncoding.EncodeToString(s.id[:]) }

func newSession(now time.Time) session {
	var s session
	_, _ = rand.Read(s.id[:])
	s.issued, s.seen = now, now
	return s
}

func sign(key []byte, purpose string, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(purpose))
	mac.Write([]byte{0})
	mac.Write(data)
	return mac.Sum(nil)
}

func (s session) encode(key []byte) string {
	p := make([]byte, payloadLen)
	p[0] = tokenVersion
	copy(p[1:17], s.id[:])
	binary.BigEndian.PutUint64(p[17:25], uint64(s.issued.Unix())) //nolint:gosec // times after 1970
	binary.BigEndian.PutUint64(p[25:33], uint64(s.seen.Unix()))   //nolint:gosec // times after 1970
	return base64.RawURLEncoding.EncodeToString(p) + "." + base64.RawURLEncoding.EncodeToString(sign(key, "session", p))
}

var (
	errNoSession  = errors.New("no session")
	errBadSession = errors.New("session rejected (signature mismatch: another password or key)")
	errExpired    = errors.New("session expired")
	errIdle       = errors.New("session expired after inactivity")
	errRevoked    = errors.New("logged out")
)

// parseSession checks the signature and the lifetimes. idle=false skips the
// idle check (for an open WebSocket the open page itself is the activity).
func parseSession(tok string, key []byte, ttl, idleTTL time.Duration, now time.Time, idle bool) (session, error) {
	var s session
	if tok == "" {
		return s, errNoSession
	}
	a, b, ok := strings.Cut(tok, ".")
	if !ok || len(tok) > 200 {
		return s, errBadSession
	}
	p, err1 := base64.RawURLEncoding.DecodeString(a)
	mac, err2 := base64.RawURLEncoding.DecodeString(b)
	if err1 != nil || err2 != nil || len(p) != payloadLen || len(key) == 0 {
		return s, errBadSession
	}
	if !hmac.Equal(mac, sign(key, "session", p)) || p[0] != tokenVersion {
		return s, errBadSession
	}
	copy(s.id[:], p[1:17])
	s.issued = time.Unix(int64(binary.BigEndian.Uint64(p[17:25])), 0) //nolint:gosec // signed by us
	s.seen = time.Unix(int64(binary.BigEndian.Uint64(p[25:33])), 0)   //nolint:gosec // signed by us
	switch {
	case s.issued.After(now.Add(clockSkew)) || s.seen.Before(s.issued):
		return s, errBadSession
	case now.Sub(s.issued) >= ttl:
		return s, errExpired
	case idle && now.Sub(s.seen) >= idleTTL:
		return s, errIdle
	}
	return s, nil
}

// logoutToken is the CSRF token of the logout form: bound to the session and the key.
func logoutToken(key []byte, s session) string {
	return base64.RawURLEncoding.EncodeToString(sign(key, "logout", s.id[:])[:24])
}

func subtleEq(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func randomToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// revocations are the ids of sessions logged out on this replica (until they
// expire).
type revocations struct {
	mu sync.Mutex
	m  map[[16]byte]time.Time
}

func (r *revocations) add(id [16]byte, until time.Time, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.m == nil {
		r.m = map[[16]byte]time.Time{}
	}
	for k, t := range r.m {
		if now.After(t) {
			delete(r.m, k)
		}
	}
	r.m[id] = until
}

func (r *revocations) has(id [16]byte) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.m[id]
	return ok
}

// setCookie sets a UI cookie with the common attributes.
func setCookie(w http.ResponseWriter, name, value, path string, maxAge int, secure bool) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: path, MaxAge: maxAge,
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteStrictMode,
	})
}
