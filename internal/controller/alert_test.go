package controller

import (
	"bufio"
	"bytes"

	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// alertToken — the bot token in tests: it must not appear in any output.
const alertToken = "123456:SECRET-TOKEN-must-not-leak"

// tgServer — a fake Bot API over TLS (the httptest certificate: example.com, 127.0.0.1).
type tgServer struct {
	srv    *httptest.Server
	mu     sync.Mutex
	msgs   []map[string]any
	status int    // the response; 0 — 200
	desc   string // description on error
	plain  bool   // the response is not JSON (as from an intermediate proxy)
}

func newTG(t *testing.T) *tgServer {
	t.Helper()
	g := &tgServer{}
	g.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot"+alertToken+"/sendMessage" || r.Host == "" {
			http.Error(w, "bad path", http.StatusNotFound)
			return
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.plain {
			http.Error(w, "upstream down", g.status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if g.status != 0 && g.status != http.StatusOK {
			w.WriteHeader(g.status)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":` + strconv.Itoa(g.status) + `,"description":` + strconv.Quote(g.desc) + `}`))
			return
		}
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		g.msgs = append(g.msgs, m)
		_, _ = w.Write([]byte(`{"ok":true,"result":{}}`))
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *tgServer) port() string {
	_, p, _ := net.SplitHostPort(g.srv.Listener.Addr().String())
	return p
}

func (g *tgServer) addr() string { return g.srv.Listener.Addr().String() }

func (g *tgServer) set(status int, desc string, plain bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.status, g.desc, g.plain = status, desc, plain
}

func (g *tgServer) messages() []map[string]any {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]map[string]any(nil), g.msgs...)
}

func (g *tgServer) pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(g.srv.Certificate())
	return p
}

// connectProxy — a fake HTTP proxy (CONNECT) that leads any CONNECT to target.
func connectProxy(t *testing.T, target string) (addr string, hits *int) {
	t.Helper()
	var mu sync.Mutex
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "only CONNECT", http.StatusMethodNotAllowed)
			return
		}
		mu.Lock()
		n++
		mu.Unlock()
		up, err := net.Dial("tcp", target)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		hj, _ := w.(http.Hijacker)
		conn, buf, _ := hj.Hijack()
		_, _ = conn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
		go func() { _, _ = io.Copy(up, buf); _ = up.Close() }()
		_, _ = io.Copy(conn, up)
		_ = conn.Close()
	}))
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String(), &n
}

func tokenFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(alertToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// alertCfg — the alert block: the paths are given as a whole by the paths string.
// The failing paths of the tests fail at once (refused, a handshake error),
// so the next path never needs the stagger; the stagger and the timeouts are
// long so that a working path that answers slowly on a loaded machine is not
// joined by the next one (tests check that the second server gets nothing).
func alertCfg(t *testing.T, g *tgServer, paths string) string {
	t.Helper()
	return `
alert:
  enabled: true
  token_file: "` + tokenFile(t) + `"
  chat_id: "-100123"
  thread_id: 7
  prefix: cluster-a
  hold: 60s
  repeat: 30m
  attempt_timeout: 1m
  stagger: 1m
  round_timeout: 2m
  api_host: example.com
  api_port: ` + g.port() + `
  paths: ` + paths + `
`
}

func fallbackOnly(addrs ...string) string {
	return `{egress_pods: false, egress_service: "", direct_dns: false, fallback_addresses: [` + strings.Join(quote(addrs), ", ") + `]}`
}

type alertCtl struct {
	*testCtl
	logs *syncBuf
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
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

func newAlertCtl(t *testing.T, g *tgServer, cfgText string, o Options) *alertCtl {
	t.Helper()
	logs := &syncBuf{}
	o.AlertRootCAs, o.LogOutput = g.pool(), logs
	return &alertCtl{testCtl: newCtlOpts(t, cfgText, o), logs: logs}
}

func allDown(t *testing.T, n int) []*fakeInstance {
	t.Helper()
	fs := three(t, "v1")[:n]
	for _, f := range fs {
		f.setUpstreams(map[string]bool{"vpn-1": false, "vpn-2": false})
	}
	return fs
}

func setUp(fs []*fakeInstance) {
	for _, f := range fs {
		f.setUpstreams(allUp)
	}
}

// An outage — after the hold, with a repeat; recovery — after the hold; a
// short critical is not reported. Messages in English (the default).
func TestAlertHoldRepeatRecovery(t *testing.T) {
	g := newTG(t)
	fs := allDown(t, 2)
	tc := newAlertCtl(t, g, staticConfig(2, addrs(fs)...)+alertCfg(t, g, fallbackOnly(g.addr())), Options{})
	ctx := t.Context()

	tc.cycleNow(t)
	tc.alert.step(ctx)
	tc.clk.Add(30 * time.Second)
	tc.cycleNow(t)
	tc.alert.step(ctx)
	if n := len(g.messages()); n != 0 {
		t.Fatalf("%d sent before the hold", n)
	}
	if ai := tc.Report().Alert; ai.Active || ai.CriticalSince == nil || !ai.Enabled {
		t.Errorf("alert before the hold: %+v", ai)
	}
	tc.clk.Add(31 * time.Second)
	tc.cycleNow(t)
	if ai := tc.Report().Alert; !ai.Active || ai.Pending != alertAlarm {
		t.Fatalf("after the hold: %+v", ai)
	}
	tc.alert.step(ctx)
	msgs := g.messages()
	if len(msgs) != 1 {
		t.Fatalf("%d messages", len(msgs))
	}
	text := msgs[0]["text"].(string)
	reason := tc.Report().Reason
	for _, want := range []string{"🚨 cluster-a: egress is unavailable — " + reason + ".",
		"Since 2026-12-09 12:00:00 UTC (1m 1s)", "instances responding: 2 of 2, ready: 0; healthy tunnels: 0 of 4"} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in %q", want, text)
		}
	}
	if msgs[0]["chat_id"] != "-100123" || msgs[0]["message_thread_id"].(float64) != 7 || msgs[0]["disable_notification"] != false {
		t.Errorf("fields: %v", msgs[0])
	}
	ai := tc.Report().Alert
	if ai.LastSentKind != alertAlarm || ai.LastPath == nil || ai.LastPath.Kind != pathFallback || ai.LastPath.Address != g.addr() || ai.Pending != "" {
		t.Errorf("after sending: %+v", ai)
	}

	// Repeat — once per repeat.
	tc.clk.Add(10 * time.Minute)
	tc.cycleNow(t)
	tc.alert.step(ctx)
	if len(g.messages()) != 1 {
		t.Fatalf("repeat before repeat")
	}
	tc.clk.Add(21 * time.Minute)
	tc.cycleNow(t)
	tc.alert.step(ctx)
	if msgs = g.messages(); len(msgs) != 2 || !strings.Contains(msgs[1]["text"].(string), "still unavailable (since 2026-12-09 12:00:00 UTC, for 32m") {
		t.Fatalf("repeat: %v", msgs)
	}

	// Recovery — after the hold; a short return does not count.
	setUp(fs)
	tc.clk.Add(time.Minute)
	tc.cycleNow(t)
	tc.clk.Add(30 * time.Second)
	tc.cycleNow(t)
	tc.alert.step(ctx)
	if len(g.messages()) != 2 || !tc.Report().Alert.Active {
		t.Fatal("recovery before the hold")
	}
	tc.clk.Add(31 * time.Second)
	tc.cycleNow(t)
	tc.alert.step(ctx)
	msgs = g.messages()
	if len(msgs) != 3 {
		t.Fatalf("%d messages", len(msgs))
	}
	rec := msgs[2]["text"].(string)
	if !strings.HasPrefix(rec, "✅ cluster-a: egress is working again. It was unavailable from 2026-12-09 12:00:00 UTC to 2026-12-09 12:33:01 UTC (33m 1s).") ||
		strings.Contains(rec, "could not be reported") || msgs[2]["disable_notification"] != true {
		t.Errorf("recovery: %q", rec)
	}
	if tc.Report().Alert.Active {
		t.Error("outage not closed")
	}

	// A short critical (less than hold) — nothing.
	for _, f := range fs {
		f.setUpstreams(map[string]bool{"vpn-1": false, "vpn-2": false})
	}
	tc.cycleNow(t)
	tc.clk.Add(30 * time.Second)
	tc.cycleNow(t)
	setUp(fs)
	tc.clk.Add(40 * time.Second)
	tc.cycleNow(t)
	tc.alert.step(ctx)
	if len(g.messages()) != 3 {
		t.Error("a short critical was reported")
	}
}

// No instance answers (all in CrashLoop) — also an outage; unknown (just
// started, no cycle completed) — not.
func TestAlertAllInstancesDownAndUnknown(t *testing.T) {
	g := newTG(t)
	tc := newAlertCtl(t, g, staticConfig(2, deadAddr(t), deadAddr(t))+alertCfg(t, g, fallbackOnly(g.addr())), Options{})
	rep := tc.Report()
	if rep.Verdict != VerdictUnknown {
		t.Fatal(rep.Verdict)
	}
	tc.alert.observe(rep, tc.clk.Now())
	tc.clk.Add(2 * time.Minute)
	tc.alert.observe(tc.Report(), tc.clk.Now())
	tc.alert.step(t.Context())
	if len(g.messages()) != 0 || tc.Report().Alert.CriticalSince != nil {
		t.Fatal("unknown is considered an outage")
	}
	tc.cycleNow(t)
	tc.clk.Add(61 * time.Second)
	tc.cycleNow(t)
	tc.alert.step(t.Context())
	if msgs := g.messages(); len(msgs) != 1 || !strings.Contains(msgs[0]["text"].(string), "— "+tc.Report().Reason+".") ||
		!strings.Contains(msgs[0]["text"].(string), "instances responding: 0 of 2") {
		t.Fatalf("outage with all instances down: %v", msgs)
	}
}

// Trying paths: a failed path — the next one; 200 — stop (the second working
// path gets no message); paths through the instances' proxies and the
// service, direct by DNS, additional proxies.
func TestAlertPathsFallthrough(t *testing.T) {
	g, g2 := newTG(t), newTG(t)
	f := newFake(t, "egress-0", "v1", allUp)
	dead := deadAddr(t)
	_, deadPort, _ := net.SplitHostPort(dead)
	proxy, hits := connectProxy(t, g.addr())
	_, proxyPort, _ := net.SplitHostPort(proxy)

	cases := []struct {
		name, paths, kind, address string
		res                        *fakeResolver
	}{
		{"fallback after a dead one", fallbackOnly(dead, g.addr(), g2.addr()), pathFallback, g.addr(), nil},
		{"instance proxy", `{egress_pods: true, proxy_port: ` + proxyPort + `, egress_service: "", direct_dns: false, fallback_addresses: []}`, pathEgressPod, "127.0.0.1:" + proxyPort, nil},
		{"instance proxy dead — service", `{egress_pods: true, proxy_port: ` + deadPort + `, egress_service: "` + proxy + `", direct_dns: false, fallback_addresses: []}`, pathEgressService, proxy, nil},
		{"direct by DNS", `{egress_pods: false, egress_service: "", direct_dns: true, fallback_addresses: []}`, pathDirectDNS, g.addr(), &fakeResolver{ips: []string{"127.0.0.1"}}},
		{"additional proxy", `{egress_pods: false, egress_service: "", direct_dns: false, fallback_addresses: ["` + dead + `"], proxies: ["http://` + proxy + `"]}`, pathProxy, proxy, nil},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			before := len(g.messages())
			o := Options{}
			if tt.res != nil {
				o.Resolver = tt.res
			}
			tc := newAlertCtl(t, g, staticConfig(1, f.addr())+alertCfg(t, g, tt.paths), o)
			tc.cycleNow(t)
			path, err := tc.alert.round(t.Context(), "test", true, nil)
			if err != nil || path.Kind != tt.kind || path.Address != tt.address {
				t.Fatalf("path %+v, error %v", path, err)
			}
			if len(g.messages()) != before+1 || len(g2.messages()) != 0 {
				t.Errorf("messages: %d / second server %d", len(g.messages())-before, len(g2.messages()))
			}
		})
	}
	if *hits == 0 {
		t.Error("the proxy was not used")
	}
}

// All paths failed — the round is repeated with a growing backoff while the
// outage lasts; once it works the message goes out; the recovery says so if
// the outage message did not go out.
func TestAlertAllPathsFailRetry(t *testing.T) {
	g := newTG(t)
	g.set(http.StatusBadGateway, "", true) // not JSON — like a proxy refusal: keep trying
	fs := allDown(t, 1)
	tc := newAlertCtl(t, g, staticConfig(1, fs[0].addr())+alertCfg(t, g, fallbackOnly(g.addr())), Options{})
	ctx := t.Context()
	tc.cycleNow(t)
	tc.clk.Add(61 * time.Second)
	tc.cycleNow(t)
	tc.alert.step(ctx)
	ai := tc.Report().Alert
	if ai.LastError == "" || ai.Pending != alertAlarm || ai.NextAttemptAt == nil || ai.NextAttemptAt.Sub(tc.clk.Now()) != 15*time.Second {
		t.Fatalf("after a failure: %+v", ai)
	}
	tc.alert.step(ctx) // too early — no attempt
	tc.clk.Add(15 * time.Second)
	tc.alert.step(ctx)
	if ai = tc.Report().Alert; ai.NextAttemptAt.Sub(tc.clk.Now()) != 30*time.Second {
		t.Fatalf("the backoff must grow: %+v", ai)
	}
	_, m := get(t, tc.serve(t).URL+"/metrics")
	if !strings.Contains(m, `egress_controller_alert_attempts_total{path="fallback",result="error"} 2`) ||
		!strings.Contains(m, `egress_controller_alert_messages_total{kind="alarm",result="failed"} 2`) ||
		!strings.Contains(m, "egress_controller_alert_active 1") {
		t.Errorf("metrics:\n%s", grepLines(m, "egress_controller_alert"))
	}

	// The outage is over, and the outage message never went out: one "was unavailable" message.
	setUp(fs)
	tc.cycleNow(t)
	tc.clk.Add(61 * time.Second)
	tc.cycleNow(t)
	g.set(0, "", false)
	tc.alert.step(ctx)
	msgs := g.messages()
	if len(msgs) != 1 || !strings.Contains(msgs[0]["text"].(string), "The outage could not be reported in time") {
		t.Fatalf("recovery after an unsent outage: %v", msgs)
	}
}

// A Bot API refusal (4xx JSON: wrong chat or token) — the round stops at
// once, other paths are not tried; the token is scrubbed from the error
// description.
func TestAlertPermanentRejection(t *testing.T) {
	g, g2 := newTG(t), newTG(t)
	g.set(http.StatusBadRequest, "Bad Request: chat not found for bot"+alertToken, false)
	fs := allDown(t, 1)
	tc := newAlertCtl(t, g, staticConfig(1, fs[0].addr())+alertCfg(t, g, fallbackOnly(g.addr(), g2.addr())), Options{})
	tc.cycleNow(t)
	tc.clk.Add(61 * time.Second)
	tc.cycleNow(t)
	tc.alert.step(t.Context())
	ai := tc.Report().Alert
	if len(g2.messages()) != 0 || !strings.Contains(ai.LastError, "chat not found") || strings.Contains(ai.LastError, alertToken) ||
		ai.NextAttemptAt.Sub(tc.clk.Now()) != 5*time.Minute {
		t.Fatalf("refusal: %+v; second server %d", ai, len(g2.messages()))
	}
}

// Two controller replicas: the replica with the lowest address among those
// answering /healthz sends; the other stays silent while the first is alive.
func TestAlertSenderSelection(t *testing.T) {
	g := newTG(t)
	var mu sync.Mutex
	peerCode := http.StatusOK
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.WriteHeader(peerCode)
	}))
	t.Cleanup(peer.Close)
	_, peerPort, _ := net.SplitHostPort(peer.Listener.Addr().String())
	fs := allDown(t, 1)
	peers := "\n  peers: {dns: egress-controller-headless.egress.svc.cluster.local., port: " + peerPort + "}\n"
	cfg := staticConfig(1, fs[0].addr()) + strings.TrimRight(alertCfg(t, g, fallbackOnly(g.addr())), "\n") + peers
	res := &fakeResolver{ips: []string{"127.0.0.2", "127.0.0.1"}}
	self := netip.MustParseAddr("127.0.0.2")
	tc := newAlertCtl(t, g, cfg, Options{Resolver: res, SelfIPs: func() []netip.Addr { return []netip.Addr{self} }})
	ctx := t.Context()
	tc.cycleNow(t)
	tc.clk.Add(61 * time.Second)
	tc.cycleNow(t)
	tc.alert.step(ctx)
	ai := tc.Report().Alert
	if len(g.messages()) != 0 || ai.Sender || !strings.Contains(ai.SenderNote, "127.0.0.1") || !ai.Active {
		t.Fatalf("the second replica must not send: %+v", ai)
	}
	// The first replica stopped answering — the second reports the ongoing outage itself.
	mu.Lock()
	peerCode = http.StatusServiceUnavailable
	mu.Unlock()
	tc.clk.Add(15 * time.Second)
	tc.alert.step(ctx)
	if len(g.messages()) != 1 || !tc.Report().Alert.Sender {
		t.Fatalf("with the first replica unreachable the second must send: %+v", tc.Report().Alert)
	}

	// This replica has the lowest address: it sends without polling the others.
	self = netip.MustParseAddr("127.0.0.1")
	if ok, _ := tc.alert.isSender(ctx); !ok {
		t.Error("the lowest address sends")
	}
	// The replicas' DNS did not answer — send (a duplicate is better than silence).
	self = netip.MustParseAddr("127.0.0.2")
	res.set(nil, &net.DNSError{Err: "timeout", IsTimeout: true})
	if ok, note := tc.alert.isSender(ctx); !ok || !strings.Contains(note.String(), "this one sends") {
		t.Errorf("on a DNS error: %v %s", ok, note)
	}
}

// The token is neither in /status, nor in metrics, nor in the log, nor in the
// -notify-test output, nor in errors (the address with the token is scrubbed
// from client errors).
func TestAlertTokenNeverLeaks(t *testing.T) {
	g := newTG(t)
	plain := httptest.NewServer(http.NotFoundHandler()) // not TLS: a handshake error
	t.Cleanup(plain.Close)
	fs := allDown(t, 1)
	tc := newAlertCtl(t, g, staticConfig(1, fs[0].addr())+alertCfg(t, g, fallbackOnly(deadAddr(t), plain.Listener.Addr().String())), Options{})
	srv := tc.serve(t)
	tc.cycleNow(t)
	tc.clk.Add(61 * time.Second)
	tc.cycleNow(t)
	tc.alert.step(t.Context())
	if tc.Report().Alert.LastError == "" {
		t.Fatal("an error was expected")
	}
	var out bytes.Buffer
	err := NotifyTest(t.Context(), Options{ConfigPath: tc.path, AlertRootCAs: g.pool(), Now: tc.clk.Now}, &out)
	for name, s := range map[string]string{
		"/status": body(t, srv.URL+"/status"), "/": body(t, srv.URL+"/"), "/metrics": body(t, srv.URL+"/metrics"),
		"log": tc.logs.String(), "notify-test": out.String() + errString(err), "last_error": tc.Report().Alert.LastError,
		"last_error ru": tc.ReportIn(i18n.RU).Alert.LastError,
	} {
		if strings.Contains(s, alertToken) || strings.Contains(s, "SECRET-TOKEN") {
			t.Errorf("%s: token in the output", name)
		}
	}
	if !strings.Contains(out.String(), "fallback") || err == nil {
		t.Errorf("notify-test on failure: %v\n%s", err, out.String())
	}
}

// -notify-test: the same path search; prints the attempts and the path that worked.
func TestNotifyTest(t *testing.T) {
	g := newTG(t)
	dead := deadAddr(t)
	tc := newAlertCtl(t, g, staticConfig(1, deadAddr(t))+alertCfg(t, g, fallbackOnly(dead, g.addr())), Options{})
	var out bytes.Buffer
	if err := NotifyTest(t.Context(), Options{ConfigPath: tc.path, AlertRootCAs: g.pool(), Lang: i18n.EN}, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	sc := bufio.NewScanner(strings.NewReader(out.String()))
	var lines []string
	for sc.Scan() {
		lines = append(lines, strings.Join(strings.Fields(sc.Text()), " "))
	}
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "fallback "+dead+" error:") || lines[1] != "fallback "+g.addr()+" worked" ||
		lines[2] != "test message sent: path fallback, address "+g.addr() {
		t.Errorf("output:\n%s", out.String())
	}
	if msgs := g.messages(); len(msgs) != 1 || !strings.HasPrefix(msgs[0]["text"].(string), "ℹ️ cluster-a: egress controller alert test") {
		t.Errorf("message: %v", msgs)
	}
	// The output follows the command language (-lang → Options.Lang), the
	// message follows alert.language.
	out.Reset()
	writeConfig(t, tc.path, staticConfig(1, deadAddr(t))+strings.Replace(alertCfg(t, g, fallbackOnly(g.addr())), "  prefix:", "  language: ru\n  prefix:", 1))
	if err := NotifyTest(t.Context(), Options{ConfigPath: tc.path, AlertRootCAs: g.pool(), Lang: i18n.EN}, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	msgs := g.messages()
	if !strings.Contains(out.String(), "test message sent") || hasCyrillic(out.String()) || len(msgs) != 2 ||
		!strings.HasPrefix(msgs[1]["text"].(string), "ℹ️ cluster-a: ") || !hasCyrillic(msgs[1]["text"].(string)) {
		t.Errorf("Russian alert, English output: %v\n%s", msgs, out.String())
	}
}

// TestAlertLanguage — the alert language: alert.language, otherwise the
// controller language; the reason comes from a report in that language.
func TestAlertLanguage(t *testing.T) {
	for _, tt := range []struct {
		name, extra, alertLang string
		want                   i18n.Lang
	}{
		{"default", "", "", i18n.EN},
		{"controller language", "language: ru\n", "", i18n.RU},
		{"alert.language", "", "ru", i18n.RU},
		{"alert.language over the controller", "language: ru\n", "en", i18n.EN},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := newTG(t)
			fs := allDown(t, 1)
			alert := alertCfg(t, g, fallbackOnly(g.addr()))
			if tt.alertLang != "" {
				alert = strings.Replace(alert, "  prefix:", "  language: "+tt.alertLang+"\n  prefix:", 1)
			}
			tc := newAlertCtl(t, g, staticConfig(1, fs[0].addr())+tt.extra+alert, Options{})
			if got := tc.alertLang(); got != tt.want {
				t.Fatalf("alertLang %s, want %s", got, tt.want)
			}
			tc.cycleNow(t)
			since := tc.clk.Now()
			tc.clk.Add(61 * time.Second)
			tc.cycleNow(t)
			tc.alert.step(t.Context())
			msgs := g.messages()
			if len(msgs) != 1 {
				t.Fatalf("%d messages", len(msgs))
			}
			rep := tc.ReportIn(tt.want)
			s := rep.Summary
			want := i18n.T(tt.want, "alert.text.alarm", "head", "cluster-a", "reason", rep.Reason, "since", fmtUTC(since),
				"age", i18n.Age(61*time.Second), "seen", i18n.M("alert.seen", "reachable", s.InstancesReachable,
					"expected", s.InstancesExpected, "ready", s.InstancesReady, "healthy", s.TunnelsHealthy, "total", s.TunnelsTotal))
			if got := msgs[0]["text"].(string); got != want {
				t.Fatalf("message:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

func TestAlertConfigValidation(t *testing.T) {
	base := "discovery: {static: [\"127.0.0.1:9090\"]}\n"
	c, err := ParseConfig([]byte(base))
	if err != nil || c.Alert.Enabled || c.Alert.Hold.D() != time.Minute || c.Alert.Repeat.D() != 30*time.Minute ||
		c.Alert.AttemptTimeout.D() != 5*time.Second || c.Alert.Paths.ProxyPort != 8888 || len(c.Alert.Paths.FallbackAddresses) != 3 ||
		!c.Alert.Paths.EgressPods || !c.Alert.Paths.DirectDNS || c.Alert.APIHost != "api.telegram.org" {
		t.Fatalf("defaults: %+v %v", c.Alert, err)
	}
	for name, text := range map[string]string{
		"no token_file":    base + "alert: {enabled: true, chat_id: \"1\"}\n",
		"no chat_id":       base + "alert: {enabled: true, token_file: /t}\n",
		"bad fallback":     base + "alert: {paths: {fallback_addresses: [api.telegram.org]}}\n",
		"bad proxy":        base + "alert: {paths: {proxies: [\"socks5://x:1\"]}}\n",
		"all paths off":    base + "alert: {paths: {egress_pods: false, egress_service: \"\", direct_dns: false, fallback_addresses: []}}\n",
		"repeat too small": base + "alert: {repeat: 10s}\n",
		"api_host":         base + "alert: {api_host: \"bad host\"}\n",
		"unknown key":      base + "alert: {token: abc}\n",
	} {
		if _, err := ParseConfig([]byte(text)); err == nil {
			t.Errorf("%s: an error was expected", name)
		}
	}
	if _, err := ParseConfig([]byte(base + "alert: {repeat: 0s, paths: {fallback_addresses: [\"149.154.167.220:443\", \"2001:67c:4e8:f004::9\"]}}\n")); err != nil {
		t.Errorf("valid: %v", err)
	}
}

func body(t *testing.T, url string) string {
	t.Helper()
	_, b := get(t, url)
	return b
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func grepLines(s, sub string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}
