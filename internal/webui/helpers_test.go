package webui

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/webui/uiconfig"
)

// testPassword is the UI password in tests (non-ASCII on purpose).
const testPassword = "correct-password-for-tests-\u00e9\u00df"

// testHash is bcrypt with the lowest cost: tests are fast.
var testHash = func() string {
	h, err := bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	if err != nil {
		panic(err)
	}
	return string(h)
}()

// testSecret is the session signing key in tests (32+ bytes).
const testSecret = "SESSION-SECRET-0123456789abcdef-0123456789"

// fakeSource is a fake controller: the report and the configuration are
// changed by the test. The report is kept in English; in Russian it is the
// same report with its texts translated (ruReport), or an explicit Russian
// report (ru) when the scenario has one (testdata/fleet/*.ru.json).
type fakeSource struct {
	mu    sync.Mutex
	rep   controller.Report
	ru    *controller.Report
	ch    chan struct{}
	cfg   *controller.Config
	langs []i18n.Lang // languages asked for, in order (tests of the hub)
}

func newSource(rep controller.Report, cfg *controller.Config) *fakeSource {
	return &fakeSource{rep: rep, ch: make(chan struct{}), cfg: cfg}
}

// newScenarioSource is a source over a named scenario in both languages.
func newScenarioSource(t testing.TB, name string, cfg *controller.Config) *fakeSource {
	f := newSource(scenario(t, name), cfg)
	if fleet, ok := strings.CutPrefix(name, "fleet-"); ok {
		if ru, native := loadFleet(t, fleet, i18n.RU); native {
			f.ru = &ru
		}
	}
	return f
}

func (f *fakeSource) ReportAndWait(l i18n.Lang) (controller.Report, <-chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.langs = append(f.langs, l)
	src := f.rep
	if l == i18n.RU && f.ru != nil {
		src = *f.ru
	}
	// A deep copy through JSON: the test may keep changing its report.
	var cp controller.Report
	b, _ := json.Marshal(src)
	_ = json.Unmarshal(b, &cp)
	if l == i18n.RU {
		cp = ruReport(cp)
	}
	return cp, f.ch
}

// asked lists the languages the source was asked for.
func (f *fakeSource) asked() []i18n.Lang {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.langs)
}

// replace swaps in the reports of another source (the stand), applying fn to
// each, as after a poll cycle.
func (f *fakeSource) replace(next *fakeSource, fn func(r *controller.Report)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rep, f.ru = next.rep, next.ru
	fn(&f.rep)
	if f.ru != nil {
		fn(f.ru)
	}
	close(f.ch)
	f.ch = make(chan struct{})
}

func (f *fakeSource) CurrentConfig() *controller.Config {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cfg
}

// update applies a new report, as after a poll cycle.
func (f *fakeSource) update(fn func(r *controller.Report)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(&f.rep)
	if f.ru != nil {
		fn(f.ru)
	}
	close(f.ch)
	f.ch = make(chan struct{})
}

// setUI sets a new configuration (as after a reload: a new pointer).
func (f *fakeSource) setUI(fn func(u *uiconfig.Config)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *f.cfg
	ui := *cp.UI
	fn(&ui)
	cp.UI = &ui
	f.cfg = &cp
}

func loadReport(t testing.TB, name string) controller.Report {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var r controller.Report
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// testConfig is a controller configuration with the UI enabled.
func testConfig() *controller.Config {
	cfg := controller.DefaultConfig()
	cfg.Discovery.Static = []string{"127.0.0.1:19090"}
	cfg.UI = &uiconfig.Config{
		Enabled: true, Listen: "127.0.0.1:0", Title: "demo",
		PasswordHash: testHash, SessionSecret: testSecret,
	}
	cfg.UI.ApplyDefaults()
	return &cfg
}

// clock is a controlled clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type env struct {
	t    *testing.T
	src  *fakeSource
	s    *Server
	ts   *httptest.Server
	clk  *clock
	logs *syncBuf
}

type syncBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// newEnv runs the UI over a fake source on an httptest server.
func newEnv(t *testing.T, src *fakeSource) *env {
	t.Helper()
	clk := &clock{t: time.Now().UTC().Truncate(time.Second)}
	logs := &syncBuf{}
	s := New(src, Options{
		Log:      slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Hostname: "egress-controller-test-0", Now: clk.Now,
	})
	s.failDelay = 0
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &env{t: t, src: src, s: s, ts: ts, clk: clk, logs: logs}
}

// secondReplica is the second controller replica: its own process (its own
// Server), the same configuration, no shared storage.
func (e *env) secondReplica() *env {
	e.t.Helper()
	s := New(e.src, Options{Log: slog.New(slog.NewJSONHandler(io.Discard, nil)), Hostname: "egress-controller-test-1", Now: e.clk.Now})
	s.failDelay = 0
	ts := httptest.NewServer(s.Handler())
	e.t.Cleanup(ts.Close)
	return &env{t: e.t, src: e.src, s: s, ts: ts, clk: e.clk, logs: e.logs}
}

func newClient(t *testing.T) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

var csrfRe = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func (e *env) get(c *http.Client, path string) (*http.Response, string) {
	e.t.Helper()
	resp, err := c.Get(e.ts.URL + path)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

// loginForm returns the CSRF token from the login page.
func (e *env) loginForm(c *http.Client) string {
	e.t.Helper()
	resp, body := e.get(c, "/login")
	m := csrfRe.FindStringSubmatch(body)
	if resp.StatusCode != http.StatusOK || m == nil {
		e.t.Fatalf("login page: %d\n%s", resp.StatusCode, body)
	}
	return m[1]
}

func (e *env) post(c *http.Client, path string, form url.Values, hdr map[string]string) (*http.Response, string) {
	e.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, e.ts.URL+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", e.ts.URL)
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

// login signs the client in; returns the response to the POST.
func (e *env) login(c *http.Client, pw string) (*http.Response, string) {
	e.t.Helper()
	csrf := e.loginForm(c)
	return e.post(c, "/login", url.Values{"csrf": {csrf}, "password": {pw}}, nil)
}

func (e *env) mustLogin(c *http.Client) {
	e.t.Helper()
	resp, body := e.login(c, testPassword)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		e.t.Fatalf("login: %d %s\n%s", resp.StatusCode, resp.Header.Get("Location"), body)
	}
}

// sessionCookieOf returns the session cookie from the client's jar.
func (e *env) sessionCookieOf(c *http.Client) *http.Cookie {
	u, _ := url.Parse(e.ts.URL)
	for _, ck := range c.Jar.Cookies(u) {
		if ck.Name == sessionCookie {
			return ck
		}
	}
	return nil
}

func bcryptHash(pw string) (string, error) {
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.MinCost)
	return string(h), err
}

func b64(b []byte) string  { return base64.RawURLEncoding.EncodeToString(b) }
func hexs(b []byte) string { return hex.EncodeToString(b) }

func discardLog() *slog.Logger { return slog.New(slog.NewJSONHandler(io.Discard, nil)) }

// ruTexts maps the English texts of the test reports to Russian: pairs of
// testdata/status-ok.json and status-ok.ru.json (same structure), plus the
// texts of the scenario builders (testdata/scenarios.ru.json). Only fields
// known to carry human text are translated (machine values such as states
// may look like words).
var ruTexts = sync.OnceValues(func() (map[string]string, map[string]bool) {
	texts, fields := map[string]string{}, map[string]bool{}
	var extra struct {
		Fields []string          `json:"fields"`
		Texts  map[string]string `json:"texts"`
	}
	if b, err := os.ReadFile("testdata/scenarios.ru.json"); err == nil {
		if err := json.Unmarshal(b, &extra); err != nil {
			panic(err)
		}
	}
	for _, f := range extra.Fields {
		fields[f] = true
	}
	for k, v := range extra.Texts {
		texts[k] = v
	}
	var en, ru any
	for name, dst := range map[string]*any{"status-ok.json": &en, "status-ok.ru.json": &ru} {
		b, err := os.ReadFile("testdata/" + name)
		if err != nil {
			panic(err)
		}
		if err := json.Unmarshal(b, dst); err != nil {
			panic(err)
		}
	}
	pairTexts(en, ru, "", texts, fields)
	return texts, fields
})

// pairTexts records the strings that differ between two reports of the same
// structure, and the field names they are in.
func pairTexts(en, ru any, field string, texts map[string]string, fields map[string]bool) {
	switch a := en.(type) {
	case map[string]any:
		b, _ := ru.(map[string]any)
		for k, v := range a {
			pairTexts(v, b[k], k, texts, fields)
		}
	case []any:
		b, _ := ru.([]any)
		for i, v := range a {
			if i < len(b) {
				pairTexts(v, b[i], field, texts, fields)
			}
		}
	case string:
		if b, ok := ru.(string); ok && b != a {
			texts[a], fields[field] = b, true
		}
	}
}

// ruReport is rep with its human texts in Russian (see ruTexts); a text with
// no translation stays as is.
func ruReport(rep controller.Report) controller.Report {
	texts, fields := ruTexts()
	b, _ := json.Marshal(rep)
	var tree any
	_ = json.Unmarshal(b, &tree)
	var walk func(v any, field string) any
	walk = func(v any, field string) any {
		switch x := v.(type) {
		case map[string]any:
			for k, e := range x {
				x[k] = walk(e, k)
			}
		case []any:
			for i, e := range x {
				x[i] = walk(e, field)
			}
		case string:
			if r, ok := texts[x]; ok && fields[field] {
				return r
			}
		}
		return v
	}
	tree = walk(tree, "")
	b, _ = json.Marshal(tree)
	var out controller.Report
	_ = json.Unmarshal(b, &out)
	return out
}

// scenarioIn is a scenario report in language l.
func scenarioIn(t testing.TB, name string, l i18n.Lang) (rep controller.Report, native bool) {
	if fleet, ok := strings.CutPrefix(name, "fleet-"); ok {
		return loadFleet(t, fleet, l)
	}
	rep = scenario(t, name)
	if l == i18n.RU {
		rep = ruReport(rep)
	}
	return rep, true
}
