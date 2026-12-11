package webui

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/webui/uiconfig"
)

// getWith is a GET with extra headers.
func (e *env) getWith(c *http.Client, path string, hdr map[string]string) (*http.Response, string) {
	e.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, e.ts.URL+path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func (e *env) setLangCookie(c *http.Client, l string) {
	u, _ := url.Parse(e.ts.URL)
	c.Jar.SetCookies(u, []*http.Cookie{{Name: i18n.CookieName, Value: l, Path: "/"}})
}

// The page language: ?lang= (remembered in the cookie), then the cookie, then
// Accept-Language, then the controller language (EGRESS_LANG, config).
func TestLanguageSelection(t *testing.T) {
	t.Setenv(i18n.EnvVar, "")
	cfg := testConfig()
	src := newSource(scenario(t, "ok"), cfg)
	e := newEnv(t, src)
	isRU := func(body string) bool { return strings.Contains(body, `<html lang="ru">`) && hasCyrillic(body) }
	isEN := func(body string) bool { return strings.Contains(body, `<html lang="en">`) && !hasCyrillic(body) }

	// Default: English, with Content-Language and Vary.
	c := newClient(t)
	resp, body := e.get(c, "/login")
	if !isEN(body) || resp.Header.Get("Content-Language") != "en" {
		t.Fatalf("default: %q\n%s", resp.Header.Get("Content-Language"), body)
	}
	if v := strings.Join(resp.Header.Values("Vary"), ","); !strings.Contains(v, "Accept-Language") || !strings.Contains(v, "Cookie") {
		t.Errorf("Vary: %q", v)
	}
	// Accept-Language.
	if resp, body := e.getWith(c, "/login", map[string]string{"Accept-Language": "ru-RU,ru;q=0.9,en;q=0.5"}); !isRU(body) || resp.Header.Get("Content-Language") != "ru" ||
		!strings.Contains(body, ruExpect().Login["submit"]) {
		t.Errorf("Accept-Language ru: %q", resp.Header.Get("Content-Language"))
	}
	// The switch: ?lang=ru sets the cookie and redirects to the page without the parameter.
	resp, _ = e.get(c, "/login?lang=ru")
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("switch: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	var ck string
	for _, v := range resp.Header.Values("Set-Cookie") {
		if strings.HasPrefix(v, i18n.CookieName+"=") {
			ck = v
		}
	}
	if !strings.HasPrefix(ck, i18n.CookieName+"=ru") || !strings.Contains(ck, "Path=/") {
		t.Fatalf("language cookie: %q", ck)
	}
	// The cookie wins over Accept-Language.
	if _, body := e.getWith(c, "/login", map[string]string{"Accept-Language": "en"}); !isRU(body) {
		t.Error("cookie must win over Accept-Language")
	}
	// ?lang= wins over the cookie (and an unsupported value is ignored).
	if _, body := e.getWith(c, "/api/session?lang=en", nil); hasCyrillic(body) {
		t.Error("?lang=en")
	}
	if resp, _ := e.get(c, "/login?lang=xx"); resp.StatusCode != http.StatusOK {
		t.Errorf("unsupported ?lang: %d", resp.StatusCode)
	}

	// Errors are in the page language.
	resp, body = e.login(c, "wrong")
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, ruExpect().Login["wrong_password"]) {
		t.Errorf("Russian wrong password: %d\n%s", resp.StatusCode, body)
	}
	// After login the page is Russian too, and English again after the switch.
	e.mustLogin(c)
	if _, body := e.get(c, "/"); !isRU(body) || !strings.Contains(body, ruExpect().Login["page"]) {
		t.Error("Russian page")
	}
	if resp, _ := e.get(c, "/?lang=en"); resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		t.Errorf("switch on the page: %d", resp.StatusCode)
	}
	if _, body := e.get(c, "/"); !isEN(body) {
		i := strings.IndexFunc(body, func(r rune) bool { return r >= 0x400 && r <= 0x4ff })
		t.Errorf("English page after the switch: …%s…", body[max(0, i-100):min(len(body), i+100)])
	}
	// API: the report and the configuration in the request language.
	_, rep := e.get(c, "/api/report?lang=ru")
	if !hasCyrillic(rep) {
		t.Error("Russian /api/report")
	}
	if _, cfgJSON := e.get(c, "/api/config?lang=ru"); !strings.Contains(cfgJSON, ruExpect().Login["config_redacted_set"]) {
		t.Errorf("Russian /api/config: %s", cfgJSON)
	}

	// The controller language is the last fallback: config "language", then EGRESS_LANG over it.
	ruCfg := testConfig()
	ruCfg.Language = "ru"
	e2 := newEnv(t, newSource(scenario(t, "ok"), ruCfg))
	if _, body := e2.get(newClient(t), "/login"); !isRU(body) {
		t.Error("controller language ru")
	}
	if _, body := e2.getWith(newClient(t), "/login", map[string]string{"Accept-Language": "en"}); !isEN(body) {
		t.Error("Accept-Language over the controller language")
	}
	t.Setenv(i18n.EnvVar, "en")
	if _, body := e2.get(newClient(t), "/login"); !isEN(body) {
		t.Error("EGRESS_LANG over the config")
	}
}

// Rate-limit and "sign-in impossible" texts are translated too.
func TestLoginErrorsRussian(t *testing.T) {
	t.Setenv(i18n.EnvVar, "")
	e := newEnv(t, newSource(scenario(t, "ok"), testConfig()))
	c := newClient(t)
	e.setLangCookie(c, "ru")
	for range freeFails + 1 {
		e.login(c, "no")
	}
	resp, body := e.login(c, testPassword)
	if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(body, ruExpect().Login["rate"]) {
		t.Errorf("rate limit: %d\n%s", resp.StatusCode, body)
	}
	e.s.creds = credCache{}
	e.src.setUI(func(u *uiconfig.Config) { u.PasswordHash = "" })
	e.clk.Add(credsRecheck)
	if resp, body := e.get(c, "/login"); resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, ruExpect().Login["unusable"]) {
		t.Errorf("unusable: %d\n%s", resp.StatusCode, body)
	}
}

// Every WebSocket connection gets snapshots in its own language; the hub
// builds one snapshot per language in use and never mixes them.
func TestWSPerLanguage(t *testing.T) {
	t.Setenv(i18n.EnvVar, "")
	src := newSource(scenario(t, "ok"), testConfig())
	e := newEnv(t, src)
	clients := map[i18n.Lang]*http.Client{}
	conns := map[i18n.Lang]*websocket.Conn{}
	for _, l := range i18n.Supported {
		c := newClient(t)
		e.mustLogin(c)
		e.setLangCookie(c, string(l))
		conn, _, err := e.dial(c, e.ts.URL, "1")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.CloseNow() })
		clients[l], conns[l] = c, conn
	}
	check := func(stage string) {
		t.Helper()
		for l, conn := range conns {
			m := readMsg(t, conn, 5*time.Second)
			secs, _ := m["sections"].(map[string]any)
			head, _ := secs["head"].(string)
			b, _ := json.Marshal(m)
			if l == i18n.RU && !hasCyrillic(head) {
				t.Errorf("%s: %s connection got a non-Russian snapshot", stage, l)
			}
			if l == i18n.EN && hasCyrillic(string(b)) {
				t.Errorf("%s: %s connection got Cyrillic", stage, l)
			}
		}
	}
	check("connect")
	if got := src.asked(); !slices.Contains(got, i18n.EN) || !slices.Contains(got, i18n.RU) {
		t.Errorf("languages asked: %v", got)
	}
	e.clk.Add(2 * minInterval)
	src.update(func(r *controller.Report) { makeCritical(r) })
	check("update")

	// The fallback poll follows the cookie too.
	_, body := e.get(clients[i18n.RU], "/api/state")
	var m stateMsg
	if err := json.Unmarshal([]byte(body), &m); err != nil || !hasCyrillic(m.Sections["head"]) {
		t.Errorf("Russian /api/state: %v", err)
	}
	_, body = e.get(clients[i18n.EN], "/api/state")
	if hasCyrillic(body) {
		t.Error("English /api/state has Cyrillic")
	}
}

// Close reasons are in the connection language; "bye" reasons stay codes.
func TestWSByeReasons(t *testing.T) {
	t.Setenv(i18n.EnvVar, "")
	e := newEnv(t, newSource(scenario(t, "ok"), testConfig()))
	c := newClient(t)
	e.mustLogin(c)
	e.setLangCookie(c, "ru")
	conn, _, err := e.dial(c, e.ts.URL, "1")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()
	readMsg(t, conn, 5*time.Second)
	e.s.closeConns(nil, "shutdown")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		_, b, err := conn.Read(ctx)
		if err != nil {
			var ce websocket.CloseError
			if !errors.As(err, &ce) || ce.Code != closeShutdown || !hasCyrillic(ce.Reason) {
				t.Fatalf("close: %v", err)
			}
			break
		}
		if strings.Contains(string(b), `"bye"`) && !strings.Contains(string(b), `"reason":"shutdown"`) {
			t.Fatalf("bye: %s", b)
		}
	}
}
