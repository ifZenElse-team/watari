package tokens

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newStore(t *testing.T) (*Store, *clock) {
	t.Helper()
	c := &clock{t: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	return &Store{Dir: t.TempDir(), Now: c.now}, c
}

var local = netip.MustParseAddr("198.51.100.7")

func spec(name string) Spec {
	return Spec{Name: name, Clusters: []string{name + "-egress"}, Sources: []string{"198.51.100.0/24"}, MaxSlots: 3, TTL: time.Hour}
}

func ok(t Token) (string, func(), error) { return "sha256:by-" + t.Name, nil, nil }

func reason(err error) string {
	var r *RejectError
	if errors.As(err, &r) {
		return r.Reason
	}
	return ""
}

func TestCreateListRevoke(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	if l, err := s.List(); err != nil || len(l) != 0 {
		t.Fatalf("no file yet: %v %v", l, err)
	}
	text, tok, err := s.Create(ctx, spec("east"))
	if err != nil {
		t.Fatal(err)
	}
	if !tokenRe.MatchString(text) || IDOf(text) != tok.ID || !strings.HasPrefix(text, Prefix) {
		t.Fatalf("format: %q", text)
	}
	text2, tok2, _ := s.Create(ctx, spec("west"))
	if text2 == text || tok2.ID == tok.ID {
		t.Fatal("tokens repeat")
	}
	st, err := os.Stat(s.Path())
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("file mode: %v %v", st, err)
	}
	raw, _ := os.ReadFile(s.Path())
	secret := strings.SplitN(text, ".", 2)[1]
	if strings.Contains(string(raw), secret) || strings.Contains(string(raw), text) {
		t.Fatal("the secret is in the file")
	}
	l, _ := s.List()
	if len(l) != 2 || l[0].ID != tok.ID || l[0].State(s.now()) != StateActive || l[0].ExpiresAt.Sub(l[0].CreatedAt) != time.Hour {
		t.Fatalf("%+v", l)
	}
	if found, err := s.Revoke(ctx, tok.ID); err != nil || !found {
		t.Fatalf("revoke: %v %v", found, err)
	}
	if found, _ := s.Revoke(ctx, tok.ID); found {
		t.Fatal("revoked twice")
	}
	if _, err := s.Redeem(ctx, text, local, ok); reason(err) != ReasonUnknown {
		t.Fatalf("a revoked token: %v", err)
	}
	if l, _ := s.List(); len(l) != 1 || l[0].ID != tok2.ID {
		t.Fatalf("%+v", l)
	}
	for _, bad := range []Spec{{Name: "x", Clusters: []string{"x"}, Sources: []string{"10.0.0.0/8"}, TTL: MaxTTL + time.Second},
		{Name: "x", Clusters: []string{"x"}, Sources: []string{"10.0.0.0/8"}}, {Name: "x", Clusters: []string{"x"}, TTL: time.Hour},
		{Name: "x", Clusters: []string{"x"}, Sources: []string{"nope"}, TTL: time.Hour}} {
		if _, _, err := s.Create(ctx, bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
}

func TestRedeem(t *testing.T) {
	s, c := newStore(t)
	ctx := context.Background()
	text, tok, _ := s.Create(ctx, spec("east"))
	id, secret, _ := strings.Cut(strings.TrimPrefix(text, Prefix), ".")
	other := "A" + secret[1:]
	if other == secret {
		other = "B" + secret[1:]
	}
	called := 0
	reg := func(t Token) (string, func(), error) { called++; return ok(t) }
	for want, in := range map[string]string{
		ReasonMalformed: "bnj_nope",
		ReasonUnknown:   Prefix + "0123456789abcdef." + secret,
		ReasonSecret:    Prefix + id + "." + other,
	} {
		if _, err := s.Redeem(ctx, in, local, reg); reason(err) != want {
			t.Fatalf("%s: %v", want, err)
		}
	}
	// Spaces inside the token are not trimmed away (around it they are, below).
	for _, in := range []string{"", text[:10] + " " + text[10:], strings.ToUpper(text)} {
		if _, err := s.Redeem(ctx, in, local, reg); reason(err) == "" {
			t.Fatalf("accepted %q", in)
		}
	}
	if _, err := s.Redeem(ctx, text, netip.MustParseAddr("203.0.113.1"), reg); reason(err) != ReasonSource {
		t.Fatalf("another source: %v", err)
	}
	// a failed registration leaves the token as it was
	boom := errors.New("boom")
	if _, err := s.Redeem(ctx, text, local, func(Token) (string, func(), error) { return "", nil, boom }); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if l, _ := s.List(); l[0].State(s.now()) != StateActive || called != 0 {
		t.Fatalf("%+v, called %d", l, called)
	}
	// an IPv4-mapped address is the same address; a pasted token with a
	// line break and spaces around it is the same token (#121)
	got, err := s.Redeem(ctx, " "+text+"\r\n", netip.MustParseAddr("::ffff:198.51.100.7"), reg)
	if err != nil || called != 1 || got.ID != tok.ID || got.UsedBy != "sha256:by-east" || got.UsedFrom != "198.51.100.7" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := s.Redeem(ctx, text, local, reg); reason(err) != ReasonUsed || called != 1 {
		t.Fatalf("second use: %v", err)
	}
	l, _ := s.List()
	if l[0].State(s.now()) != StateUsed || l[0].UsedAt == nil || l[0].UsedBy == "" {
		t.Fatalf("%+v", l[0])
	}

	// expiry
	text2, _, _ := s.Create(ctx, spec("west"))
	c.add(time.Hour)
	if _, err := s.Redeem(ctx, text2, local, reg); reason(err) != ReasonExpired {
		t.Fatalf("expired: %v", err)
	}
	if l, _ := s.List(); l[1].State(s.now()) != StateExpired {
		t.Fatalf("%+v", l[1])
	}
}

// A used or expired token stays in the list for Retention and is dropped by
// the next write after that.
func TestPrune(t *testing.T) {
	s, c := newStore(t)
	ctx := context.Background()
	used, _, _ := s.Create(ctx, spec("used"))
	if _, err := s.Redeem(ctx, used, local, ok); err != nil {
		t.Fatal(err)
	}
	_, _, _ = s.Create(ctx, spec("expired"))
	c.add(Retention - time.Minute)
	_, _, _ = s.Create(ctx, spec("fresh"))
	if l, _ := s.List(); len(l) != 3 {
		t.Fatalf("pruned too early: %+v", l)
	}
	c.add(2 * time.Hour) // "used" is past Retention since its use, "expired" — since its expiry
	_, _, _ = s.Create(ctx, spec("last"))
	l, _ := s.List()
	if len(l) != 2 || l[0].Name != "fresh" || l[1].Name != "last" {
		t.Fatalf("%+v", l)
	}
}

// Many callers present one token at once: one registration, one winner; the
// tokens created meanwhile and the "used" mark all survive.
func TestConcurrent(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	text, _, _ := s.Create(ctx, spec("east"))
	var regs, wins atomic.Int32
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			// A separate Store value, as another process would have.
			o := &Store{Dir: s.Dir, Now: s.Now}
			_, err := o.Redeem(ctx, text, local, func(t Token) (string, func(), error) {
				regs.Add(1)
				time.Sleep(time.Millisecond)
				return ok(t)
			})
			if err == nil {
				wins.Add(1)
			} else if reason(err) != ReasonUsed {
				t.Errorf("redeem: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			o := &Store{Dir: s.Dir, Now: s.Now}
			if _, _, err := o.Create(ctx, spec("c"+string(rune('a'+i)))); err != nil {
				t.Errorf("create: %v", err)
			}
		}()
	}
	wg.Wait()
	if regs.Load() != 1 || wins.Load() != 1 {
		t.Fatalf("registrations %d, winners %d", regs.Load(), wins.Load())
	}
	l, err := s.List()
	if err != nil || len(l) != 17 {
		t.Fatalf("%d tokens, %v", len(l), err)
	}
	usedN := 0
	for i := range l {
		if l[i].State(s.now()) == StateUsed {
			usedN++
		}
	}
	if usedN != 1 {
		t.Fatalf("used marks: %d", usedN)
	}
}

// When the "used" mark cannot be saved, the registration is undone.
func TestRedeemUndo(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	s, _ := newStore(t)
	ctx := context.Background()
	text, _, _ := s.Create(ctx, spec("east"))
	undone := false
	_, err := s.Redeem(ctx, text, local, func(Token) (string, func(), error) {
		_ = os.Chmod(s.Dir, 0o500) // the rename of the new tokens file will fail
		return "x", func() { undone = true }, nil
	})
	_ = os.Chmod(s.Dir, 0o700)
	if err == nil || !undone {
		t.Fatalf("err %v, undone %v", err, undone)
	}
	if l, _ := s.List(); l[0].State(s.now()) != StateActive {
		t.Fatal("the token is marked used")
	}
}

func TestCache(t *testing.T) {
	s, c := newStore(t)
	ctx := context.Background()
	var errs []error
	ch := &Cache{Store: s, CheckEvery: -1, OnError: func(err error) { errs = append(errs, err) }}
	if ch.Admits(local) {
		t.Fatal("admitted without tokens")
	}
	text, tok, _ := s.Create(ctx, spec("east"))
	if !ch.Admits(local) || !ch.Admits(netip.MustParseAddr("::ffff:198.51.100.9")) || ch.Admits(netip.MustParseAddr("203.0.113.1")) {
		t.Fatal("an active token: its sources and nothing else")
	}
	c.add(time.Hour)
	if ch.Admits(local) {
		t.Fatal("an expired token admits")
	}
	c.add(-time.Hour)
	if _, err := s.Redeem(ctx, text, local, ok); err != nil {
		t.Fatal(err)
	}
	ch.Invalidate()
	if ch.Admits(local) {
		t.Fatal("a used token admits")
	}
	_, _, _ = s.Create(ctx, spec("west"))
	if !ch.Admits(local) {
		t.Fatal("a new token was not noticed")
	}
	if found, _ := s.Revoke(ctx, tok.ID); !found {
		t.Fatal("revoke")
	}
	// a broken file admits nobody and is reported
	if err := os.WriteFile(s.Path(), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	ch.Invalidate()
	if ch.Admits(local) || len(errs) != 1 {
		t.Fatalf("a broken file: errors %v", errs)
	}
}

func TestUnredeem(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	text, tok, _ := s.Create(ctx, spec("east"))
	if found, err := s.Unredeem(ctx, tok.ID, "sha256:by-east"); err != nil || found {
		t.Fatalf("an unused token: %v %v", found, err)
	}
	if _, err := s.Redeem(ctx, text, local, ok); err != nil {
		t.Fatal(err)
	}
	// Only the registration that used the token can take it back.
	if found, _ := s.Unredeem(ctx, tok.ID, "sha256:someone-else"); found {
		t.Fatal("taken back by another key")
	}
	if found, err := s.Unredeem(ctx, tok.ID, "sha256:by-east"); err != nil || !found {
		t.Fatalf("unredeem: %v %v", found, err)
	}
	l, _ := s.List()
	if l[0].State(s.now()) != StateActive || l[0].UsedBy != "" || l[0].UsedFrom != "" {
		t.Fatalf("%+v", l[0])
	}
	if _, err := s.Redeem(ctx, text, local, ok); err != nil {
		t.Fatalf("redeem after unredeem: %v", err)
	}
}
