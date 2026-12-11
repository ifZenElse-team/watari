// Package webui is the web UI of the egress controller: a read-only view of
// the state (everything in /status and the effective configuration without
// secrets) with live updates over WebSocket. It is enabled by the ui block of
// the controller configuration, listens on its own address, and login is by a
// single password.
//
// The UI changes nothing: it has no endpoint that changes the state of egress
// or the controller (except the viewer's own login, logout and language
// preference).
//
// Language: every page, message and error is rendered in the viewer's
// language — ?lang=, then the egress_lang cookie (set by the switch in the
// page header), then Accept-Language, then the controller language
// (EGRESS_LANG, "language" of the controller config, English).
package webui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/webui/uiconfig"
)

// Source is where the UI gets its data (the controller; a fake in tests).
type Source interface {
	// ReportAndWait returns the report with its human texts in language l and
	// a channel closed after the next poll cycle.
	ReportAndWait(l i18n.Lang) (controller.Report, <-chan struct{})
	// CurrentConfig is the effective configuration (after a reload, the new one).
	CurrentConfig() *controller.Config
}

// Options are the UI parameters.
type Options struct {
	Log *slog.Logger
	// Hostname is the name of this controller replica (pod name); "" — os.Hostname.
	Hostname string
	// Now is the clock (tests); nil — time.Now.
	Now func() time.Time
	// WatchInterval is how often to check the configuration (enabled,
	// address, warnings); 0 — 1 s.
	WatchInterval time.Duration
	// Replicas returns the UI base URLs ("http://host:port") of the
	// controller replicas a logout is shared with (tests); nil — the
	// addresses behind replicas.dns with the port of ui.listen.
	Replicas func(ctx context.Context) ([]string, error)
}

// Server is the web UI of one controller replica.
type Server struct {
	src  Source
	opt  Options
	log  *slog.Logger
	now  func() time.Time
	tmpl templateSet
	dict map[i18n.Lang]json.RawMessage // ui.js.* entries per language

	creds   credCache
	lim     *limiter
	revoked revocations
	// Sharing logouts with the other replicas (revoke.go): the background
	// deliveries, their context (cancelled by Shutdown) and the HTTP client.
	bg       sync.WaitGroup
	bgCtx    context.Context
	bgStop   context.CancelFunc
	peerHTTP *http.Client
	// proxyWarned: the "proxy is not in ui.trusted_proxies" warning was logged.
	proxyWarned atomic.Bool
	hub         hub
	// bcrypt — at most two password checks at a time (controller CPU).
	bcrypt chan struct{}
	// failDelay is the delay of the answer to a wrong password (tests shorten it).
	failDelay time.Duration

	wsCount atomic.Int64
	connsMu sync.Mutex
	conns   map[*wsConn]struct{}

	mu        sync.Mutex
	srv       *http.Server
	bound     string // ui.listen the port was opened with
	addr      string // actual address
	listenErr string
	warnedFor string // ui.listen whose change was already warned about
	lastCfg   *controller.Config
	lastWarn  string
	lastCred  string

	stop chan struct{}
	done chan struct{}
}

// New creates the UI over a source; the port is opened in Start if ui.enabled.
func New(src Source, opt Options) *Server {
	if opt.Log == nil {
		opt.Log = slog.New(slog.NewJSONHandler(os.Stdout, nil)).With("component", "webui")
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Hostname == "" {
		opt.Hostname, _ = os.Hostname()
	}
	if opt.WatchInterval == 0 {
		opt.WatchInterval = time.Second
	}
	s := &Server{
		src: src, opt: opt, log: opt.Log, now: opt.Now,
		lim: newLimiter(), bcrypt: make(chan struct{}, 2), conns: map[*wsConn]struct{}{}, failDelay: failDelay,
	}
	s.bgCtx, s.bgStop = context.WithCancel(context.Background())
	// Replicas are addressed directly: no proxy from the environment, no
	// redirects, no connection reuse to pods that come and go.
	s.peerHTTP = &http.Client{
		Timeout:       3 * time.Second,
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true, ResponseHeaderTimeout: 3 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	s.tmpl = parseTemplates(s.now)
	s.dict = map[i18n.Lang]json.RawMessage{}
	for _, l := range i18n.Supported {
		s.dict[l] = jsDict(l)
	}
	s.hub.s = s
	return s
}

// Start checks the configuration at once and then every WatchInterval: the UI
// is enabled and disabled on the fly; a change of ui.listen applies after a
// restart. A failure to open the port does not stop the controller: it is
// logged and retried.
func (s *Server) Start() {
	s.stop, s.done = make(chan struct{}), make(chan struct{})
	s.apply()
	go func() {
		defer close(s.done)
		t := time.NewTicker(s.opt.WatchInterval)
		defer t.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-t.C:
				s.apply()
			}
		}
	}()
}

// Shutdown closes the port and all connections.
func (s *Server) Shutdown(ctx context.Context) {
	if s.stop != nil {
		close(s.stop)
		<-s.done
	}
	s.bgStop()
	s.bg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeLocked(ctx, "shutdown")
}

// Addr is the actual address of the UI; "" — the port is not open.
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addr
}

func (s *Server) uiConfig() *uiconfig.Config {
	if c := s.src.CurrentConfig(); c != nil && c.UI != nil {
		return c.UI
	}
	return nil
}

// uiKey is the context key of the ui block a request is served with.
type uiKey struct{}

// ui is the ui block of the request: read once when the request arrives
// (secure) and used until the answer, so a reload that removes or changes
// the block in between cannot leave a handler with half of each (or with
// none: the handlers rely on it being there). Never nil behind secure.
func (s *Server) ui(r *http.Request) *uiconfig.Config {
	if ui, _ := r.Context().Value(uiKey{}).(*uiconfig.Config); ui != nil {
		return ui
	}
	return s.uiConfig()
}

// serverLang is the controller language: EGRESS_LANG, then "language" of
// the controller config, then English — the last fallback of a page.
func (s *Server) serverLang() i18n.Lang {
	lang := ""
	if c := s.src.CurrentConfig(); c != nil {
		lang = c.Language
	}
	return i18n.ServiceLang(lang)
}

// lang is the language of a request (?lang=, cookie, Accept-Language,
// controller language).
func (s *Server) lang(r *http.Request) i18n.Lang {
	return i18n.FromUIRequest(r, s.serverLang())
}

func (s *Server) title(cfg *controller.Config) string {
	if cfg != nil && cfg.UI != nil && cfg.UI.Title != "" {
		return cfg.UI.Title
	}
	return "egress"
}

// apply opens or closes the port according to the configuration; warnings go to the log.
func (s *Server) apply() {
	cfg := s.src.CurrentConfig()
	ui := (*uiconfig.Config)(nil)
	if cfg != nil {
		ui = cfg.UI
	}
	want := ui != nil && ui.Enabled
	s.mu.Lock()
	defer s.mu.Unlock()

	if cfg != s.lastCfg {
		s.lastCfg = cfg
		if want {
			if w := strings.Join(ui.Warnings(), "\n"); w != s.lastWarn {
				s.lastWarn = w
				for _, line := range ui.Warnings() {
					s.log.Warn("web UI configuration warning", "warning", line)
				}
			}
		}
	}
	if want {
		c, _ := s.creds.get(ui, s.now())
		msg := ""
		if c.err != nil {
			msg = c.err.Error()
		}
		if msg != s.lastCred {
			if msg != "" {
				s.log.Error("web UI: login impossible", "error", msg)
			} else if s.lastCred != "" {
				s.log.Info("web UI: password readable again, login possible")
			}
			s.lastCred = msg
		}
	}

	switch {
	case !want && s.srv != nil:
		s.log.Info("web UI disabled in the configuration, port closed", "listen", s.addr)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		s.closeLocked(ctx, "disabled")
		cancel()
	case want && s.srv == nil:
		s.openLocked(ui)
	case want && ui.Listen != s.bound && ui.Listen != s.warnedFor:
		s.warnedFor = ui.Listen
		s.log.Warn("ui.listen changed, applies after a controller restart", "listen", s.bound, "new_listen", ui.Listen)
	}
}

func (s *Server) openLocked(ui *uiconfig.Config) {
	ls, err := net.Listen("tcp", ui.Listen)
	if err != nil {
		if err.Error() != s.listenErr {
			s.listenErr = err.Error()
			s.log.Error("web UI: port not opened, retrying", "listen", ui.Listen, "error", err)
		}
		return
	}
	s.listenErr = ""
	s.srv = &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
		// WriteTimeout is not set: WebSocket has its own deadline per
		// message; ordinary responses get theirs in secure.
	}
	s.bound, s.addr, s.warnedFor = ui.Listen, ls.Addr().String(), ""
	srv := s.srv
	go func() { _ = srv.Serve(ls) }()
	s.log.Info("web UI started", "listen", s.addr, "password_source", ui.PasswordSource())
}

func (s *Server) closeLocked(ctx context.Context, reason string) {
	if s.srv == nil {
		return
	}
	s.closeConns(nil, reason)
	_ = s.srv.Shutdown(ctx)
	s.srv, s.addr, s.bound = nil, "", ""
}

// Handler is the UI routes. Without a session only the login page and its
// styles are available.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login", s.handleLoginPage)
	mux.HandleFunc("POST /login", s.handleLogin)
	mux.HandleFunc("POST /logout", s.auth(s.handleLogout))
	mux.HandleFunc("GET /{$}", s.handlePage)
	mux.HandleFunc("GET /api/state", s.auth(s.handleState))
	mux.HandleFunc("GET /api/report", s.auth(s.handleReport))
	mux.HandleFunc("GET /api/config", s.auth(s.handleConfig))
	mux.HandleFunc("GET /api/session", s.auth(s.handleSession))
	mux.HandleFunc("GET /ws", s.handleWS)
	mux.HandleFunc("POST "+revokePath, s.handleRevoke)
	static, _ := fs.Sub(staticFS, "static")
	files := http.FileServerFS(static)
	mux.HandleFunc("GET /static/{file}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("file")
		if !publicStatic[name] {
			if _, ok := s.session(w, r, true); !ok {
				http.Error(w, i18n.T(s.lang(r), "ui.err.login_required"), http.StatusUnauthorized)
				return
			}
		}
		w.Header().Set("Cache-Control", "no-cache")
		http.StripPrefix("/static/", files).ServeHTTP(w, r)
	})
	return s.secure(mux)
}

// publicStatic is the static content of the login page (no session needed).
var publicStatic = map[string]bool{"style.css": true, "favicon.svg": true}

// secure sets the security headers and the response deadline, refuses
// requests while the UI is disabled, and applies the language switch.
func (s *Server) secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		host := r.Host
		if !validHost(host) {
			host = ""
		}
		connect := "'self'"
		if host != "" {
			connect += " ws://" + host + " wss://" + host
		}
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; "+
			"connect-src "+connect+"; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		// same-origin, not no-referrer: with no-referrer the browser sends
		// Origin: null from forms and the login form origin check would not
		// work; the address never goes to other sites.
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), interest-cohort=()")
		ui := s.uiConfig()
		if ui == nil || !ui.Enabled {
			http.Error(w, i18n.T(s.lang(r), "ui.err.disabled"), http.StatusServiceUnavailable)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), uiKey{}, ui))
		if s.switchLang(w, r) {
			return
		}
		if r.URL.Path != "/ws" {
			rc := http.NewResponseController(w)
			_ = rc.SetWriteDeadline(time.Now().Add(15 * time.Second))
		}
		next.ServeHTTP(w, r)
	})
}

// switchLang handles the language switch: GET / or /login with a supported
// ?lang= remembers the choice in the egress_lang cookie and redirects to the
// same page without the parameter. It only sets the viewer's preference —
// nothing in the system changes. Reports whether it answered.
func (s *Server) switchLang(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet || (r.URL.Path != "/" && r.URL.Path != "/login") {
		return false
	}
	v := r.URL.Query().Get(i18n.QueryParam)
	if v == "" {
		return false
	}
	l, ok := i18n.Parse(v)
	if !ok {
		return false
	}
	_, https := s.clientInfo(r)
	http.SetCookie(w, &http.Cookie{
		Name: i18n.CookieName, Value: string(l), Path: "/", MaxAge: langCookieAge,
		HttpOnly: true, Secure: secureCookie(s.ui(r), https), SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, r.URL.Path, http.StatusSeeOther)
	return true
}

// langCookieAge is how long the language choice is remembered (a year).
const langCookieAge = 365 * 24 * 3600

// validHost reports whether Host is fit for CSP (a name or address with a port, no junk).
func validHost(h string) bool {
	if h == "" || len(h) > 255 {
		return false
	}
	for _, r := range h {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(".-:[]", r)
		if !ok {
			return false
		}
	}
	return true
}

// clientInfo is the client address and whether the request is HTTPS (taking
// trusted proxies into account).
func (s *Server) clientInfo(r *http.Request) (netip.Addr, bool) {
	ap, _ := netip.ParseAddrPort(r.RemoteAddr)
	addr := ap.Addr().Unmap()
	https := r.TLS != nil
	ui := s.ui(r)
	if ui == nil || !s.trusted(ui, addr) {
		return addr, https
	}
	if p := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]); p != "" {
		https = strings.EqualFold(p, "https")
	}
	// X-Forwarded-For from right to left: the first untrusted address is the client.
	var hops []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(v, ",")...)
	}
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break
		}
		addr = a.Unmap()
		if !s.trusted(ui, addr) {
			break
		}
	}
	return addr, https
}

// secureCookie decides the Secure attribute of the UI cookies:
// ui.secure_cookies always / never, or (auto) whether the request is HTTPS
// as far as this replica can tell — its own TLS, or X-Forwarded-Proto of a
// trusted proxy.
func secureCookie(ui *uiconfig.Config, https bool) bool {
	if ui != nil {
		switch ui.SecureCookies {
		case uiconfig.SecureCookiesAlways:
			return true
		case uiconfig.SecureCookiesNever:
			return false
		}
	}
	return https
}

// warnUntrustedProxy logs once, in the auto mode, that a login came through
// a TLS-terminating proxy this replica does not trust: the session cookie is
// then set without Secure and every client is counted as the proxy's address
// by the login attempt limit. The log line names the address to add.
func (s *Server) warnUntrustedProxy(ui *uiconfig.Config, r *http.Request) {
	if ui.SecureCookies == uiconfig.SecureCookiesAlways || ui.SecureCookies == uiconfig.SecureCookiesNever || r.TLS != nil {
		return
	}
	proto := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])
	if !strings.EqualFold(proto, "https") {
		return
	}
	ap, _ := netip.ParseAddrPort(r.RemoteAddr)
	addr := ap.Addr().Unmap()
	if s.trusted(ui, addr) || !s.proxyWarned.CompareAndSwap(false, true) {
		return
	}
	s.log.Warn("web UI: a login came through an HTTPS proxy that is not in ui.trusted_proxies: the session cookie is set without Secure, and the login attempt limit counts all clients as this one address; add the proxy's address or network to ui.trusted_proxies (spec.ui.trustedProxies), or set ui.secure_cookies: always (spec.ui.secureCookies)",
		"proxy", addr.String())
}

func (s *Server) trusted(ui *uiconfig.Config, a netip.Addr) bool {
	for _, p := range ui.TrustedProxies {
		if pf, err := uiconfig.ParsePrefix(p); err == nil && pf.Contains(a) {
			return true
		}
	}
	return false
}

// session is the valid session of the request; touch extends the activity
// (the cookie is rewritten at most every touchEvery).
func (s *Server) session(w http.ResponseWriter, r *http.Request, touch bool) (session, bool) {
	sess, _, err := s.checkSession(r, true)
	if err != nil {
		return sess, false
	}
	if touch && s.now().Sub(sess.seen) >= touchEvery {
		ui := s.ui(r)
		c, _ := s.creds.get(ui, s.now())
		sess.seen = s.now()
		_, https := s.clientInfo(r)
		setCookie(w, sessionCookie, sess.encode(c.key), "/", int(ui.SessionTTL.D().Seconds()), secureCookie(ui, https))
	}
	return sess, true
}

// checkSession reads the session from the cookie; idle=false skips the idle check.
func (s *Server) checkSession(r *http.Request, idle bool) (session, *creds, error) {
	ui := s.ui(r)
	if ui == nil {
		return session{}, nil, errNoSession
	}
	c, _ := s.creds.get(ui, s.now())
	if !c.usable() {
		return session{}, c, errNoSession
	}
	ck, err := r.Cookie(sessionCookie)
	if err != nil {
		return session{}, c, errNoSession
	}
	sess, err := parseSession(ck.Value, c.key, ui.SessionTTL.D(), ui.IdleTimeout.D(), s.now(), idle)
	if err != nil {
		return sess, c, err
	}
	if s.revoked.has(sess.id) {
		return sess, c, errRevoked
	}
	return sess, c, nil
}

// auth allows only requests with a session; otherwise 401 (JSON for /api,
// a redirect to the login page for pages).
func (s *Server) auth(next func(http.ResponseWriter, *http.Request, session)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, ok := s.session(w, r, true)
		if !ok {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				l := s.lang(r)
				i18n.SetHeaders(w, l, true)
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": i18n.T(l, "ui.err.login_required"), "login": "/login"})
				return
			}
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		next(w, r, sess)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// --- pages ---

type loginView struct {
	Lang     i18n.Lang
	Langs    []langLink
	Title    string
	CSRF     string
	Error    string
	Disabled bool
}

// renderLogin renders the login page in the request language; msg is the
// error to show (the zero Message — none).
func (s *Server) renderLogin(w http.ResponseWriter, r *http.Request, code int, msg i18n.Message) {
	l := s.lang(r)
	ui := s.ui(r)
	c, _ := s.creds.get(ui, s.now())
	v := loginView{Lang: l, Langs: langLinks(l), Title: s.title(s.src.CurrentConfig()), Error: msg.In(l), CSRF: randomToken()}
	if !c.usable() {
		v.Disabled = true
		code = http.StatusServiceUnavailable
		v.Error = i18n.T(l, "ui.login.err.unusable")
	}
	_, https := s.clientInfo(r)
	setCookie(w, csrfCookie, v.CSRF, "/login", 3600, secureCookie(ui, https))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	i18n.SetHeaders(w, l, true)
	var b bytes.Buffer
	if err := s.tmpl.in(l).ExecuteTemplate(&b, "login", v); err != nil {
		s.log.Error("web UI: login template failed", "error", err)
		http.Error(w, i18n.T(l, "ui.err.template"), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(code)
	_, _ = w.Write(b.Bytes())
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.session(w, r, false); ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.renderLogin(w, r, http.StatusOK, i18n.Message{})
}

// publicHost is the page address as the browser sees it: Host, and behind a
// trusted proxy X-Forwarded-Host if present.
func (s *Server) publicHost(r *http.Request) string {
	h := r.Host
	if ui := s.ui(r); ui != nil {
		ap, _ := netip.ParseAddrPort(r.RemoteAddr)
		if s.trusted(ui, ap.Addr().Unmap()) {
			if fh := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0]); fh != "" {
				h = fh
			}
		}
	}
	return strings.ToLower(h)
}

// sameOrigin reports whether a form request came from a UI page: Origin (if
// the browser sent it) matches the page address, and Sec-Fetch-Site is not a
// foreign site.
func (s *Server) sameOrigin(r *http.Request) bool {
	if sf := r.Header.Get("Sec-Fetch-Site"); sf != "" && sf != "same-origin" && sf != "none" {
		return false
	}
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	return originHost(o) == s.publicHost(r)
}

func originHost(o string) string {
	_, rest, ok := strings.Cut(o, "://")
	if !ok {
		return ""
	}
	return strings.ToLower(rest)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		s.renderLogin(w, r, http.StatusBadRequest, i18n.M("ui.login.err.bad_request"))
		return
	}
	ui := s.ui(r)
	ip, https := s.clientInfo(r)
	https = secureCookie(ui, https)
	s.warnUntrustedProxy(ui, r)
	ua := truncate(r.UserAgent(), 120)
	ck, err := r.Cookie(csrfCookie)
	if err != nil || !s.sameOrigin(r) || !equalToken(ck.Value, r.PostFormValue("csrf")) {
		s.log.Warn("web UI: login rejected by the CSRF check", "client", ip.String(), "user_agent", ua,
			"csrf_cookie", err == nil, "origin", truncate(r.Header.Get("Origin"), 100), "sec_fetch_site", r.Header.Get("Sec-Fetch-Site"))
		s.renderLogin(w, r, http.StatusForbidden, i18n.M("ui.login.err.stale_form"))
		return
	}
	if wait, global := s.lim.allow(ip, s.now()); wait > 0 {
		sec := max(1, int((wait+time.Second-1)/time.Second))
		w.Header().Set("Retry-After", strconv.Itoa(sec))
		msg := i18n.M("ui.login.err.rate_client", "n", sec)
		if global {
			msg = i18n.M("ui.login.err.rate_global", "n", sec)
		}
		s.log.Warn("web UI: login delayed by the attempt limit", "client", ip.String(), "global", global, "retry_after_seconds", sec)
		s.renderLogin(w, r, http.StatusTooManyRequests, msg)
		return
	}
	c, _ := s.creds.get(ui, s.now())
	if !c.usable() {
		s.renderLogin(w, r, http.StatusServiceUnavailable, i18n.Message{})
		return
	}
	pw := r.PostFormValue("password")
	ok, err := s.verify(r.Context(), c, pw)
	if err != nil {
		s.renderLogin(w, r, http.StatusServiceUnavailable, i18n.M("ui.login.err.busy"))
		return
	}
	if !ok {
		lock := s.lim.fail(ip, s.now())
		s.log.Warn("web UI: failed login", "client", ip.String(), "user_agent", ua, "lockout_seconds", int(lock.Seconds()))
		select {
		case <-time.After(s.failDelay):
		case <-r.Context().Done():
			return
		}
		s.renderLogin(w, r, http.StatusUnauthorized, i18n.M("ui.login.err.wrong_password"))
		return
	}
	s.lim.success(ip)
	sess := newSession(s.now())
	setCookie(w, sessionCookie, sess.encode(c.key), "/", int(ui.SessionTTL.D().Seconds()), https)
	setCookie(w, csrfCookie, "", "/login", -1, https)
	s.log.Info("web UI: login", "client", ip.String(), "user_agent", ua, "session", sess.idString()[:8])
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// verify checks the password; at most two bcrypt checks at a time.
func (s *Server) verify(ctx context.Context, c *creds, pw string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	select {
	case s.bcrypt <- struct{}{}:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	defer func() { <-s.bcrypt }()
	return c.verify(pw), nil
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request, sess session) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	_ = r.ParseForm()
	ui := s.ui(r)
	c, _ := s.creds.get(ui, s.now())
	if !s.sameOrigin(r) || !equalToken(logoutToken(c.key, sess), r.PostFormValue("csrf")) {
		http.Error(w, i18n.T(s.lang(r), "ui.err.csrf"), http.StatusForbidden)
		return
	}
	until := sess.issued.Add(ui.SessionTTL.D())
	s.revoked.add(sess.id, until, s.now())
	s.closeConns(&sess.id, "session")
	s.announceRevocation(ui, c.key, sess.id, until)
	ip, https := s.clientInfo(r)
	setCookie(w, sessionCookie, "", "/", -1, secureCookie(ui, https))
	s.log.Info("web UI: logout", "client", ip.String(), "session", sess.idString()[:8])
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) handlePage(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.session(w, r, true)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	l := s.lang(r)
	i18n.SetHeaders(w, l, true)
	snap, err := s.hub.current(l, minInterval)
	if err != nil {
		s.log.Error("web UI: snapshot failed", "error", err)
		http.Error(w, i18n.T(l, "ui.err.page"), http.StatusInternalServerError)
		return
	}
	cfg := s.src.CurrentConfig()
	rep := snap.rep
	v := buildView(l, &rep, s.title(cfg), s.opt.Hostname, sanitizeConfig(l, cfg), cfg.SettingsFromEgress())
	c, _ := s.creds.get(s.ui(r), s.now())
	v.LogoutCSRF = logoutToken(c.key, sess)
	v.Protocol = ProtocolVersion
	v.Initial = json.RawMessage(snap.msg)
	v.Dict = s.dict[l]
	var b bytes.Buffer
	if err := s.tmpl.in(l).ExecuteTemplate(&b, "page", v); err != nil {
		s.log.Error("web UI: page template failed", "error", err)
		http.Error(w, i18n.T(l, "ui.err.template"), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b.Bytes())
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request, _ session) {
	l := s.lang(r)
	i18n.SetHeaders(w, l, true)
	snap, err := s.hub.current(l, minInterval)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": i18n.T(l, "ui.err.snapshot")})
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(snap.msg)
}

func (s *Server) handleReport(w http.ResponseWriter, r *http.Request, _ session) {
	l := s.lang(r)
	i18n.SetHeaders(w, l, true)
	rep, _ := s.src.ReportAndWait(l)
	writeJSON(w, http.StatusOK, rep)
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request, _ session) {
	l := s.lang(r)
	i18n.SetHeaders(w, l, true)
	writeJSON(w, http.StatusOK, treeJSON(l, sanitizeConfig(l, s.src.CurrentConfig())))
}

// handleSession tells how much time is left; it also extends the activity
// (an open page calls it once a minute).
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request, sess session) {
	ui := s.ui(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"expires_at":           sess.issued.Add(ui.SessionTTL.D()).UTC(),
		"idle_timeout_seconds": ui.IdleTimeout.D().Seconds(),
	})
}

func equalToken(a, b string) bool {
	if a == "" || b == "" || len(a) > 256 || len(b) > 256 {
		return false
	}
	return subtleEq(a, b)
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// closeConns closes the connections of session id (nil — all).
func (s *Server) closeConns(id *[16]byte, reason string) {
	s.connsMu.Lock()
	list := make([]*wsConn, 0, len(s.conns))
	for c := range s.conns {
		if id == nil || c.sess.id == *id {
			list = append(list, c)
		}
	}
	s.connsMu.Unlock()
	for _, c := range list {
		c.kick(reason)
	}
}

var errLimit = errors.New("connection limit reached")

func (s *Server) register(c *wsConn, limit int) error {
	if s.wsCount.Add(1) > int64(limit) {
		s.wsCount.Add(-1)
		return errLimit
	}
	s.connsMu.Lock()
	s.conns[c] = struct{}{}
	s.connsMu.Unlock()
	return nil
}

func (s *Server) unregister(c *wsConn) {
	s.connsMu.Lock()
	if _, ok := s.conns[c]; ok {
		delete(s.conns, c)
		s.wsCount.Add(-1)
	}
	s.connsMu.Unlock()
}
