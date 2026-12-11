package webui

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/webui/uiconfig"
)

// --- login ---

func TestLoginOKAndWrong(t *testing.T) {
	e := newEnv(t, newSource(scenario(t, "ok"), testConfig()))
	c := newClient(t)

	// Without a session: the page redirects to login, the API and the app's static files answer 401.
	if resp, _ := e.get(c, "/"); resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("/ without a session: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	for _, p := range []string{"/api/state", "/api/report", "/api/config", "/api/session", "/static/app.js", "/ws"} {
		if resp, _ := e.get(c, p); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s without a session: %d", p, resp.StatusCode)
		}
	}
	// The login page's static files need no session.
	if resp, _ := e.get(c, "/static/style.css"); resp.StatusCode != http.StatusOK {
		t.Errorf("style.css: %d", resp.StatusCode)
	}

	resp, body := e.login(c, "not-this-one")
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "Wrong password") {
		t.Fatalf("wrong password: %d\n%s", resp.StatusCode, body)
	}
	if e.sessionCookieOf(c) != nil {
		t.Fatal("session after a wrong password")
	}
	e.mustLogin(c)
	resp, body = e.get(c, "/")
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "Instance × server") {
		t.Fatalf("page: %d", resp.StatusCode)
	}
	ck := e.sessionCookieOf(c)
	if ck == nil {
		t.Fatal("no session cookie")
	}
	logs := e.logs.String()
	if !strings.Contains(logs, "web UI: failed login") || !strings.Contains(logs, "web UI: login") {
		t.Errorf("login log:\n%s", logs)
	}
	if strings.Contains(logs, testPassword) || strings.Contains(logs, "not-this-one") {
		t.Error("password in the log")
	}
	// Already signed in — /login leads to the main page.
	if resp, _ := e.get(c, "/login"); resp.StatusCode != http.StatusSeeOther {
		t.Errorf("/login with a session: %d", resp.StatusCode)
	}
}

func TestLoginCookieFlags(t *testing.T) {
	cfg := testConfig()
	cfg.UI.TrustedProxies = []string{"127.0.0.1/32"}
	e := newEnv(t, newSource(scenario(t, "ok"), cfg))
	c := newClient(t)
	csrf := e.loginForm(c)
	req, _ := http.NewRequest(http.MethodPost, e.ts.URL+"/login", strings.NewReader(url.Values{"csrf": {csrf}, "password": {testPassword}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", e.ts.URL)
	req.Header.Set("X-Forwarded-Proto", "https")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	var sc string
	for _, v := range resp.Header.Values("Set-Cookie") {
		if strings.HasPrefix(v, sessionCookie+"=") {
			sc = v
		}
	}
	for _, want := range []string{"HttpOnly", "SameSite=Strict", "Secure", "Path=/"} {
		if !strings.Contains(sc, want) {
			t.Errorf("cookie without %s: %s", want, sc)
		}
	}
}

func TestLoginCSRF(t *testing.T) {
	e := newEnv(t, newSource(scenario(t, "ok"), testConfig()))
	c := newClient(t)
	csrf := e.loginForm(c)
	cases := []struct {
		name string
		form url.Values
		hdr  map[string]string
	}{
		{"no token", url.Values{"password": {testPassword}}, nil},
		{"foreign token", url.Values{"csrf": {"x" + csrf}, "password": {testPassword}}, nil},
		{"foreign Origin", url.Values{"csrf": {csrf}, "password": {testPassword}}, map[string]string{"Origin": "https://evil.example"}},
		{"Origin null", url.Values{"csrf": {csrf}, "password": {testPassword}}, map[string]string{"Origin": "null"}},
		{"cross-site request", url.Values{"csrf": {csrf}, "password": {testPassword}}, map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": ""}},
	}
	for _, tc := range cases {
		resp, _ := e.post(c, "/login", tc.form, tc.hdr)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: %d", tc.name, resp.StatusCode)
		}
	}
	// Without the CSRF cookie (another browser) — refused too.
	other := newClient(t)
	if resp, _ := e.post(other, "/login", url.Values{"csrf": {csrf}, "password": {testPassword}}, nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("without cookie: %d", resp.StatusCode)
	}
	if e.sessionCookieOf(c) != nil {
		t.Fatal("session issued without CSRF")
	}
}

func TestLoginRateLimitPerClient(t *testing.T) {
	e := newEnv(t, newSource(scenario(t, "ok"), testConfig()))
	c := newClient(t)
	for i := range freeFails {
		if resp, _ := e.login(c, "no"); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d", i+1, resp.StatusCode)
		}
	}
	// The fourth failure starts a 1 s pause; the fifth right away gets 429 even with the right password.
	if resp, _ := e.login(c, "no"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("4th: %d", resp.StatusCode)
	}
	resp, body := e.login(c, testPassword)
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" || !strings.Contains(body, "Try again in") {
		t.Fatalf("after the pause: %d %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	// The pause grows: after it and one more failure — 2 s.
	e.clk.Add(1100 * time.Millisecond)
	if resp, _ := e.login(c, "no"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("after the pause: %d", resp.StatusCode)
	}
	e.clk.Add(1100 * time.Millisecond)
	if resp, _ := e.login(c, testPassword); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("the pause must grow to 2 s: %d", resp.StatusCode)
	}
	e.clk.Add(time.Second)
	e.mustLogin(c)
	// A successful login resets the count.
	if st := e.s.lim.per[clientKey(netip.MustParseAddr("127.0.0.1"))]; st != nil {
		t.Errorf("count not reset: %+v", st)
	}
}

func TestLoginRateLimitGlobal(t *testing.T) {
	cfg := testConfig()
	cfg.UI.TrustedProxies = []string{"127.0.0.1"}
	e := newEnv(t, newSource(scenario(t, "ok"), cfg))
	c := newClient(t)
	code := 0
	for i := range globalBurst + 1 {
		// Every attempt comes "from another address" (behind a trusted proxy).
		csrf := e.loginForm(c)
		resp, _ := e.post(c, "/login", url.Values{"csrf": {csrf}, "password": {"no"}},
			map[string]string{"X-Forwarded-For": "198.51.100." + strconv.Itoa(i+1)})
		code = resp.StatusCode
	}
	if code != http.StatusTooManyRequests {
		t.Fatalf("per-replica limit: %d", code)
	}
	if !strings.Contains(e.logs.String(), `"global":true`) {
		t.Error("no per-replica limit in the log")
	}
}

// --- sessions ---

func TestSessionExpiry(t *testing.T) {
	cfg := testConfig()
	cfg.UI.SessionTTL = uiconfig.Duration(2 * time.Hour)
	cfg.UI.IdleTimeout = uiconfig.Duration(10 * time.Minute)
	e := newEnv(t, newSource(scenario(t, "ok"), cfg))
	c := newClient(t)
	e.mustLogin(c)

	// Activity extends it: a request every 9 minutes keeps the session alive longer than idle.
	for range 5 {
		e.clk.Add(9 * time.Minute)
		if resp, _ := e.get(c, "/api/session"); resp.StatusCode != http.StatusOK {
			t.Fatalf("extension: %d", resp.StatusCode)
		}
	}
	// Inactivity longer than idle_timeout — signed out.
	e.clk.Add(11 * time.Minute)
	if resp, _ := e.get(c, "/api/session"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("inactivity: %d", resp.StatusCode)
	}

	// Absolute lifetime: activity does not extend past session_ttl.
	c2 := newClient(t)
	e.mustLogin(c2)
	for range 14 {
		e.clk.Add(9 * time.Minute)
		_, _ = e.get(c2, "/api/session")
	}
	if resp, _ := e.get(c2, "/"); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("after session_ttl: %d", resp.StatusCode)
	}
}

func TestSessionLogout(t *testing.T) {
	e := newEnv(t, newSource(scenario(t, "ok"), testConfig()))
	c := newClient(t)
	e.mustLogin(c)
	old := e.sessionCookieOf(c)
	_, page := e.get(c, "/")
	m := csrfRe.FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no logout CSRF")
	}
	// Without the right token — refused (a foreign page cannot sign out).
	if resp, _ := e.post(c, "/logout", url.Values{"csrf": {"x"}}, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("logout without token: %d", resp.StatusCode)
	}
	resp, _ := e.post(c, "/logout", url.Values{"csrf": {m[1]}}, nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("logout: %d", resp.StatusCode)
	}
	if e.sessionCookieOf(c) != nil {
		t.Fatal("cookie not deleted")
	}
	// The old token (if someone kept it) is no longer accepted by this replica.
	c2 := newClient(t)
	u, _ := url.Parse(e.ts.URL)
	c2.Jar.SetCookies(u, []*http.Cookie{old})
	if resp, _ := e.get(c2, "/api/state"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("token after logout: %d", resp.StatusCode)
	}
}

// The second controller replica accepts the first one's session without shared storage.
func TestSessionSecondReplica(t *testing.T) {
	e := newEnv(t, newSource(scenario(t, "ok"), testConfig()))
	e2 := e.secondReplica()
	c := newClient(t)
	e.mustLogin(c)
	ck := e.sessionCookieOf(c)
	c2 := newClient(t)
	u, _ := url.Parse(e2.ts.URL)
	c2.Jar.SetCookies(u, []*http.Cookie{ck})
	resp, body := e2.get(c2, "/")
	// The answering replica's name comes from its report (controller.replica);
	// the replicas share the source in the test, so the name is the same.
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "egress-controller-7d9f-x2k4q") {
		t.Fatalf("second replica: %d", resp.StatusCode)
	}
	// A replica with another signing key does not accept it.
	cfg := testConfig()
	cfg.UI.SessionSecret = strings.Repeat("z", 40)
	e3 := newEnv(t, newSource(scenario(t, "ok"), cfg))
	c3 := newClient(t)
	u3, _ := url.Parse(e3.ts.URL)
	c3.Jar.SetCookies(u3, []*http.Cookie{ck})
	if resp, _ := e3.get(c3, "/api/state"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("foreign key: %d", resp.StatusCode)
	}
}

// A password (and key) change invalidates all sessions.
func TestSessionPasswordChange(t *testing.T) {
	src := newSource(scenario(t, "ok"), testConfig())
	e := newEnv(t, src)
	e2 := e.secondReplica()
	c := newClient(t)
	e.mustLogin(c)
	ck := e.sessionCookieOf(c)
	newHash, _ := bcryptHash("another-password-twelve")
	src.setUI(func(u *uiconfig.Config) { u.PasswordHash = newHash })
	e.clk.Add(credsRecheck)
	if resp, _ := e.get(c, "/api/state"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("after the password change (replica 1): %d", resp.StatusCode)
	}
	c2 := newClient(t)
	u, _ := url.Parse(e2.ts.URL)
	c2.Jar.SetCookies(u, []*http.Cookie{ck})
	if resp, _ := e2.get(c2, "/api/state"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("after the password change (replica 2): %d", resp.StatusCode)
	}
	if resp, _ := e.login(newClient(t), testPassword); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old password: %d", resp.StatusCode)
	}
}

// password_file: a hash or a plain password; re-read on the fly; empty —
// sign-in impossible.
func TestPasswordFile(t *testing.T) {
	dir := t.TempDir()
	pf := filepath.Join(dir, "password")
	sf := filepath.Join(dir, "session-secret")
	must(t, os.WriteFile(pf, []byte(testHash+"\n"), 0o600))
	must(t, os.WriteFile(sf, []byte(testSecret+"\n"), 0o600))
	cfg := testConfig()
	cfg.UI.PasswordHash, cfg.UI.SessionSecret = "", ""
	cfg.UI.PasswordFile, cfg.UI.SessionSecretFile = pf, sf
	e := newEnv(t, newSource(scenario(t, "ok"), cfg))
	c := newClient(t)
	e.mustLogin(c)

	// A plain password in the secret file.
	must(t, os.WriteFile(pf, []byte("plain-password-in-secret\n"), 0o600))
	e.clk.Add(credsRecheck)
	if resp, _ := e.get(c, "/api/state"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old session after the file change: %d", resp.StatusCode)
	}
	if resp, _ := e.login(newClient(t), "plain-password-in-secret"); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login with the plain password from the file: %d", resp.StatusCode)
	}
	// An empty file — sign-in impossible (503), the form is disabled.
	must(t, os.WriteFile(pf, []byte("\n"), 0o600))
	e.clk.Add(credsRecheck)
	resp, body := e.get(newClient(t), "/login")
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "Sign-in is not possible") {
		t.Fatalf("empty file: %d", resp.StatusCode)
	}
	// A short signing key — the same.
	must(t, os.WriteFile(pf, []byte(testHash), 0o600))
	must(t, os.WriteFile(sf, []byte("short"), 0o600))
	e.clk.Add(credsRecheck)
	if resp, _ := e.get(newClient(t), "/login"); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("short key: %d", resp.StatusCode)
	}
}

// --- WebSocket ---

func (e *env) dial(c *http.Client, origin, v string) (*websocket.Conn, *http.Response, error) {
	u := "ws" + strings.TrimPrefix(e.ts.URL, "http") + "/ws?v=" + v
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h := http.Header{}
	if origin != "" {
		h.Set("Origin", origin)
	}
	conn, resp, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPClient: c, HTTPHeader: h})
	if conn != nil {
		conn.SetReadLimit(8 << 20)
	}
	return conn, resp, err
}

func readMsg(t *testing.T, conn *websocket.Conn, d time.Duration) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	_, b, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestWSAuthAndOrigin(t *testing.T) {
	e := newEnv(t, newSource(scenario(t, "ok"), testConfig()))
	c := newClient(t)
	if _, resp, err := e.dial(c, e.ts.URL, "1"); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("without a session: %v %v", err, resp)
	}
	e.mustLogin(c)
	for _, o := range []string{"https://evil.example", "", "null"} {
		if _, resp, err := e.dial(c, o, "1"); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Errorf("Origin %q: %v", o, err)
		}
	}
	// Another protocol version — closed with code 4003.
	conn, _, err := e.dial(c, e.ts.URL, "999")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = conn.Read(context.Background())
	if websocket.CloseStatus(err) != closeProtocol {
		t.Fatalf("protocol version: %v", err)
	}
}

func TestWSSnapshotAndChange(t *testing.T) {
	src := newSource(scenario(t, "ok"), testConfig())
	e := newEnv(t, src)
	c := newClient(t)
	e.mustLogin(c)
	conn, _, err := e.dial(c, e.ts.URL, "1")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()
	m := readMsg(t, conn, 5*time.Second)
	if m["type"] != "state" || m["v"] != float64(ProtocolVersion) || m["verdict"] != "ok" {
		t.Fatalf("snapshot: %v %v %v", m["type"], m["v"], m["verdict"])
	}
	secs, _ := m["sections"].(map[string]any)
	for _, s := range sections {
		if _, ok := secs[s]; !ok {
			t.Errorf("no section %s", s)
		}
	}
	if rep, _ := m["report"].(map[string]any); rep == nil || rep["schema_version"] != float64(3) {
		t.Fatal("no report")
	}
	// A change — a new message (coalescing: not before minInterval by the server clock).
	e.clk.Add(2 * minInterval)
	src.update(func(r *controller.Report) { makeCritical(r) })
	m = readMsg(t, conn, 5*time.Second)
	if m["verdict"] != "critical" || !strings.Contains(m["sections"].(map[string]any)["head"].(string), "CRITICAL") {
		t.Fatalf("after the change: %v", m["verdict"])
	}
}

func TestWSLimitAndLogout(t *testing.T) {
	cfg := testConfig()
	cfg.UI.MaxConnections = 1
	e := newEnv(t, newSource(scenario(t, "ok"), cfg))
	c := newClient(t)
	e.mustLogin(c)
	conn, _, err := e.dial(c, e.ts.URL, "1")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()
	readMsg(t, conn, 5*time.Second)
	if _, resp, err := e.dial(c, e.ts.URL, "1"); err == nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("connection limit: %v", err)
	}
	// Logout closes the connection with code 4001 (to the login page).
	_, page := e.get(c, "/")
	csrf := csrfRe.FindStringSubmatch(page)[1]
	if resp, _ := e.post(c, "/logout", url.Values{"csrf": {csrf}}, nil); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("logout: %d", resp.StatusCode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		_, b, err := conn.Read(ctx)
		if err != nil {
			if websocket.CloseStatus(err) != closeSession {
				t.Fatalf("close: %v", err)
			}
			break
		}
		if !strings.Contains(string(b), `"bye"`) && !strings.Contains(string(b), `"state"`) {
			t.Fatalf("message: %s", b)
		}
	}
	// The slot is free again.
	deadline := time.Now().Add(2 * time.Second)
	for e.s.wsCount.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := e.s.wsCount.Load(); n != 0 {
		t.Fatalf("connections after logout: %d", n)
	}
}

// The fallback poll: the same message structure; without a session — 401 JSON.
func TestPollFallback(t *testing.T) {
	e := newEnv(t, newSource(scenario(t, "degraded"), testConfig()))
	c := newClient(t)
	resp, body := e.get(c, "/api/state")
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, `"login"`) {
		t.Fatalf("without a session: %d %s", resp.StatusCode, body)
	}
	e.mustLogin(c)
	resp, body = e.get(c, "/api/state")
	var m stateMsg
	if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(body), &m) != nil {
		t.Fatalf("poll: %d", resp.StatusCode)
	}
	if m.Type != "state" || m.V != ProtocolVersion || m.Verdict != "degraded" || len(m.Sections) != len(sections) || len(m.Report) == 0 {
		t.Fatalf("poll message: %+v", m.Type)
	}
	if m.Server.Replica != "egress-controller-7d9f-x2k4q" || m.Server.Role != controller.RoleLeader || m.Server.ConfigHash == "" {
		t.Errorf("replica: %+v", m.Server)
	}
}

// --- sanitized configuration and the secrets guard ---

func TestSanitizedConfig(t *testing.T) {
	cfg := testConfig()
	cfg.Alert.TokenFile = "/etc/egress-telegram/token"
	cfg.Accounts = &controller.Accounts{Cluster: "demo", TLS: controller.AccountsTLS{KeyFile: "/etc/tls/tls.key"}}
	tree := sanitizeConfig(i18n.EN, cfg)
	j, _ := json.Marshal(treeJSON(i18n.EN, tree))
	s := string(j)
	for _, bad := range []string{testHash, testSecret} {
		if strings.Contains(s, bad) {
			t.Fatalf("secret in the configuration: %s", s)
		}
	}
	for _, want := range []string{`"token_file":"/etc/egress-telegram/token"`, `"key_file":"/etc/tls/tls.key"`, `"password_hash":"hidden (set)"`, `"session_secret":"hidden (set)"`, `"password":"not set"`, `"listen":"127.0.0.1:0"`} {
		if !strings.Contains(s, want) {
			t.Errorf("no %s in %s", want, s)
		}
	}
	// The same marks in Russian.
	j, _ = json.Marshal(treeJSON(i18n.RU, sanitizeConfig(i18n.RU, cfg)))
	if want := `"password_hash":"` + ruExpect().Login["config_redacted_set"] + `"`; !strings.Contains(string(j), want) {
		t.Errorf("no %s in %s", want, j)
	}
	for k, want := range map[string]bool{
		"password": true, "password_hash": true, "session_secret": true, "api_token": true, "private_key": true, "key": true,
		"password_file": false, "key_file": false, "token_file": false, "public_key": true, "listen": false, "chat_id": false,
	} {
		if secretKey(k) != want {
			t.Errorf("secretKey(%q) = %v", k, !want)
		}
	}
}

// Guard: no served page, file or message contains the password, the hash,
// the session signing key (or the key derived from it), or the bot token.
func TestNoSecretsAnywhere(t *testing.T) {
	dir := t.TempDir()
	const botToken = "123456:BOT-TOKEN-SECRET-xyz"
	tok := filepath.Join(dir, "token")
	must(t, os.WriteFile(tok, []byte(botToken), 0o600))
	// The scaling ServiceAccount token (scaling block) — only its path is in the configuration.
	const saToken = "eyJhbGciOiJSUzI1NiJ9.SA-TOKEN-SECRET.sig"
	saTok := filepath.Join(dir, "sa-token")
	must(t, os.WriteFile(saTok, []byte(saToken), 0o600))
	cfg := testConfig()
	cfg.Alert.Enabled, cfg.Alert.TokenFile, cfg.Alert.ChatID = true, tok, "-100123"
	cfg.Scaling = &controller.Scaling{Mode: controller.ScaleFixed, Count: 3, StatefulSet: "egress",
		Kubernetes: controller.KubeAPI{TokenFile: saTok, CAFile: "/var/run/ca.crt"}}
	src := newSource(scenario(t, "critical"), cfg)
	e := newEnv(t, src)
	c := newClient(t)
	e.mustLogin(c)
	cr, _ := e.s.creds.get(cfg.UI, e.clk.Now())
	secrets := []string{testPassword, testHash, testSecret, botToken, saToken,
		string(cr.key), b64(cr.key), hexs(cr.key)}

	var everything strings.Builder
	for _, p := range []string{"/login", "/", "/api/state", "/api/report", "/api/config", "/api/session", "/static/app.js", "/static/style.css", "/static/favicon.svg"} {
		resp, body := e.get(c, p)
		if resp.StatusCode != http.StatusOK && p != "/login" {
			t.Errorf("%s: %d", p, resp.StatusCode)
		}
		everything.WriteString(body)
		for k, v := range resp.Header {
			if k != "Set-Cookie" {
				everything.WriteString(strings.Join(v, " "))
			}
		}
	}
	conn, _, err := e.dial(c, e.ts.URL, "1")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()
	m := readMsg(t, conn, 5*time.Second)
	b, _ := json.Marshal(m)
	everything.Write(b)
	out := everything.String()
	for _, s := range secrets {
		if s != "" && strings.Contains(out, s) {
			t.Fatalf("secret %q.. in the UI responses", s[:min(6, len(s))])
		}
	}
	// Public keys of the instances (not a secret) are shown.
	if !strings.Contains(out, src.rep.Tunnels[0].Account.PublicKey) {
		t.Error("no public key")
	}
	if strings.Contains(e.logs.String(), testPassword) {
		t.Error("password in the log")
	}
	// The path to the ServiceAccount token is shown (not a secret), its contents are not.
	if !strings.Contains(out, saTok) {
		t.Error("no scaling.kubernetes.token_file path in the configuration")
	}
}

// --- headers ---

func TestSecurityHeaders(t *testing.T) {
	e := newEnv(t, newSource(scenario(t, "ok"), testConfig()))
	resp, body := e.get(newClient(t), "/login")
	h := resp.Header
	csp := h.Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "script-src 'self'", "style-src 'self'", "frame-ancestors 'none'", "form-action 'self'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP without %s: %s", want, csp)
		}
	}
	if strings.Contains(csp, "unsafe") {
		t.Errorf("CSP with unsafe: %s", csp)
	}
	for k, v := range map[string]string{"X-Frame-Options": "DENY", "X-Content-Type-Options": "nosniff", "Referrer-Policy": "same-origin"} {
		if h.Get(k) != v {
			t.Errorf("%s: %q", k, h.Get(k))
		}
	}
	// No external resources and no inline scripts/styles.
	for _, bad := range []string{"http://", "https://", "<style", "style=\"", "onclick", "onload"} {
		if strings.Contains(body, bad) {
			t.Errorf("the login page contains %q", bad)
		}
	}
	// A big form body — refused.
	c := newClient(t)
	csrf := e.loginForm(c)
	resp, _ = e.post(c, "/login", url.Values{"csrf": {csrf}, "password": {strings.Repeat("x", 10000)}}, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("big body: %d", resp.StatusCode)
	}
}

// --- enabling and disabling ---

func freePort(t *testing.T) string {
	t.Helper()
	ls, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := ls.Addr().String()
	_ = ls.Close()
	return a
}

func TestDisabledDoesNotListen(t *testing.T) {
	addr := freePort(t)
	cfg := testConfig()
	cfg.UI.Enabled, cfg.UI.Listen = false, addr
	src := newSource(scenario(t, "ok"), cfg)
	s := New(src, Options{Log: discardLog(), WatchInterval: 20 * time.Millisecond})
	s.Start()
	defer s.Shutdown(context.Background())
	if s.Addr() != "" {
		t.Fatalf("disabled UI listens on %s", s.Addr())
	}
	if conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Fatal("port open")
	}
	// Without the ui block — the same.
	cfg2 := controller.DefaultConfig()
	s2 := New(newSource(scenario(t, "ok"), &cfg2), Options{Log: discardLog()})
	s2.Start()
	defer s2.Shutdown(context.Background())
	if s2.Addr() != "" {
		t.Fatal("port open without the ui block")
	}

	// Enabling on the fly opens the port; disabling closes it.
	src.setUI(func(u *uiconfig.Config) { u.Enabled = true })
	waitFor(t, func() bool { return s.Addr() == addr })
	resp, err := http.Get("http://" + addr + "/login")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("after enabling: %v", err)
	}
	_ = resp.Body.Close()
	src.setUI(func(u *uiconfig.Config) { u.Enabled = false })
	waitFor(t, func() bool { return s.Addr() == "" })
	if conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Fatal("port open after disabling")
	}
}

func waitFor(t *testing.T, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
