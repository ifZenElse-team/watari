package webui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/webui/uiconfig"
)

// loginWith signs in with extra request headers and returns the Set-Cookie
// line of the session cookie.
func (e *env) loginWith(c *http.Client, hdr map[string]string) string {
	e.t.Helper()
	csrf := e.loginForm(c)
	resp, body := e.post(c, "/login", url.Values{"csrf": {csrf}, "password": {testPassword}}, hdr)
	if resp.StatusCode != http.StatusSeeOther {
		e.t.Fatalf("login: %d\n%s", resp.StatusCode, body)
	}
	for _, v := range resp.Header.Values("Set-Cookie") {
		if strings.HasPrefix(v, sessionCookie+"=") {
			return v
		}
	}
	e.t.Fatal("no session cookie")
	return ""
}

// ui.secure_cookies: always sets Secure with no proxy information at all,
// never leaves it out even behind a trusted HTTPS proxy, auto follows the
// trusted proxy.
func TestSecureCookiesSetting(t *testing.T) {
	https := map[string]string{"X-Forwarded-Proto": "https"}
	cases := []struct {
		name    string
		mode    string
		trusted bool
		hdr     map[string]string
		secure  bool
	}{
		{"auto, plain HTTP", "", false, nil, false},
		{"auto, trusted HTTPS proxy", uiconfig.SecureCookiesAuto, true, https, true},
		{"auto, untrusted proxy", uiconfig.SecureCookiesAuto, false, https, false},
		{"always, plain HTTP", uiconfig.SecureCookiesAlways, false, nil, true},
		{"always, untrusted proxy", uiconfig.SecureCookiesAlways, false, https, true},
		{"never, trusted HTTPS proxy", uiconfig.SecureCookiesNever, true, https, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.UI.SecureCookies = tc.mode
			if tc.trusted {
				cfg.UI.TrustedProxies = []string{"127.0.0.1/32"}
			}
			e := newEnv(t, newSource(scenario(t, "ok"), cfg))
			sc := e.loginWith(newClient(t), tc.hdr)
			if got := strings.Contains(sc, "; Secure"); got != tc.secure {
				t.Errorf("Secure=%v, want %v: %s", got, tc.secure, sc)
			}
		})
	}
	for _, bad := range []string{"yes", "Always", "true"} {
		c := uiconfig.Config{Enabled: true, Password: "long-password", SecureCookies: bad}
		c.ApplyDefaults()
		found := false
		for _, err := range c.Validate(":9090") {
			found = found || strings.Contains(err.Error(), "ui.secure_cookies")
		}
		if !found {
			t.Errorf("secure_cookies %q accepted", bad)
		}
	}
}

// In the auto mode a login that came through an HTTPS proxy outside
// ui.trusted_proxies is logged once, with the proxy address and the setting
// to change; a trusted proxy, plain HTTP and the always mode are silent.
func TestUntrustedProxyWarning(t *testing.T) {
	const marker = "not in ui.trusted_proxies"
	https := map[string]string{"X-Forwarded-Proto": "https"}

	e := newEnv(t, newSource(scenario(t, "ok"), testConfig()))
	e.loginWith(newClient(t), nil)
	if strings.Contains(e.logs.String(), marker) {
		t.Fatal("warning on plain HTTP")
	}
	e.loginWith(newClient(t), https)
	e.loginWith(newClient(t), https)
	logs := e.logs.String()
	if n := strings.Count(logs, marker); n != 1 {
		t.Fatalf("warning logged %d times, want once:\n%s", n, logs)
	}
	if !strings.Contains(logs, `"proxy":"127.0.0.1"`) || !strings.Contains(logs, "spec.ui.trustedProxies") {
		t.Errorf("the warning does not say what to set:\n%s", logs)
	}

	for name, change := range map[string]func(*controller.Config){
		"trusted": func(c *controller.Config) { c.UI.TrustedProxies = []string{"127.0.0.1"} },
		"always":  func(c *controller.Config) { c.UI.SecureCookies = uiconfig.SecureCookiesAlways },
	} {
		cfg := testConfig()
		change(cfg)
		e := newEnv(t, newSource(scenario(t, "ok"), cfg))
		e.loginWith(newClient(t), https)
		if strings.Contains(e.logs.String(), marker) {
			t.Errorf("%s: warning logged", name)
		}
	}
}

// shareLogouts makes replica e deliver its logouts to the given replicas.
func (e *env) shareLogouts(to ...*env) {
	e.s.opt.Replicas = func(context.Context) ([]string, error) {
		urls := []string{e.ts.URL} // itself too, as with the headless Service
		for _, o := range to {
			urls = append(urls, o.ts.URL)
		}
		return urls, nil
	}
}

func (e *env) logout(c *http.Client) {
	e.t.Helper()
	_, page := e.get(c, "/")
	m := csrfRe.FindStringSubmatch(page)
	if m == nil {
		e.t.Fatal("no logout CSRF")
	}
	if resp, _ := e.post(c, "/logout", url.Values{"csrf": {m[1]}}, nil); resp.StatusCode != http.StatusSeeOther {
		e.t.Fatalf("logout: %d", resp.StatusCode)
	}
}

// A logout on one replica ends the session on the other one as well: a
// cookie copied before the logout is refused there.
func TestLogoutSharedWithReplicas(t *testing.T) {
	e := newEnv(t, newSource(scenario(t, "ok"), testConfig()))
	e2 := e.secondReplica()
	e.shareLogouts(e2)
	c := newClient(t)
	e.mustLogin(c)
	stolen := e.sessionCookieOf(c)
	other := newClient(t)
	u2, _ := url.Parse(e2.ts.URL)
	other.Jar.SetCookies(u2, []*http.Cookie{stolen})
	if resp, _ := e2.get(other, "/api/state"); resp.StatusCode != http.StatusOK {
		t.Fatalf("second replica before the logout: %d", resp.StatusCode)
	}
	// A page open on the second replica is closed by the logout.
	conn, _, err := e2.dial(other, e2.ts.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()

	e.logout(c)
	e.s.bg.Wait() // the deliveries are done

	if resp, _ := e2.get(other, "/api/state"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("second replica after the logout: %d, want 401", resp.StatusCode)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		if _, _, err := conn.Read(ctx); err != nil {
			if ctx.Err() != nil {
				t.Fatal("the WebSocket on the second replica stayed open")
			}
			break
		}
	}
	// Another session is not affected.
	c3 := newClient(t)
	e2.mustLogin(c3)
	if resp, _ := e2.get(c3, "/api/state"); resp.StatusCode != http.StatusOK {
		t.Fatalf("another session: %d", resp.StatusCode)
	}
}

// The revocation endpoint accepts only messages signed with the session key:
// nobody without the key can end someone's session, and a message cannot ask
// to remember an id for longer than a session lives.
func TestRevokeEndpointNeedsTheKey(t *testing.T) {
	e := newEnv(t, newSource(scenario(t, "ok"), testConfig()))
	c := newClient(t)
	e.mustLogin(c)
	ui := e.src.CurrentConfig().UI
	cr, _ := e.s.creds.get(ui, e.clk.Now())
	sess, _, err := e.s.checkSession(requestWithCookie(e, c), true)
	if err != nil {
		t.Fatal(err)
	}
	until := sess.issued.Add(ui.SessionTTL.D())
	post := func(body string) int {
		resp, err := http.Post(e.ts.URL+revokePath, "text/plain", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	good := encodeRevocation(cr.key, sess.id, until)
	for name, body := range map[string]string{
		"empty":          "",
		"junk":           "abc.def",
		"another key":    encodeRevocation([]byte("another-key-another-key-another-key"), sess.id, until),
		"cut signature":  good[:len(good)-4],
		"far future":     encodeRevocation(cr.key, sess.id, e.clk.Now().Add(30*24*time.Hour)),
		"oversized body": strings.Repeat("a", maxRevokeBody+10),
	} {
		if code := post(body); code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", name, code)
		}
	}
	if resp, _ := e.get(c, "/api/state"); resp.StatusCode != http.StatusOK {
		t.Fatalf("the session was ended by a forged message: %d", resp.StatusCode)
	}
	if code := post(good); code != http.StatusNoContent {
		t.Fatalf("signed message: %d", code)
	}
	if code := post(good); code != http.StatusNoContent {
		t.Fatalf("repeated message: %d", code)
	}
	if resp, _ := e.get(c, "/api/state"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("after the signed message: %d, want 401", resp.StatusCode)
	}
}

func requestWithCookie(e *env, c *http.Client) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(e.sessionCookieOf(c))
	return r
}

// An unreachable replica is retried and then reported in the log; the logout
// itself is not held up.
func TestLogoutReplicaUnreachable(t *testing.T) {
	old := revokeAttempts
	revokeAttempts = []time.Duration{0, time.Millisecond}
	t.Cleanup(func() { revokeAttempts = old })
	e := newEnv(t, newSource(scenario(t, "ok"), testConfig()))
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	e.s.opt.Replicas = func(context.Context) ([]string, error) { return []string{deadURL}, nil }
	c := newClient(t)
	e.mustLogin(c)
	e.logout(c)
	e.s.bg.Wait()
	if logs := e.logs.String(); !strings.Contains(logs, "logout not delivered to a replica") || !strings.Contains(logs, deadURL) {
		t.Fatalf("no warning about the unreachable replica:\n%s", logs)
	}
}

// vanishingSource gives the ui block to the first reader after arm() and
// none to everyone after it: a reload that removes the block while a request
// is being served.
type vanishingSource struct {
	*fakeSource
	mu    sync.Mutex
	armed bool
	left  int
}

func (v *vanishingSource) arm() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.armed, v.left = true, 1
}

func (v *vanishingSource) CurrentConfig() *controller.Config {
	cfg := v.fakeSource.CurrentConfig()
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.armed {
		return cfg
	}
	if v.left > 0 {
		v.left--
		return cfg
	}
	cp := *cfg
	cp.UI = nil
	return &cp
}

// A request that passed the "UI enabled" check is served to the end with the
// configuration it started with: a reload removing the ui block in between
// does not crash the handler.
func TestConfigRemovedWhileServing(t *testing.T) {
	src := &vanishingSource{fakeSource: newSource(scenario(t, "ok"), testConfig())}
	e := newEnv(t, src.fakeSource)
	e.s.src = src
	c := newClient(t)
	csrf := e.loginForm(c)

	src.arm()
	resp, body := e.post(c, "/login", url.Values{"csrf": {csrf}, "password": {testPassword}}, nil)
	if resp.StatusCode != http.StatusSeeOther || e.sessionCookieOf(c) == nil {
		t.Fatalf("login while the block disappears: %d\n%s", resp.StatusCode, body)
	}
	for _, p := range []string{"/", "/api/session", "/api/state", "/api/config"} {
		src.arm()
		if resp, body := e.get(c, p); resp.StatusCode != http.StatusOK {
			t.Errorf("%s while the block disappears: %d\n%s", p, resp.StatusCode, body)
		}
	}
	src.arm()
	_ = e.loginForm(newClient(t)) // the login page
	// Once the block is gone for good, the UI says it is disabled.
	src.mu.Lock()
	src.left = 0
	src.mu.Unlock()
	if resp, _ := e.get(c, "/"); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("without the block: %d, want 503", resp.StatusCode)
	}
}
