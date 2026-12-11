package api_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/api"
	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/host/fake"
	"github.com/ifZenElse-team/watari/bannin/internal/tokens"
)

// joinEnv is an agent with the join endpoint on. Its allowed_sources do not
// include the loopback address the tests connect from: without an active
// token for 127.0.0.1 the connection is closed before TLS, exactly like a
// stranger's.
type joinEnv struct {
	*modeEnv
	store *tokens.Store
	now   *fakeNow
	// reloadFails — how many of the next config reloads of the join path fail
	// (a transient failure: nothing is wrong with the files).
	reloadFails atomic.Int32
}

type fakeNow struct {
	mu    sync.Mutex
	shift time.Duration
}

func (f *fakeNow) now() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return time.Now().Add(f.shift) }
func (f *fakeNow) add(d time.Duration) {
	f.mu.Lock()
	f.shift += d
	f.mu.Unlock()
}

const joinInclude = "include: [\"clients.d/*.yaml\"]\n"

// otherPin is the key of the client the main config already has.
var otherPin = client.Pin{1, 2, 3}

func newJoinEnv(t *testing.T, tlsYAML, clientsYAML string, o api.JoinOptions) *joinEnv {
	t.Helper()
	e := &joinEnv{modeEnv: newModeEnv(t, tlsCA, clientsCA), now: &fakeNow{}}
	e.baseYAML = strings.Replace(e.baseYAML, "allowed_sources: [127.0.0.0/8]", "allowed_sources: [192.0.2.0/24]", 1)
	if err := e.reload(tlsYAML, clientsYAML, ""); err != nil {
		t.Fatal(err)
	}
	e.store = &tokens.Store{Dir: e.dir, Now: e.now.now}
	o.ConfigPath, o.Tokens, o.CheckEvery = e.cfgPath, e.store, -1
	o.Reload = func(reason string) error {
		if e.reloadFails.Add(-1) >= 0 {
			return errors.New("injected reload failure")
		}
		return e.reloader.Reload(reason)
	}
	if o.RateBurst == 0 {
		o.RatePerMinute, o.RateBurst = 6000, 1000
	}
	e.srv.EnableJoin(o)
	return e
}

func newPinnedJoinEnv(t *testing.T) *joinEnv {
	return newJoinEnv(t, tlsPinned, joinInclude+clientsPinned(otherPin), api.JoinOptions{})
}

// token issues a join token for the given clusters, accepted from sources
// (default: the loopback address).
func (e *joinEnv) token(name string, clusters []string, sources ...string) (string, tokens.Token) {
	e.t.Helper()
	if len(sources) == 0 {
		sources = []string{"127.0.0.1/32"}
	}
	text, tok, err := e.store.Create(context.Background(), tokens.Spec{Name: name, Clusters: clusters, Sources: sources, MaxSlots: 5, TTL: time.Hour})
	if err != nil {
		e.t.Fatal(err)
	}
	return text, tok
}

// newKey creates a client key pair the agent does not know.
func (e *joinEnv) newKey(name string) (cert, key string, pin client.Pin) {
	e.t.Helper()
	cert, key = e.path(name+".crt"), e.path(name+".key")
	pin, err := client.WriteKeyPair(cert, key, client.KeygenOptions{Name: name}, false)
	if err != nil {
		e.t.Fatal(err)
	}
	return cert, key, pin
}

func (e *joinEnv) state(id string) string {
	e.t.Helper()
	l, err := e.store.List()
	if err != nil {
		e.t.Fatal(err)
	}
	for i := range l {
		if l[i].ID == id {
			return l[i].State(e.now.now())
		}
	}
	return "absent"
}

// rawReq sends one request with the key pair over a connection of its own
// (no verification of the agent) and returns the status and the error code;
// status 0 — the connection or the handshake failed.
func (e *joinEnv) rawReq(cert, key, method, path, body string) (int, string, string) {
	e.t.Helper()
	pair, err := tls.LoadX509KeyPair(cert, key)
	if err != nil {
		e.t.Fatal(err)
	}
	hc := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true,
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}}}} // #nosec G402 -- test client
	req, _ := http.NewRequest(method, "https://"+e.addr+path, bytes.NewReader([]byte(body)))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, "", ""
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var eb client.ErrorBody
	_ = json.Unmarshal(raw, &eb)
	return resp.StatusCode, eb.Error.Code, string(raw)
}

func joinBody(token, cluster string) string {
	b, _ := json.Marshal(client.JoinRequest{Token: token, Cluster: cluster})
	return string(b)
}

func TestJoinHappyPath(t *testing.T) {
	e := newPinnedJoinEnv(t)
	ctx := context.Background()
	cert, key, pin := e.newKey("east")
	c := e.pinnedClient(cert, key, e.agentPin)

	// No token: the address is not allowed, the connection dies before TLS.
	if _, err := c.List(ctx); err == nil || client.IsCode(err, client.CodeUnauthenticated) {
		t.Fatalf("without a token the agent must not talk at all: %v", err)
	}
	if st, _, _ := e.rawReq(cert, key, http.MethodPost, "/v1/join", joinBody("bnj_x", "")); st != 0 {
		t.Fatalf("join without any token: HTTP %d", st)
	}

	text, tok := e.token("east", []string{"east", "east-2"})

	// While the token is active an unknown key completes TLS but may call
	// nothing except the join endpoint.
	for _, rq := range [][2]string{{http.MethodGet, "/v1/peers"}, {http.MethodGet, "/v1/server"}, {http.MethodPost, "/v1/renew"},
		{http.MethodPut, "/v1/peers/east/egress-0"}, {http.MethodDelete, "/v1/peers/demo/egress-0"}, {http.MethodGet, "/v1/join/x"},
		{http.MethodPost, "/v1/join%2F"}, {http.MethodGet, "/metrics"}, {http.MethodPost, "/v1/peers/../join"}} {
		st, code, _ := e.rawReq(cert, key, rq[0], rq[1], `{"public_key":"x"}`)
		if st != http.StatusForbidden || code != client.CodeForbiddenSource {
			t.Fatalf("%s %s by an unknown client: HTTP %d %s", rq[0], rq[1], st, code)
		}
	}
	if st, code, _ := e.rawReq(cert, key, http.MethodGet, "/v1/join", ""); st != http.StatusMethodNotAllowed {
		t.Fatalf("GET /v1/join: %d %s", st, code)
	}
	if e.fk.CallCount() != 0 {
		t.Fatal("an unknown client reached the server commands")
	}

	res, err := c.Join(ctx, text, "east")
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if res.Name != "east" || strings.Join(res.Clusters, ",") != "east,east-2" || res.MaxSlots != 5 {
		t.Fatalf("%+v", res)
	}
	// The same code path as `bannin client add`: one file, the usual format.
	file := filepath.Join(e.dir, "clients.d", "east.yaml")
	body, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(body), pin.String()) || !strings.Contains(string(body), "127.0.0.1/32") {
		t.Fatalf("client file: %s %v", body, err)
	}
	if st, _ := os.Stat(file); st.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v", st.Mode())
	}
	cfg, err := config.Load(e.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cl, found := cfg.ClientByPin(pin)
	if !found || cl.Name != "east" || cl.MaxSlots != 5 || cl.File() != "clients.d/east.yaml" {
		t.Fatalf("%+v", cl)
	}
	// Applied at once: the API works right away, within the token's clusters.
	if _, err := c.List(ctx); err != nil {
		t.Fatalf("list right after join: %v", err)
	}
	_, k := fake.GenKey()
	if _, err := c.Put(ctx, slot("east/egress-0"), client.PutRequest{PublicKey: k}); err != nil {
		t.Fatalf("put right after join: %v", err)
	}
	if _, err := c.Put(ctx, slot("demo/egress-0"), client.PutRequest{PublicKey: k}); !client.IsCode(err, client.CodeForbiddenCluster) {
		t.Fatalf("a cluster outside the token: %v", err)
	}
	if e.state(tok.ID) != tokens.StateUsed {
		t.Fatal("the token is not marked used")
	}
	l, _ := e.store.List()
	if l[0].UsedBy != pin.String() || l[0].UsedFrom != "127.0.0.1" {
		t.Fatalf("%+v", l[0])
	}

	// The registered client has nothing to join, with any token.
	if _, err := c.Join(ctx, text, ""); !client.IsCode(err, client.CodeAlreadyRegistered) {
		t.Fatalf("join by a registered client: %v", err)
	}
	// The token is spent: another key gets the one answer for bad tokens.
	cert2, key2, _ := e.newKey("thief")
	e.token("keep-open", []string{"keep-open"}) // another active token keeps the endpoint reachable
	if st, code, _ := e.rawReq(cert2, key2, http.MethodPost, "/v1/join", joinBody(text, "")); st != http.StatusForbidden || code != client.CodeInvalidJoinToken {
		t.Fatalf("a used token: %d %s", st, code)
	}

	logs := e.logs.String()
	secret := strings.SplitN(text, ".", 2)[1]
	if strings.Contains(logs, secret) || strings.Contains(logs, text) {
		t.Fatal("the token is in the log")
	}
	for _, want := range []string{`"op":"join"`, `"token_id":"` + tok.ID + `"`, `"result":"ok"`, `"reason":"used"`, pin.String()} {
		if !strings.Contains(logs, want) {
			t.Fatalf("no %s in the log:\n%s", want, logs)
		}
	}
	var mb bytes.Buffer
	_, _ = e.m.WriteTo(&mb)
	for _, want := range []string{`bannin_join_total{result="ok"} 1`, `bannin_join_total{result="invalid_join_token"} 1`,
		`bannin_join_total{result="already_registered"} 1`} {
		if !strings.Contains(mb.String(), want) {
			t.Fatalf("no %s in the metrics:\n%s", want, mb.String())
		}
	}
}

// Every way a token can be wrong gives the same answer, changes nothing and
// leaves the other tokens alone.
func TestJoinRejections(t *testing.T) {
	e := newPinnedJoinEnv(t)
	cert, key, _ := e.newKey("east")
	good, tok := e.token("east", []string{"east"})
	id, secret, _ := strings.Cut(strings.TrimPrefix(good, tokens.Prefix), ".")
	flipped := "A" + secret[1:]
	if flipped == secret {
		flipped = "B" + secret[1:]
	}
	expired, tokExpired := e.token("late", []string{"late"})
	e.now.add(time.Hour + time.Second)
	elsewhere, tokElsewhere := e.token("far", []string{"far"}, "198.51.100.0/24")
	fresh, tokFresh := e.token("fresh", []string{"fresh"})

	var first string
	for name, text := range map[string]string{
		"wrong secret":   tokens.Prefix + id + "." + flipped,
		"unknown id":     tokens.Prefix + "00000000deadbeef." + secret,
		"malformed":      "not-a-token",
		"empty":          "",
		"expired":        expired,
		"good but stale": good, // issued an hour ago too
		"another source": elsewhere,
	} {
		st, code, body := e.rawReq(cert, key, http.MethodPost, "/v1/join", joinBody(text, ""))
		if st != http.StatusForbidden || code != client.CodeInvalidJoinToken {
			t.Fatalf("%s: HTTP %d %s", name, st, code)
		}
		if first == "" {
			first = body
		}
		if body != first {
			t.Fatalf("%s: the answer differs, so it tells the cases apart:\n%s\n%s", name, body, first)
		}
	}
	if got := dirFiles(t, filepath.Join(e.dir, "clients.d")); len(got) != 0 {
		t.Fatalf("something was written: %v", got)
	}
	for id, want := range map[string]string{tok.ID: tokens.StateExpired, tokElsewhere.ID: tokens.StateActive,
		tokExpired.ID: tokens.StateExpired, tokFresh.ID: tokens.StateActive} {
		if got := e.state(id); got != want {
			t.Fatalf("token %s: %s, want %s", id, got, want)
		}
	}
	for _, r := range []string{"secret", "unknown", "malformed", "expired", "source"} {
		if !strings.Contains(e.logs.String(), `"reason":"`+r+`"`) {
			t.Fatalf("the log does not say %q", r)
		}
	}
	// bad bodies
	for name, body := range map[string]string{"not JSON": "{", "unknown field": `{"token":"x","extra":1}`,
		"bad cluster": joinBody(fresh, "No_Such")} {
		if st, code, _ := e.rawReq(cert, key, http.MethodPost, "/v1/join", body); st != http.StatusBadRequest || code != client.CodeBadRequest {
			t.Fatalf("%s: HTTP %d %s", name, st, code)
		}
	}
	if st, _, _ := e.rawReq(cert, key, http.MethodPost, "/v1/join", joinBody(strings.Repeat("x", 8192), "")); st != http.StatusRequestEntityTooLarge {
		t.Fatalf("a huge body: HTTP %d", st)
	}
	if e.state(tokFresh.ID) != tokens.StateActive {
		t.Fatal("a bad request consumed the token")
	}
}

func dirFiles(t *testing.T, dir string) []string {
	t.Helper()
	es, _ := os.ReadDir(dir)
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

// A good token whose registration does not fit: the token stays usable.
func TestJoinKeepsTokenOnConflict(t *testing.T) {
	e := newPinnedJoinEnv(t)
	ctx := context.Background()
	cert, key, _ := e.newKey("east")
	c := e.pinnedClient(cert, key, e.agentPin)

	t.Run("cluster not in the token", func(t *testing.T) {
		text, tok := e.token("east", []string{"east"})
		_, err := c.Join(ctx, text, "west")
		if !client.IsCode(err, client.CodeForbiddenCluster) || e.state(tok.ID) != tokens.StateActive {
			t.Fatalf("%v, token %s", err, e.state(tok.ID))
		}
		_, _ = e.store.Revoke(ctx, tok.ID)
	})
	t.Run("taken cluster", func(t *testing.T) {
		text, tok := e.token("east", []string{"east", "demo"}) // demo belongs to demo-ctl of the main config
		_, err := c.Join(ctx, text, "east")
		if !client.IsCode(err, client.CodeJoinConflict) || e.state(tok.ID) != tokens.StateActive {
			t.Fatalf("%v, token %s", err, e.state(tok.ID))
		}
		var ce *client.Error
		if asErr(err, &ce); strings.Contains(ce.Message, "demo-ctl") || strings.Contains(ce.Message, "config.yaml") {
			t.Fatalf("the answer describes the agent's config: %s", ce.Message)
		}
		if !strings.Contains(e.logs.String(), "demo is already in") {
			t.Fatal("the log does not say what conflicts")
		}
		_, _ = e.store.Revoke(ctx, tok.ID)
	})
	t.Run("taken name", func(t *testing.T) {
		text, tok := e.token("demo-ctl", []string{"east"})
		_, err := c.Join(ctx, text, "")
		if !client.IsCode(err, client.CodeJoinConflict) || e.state(tok.ID) != tokens.StateActive {
			t.Fatalf("%v, token %s", err, e.state(tok.ID))
		}
		_, _ = e.store.Revoke(ctx, tok.ID)
	})
	t.Run("read-only", func(t *testing.T) {
		text, tok := e.token("east", []string{"east"})
		if err := e.reload(tlsPinned, joinInclude+clientsPinned(otherPin), "read_only: true"); err != nil {
			t.Fatal(err)
		}
		_, err := c.Join(ctx, text, "")
		if !client.IsCode(err, client.CodeReadOnly) || e.state(tok.ID) != tokens.StateActive {
			t.Fatalf("%v, token %s", err, e.state(tok.ID))
		}
		if err := e.reload(tlsPinned, joinInclude+clientsPinned(otherPin), ""); err != nil {
			t.Fatal(err)
		}
		_, _ = e.store.Revoke(ctx, tok.ID)
	})
	t.Run("config does not read clients.d", func(t *testing.T) {
		text, tok := e.token("east", []string{"east"})
		if err := e.reload(tlsPinned, clientsPinned(otherPin), ""); err != nil {
			t.Fatal(err)
		}
		_, err := c.Join(ctx, text, "")
		if !client.IsCode(err, client.CodeJoinUnavailable) || e.state(tok.ID) != tokens.StateActive {
			t.Fatalf("%v, token %s", err, e.state(tok.ID))
		}
		if err := e.reload(tlsPinned, joinInclude+clientsPinned(otherPin), ""); err != nil {
			t.Fatal(err)
		}
		// and now the very same token works
		if _, err := c.Join(ctx, text, "east"); err != nil {
			t.Fatalf("join after the config was fixed: %v", err)
		}
		if _, err := c.List(ctx); err != nil {
			t.Fatal(err)
		}
	})
	if got := dirFiles(t, filepath.Join(e.dir, "clients.d")); len(got) != 1 || got[0] != "east.yaml" {
		t.Fatalf("clients.d: %v", got)
	}
}

func asErr(err error, target **client.Error) {
	if ce, ok := err.(*client.Error); ok {
		*target = ce
		return
	}
	*target = &client.Error{}
}

// Without an active token nothing differs from an agent without the join
// endpoint, in every TLS mode: a stranger is cut off before TLS, an unknown
// key from an allowed address fails the handshake.
func TestJoinInactiveChangesNothing(t *testing.T) {
	for name, m := range map[string]struct{ tls, clients string }{
		"pinned": {tlsPinned, joinInclude + clientsPinned(otherPin)},
		"mixed":  {tlsMixedPinned, joinInclude + clientsMixed(otherPin)},
		"ca":     {tlsCA, joinInclude + clientsCA},
	} {
		t.Run(name, func(t *testing.T) {
			e := newJoinEnv(t, m.tls, m.clients, api.JoinOptions{})
			cert, key, _ := e.newKey("east")
			pair, _ := tls.LoadX509KeyPair(cert, key)
			used, _ := e.token("used", []string{"used"})
			if name != "ca" {
				c := e.pinnedClient(cert, key, e.agentPin)
				if _, err := c.Join(context.Background(), used, ""); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(filepath.Join(e.dir, "clients.d", "used.yaml")); err != nil {
					t.Fatal(err)
				}
				if err := e.reloader.Reload("test"); err != nil {
					t.Fatal(err)
				}
			}
			e.token("expired", []string{"expired"})
			e.now.add(2 * time.Hour)
			if name == "ca" {
				// In ca mode even an active token opens nothing.
				e.token("active", []string{"active"})
			}
			rejected := func(what string) {
				t.Helper()
				e.handshakeFails(&pair)
				if st, _, _ := e.rawReq(cert, key, http.MethodPost, "/v1/join", joinBody(used, "")); st != 0 {
					t.Fatalf("%s: join answered HTTP %d", what, st)
				}
			}
			// from an address outside allowed_sources: closed before TLS
			rejected("a stranger")
			if !strings.Contains(e.logs.String(), "rejected: source address not allowed") {
				t.Fatal("the connection was not closed by the source filter")
			}
			// from an allowed address: the handshake fails as always
			e.baseYAML = strings.Replace(e.baseYAML, "allowed_sources: [192.0.2.0/24]", "allowed_sources: [127.0.0.0/8]", 1)
			if err := e.reload(m.tls, m.clients, ""); err != nil {
				t.Fatal(err)
			}
			rejected("an unknown key")
			if !strings.Contains(e.logs.String(), "rejected: client not allowed") && name != "ca" {
				t.Fatal("the handshake was not rejected by identity")
			}
			if strings.Contains(e.logs.String(), `"op":"join","remote":"127.0.0.1","result":"error"`) {
				t.Fatal("the join endpoint was reached")
			}
		})
	}
}

// mixed mode: a key registers by fingerprint, next to CA clients.
func TestJoinMixed(t *testing.T) {
	e := newJoinEnv(t, tlsMixedPinned, joinInclude+clientsMixed(otherPin), api.JoinOptions{})
	ctx := context.Background()
	cert, key, _ := e.newKey("east")
	c := e.pinnedClient(cert, key, e.agentPin)
	text, _ := e.token("east", []string{"east"})
	// A CA certificate with a URI nobody listed is unknown too: only join.
	forged := e.clientCA.issue(t, "x", []string{"spiffe://x/unlisted"}, false, time.Now().Add(time.Hour))
	e.write("forged.crt", forged.certPEM)
	e.write("forged.key", forged.keyPEM)
	if st, code, _ := e.rawReq(e.path("forged.crt"), e.path("forged.key"), http.MethodGet, "/v1/peers", ""); st != http.StatusForbidden || code != client.CodeForbiddenSource {
		t.Fatalf("an unlisted CA certificate: %d %s", st, code)
	}
	if _, err := c.Join(ctx, text, "east"); err != nil {
		t.Fatal(err)
	}
	_, k := fake.GenKey()
	if _, err := c.Put(ctx, slot("east/egress-0"), client.PutRequest{PublicKey: k}); err != nil {
		t.Fatal(err)
	}
}

// An unknown client from an address that allowed_sources has as well gets
// the usual 403 on every path but join.
func TestJoinUnknownFromAllowedSource(t *testing.T) {
	e := newPinnedJoinEnv(t)
	e.baseYAML = strings.Replace(e.baseYAML, "allowed_sources: [192.0.2.0/24]", "allowed_sources: [127.0.0.0/8]", 1)
	if err := e.reload(tlsPinned, joinInclude+clientsPinned(otherPin), ""); err != nil {
		t.Fatal(err)
	}
	cert, key, _ := e.newKey("east")
	text, _ := e.token("east", []string{"east"})
	for _, rq := range [][2]string{{http.MethodGet, "/v1/peers"}, {http.MethodGet, "/v1/server"}, {http.MethodPut, "/v1/peers/east/egress-0"}} {
		if st, code, _ := e.rawReq(cert, key, rq[0], rq[1], ""); st != http.StatusForbidden || code != client.CodeUnauthenticated {
			t.Fatalf("%s %s: %d %s", rq[0], rq[1], st, code)
		}
	}
	if e.fk.CallCount() != 0 {
		t.Fatal("an unknown client reached the server commands")
	}
	if _, err := e.pinnedClient(cert, key, e.agentPin).Join(context.Background(), text, ""); err != nil {
		t.Fatal(err)
	}
}

func TestJoinRateLimit(t *testing.T) {
	e := newJoinEnv(t, tlsPinned, joinInclude+clientsPinned(otherPin), api.JoinOptions{RatePerMinute: 1, RateBurst: 3})
	cert, key, _ := e.newKey("east")
	text, tok := e.token("east", []string{"east"})
	for i := range 3 {
		if st, code, _ := e.rawReq(cert, key, http.MethodPost, "/v1/join", joinBody("bnj_guess", "")); code != client.CodeInvalidJoinToken {
			t.Fatalf("attempt %d: %d %s", i, st, code)
		}
	}
	// the limit holds even for the right token
	if st, code, _ := e.rawReq(cert, key, http.MethodPost, "/v1/join", joinBody(text, "")); st != http.StatusTooManyRequests || code != client.CodeRateLimited {
		t.Fatalf("over the limit: %d %s", st, code)
	}
	if e.state(tok.ID) != tokens.StateActive {
		t.Fatal("a limited request consumed the token")
	}
}

// Two keys present one token at the same moment: one becomes the client.
func TestJoinConcurrent(t *testing.T) {
	e := newPinnedJoinEnv(t)
	text, _ := e.token("east", []string{"east"})
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for i := range 6 {
		cert, key, _ := e.newKey("k" + string(rune('a'+i)))
		wg.Add(1)
		go func() {
			defer wg.Done()
			st, code, _ := e.rawReq(cert, key, http.MethodPost, "/v1/join", joinBody(text, ""))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case st == http.StatusOK:
				won++
			case st == 0, code == client.CodeInvalidJoinToken, code == client.CodeForbiddenSource,
				st == http.StatusForbidden && code == client.CodeUnauthenticated:
				// lost the race: the token is used (or, a moment later, no token
				// opens the door for this address any more: an address outside
				// allowed_sources is refused as a source, one inside it as an
				// unknown client)
			default:
				t.Errorf("HTTP %d %s", st, code)
			}
		}()
	}
	wg.Wait()
	if won != 1 {
		t.Fatalf("winners: %d", won)
	}
	if _, err := config.Load(e.cfgPath); err != nil {
		t.Fatalf("the config after the race: %v", err)
	}
}

// A reload that fails right after the registration must not use the token up:
// the registration is taken back and the retry of the controller goes through.
func TestJoinReloadFailureKeepsToken(t *testing.T) {
	e := newPinnedJoinEnv(t)
	ctx := context.Background()
	cert, key, pin := e.newKey("east")
	c := e.pinnedClient(cert, key, e.agentPin)
	text, tok := e.token("east", []string{"east"})
	file := filepath.Join(e.dir, "clients.d", "east.yaml")

	e.reloadFails.Store(1)
	if _, err := c.Join(ctx, text, ""); !client.IsCode(err, client.CodeInternal) {
		t.Fatalf("join with a failing reload: %v", err)
	}
	if got := e.state(tok.ID); got != tokens.StateActive {
		t.Fatalf("token after a failed reload: %s, want active", got)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("the client file of a failed registration stayed: %v", err)
	}
	if !strings.Contains(e.logs.String(), `"rolled_back":true`) {
		t.Fatal("no log record about the rollback")
	}
	// The cause is gone: the same token works.
	res, err := c.Join(ctx, text, "")
	if err != nil || res.Name != "east" {
		t.Fatalf("retry: %+v %v", res, err)
	}
	if got := e.state(tok.ID); got != tokens.StateUsed {
		t.Fatalf("token after the retry: %s", got)
	}
	if _, err := c.List(ctx); err != nil {
		t.Fatalf("list after the retry: %v", err)
	}
	l, _ := e.store.List()
	if l[0].UsedBy != pin.String() {
		t.Fatalf("%+v", l[0])
	}
}
