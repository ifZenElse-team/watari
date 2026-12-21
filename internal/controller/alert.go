package controller

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/oneline"
)

// The controller's alert.
//
// When: a critical verdict (no healthy tunnel at any instance, or no instance
// answers) lasts longer than alert.hold — an "outage"; a non-critical verdict
// lasts hold — "recovery". The decision is made only on completed poll
// cycles, so unknown (the controller has just started, the cycle is stuck) is
// not an outage; an unknown verdict (a wait: the registration at an agent,
// the tunnels starting) also restarts the count of a critical stretch.
//
// How: paths are tried until the first Telegram response (alertPaths); one
// controller replica sends, the others stay silent (isSender).
//
// Language: alert.language, otherwise the controller language (alertLang).

// Kinds of messages.
const (
	alertAlarm    = "alarm"    // 🚨 outage
	alertRepeat   = "repeat"   // 🚨 still an outage
	alertRecovery = "recovery" // ✅ recovery
	alertTest     = "test"     // ℹ️ test (-notify-test)
)

// Kinds of paths (metric labels, /status).
const (
	pathEgressPod     = "egress_pod"
	pathEgressService = "egress_service"
	pathDirectDNS     = "direct_dns"
	pathFallback      = "fallback"
	pathProxy         = "proxy"
)

// AlertPath — the path the message went (or tried to go) through.
type AlertPath struct {
	Kind    string `json:"kind"`    // egress_pod | egress_service | direct_dns | fallback | proxy
	Address string `json:"address"` // proxy address or Bot API address (without the token)
}

// AlertInfo — the alert block in the controller's /status.
type AlertInfo struct {
	Enabled bool `json:"enabled"`
	// Active — an outage from the alerter's point of view (critical lasted
	// hold and has not recovered for hold yet).
	Active        bool       `json:"active"`
	ActiveSince   *time.Time `json:"active_since"`
	CriticalSince *time.Time `json:"critical_since"` // continuous critical, even before hold
	// Sender — this controller replica sends (one of the replicas, see
	// docs/reference.md).
	Sender     bool   `json:"sender"`
	SenderNote string `json:"sender_note"`
	// Pending — which message is waiting to be sent: alarm | repeat | recovery; "" — none.
	Pending       string     `json:"pending"`
	NextAttemptAt *time.Time `json:"next_attempt_at"`
	LastSentAt    *time.Time `json:"last_sent_at"`
	LastSentKind  string     `json:"last_sent_kind"`
	LastPath      *AlertPath `json:"last_path"`
	LastError     string     `json:"last_error"`
	LastErrorAt   *time.Time `json:"last_error_at"`
	// LastSentSource — where last_sent_*, last_path, last_error come from:
	// self (this replica) or leader (at the follower — from the leader, age —
	// controller.leader_state).
	LastSentSource string `json:"last_sent_source"`
}

// alertMsg — a message waiting to be sent.
type alertMsg struct {
	kind         string
	since, until time.Time // outage: since when; recovery: until when
	failedBefore bool      // this replica tried to report the outage and could not
}

type alerter struct {
	c *Controller

	mu            sync.Mutex
	critSince     time.Time // continuous critical
	okSince       time.Time // continuous "not critical" during an outage
	active        bool
	activeSince   time.Time
	alarmSent     bool // the outage message was delivered by this replica
	alarmFailed   bool // this replica tried to report the outage and could not
	lastAlarmAt   time.Time
	pending       *alertMsg
	nextAttempt   time.Time
	backoff       time.Duration
	last          Report // the last report after a poll cycle
	sender        bool
	senderNote    i18n.Message
	lastSentAt    time.Time
	lastSentKind  string
	lastPath      *AlertPath
	lastErr       error
	lastErrAt     time.Time
	roundInFlight bool
}

func newAlerter(c *Controller) *alerter { return &alerter{c: c, sender: true} }

// alertLang — the language of the alert messages: alert.language, otherwise
// the controller language.
func (c *Controller) alertLang() i18n.Lang {
	if l, ok := i18n.Parse(c.cfg.Load().Alert.Language); ok {
		return l
	}
	return c.Lang()
}

// observe — after every completed poll cycle: transitions outage / recovery
// with the hold delay, the "still down" repeat.
func (a *alerter) observe(rep Report, now time.Time) {
	cfg := a.c.cfg.Load().Alert
	a.mu.Lock()
	defer a.mu.Unlock()
	a.last = rep
	if rep.Verdict == VerdictUnknown {
		// The state is unknown — neither an outage nor a recovery. A
		// critical stretch before it does not continue through it: the
		// unknown states are waits (the cluster awaits its registration at
		// an agent, the tunnels are starting, the controller has just
		// started), and their time must not count towards alert.hold —
		// otherwise the first critical cycle after a long wait would raise
		// the outage at once.
		a.critSince = time.Time{}
		return
	}
	hold := cfg.Hold.D()
	if rep.Verdict == VerdictCritical {
		a.okSince = time.Time{}
		if a.critSince.IsZero() {
			a.critSince = now
		}
		switch {
		case !a.active && now.Sub(a.critSince) >= hold:
			a.active, a.activeSince = true, a.critSince
			a.alarmSent, a.alarmFailed = false, false
			a.setPending(&alertMsg{kind: alertAlarm, since: a.critSince}, now)
			a.c.log.Warn("outage: critical verdict has lasted longer than alert.hold", "since", a.critSince, "reason", rep.Reason)
		case a.active && a.alarmSent && cfg.Repeat > 0 && a.pending == nil && now.Sub(a.lastAlarmAt) >= cfg.Repeat.D():
			a.setPending(&alertMsg{kind: alertRepeat, since: a.activeSince}, now)
		}
		return
	}
	a.critSince = time.Time{}
	if !a.active {
		return
	}
	if a.okSince.IsZero() {
		a.okSince = now
	}
	if now.Sub(a.okSince) >= hold {
		a.active = false
		// A recovery replaces an unsent outage message.
		a.setPending(&alertMsg{kind: alertRecovery, since: a.activeSince, until: a.okSince, failedBefore: a.alarmFailed && !a.alarmSent}, now)
		a.c.log.Info("outage over", "since", a.activeSince, "until", a.okSince)
	}
}

func (a *alerter) setPending(m *alertMsg, now time.Time) {
	a.pending, a.nextAttempt, a.backoff = m, now, 0
}

// run — background sending: once a second, if there is something to send.
func (a *alerter) run(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.step(ctx)
		}
	}
}

// step — one attempt to send the waiting message (a round over the paths),
// if it is time and this replica is the sender.
func (a *alerter) step(ctx context.Context) {
	cfg := a.c.cfg.Load().Alert
	if !cfg.Enabled {
		return
	}
	now := a.c.now()
	a.mu.Lock()
	if a.roundInFlight || now.Before(a.nextAttempt) {
		a.mu.Unlock()
		return
	}
	// An outage is going on and this replica has not reported it (it was not
	// the sender, or it failed): re-check the role and, if it is the sender
	// now (the previous one disappeared), report it itself — a rare duplicate
	// is better than silence.
	if a.pending == nil && a.active && !a.alarmSent {
		a.pending = &alertMsg{kind: alertAlarm, since: a.activeSince}
	}
	if a.pending == nil {
		a.mu.Unlock()
		return
	}
	a.roundInFlight = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.roundInFlight = false
		a.mu.Unlock()
	}()

	sender, note := a.isSender(ctx)
	a.mu.Lock()
	if sender != a.sender {
		a.c.log.Info("alert: controller replica role", "sender", sender, "note", note.String())
	}
	a.sender, a.senderNote = sender, note
	if !sender {
		// Another replica sends; this replica remembers the outage (active)
		// and, if it becomes the sender in the middle of it, reports it
		// itself.
		a.pending, a.nextAttempt = nil, now.Add(cfg.RetryMin.D())
		a.mu.Unlock()
		return
	}
	m := *a.pending
	rep := a.last
	a.mu.Unlock()

	lang := a.c.alertLang()
	if lang != a.c.Lang() {
		// The report after the poll cycle is in the controller language; the
		// reason is taken from a report in the alert language.
		rep.Reason = a.c.ReportIn(lang).Reason
	}
	text, silent := a.text(m, rep, now, lang)
	path, err := a.round(ctx, text, silent, nil)
	a.c.metrics.alertMessages.WithLabelValues(m.kind, map[bool]string{true: "sent", false: "failed"}[err == nil]).Inc()

	a.mu.Lock()
	defer a.mu.Unlock()
	now = a.c.now()
	if err != nil {
		a.lastErr, a.lastErrAt = err, now
		if m.kind == alertAlarm {
			a.alarmFailed = true
		}
		var pe permanentError
		switch {
		case errors.As(err, &pe) && pe.retryAfter > 0:
			a.backoff = pe.retryAfter
		case errors.As(err, &pe):
			a.backoff = cfg.RetryMax.D() // wrong token or chat: retrying often is useless
		case a.backoff == 0:
			a.backoff = cfg.RetryMin.D()
		default:
			a.backoff = min(2*a.backoff, cfg.RetryMax.D())
		}
		a.nextAttempt = now.Add(a.backoff)
		a.c.log.Warn("alert not sent", "kind", m.kind, "error", err, "retry_in", a.backoff)
		return
	}
	a.c.log.Info("alert sent", "kind", m.kind, "path", path.Kind, "address", path.Address)
	a.lastSentAt, a.lastSentKind, a.lastPath, a.lastErr = now, m.kind, &path, nil
	a.backoff = 0
	if a.pending != nil && *a.pending == m {
		a.pending = nil
	}
	if m.kind == alertAlarm || m.kind == alertRepeat {
		a.alarmSent, a.lastAlarmAt = true, now
	}
}

// isSender — whether this replica sends: it is the leader (leader.go) — the
// only replica, its address is the lowest among the replicas, or no replica
// with a lower address answers /healthz. A DNS error — send (a duplicate is
// better than silence).
func (a *alerter) isSender(ctx context.Context) (bool, i18n.Message) {
	l := a.c.leader(ctx)
	switch {
	case l.single:
		return true, i18n.M("alert.sender.single")
	case l.dnsErr != "":
		return true, i18n.M("alert.sender.dns_error", "error", l.dnsErr)
	case !l.leader:
		return false, i18n.M("alert.sender.other", "other", l.other.String())
	}
	return true, i18n.M("alert.sender.lowest")
}

// selfIPs — this replica's addresses (the pod's interfaces; substitutes in tests).
func (c *Controller) selfIPs() []netip.Addr {
	if c.opt.SelfIPs != nil {
		return c.opt.SelfIPs()
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []netip.Addr
	for _, x := range addrs {
		if p, err := netip.ParsePrefix(x.String()); err == nil {
			out = append(out, p.Addr().Unmap())
		}
	}
	return out
}

// text — the message text in the style of the instances' notifications: an
// icon, the prefix, what happened in one line, what is seen, the time in UTC;
// in language l.
func (a *alerter) text(m alertMsg, rep Report, now time.Time, l i18n.Lang) (string, bool) {
	cfg := a.c.cfg.Load().Alert
	head := cfg.Prefix
	s := rep.Summary
	seen := i18n.M("alert.seen", "reachable", s.InstancesReachable, "expected", s.InstancesExpected,
		"ready", s.InstancesReady, "healthy", s.TunnelsHealthy, "total", s.TunnelsTotal)
	switch m.kind {
	case alertAlarm:
		return i18n.T(l, "alert.text.alarm", "head", head, "reason", rep.Reason, "since", fmtUTC(m.since),
			"age", i18n.Age(now.Sub(m.since)), "seen", seen), false
	case alertRepeat:
		return i18n.T(l, "alert.text.repeat", "head", head, "since", fmtUTC(m.since), "age", i18n.Age(now.Sub(m.since)),
			"reason", rep.Reason, "seen", seen), false
	case alertRecovery:
		if m.failedBefore {
			return i18n.T(l, "alert.text.recovery_late", "head", head, "since", fmtUTC(m.since), "until", fmtUTC(m.until),
				"duration", i18n.Age(m.until.Sub(m.since)), "reason", rep.Reason, "seen", seen), true
		}
		return i18n.T(l, "alert.text.recovery", "head", head, "since", fmtUTC(m.since), "until", fmtUTC(m.until),
			"duration", i18n.Age(m.until.Sub(m.since)), "reason", rep.Reason, "seen", seen), true
	}
	return i18n.T(l, "alert.text.test", "head", head, "time", fmtUTC(now)), true
}

func fmtUTC(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05 UTC") }

// alertTarget — one sending path.
type alertTarget struct {
	path   AlertPath
	client *http.Client
}

// permanentError — Telegram refused (4xx): the answer will be the same via
// other paths, so the round stops.
type permanentError struct {
	err        error
	retryAfter time.Duration
}

func (e permanentError) Error() string { return e.err.Error() }

// Localize implements i18n.Localizer.
func (e permanentError) Localize(l i18n.Lang) string { return i18n.Text(l, e.err) }

// errList — errors of the paths of one round, joined with "; " and rendered
// in the reader's language.
type errList []error

// Localize implements i18n.Localizer.
func (e errList) Localize(l i18n.Lang) string {
	out := make([]string, len(e))
	for i, err := range e {
		out[i] = i18n.Text(l, err)
	}
	return strings.Join(out, "; ")
}

// attemptLog — the result of one attempt (for -notify-test).
type attemptLog struct {
	path AlertPath
	err  error
}

// round — one round over the paths: paths are started one by one, the next
// one when the previous one failed or did not answer within stagger, at most
// parallel at a time; the first Telegram 200 ends the round (the other
// attempts are cancelled — there is one message; a duplicate is possible only
// if a cancelled attempt had already reached Telegram). The error does not
// contain the token.
func (a *alerter) round(ctx context.Context, text string, silent bool, logf func(attemptLog)) (AlertPath, error) {
	cfg := a.c.cfg.Load().Alert
	raw, err := os.ReadFile(cfg.TokenFile)
	if err != nil {
		return AlertPath{}, i18n.Wrap(err, "alert.token_file")
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return AlertPath{}, i18n.Errorf("alert.token_empty")
	}
	// A text over the Bot API limit is refused (400), and the alert would be
	// retried for ever: it is cut at a character boundary, with a marker,
	// instead (#121).
	text = oneline.CutUTF16(text, oneline.TelegramLimit)
	body := map[string]any{"chat_id": cfg.ChatID, "text": text, "disable_notification": silent}
	if cfg.ThreadID != 0 {
		body["message_thread_id"] = cfg.ThreadID
	}
	payload, _ := json.Marshal(body)

	ctx, cancel := context.WithTimeout(ctx, cfg.RoundTimeout.D())
	defer cancel()
	targets, prep := a.targets(ctx, cfg)
	for _, l := range prep {
		a.c.metrics.alertAttempts.WithLabelValues(l.path.Kind, "error").Inc()
		if logf != nil {
			logf(l)
		}
	}
	if len(targets) == 0 {
		return AlertPath{}, i18n.Errorf("alert.no_paths")
	}
	host := cfg.APIHost
	if cfg.APIPort != 443 {
		host = net.JoinHostPort(cfg.APIHost, strconv.Itoa(cfg.APIPort))
	}
	endpoint := "https://" + host + "/bot" + token + "/sendMessage"

	type result struct {
		path AlertPath
		err  error
	}
	results := make(chan result, len(targets))
	next, running := 0, 0
	var errs errList
	for {
		if next < len(targets) && running < cfg.Parallel {
			t := targets[next]
			next++
			running++
			go func() {
				err := a.attempt(ctx, t, endpoint, payload, token)
				results <- result{t.path, err}
			}()
		}
		var stagger <-chan time.Time
		var tm *time.Timer
		if next < len(targets) && running < cfg.Parallel {
			tm = time.NewTimer(cfg.Stagger.D())
			stagger = tm.C
		}
		r, ok, done := result{}, false, false
		select {
		case r = <-results:
			ok = true
		case <-stagger:
		case <-ctx.Done():
			done = true
		}
		if tm != nil {
			tm.Stop()
		}
		switch {
		case done:
			return AlertPath{}, i18n.Errorf("alert.round_timeout", "timeout", cfg.RoundTimeout.D().String(), "errors", errs)
		case !ok:
			continue
		}
		running--
		res := "ok"
		var pe permanentError
		switch {
		case r.err == nil:
		case errors.As(r.err, &pe):
			res = "rejected"
		default:
			res = "error"
		}
		a.c.metrics.alertAttempts.WithLabelValues(r.path.Kind, res).Inc()
		if logf != nil {
			logf(attemptLog(r))
		}
		if r.err == nil {
			return r.path, nil
		}
		if errors.As(r.err, &pe) {
			return r.path, permanentError{err: fmt.Errorf("%s %s: %w", r.path.Kind, r.path.Address, pe.err), retryAfter: pe.retryAfter}
		}
		errs = append(errs, fmt.Errorf("%s %s: %w", r.path.Kind, r.path.Address, r.err))
		if next == len(targets) && running == 0 {
			return AlertPath{}, i18n.Errorf("alert.all_failed", "n", len(errs), "errors", errs)
		}
	}
}

// targets — the paths in the order they are tried, and the errors of
// preparing them (DNS of api_host).
func (a *alerter) targets(ctx context.Context, cfg Alert) ([]alertTarget, []attemptLog) {
	var out []alertTarget
	var prep []attemptLog
	seen := map[string]bool{}
	addProxy := func(kind, proxy string) {
		u, err := url.Parse(proxy)
		if err != nil || seen[kind+proxy] {
			return
		}
		seen[kind+proxy] = true
		out = append(out, alertTarget{path: AlertPath{Kind: kind, Address: u.Host}, client: a.client(cfg, u, netip.AddrPort{})})
	}
	addDirect := func(kind string, ap netip.AddrPort) {
		if seen[ap.String()] {
			return
		}
		seen[ap.String()] = true
		out = append(out, alertTarget{path: AlertPath{Kind: kind, Address: ap.String()}, client: a.client(cfg, nil, ap)})
	}
	p := cfg.Paths
	if p.EgressPods {
		a.c.mu.Lock()
		var pods []string
		for _, t := range a.c.targets {
			if h, _, err := net.SplitHostPort(t.addr); err == nil && t.inDiscovery {
				pods = append(pods, net.JoinHostPort(h, strconv.Itoa(p.ProxyPort)))
			}
		}
		a.c.mu.Unlock()
		sortAddrs(pods)
		for _, pod := range pods {
			addProxy(pathEgressPod, "http://"+pod)
		}
	}
	if p.EgressService != "" {
		addProxy(pathEgressService, "http://"+p.EgressService)
	}
	if p.DirectDNS {
		dctx, cancel := context.WithTimeout(ctx, cfg.AttemptTimeout.D())
		ips, err := a.c.opt.Resolver.LookupHost(dctx, cfg.APIHost)
		cancel()
		if err != nil {
			prep = append(prep, attemptLog{AlertPath{Kind: pathDirectDNS, Address: cfg.APIHost}, fmt.Errorf("DNS: %w", err)})
		}
		var aps []netip.AddrPort
		for _, s := range ips {
			if ip, err := netip.ParseAddr(s); err == nil {
				aps = append(aps, netip.AddrPortFrom(ip.Unmap(), uint16(cfg.APIPort))) //nolint:gosec // the port is validated
			}
		}
		slices.SortFunc(aps, netip.AddrPort.Compare)
		for _, ap := range aps {
			addDirect(pathDirectDNS, ap)
		}
	}
	for _, f := range p.FallbackAddresses {
		if ap, err := parseFallback(f, cfg.APIPort); err == nil {
			addDirect(pathFallback, ap)
		}
	}
	for _, x := range p.Proxies {
		addProxy(pathProxy, x)
	}
	return out, prep
}

// client — the HTTP client of one path: through a proxy (CONNECT to
// api_host) or directly to the address ap. TLS — always with the SNI of
// api_host and certificate verification.
func (a *alerter) client(cfg Alert, proxy *url.URL, ap netip.AddrPort) *http.Client {
	tr := &http.Transport{
		TLSClientConfig:     &tls.Config{ServerName: strings.TrimSuffix(cfg.APIHost, "."), RootCAs: a.c.opt.AlertRootCAs, MinVersion: tls.VersionTLS12},
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: cfg.AttemptTimeout.D(),
		ForceAttemptHTTP2:   false,
	}
	d := &net.Dialer{Timeout: cfg.AttemptTimeout.D()}
	if proxy != nil {
		tr.Proxy = http.ProxyURL(proxy)
		tr.DialContext = d.DialContext
	} else {
		tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return d.DialContext(ctx, network, ap.String())
		}
	}
	return &http.Client{Transport: tr, Timeout: cfg.AttemptTimeout.D()}
}

// attempt — one sendMessage call over one path.
func (a *alerter) attempt(ctx context.Context, t alertTarget, endpoint string, payload []byte, token string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return i18n.Errorf("alert.bad_endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // url.Error contains the address with the token
		}
		return scrubToken(err, token)
	}
	defer func() { _ = resp.Body.Close() }()
	var ar struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&ar)
	if resp.StatusCode == http.StatusOK && ar.OK {
		return nil
	}
	desc := strings.ReplaceAll(shortText(i18n.Default, ar.Description), token, "***")
	err = scrubToken(i18n.Errorf("alert.api_response", "status", resp.StatusCode, "description", desc), token)
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return permanentError{err: err, retryAfter: time.Duration(max(ar.Parameters.RetryAfter, 1)) * time.Second}
	case resp.StatusCode >= 400 && resp.StatusCode < 500 && isTelegramAnswer(resp):
		return permanentError{err: err} // wrong chat or token — the same via other paths
	}
	return err
}

// isTelegramAnswer — the answer came from the Bot API (JSON), not from an
// intermediate proxy: a proxy's 4xx is a reason to try the next path.
func isTelegramAnswer(resp *http.Response) bool {
	return strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json")
}

func scrubToken(err error, token string) error {
	if err == nil || token == "" || !strings.Contains(err.Error(), token) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), token, "***"))
}

// alertInfoIn — the alert block of the report in language l; at a follower
// the sending state (last_sent_*, last_path, last_error) comes from the
// leader, its error rebuilt from the code and rendered in l.
func (c *Controller) alertInfoIn(li leaderInput, l i18n.Lang) AlertInfo {
	ai, _ := c.alert.infoIn(l)
	ai.LastSentSource = SourceSelf
	if li.source == SourceLeader {
		a := li.state.Alert
		ai.LastSentAt, ai.LastSentKind, ai.LastPath = ptrTimeP(a.LastSentAt), a.LastSentKind, a.LastPath
		ai.LastError, ai.LastErrorAt = i18n.Text(l, a.lastErr()), ptrTimeP(a.LastErrorAt)
		ai.LastSentSource = SourceLeader
	}
	return ai
}

// infoIn — the alert block for /status with texts in language l, and the
// last sending error itself (for /v1/replica).
func (a *alerter) infoIn(l i18n.Lang) (AlertInfo, error) {
	cfg := a.c.cfg.Load().Alert
	a.mu.Lock()
	defer a.mu.Unlock()
	ai := AlertInfo{
		Enabled: cfg.Enabled, Active: a.active, Sender: a.sender, SenderNote: a.senderNote.In(l),
		LastSentKind: a.lastSentKind, LastError: i18n.Text(l, a.lastErr),
		CriticalSince: ptrTime(a.critSince), LastSentAt: ptrTime(a.lastSentAt), LastErrorAt: ptrTime(a.lastErrAt),
	}
	if a.active {
		ai.ActiveSince = ptrTime(a.activeSince)
	}
	if a.pending != nil {
		ai.Pending = a.pending.kind
		ai.NextAttemptAt = ptrTime(a.nextAttempt)
	}
	if a.lastPath != nil {
		p := *a.lastPath
		ai.LastPath = &p
	}
	return ai, a.lastErr
}

// NotifyTest sends a test message over the same paths (for `watari
// controller -notify-test`): discover the instances once (their proxy
// addresses are paths too), then one round. It prints every attempt; the
// token is never printed. The output is in the command's language (the -lang
// flag via Options.Lang, WATARI_LANG, "language" in the config, the locale);
// the message itself is in the alert language. Returned errors are
// localizable (i18n.Text).
func NotifyTest(ctx context.Context, o Options, out io.Writer) error {
	o.LogOutput = io.Discard
	c, err := New(o)
	if err != nil {
		return err
	}
	cfg := c.cfg.Load()
	lang := i18n.Resolve(i18n.Sources{Flag: string(o.Lang), Env: os.Getenv(i18n.EnvVar), Config: cfg.Language, Locale: os.Getenv})
	if cfg.Alert.TokenFile == "" || cfg.Alert.ChatID == "" {
		return i18n.Errorf("alert.notify_test.required")
	}
	c.started = c.now()
	if found, ok, _, derr := c.discover(ctx, cfg); ok {
		c.mu.Lock()
		c.applyDiscovery(found, c.now())
		c.mu.Unlock()
	} else if derr != nil {
		_, _ = fmt.Fprintln(out, i18n.T(lang, "alert.notify_test.discovery", "error", derr))
	}
	text, silent := c.alert.text(alertMsg{kind: alertTest}, Report{}, c.now(), c.alertLang())
	path, err := c.alert.round(ctx, text, silent, func(a attemptLog) {
		res := i18n.T(lang, "alert.notify_test.ok")
		if a.err != nil {
			res = i18n.T(lang, "alert.notify_test.error", "error", a.err)
		}
		_, _ = fmt.Fprintf(out, "  %-14s %-40s %s\n", a.path.Kind, a.path.Address, res)
	})
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(out, i18n.T(lang, "alert.notify_test.sent", "kind", path.Kind, "address", path.Address))
	return nil
}
