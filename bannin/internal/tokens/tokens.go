// Package tokens keeps the one-time join tokens of the agent: a server
// administrator issues a token (`bannin token create`), the controller of a
// cluster presents it to POST /v1/join and the agent registers that
// controller as a client by itself.
//
// The file <state dir>/tokens.json (0600) holds no secrets a reader could
// use: only the SHA-256 of each token's secret part (the secret has 256 bits
// of entropy from crypto/rand, so a plain hash is enough). The CLI and the
// service both write the file; every change is made under an exclusive lock
// (flock on tokens.lock) as read → modify → atomic rename, so a "used" mark
// and a newly created token never overwrite each other.
package tokens

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ifZenElse-team/watari/bannin/internal/state"
	"github.com/ifZenElse-team/watari/internal/filestamp"
)

const (
	// Prefix makes a join token recognisable (in a Secret, in a leak scanner).
	Prefix = "bnj_"
	// FileName is the tokens file in the state directory.
	FileName = "tokens.json"
	// DefaultTTL and MaxTTL bound the lifetime of a token.
	DefaultTTL = time.Hour
	MaxTTL     = 7 * 24 * time.Hour
	// Retention is how long a used or expired token stays in the file (for
	// `bannin token list`) before a later write prunes it.
	Retention = 7 * 24 * time.Hour

	formatVersion = 1
	idBytes       = 8
	secretBytes   = 32
)

// Token states (Token.State).
const (
	StateActive  = "active"
	StateUsed    = "used"
	StateExpired = "expired"
)

// Token is one join token as stored: what it registers and who may present
// it. The secret itself is never stored.
type Token struct {
	ID string `json:"id"`
	// SecretSHA256 is the hex SHA-256 of the secret part of the token.
	SecretSHA256 string `json:"secret_sha256"`
	// Name, Clusters, MaxSlots — the client the token registers.
	Name     string   `json:"name"`
	Clusters []string `json:"clusters"`
	MaxSlots int      `json:"max_slots,omitempty"`
	// Sources — CIDRs the token is accepted from; they also become the
	// allowed_sources of the registered client.
	Sources   []string  `json:"sources"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	// UsedAt, UsedBy (public key fingerprint of the registered client) and
	// UsedFrom (its address) are set once the token has been redeemed.
	UsedAt   *time.Time `json:"used_at,omitempty"`
	UsedBy   string     `json:"used_by,omitempty"`
	UsedFrom string     `json:"used_from,omitempty"`

	prefixes []netip.Prefix
}

// State is active, used or expired at time now.
func (t *Token) State(now time.Time) string {
	switch {
	case t.UsedAt != nil:
		return StateUsed
	case !now.Before(t.ExpiresAt):
		return StateExpired
	}
	return StateActive
}

// Admits reports whether addr is within the token's sources.
func (t *Token) Admits(addr netip.Addr) bool {
	addr = addr.Unmap()
	for _, p := range t.prefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func (t *Token) parse() error {
	t.prefixes = t.prefixes[:0]
	for _, s := range t.Sources {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return fmt.Errorf("token %s: source %q: %w", t.ID, s, err)
		}
		t.prefixes = append(t.prefixes, p.Masked())
	}
	return nil
}

type file struct {
	Version int      `json:"version"`
	Tokens  []*Token `json:"tokens"`
}

// Store is the tokens file in directory Dir (the agent state directory).
type Store struct {
	Dir string
	// Now is the clock (tests); nil — time.Now.
	Now func() time.Time
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Path returns the tokens file path.
func (s *Store) Path() string { return filepath.Join(s.Dir, FileName) }

// List reads the tokens (a missing file — none), oldest first. It takes no
// lock: the file is only ever replaced by an atomic rename.
func (s *Store) List() ([]Token, error) {
	f, err := s.load()
	if err != nil {
		return nil, err
	}
	out := make([]Token, 0, len(f.Tokens))
	for _, t := range f.Tokens {
		out = append(out, *t)
	}
	return out, nil
}

func (s *Store) load() (*file, error) {
	b, err := os.ReadFile(s.Path())
	if errors.Is(err, os.ErrNotExist) {
		return &file{Version: formatVersion}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("tokens: %w", err)
	}
	f := &file{}
	if err := json.Unmarshal(b, f); err != nil {
		return nil, fmt.Errorf("tokens %s: %w", s.Path(), err)
	}
	if f.Version != formatVersion {
		return nil, fmt.Errorf("tokens %s: format version %d, expected %d", s.Path(), f.Version, formatVersion)
	}
	for _, t := range f.Tokens {
		if t == nil || !idRe.MatchString(t.ID) || len(t.SecretSHA256) != sha256.Size*2 {
			return nil, fmt.Errorf("tokens %s: invalid entry", s.Path())
		}
		if err := t.parse(); err != nil {
			return nil, fmt.Errorf("tokens %s: %w", s.Path(), err)
		}
	}
	return f, nil
}

// save prunes long-finished tokens and writes the file atomically (0600).
func (s *Store) save(f *file) error {
	now := s.now()
	kept := f.Tokens[:0]
	for _, t := range f.Tokens {
		end := t.ExpiresAt
		if t.UsedAt != nil {
			end = *t.UsedAt
		}
		if now.Sub(end) < Retention {
			kept = append(kept, t)
		}
	}
	f.Tokens = kept
	sort.SliceStable(f.Tokens, func(i, j int) bool { return f.Tokens[i].CreatedAt.Before(f.Tokens[j].CreatedAt) })
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return state.WriteFileAtomic(s.Path(), append(b, '\n'), 0o600)
}

// update runs fn on the tokens under the inter-process lock and writes the
// result when fn asks for it.
func (s *Store) update(ctx context.Context, fn func(f *file) (write bool, err error)) error {
	unlock, err := state.LockFile(ctx, filepath.Join(s.Dir, "tokens.lock"))
	if err != nil {
		return fmt.Errorf("tokens: %w", err)
	}
	defer unlock()
	f, err := s.load()
	if err != nil {
		return err
	}
	write, err := fn(f)
	if err != nil || !write {
		return err
	}
	return s.save(f)
}

// Spec is what `bannin token create` asks for.
type Spec struct {
	Name     string
	Clusters []string
	Sources  []string // CIDRs, already validated
	MaxSlots int
	TTL      time.Duration
}

// Create issues a token and returns its text — the only time the secret
// exists outside the caller of the endpoint.
func (s *Store) Create(ctx context.Context, sp Spec) (string, Token, error) {
	if sp.TTL <= 0 || sp.TTL > MaxTTL {
		return "", Token{}, fmt.Errorf("tokens: ttl %s: want up to %s", sp.TTL, MaxTTL)
	}
	if len(sp.Clusters) == 0 || len(sp.Sources) == 0 {
		return "", Token{}, errors.New("tokens: clusters and sources are required")
	}
	raw := make([]byte, idBytes+secretBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", Token{}, err
	}
	id := hex.EncodeToString(raw[:idBytes])
	secret := base64.RawURLEncoding.EncodeToString(raw[idBytes:])
	now := s.now().UTC().Truncate(time.Second)
	t := &Token{ID: id, SecretSHA256: hashOf(secret), Name: sp.Name, Clusters: append([]string(nil), sp.Clusters...),
		Sources: append([]string(nil), sp.Sources...), MaxSlots: sp.MaxSlots, CreatedAt: now, ExpiresAt: now.Add(sp.TTL)}
	if err := t.parse(); err != nil {
		return "", Token{}, err
	}
	err := s.update(ctx, func(f *file) (bool, error) {
		f.Tokens = append(f.Tokens, t)
		return true, nil
	})
	if err != nil {
		return "", Token{}, err
	}
	return Prefix + id + "." + secret, *t, nil
}

// Revoke removes a token by id; false — there is no such token.
func (s *Store) Revoke(ctx context.Context, id string) (bool, error) {
	found := false
	err := s.update(ctx, func(f *file) (bool, error) {
		kept := f.Tokens[:0]
		for _, t := range f.Tokens {
			if t.ID == id {
				found = true
				continue
			}
			kept = append(kept, t)
		}
		f.Tokens = kept
		return found, nil
	})
	return found, err
}

var (
	idRe    = regexp.MustCompile(`^[0-9a-f]{16}$`)
	tokenRe = regexp.MustCompile(`^bnj_([0-9a-f]{16})\.([A-Za-z0-9_-]{43})$`)
)

func hashOf(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

// Rejection reasons (for the log and metrics only; the caller of the
// endpoint gets one error for all of them).
const (
	ReasonMalformed = "malformed"
	ReasonUnknown   = "unknown"
	ReasonSecret    = "secret"
	ReasonExpired   = "expired"
	ReasonUsed      = "used"
	ReasonSource    = "source"
)

// RejectError — the presented token is not accepted. ID is the id part when
// the text had the token format ("" otherwise); it is not a secret.
type RejectError struct {
	Reason string
	ID     string
}

func (e *RejectError) Error() string { return "join token rejected: " + e.Reason }

// IDOf returns the id part of a token text ("" when it is not a token).
func IDOf(text string) string {
	if m := tokenRe.FindStringSubmatch(strings.TrimSpace(text)); m != nil {
		return m[1]
	}
	return ""
}

// Redeem checks a presented token (format, existence, secret in constant
// time, not used, not expired, the caller's address within its sources) and,
// when it is good, calls register under the tokens lock. Only if register
// succeeds is the token marked used (by, from) and the file written; if that
// write fails, undo (when not nil) is called and the error returned. An
// error of register is returned as is and leaves the token untouched.
func (s *Store) Redeem(ctx context.Context, text string, from netip.Addr,
	register func(t Token) (by string, undo func(), err error)) (Token, error) {
	// A pasted token may come with a line break or spaces around it.
	m := tokenRe.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil {
		return Token{}, &RejectError{Reason: ReasonMalformed}
	}
	id, sum := m[1], hashOf(m[2])
	var out Token
	err := s.update(ctx, func(f *file) (bool, error) {
		var t *Token
		for _, x := range f.Tokens {
			if x.ID == id {
				t = x
			}
		}
		// The comparison runs for an unknown id too, against a hash nothing
		// matches, so that the two cases take the same time.
		want := strings.Repeat("0", sha256.Size*2)
		if t != nil {
			want = t.SecretSHA256
		}
		match := subtle.ConstantTimeCompare([]byte(sum), []byte(want)) == 1
		now := s.now()
		switch {
		case t == nil:
			return false, &RejectError{Reason: ReasonUnknown, ID: id}
		case !match:
			return false, &RejectError{Reason: ReasonSecret, ID: id}
		case t.UsedAt != nil:
			return false, &RejectError{Reason: ReasonUsed, ID: id}
		case !now.Before(t.ExpiresAt):
			return false, &RejectError{Reason: ReasonExpired, ID: id}
		case !t.Admits(from):
			return false, &RejectError{Reason: ReasonSource, ID: id}
		}
		by, undo, err := register(*t)
		if err != nil {
			return false, err
		}
		at := now.UTC().Truncate(time.Second)
		t.UsedAt, t.UsedBy, t.UsedFrom = &at, by, from.Unmap().String()
		out = *t
		if err := s.save(f); err != nil {
			t.UsedAt, t.UsedBy, t.UsedFrom = nil, "", ""
			if undo != nil {
				undo()
			}
			return false, err
		}
		return false, nil
	})
	if err != nil {
		return Token{}, err
	}
	return out, nil
}

// Unredeem takes back a Redeem whose registration could not be completed:
// the token id, used by by, is active again (until it expires). It reports
// whether the token was found in that state.
func (s *Store) Unredeem(ctx context.Context, id, by string) (bool, error) {
	found := false
	err := s.update(ctx, func(f *file) (bool, error) {
		for _, t := range f.Tokens {
			if t.ID == id && t.UsedAt != nil && t.UsedBy == by {
				t.UsedAt, t.UsedBy, t.UsedFrom = nil, "", ""
				found = true
			}
		}
		return found, nil
	})
	return found, err
}

// Cache answers, for the connection filter of the service, whether an
// address may present a join token right now. It re-reads the file when it
// changes (filestamp.Of), checking at most once per CheckEvery;
// an unreadable file admits nobody.
type Cache struct {
	Store *Store
	// CheckEvery — how often the file is looked at (default 1s).
	CheckEvery time.Duration
	// OnError is called when the file cannot be read (once per change).
	OnError func(error)

	mu      sync.Mutex
	stamp   string
	checked time.Time
	loaded  bool
	tokens  []Token
}

func (c *Cache) refresh(now time.Time) {
	every := c.CheckEvery
	if every == 0 {
		every = time.Second
	}
	if c.loaded && every > 0 && now.Sub(c.checked) < every {
		return
	}
	c.checked = now
	stamp := filestamp.Of(c.Store.Path())
	if c.loaded && stamp == c.stamp {
		return
	}
	c.stamp, c.loaded = stamp, true
	ts, err := c.Store.List()
	if err != nil {
		c.tokens = nil
		if c.OnError != nil {
			c.OnError(err)
		}
		return
	}
	c.tokens = ts
}

// Invalidate makes the next call read the file again.
func (c *Cache) Invalidate() {
	c.mu.Lock()
	c.loaded = false
	c.mu.Unlock()
}

// Admits reports whether some active token accepts the address.
func (c *Cache) Admits(addr netip.Addr) bool {
	now := c.Store.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refresh(now)
	for i := range c.tokens {
		if c.tokens[i].State(now) == StateActive && c.tokens[i].Admits(addr) {
			return true
		}
	}
	return false
}
