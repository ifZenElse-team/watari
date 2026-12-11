package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

const testToken = "123456:TEST-token-not-real"

type sent struct {
	Path   string
	ChatID string `json:"chat_id"`
	Thread int64  `json:"message_thread_id"`
	Text   string `json:"text"`
	Silent bool   `json:"disable_notification"`
}

// botAPI is a fake Bot API server.
type botAPI struct {
	srv     *httptest.Server
	mu      sync.Mutex
	msgs    []sent
	respond func(n int) (int, string) // n is the request number from 1
	calls   int
}

func newBotAPI(t *testing.T) *botAPI {
	b := &botAPI{}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m sent
		_ = json.NewDecoder(r.Body).Decode(&m)
		m.Path = r.URL.Path
		b.mu.Lock()
		b.calls++
		n := b.calls
		resp := b.respond
		b.mu.Unlock()
		code, body := 200, `{"ok":true,"result":{}}`
		if resp != nil {
			code, body = resp(n)
		}
		if code == 200 {
			b.mu.Lock()
			b.msgs = append(b.msgs, m)
			b.mu.Unlock()
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(b.srv.Close)
	return b
}

func (b *botAPI) messages() []sent {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]sent(nil), b.msgs...)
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

type harness struct {
	n       *Notifier
	api     *botAPI
	healthy atomic.Bool
	offset  atomic.Int64 // clock offset of the "decider"
	logs    *syncBuf
	reg     *prometheus.Registry
	cfg     config.Telegram
	queue   config.Queue
}

func setup(t *testing.T, mod func(*config.Telegram)) *harness {
	return setupQ(t, mod, nil)
}

func setupQ(t *testing.T, mod func(*config.Telegram), qmod func(*config.Queue)) *harness {
	t.Helper()
	h := &harness{api: newBotAPI(t), logs: &syncBuf{}, reg: prometheus.NewRegistry()}
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(testToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.cfg = config.Default().Notify.Telegram
	h.cfg.Enabled = true
	h.cfg.TokenFile = tokenFile
	h.cfg.ChatID = "-1001234"
	h.cfg.ThreadID = 77
	h.cfg.Prefix = "cluster-a"
	h.cfg.Hold = config.Duration(150 * time.Millisecond)
	h.cfg.MinInterval = config.Duration(time.Second)
	h.cfg.APIURL = h.api.srv.URL
	h.cfg.Timeout = config.Duration(2 * time.Second)
	if mod != nil {
		mod(&h.cfg)
	}
	h.queue = config.Default().Notify.Queue
	if qmod != nil {
		qmod(&h.queue)
	}
	h.healthy.Store(true)
	var d net.Dialer
	h.n = New(config.Notify{Telegram: h.cfg, Queue: h.queue}, Options{
		Instance: "egress-0",
		Version:  "test",
		Dial: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
			return d.DialContext(ctx, "tcp", net.JoinHostPort(host, itoa(port)))
		},
		Healthy:     h.healthy.Load,
		Log:         slog.New(slog.NewJSONHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Registerer:  h.reg,
		Tick:        10 * time.Millisecond,
		BackoffBase: 20 * time.Millisecond,
		Now:         func() time.Time { return time.Now().Add(time.Duration(h.offset.Load())) },
		Lang:        func() i18n.Lang { return i18n.EN },
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.n.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		<-done
		h.n.Close()
		if strings.Contains(h.logs.String(), testToken) {
			t.Error("the bot token got into the log")
		}
	})
	// The instance is ready at once (the initial "no tunnels" is not an outage).
	h.n.Instance(true, time.Now())
	return h
}

func itoa(p uint16) string { return strconv.Itoa(int(p)) }

func waitMsgs(t *testing.T, h *harness, n int) []sent {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if m := h.api.messages(); len(m) >= n {
			return m
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("want %d messages, got %d: %+v", n, len(h.api.messages()), h.api.messages())
	return nil
}

func TestDownThenUp(t *testing.T) {
	h := setup(t, nil)
	h.n.Upstream("vpn-2", false, time.Now(), "https://api.telegram.org/: dial tcp 149.154.167.220:443: i/o timeout")
	m := waitMsgs(t, h, 1)
	down := m[0]
	for _, want := range []string{"cluster-a: ", "upstream vpn-2 is unhealthy on egress-0", "UTC", "Probe error (egress-0): https://api.telegram.org/: dial tcp"} {
		if !strings.Contains(down.Text, want) {
			t.Errorf("no %q in the loss message: %s", want, down.Text)
		}
	}
	if down.Silent || down.ChatID != "-1001234" || down.Thread != 77 || down.Path != "/bot"+testToken+"/sendMessage" {
		t.Errorf("call parameters: %+v", down)
	}
	time.Sleep(50 * time.Millisecond)
	h.n.Upstream("vpn-2", true, time.Now(), "")
	m = waitMsgs(t, h, 2)
	up := m[1]
	if !strings.Contains(up.Text, "upstream vpn-2 recovered on egress-0") || !strings.Contains(up.Text, "downtime") || !up.Silent {
		t.Errorf("recovery message: %+v", up)
	}
	if v := testutil.ToFloat64(h.n.mMsgs.WithLabelValues("sent")); v != 2 {
		t.Errorf("sent = %v", v)
	}
}

func TestHoldSuppressesBlip(t *testing.T) {
	h := setup(t, nil)
	h.n.Upstream("vpn-2", false, time.Now(), "error")
	time.Sleep(50 * time.Millisecond) // shorter than the hold time
	h.n.Upstream("vpn-2", true, time.Now(), "")
	time.Sleep(400 * time.Millisecond)
	if m := h.api.messages(); len(m) != 0 {
		t.Fatalf("a blip shorter than the hold time must not be reported: %+v", m)
	}
}

func TestFlappingCollapsesIntoSummary(t *testing.T) {
	h := setup(t, func(c *config.Telegram) {
		c.Hold = config.Duration(30 * time.Millisecond)
		c.MinInterval = config.Duration(800 * time.Millisecond)
	})
	cycle := func() {
		h.n.Upstream("vpn-2", false, time.Now(), "error")
		time.Sleep(80 * time.Millisecond)
		h.n.Upstream("vpn-2", true, time.Now(), "")
		time.Sleep(40 * time.Millisecond)
	}
	cycle() // loss + recovery: two messages
	waitMsgs(t, h, 2)
	cycle() // then within the interval: suppressed
	cycle()
	cycle()
	if m := h.api.messages(); len(m) != 2 {
		t.Fatalf("extra messages within the interval: %d", len(m))
	}
	m := waitMsgs(t, h, 3)
	if !strings.Contains(m[2].Text, "is unstable") || !strings.Contains(m[2].Text, "3 connection losses") || !strings.Contains(m[2].Text, "healthy now") {
		t.Errorf("summary: %s", m[2].Text)
	}
	time.Sleep(200 * time.Millisecond)
	if n := len(h.api.messages()); n != 3 {
		t.Errorf("more messages after the summary: %d", n)
	}
}

func TestQueueWhileNoHealthyTunnel(t *testing.T) {
	h := setup(t, nil)
	h.healthy.Store(false)
	h.n.Upstream("vpn-2", false, time.Now(), "error")
	h.n.Instance(false, time.Now())
	deadline := time.Now().Add(2 * time.Second)
	for h.n.QueueLen() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if h.n.QueueLen() != 2 || len(h.api.messages()) != 0 {
		t.Fatalf("without tunnels: %d queued, %d sent", h.n.QueueLen(), len(h.api.messages()))
	}
	h.offset.Store(int64(2 * time.Minute)) // two minutes "passed"
	h.n.Instance(true, time.Now().Add(2*time.Minute))
	h.healthy.Store(true)
	m := waitMsgs(t, h, 3)
	all := m[0].Text + "\n" + m[1].Text + "\n" + m[2].Text
	iDown := strings.Index(all, "no healthy tunnel on egress-0")
	iUp := strings.Index(all, "a healthy tunnel is back on egress-0")
	if !strings.Contains(all, "upstream vpn-2 is unhealthy on egress-0") || iDown < 0 || iUp < iDown {
		t.Errorf("messages or the loss→recovery order: %s", all)
	}
	if !strings.Contains(all, "sent with a delay") {
		t.Errorf("no delay note: %s", all)
	}
}

func TestQueueOverflow(t *testing.T) {
	h := setupQ(t, nil, func(q *config.Queue) { q.Size = 2 })
	h.healthy.Store(false)
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		h.n.Upstream(n, false, time.Now(), "error")
	}
	deadline := time.Now().Add(2 * time.Second)
	for testutil.ToFloat64(h.n.mMsgs.WithLabelValues("dropped")) < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	h.healthy.Store(true)
	m := waitMsgs(t, h, 3)
	if !strings.Contains(m[0].Text, "3 events skipped") {
		t.Errorf("the first after overflow: %s", m[0].Text)
	}
	time.Sleep(100 * time.Millisecond)
	if n := len(h.api.messages()); n != 3 {
		t.Errorf("%d messages, want 3 (summary + the last 2)", n)
	}
}

func TestRetryWithBackoff(t *testing.T) {
	h := setup(t, nil)
	h.api.mu.Lock()
	h.api.respond = func(n int) (int, string) {
		if n <= 2 {
			return 500, `{"ok":false,"error_code":500,"description":"Internal"}`
		}
		return 200, `{"ok":true}`
	}
	h.api.mu.Unlock()
	h.n.Upstream("vpn-2", false, time.Now(), "error")
	waitMsgs(t, h, 1)
	if h.api.calls != 3 {
		t.Errorf("%d calls, want 3", h.api.calls)
	}
	if !strings.Contains(h.logs.String(), "retrying") {
		t.Error("retries are not in the log")
	}
}

func TestPermanentErrorNotRetried(t *testing.T) {
	h := setup(t, nil)
	h.api.mu.Lock()
	h.api.respond = func(int) (int, string) {
		return 400, `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`
	}
	h.api.mu.Unlock()
	h.n.Upstream("vpn-2", false, time.Now(), "error")
	deadline := time.Now().Add(2 * time.Second)
	for testutil.ToFloat64(h.n.mMsgs.WithLabelValues("failed")) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if h.api.calls != 1 {
		t.Errorf("a permanent error was retried: %d calls", h.api.calls)
	}
	if !strings.Contains(h.logs.String(), "chat not found") {
		t.Error("the Bot API error is not in the log")
	}
}

func TestGivesUpAfterMaxAttempts(t *testing.T) {
	h := setup(t, func(c *config.Telegram) {
		c.MaxAttempts = 3
		c.APIURL = "http://127.0.0.1:1" // nobody listens
	})
	h.n.Upstream("vpn-2", false, time.Now(), "error")
	deadline := time.Now().Add(3 * time.Second)
	for testutil.ToFloat64(h.n.mMsgs.WithLabelValues("failed")) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if v := testutil.ToFloat64(h.n.mMsgs.WithLabelValues("failed")); v != 1 {
		t.Fatalf("failed = %v", v)
	}
	if h.n.QueueLen() != 0 {
		t.Error("the message stayed in the queue")
	}
	// A connection error would contain the URL with the token: the log is checked for the token in Cleanup.
}

func TestStartAndDisabled(t *testing.T) {
	h := setup(t, func(c *config.Telegram) { c.NotifyStart = true })
	h.n.Started(3)
	m := waitMsgs(t, h, 1)
	if !strings.Contains(m[0].Text, "started egress-0 (version test, 3 upstreams)") || !m[0].Silent {
		t.Errorf("start: %+v", m[0])
	}

	off := setup(t, func(c *config.Telegram) { c.Enabled = false })
	off.n.Upstream("vpn-2", false, time.Now(), "error")
	off.n.Started(1)
	time.Sleep(300 * time.Millisecond)
	if len(off.api.messages()) != 0 {
		t.Error("disabled notifications sent a message")
	}
}

func TestRemovedUpstreamForgotten(t *testing.T) {
	h := setup(t, nil)
	h.n.Upstream("old", false, time.Now(), "error")
	h.n.Removed("old")
	time.Sleep(400 * time.Millisecond)
	if len(h.api.messages()) != 0 {
		t.Error("a removed upstream must not be reported")
	}
}

func TestInstanceNeverReady(t *testing.T) {
	api := newBotAPI(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(tokenFile, []byte(testToken), 0o600)
	cfg := config.Default().Notify.Telegram
	cfg.Enabled, cfg.TokenFile, cfg.ChatID, cfg.APIURL = true, tokenFile, "1", api.srv.URL
	cfg.Hold = config.Duration(100 * time.Millisecond)
	var healthy atomic.Bool
	var d net.Dialer
	n := New(config.Notify{Telegram: cfg, Queue: config.Default().Notify.Queue}, Options{Instance: "egress-1", Healthy: healthy.Load, Tick: 10 * time.Millisecond,
		Log: slog.New(slog.NewTextHandler(&syncBuf{}, nil)),
		Dial: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
			return d.DialContext(ctx, "tcp", net.JoinHostPort(host, itoa(port)))
		}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go n.Run(ctx)
	time.Sleep(300 * time.Millisecond) // readiness never came
	if n.QueueLen() != 1 {
		t.Fatalf("%d queued, want the \"no healthy tunnels\" message", n.QueueLen())
	}
	healthy.Store(true)
	n.Instance(true, time.Now())
	deadline := time.Now().Add(3 * time.Second)
	for len(api.messages()) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	m := api.messages()
	if len(m) != 2 || !strings.Contains(m[0].Text, "no healthy tunnel") || !strings.Contains(m[1].Text, "a healthy tunnel is back") {
		t.Fatalf("messages: %+v", m)
	}
	if !strings.HasPrefix(m[0].Text, "🚨 egress: no healthy tunnel on egress-1") {
		t.Errorf("default prefix: %s", m[0].Text)
	}
}

// The kind of a message shows from the first character: the mark tells whether it is bad or good.
func TestMessageMarks(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		kind string
		mark string
	}{
		{KindUpstreamDown, "🔴 "},
		{KindUpstreamUp, "🟢 "},
		{KindInstanceDown, "🚨 "},
		{KindInstanceUp, "✅ "},
	}
	for _, c := range cases {
		e := Event{Kind: c.kind, Instance: "egress-0", Upstream: "vpn-1", At: at, Since: at.Add(-time.Minute)}
		got := runText(i18n.EN, "cluster-a", []Event{e}, 0)
		if !strings.HasPrefix(got, c.mark) {
			t.Errorf("%v: no mark %q at the start: %s", c.kind, c.mark, got)
		}
	}
}

// The "N skipped" message did not go out (a temporary Bot API error): the
// note is not lost, the retry starts with it.
func TestDroppedNoteSurvivesFailedSend(t *testing.T) {
	h := setupQ(t, nil, func(q *config.Queue) { q.Size = 2 })
	h.api.mu.Lock()
	h.api.respond = func(n int) (int, string) {
		if n == 1 {
			return 500, `{"ok":false,"error_code":500,"description":"Internal"}`
		}
		return 200, `{"ok":true}`
	}
	h.api.mu.Unlock()
	h.healthy.Store(false)
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		h.n.Upstream(n, false, time.Now(), "error")
	}
	deadline := time.Now().Add(2 * time.Second)
	for testutil.ToFloat64(h.n.mMsgs.WithLabelValues("dropped")) < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	h.healthy.Store(true)
	m := waitMsgs(t, h, 3)
	if !strings.Contains(m[0].Text, "3 events skipped") {
		t.Fatalf("the \"skipped\" note was lost after a failed send; the first: %s", m[0].Text)
	}
	time.Sleep(100 * time.Millisecond)
	if n := len(h.api.messages()); n != 3 {
		t.Errorf("%d messages, want 3", n)
	}
}
