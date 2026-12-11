package notify

import (
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// decider is a notifier whose goroutines are not started: the test calls the
// decider (handle, tick) and the delivery itself and owns the clock, so
// nothing depends on how fast the machine is.
type decider struct {
	t   *testing.T
	n   *Notifier
	now time.Time
	cfg config.Notify
	// last is what the last after() took out of the queue.
	last []Event
}

func newDecider(t *testing.T, enabled bool, apiURL string) *decider {
	t.Helper()
	d := &decider{t: t, now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(testToken), 0o600); err != nil {
		t.Fatal(err)
	}
	d.cfg = config.Default().Notify
	tg := &d.cfg.Telegram
	tg.Enabled, tg.TokenFile, tg.ChatID, tg.APIURL = enabled, tokenFile, "-1", apiURL
	tg.Hold, tg.MinInterval, tg.MaxAttempts = config.Duration(30*time.Second), config.Duration(10*time.Minute), 3
	var dialer net.Dialer
	d.n = New(d.cfg, Options{
		Instance: "egress-0", Version: "test", Healthy: func() bool { return true },
		Dial: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, itoa(port)))
		},
		Log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:         func() time.Time { return d.now },
		Lang:        func() i18n.Lang { return i18n.EN },
		BackoffBase: time.Second,
	})
	t.Cleanup(d.n.Close)
	d.n.begin()
	return d
}

func (d *decider) enable(on bool) {
	d.cfg.Telegram.Enabled = on
	d.n.SetConfig(d.cfg)
}

// upstream reports a health edge the way the application does: through the
// event channel, which the test then drains into the decider.
func (d *decider) upstream(name string, healthy bool) {
	d.t.Helper()
	d.n.Upstream(name, healthy, d.now, "probe failed")
	d.pump()
}

func (d *decider) pump() {
	for {
		select {
		case e := <-d.n.events:
			d.n.handle(e)
		default:
			return
		}
	}
}

// after moves the clock, runs one decider tick and returns the kinds of the
// events it and the calls before it put into the queue ("kind upstream").
func (d *decider) after(dt time.Duration) []string {
	d.t.Helper()
	d.now = d.now.Add(dt)
	d.n.tick()
	var out []string
	d.last = nil
	for {
		b, err := d.n.store.mem.Claim(d.t.Context(), d.now.Add(time.Hour))
		if err != nil || b == nil {
			return out
		}
		for _, e := range b.Events {
			out = append(out, e.Kind+" "+e.Upstream)
		}
		d.last = append(d.last, b.Events...)
		_ = d.n.store.mem.Ack(d.t.Context(), b, len(b.Events), d.now)
	}
}

func same(a []string, b ...string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Health edges that happen while Telegram is off must not leave the decider
// with the state it had when it was switched off.
func TestEdgeStateAcrossDisable(t *testing.T) {
	// A loss was reported, then notifications were switched off and the
	// upstream recovered. After switching on, a new loss is a new loss (it
	// used to be ignored: the upstream was still "down" for the decider), and
	// the recovery nobody could be told about is not reported late.
	d := newDecider(t, true, "http://127.0.0.1:1")
	d.n.Instance(true, d.now)
	d.upstream("vpn-1", false)
	if got := d.after(time.Minute); !same(got, KindUpstreamDown+" vpn-1") {
		t.Fatalf("loss: %v", got)
	}
	d.enable(false)
	d.upstream("vpn-1", true)
	if got := d.after(time.Minute); len(got) != 0 {
		t.Fatalf("while off: %v", got)
	}
	d.enable(true)
	if got := d.after(time.Minute); len(got) != 0 {
		t.Fatalf("after switching on, nothing is wrong: %v", got)
	}
	d.upstream("vpn-1", false)
	// The interval since the message before the switch does not suppress
	// this one: the bookkeeping was reset.
	if got := d.after(time.Minute); !same(got, KindUpstreamDown+" vpn-1") {
		t.Fatalf("a loss after switching on: %v", got)
	}
	d.upstream("vpn-1", true)
	if got := d.after(time.Second); !same(got, KindUpstreamUp+" vpn-1") {
		t.Fatalf("recovery: %v", got)
	}
}

func TestEdgeStateEnabledLater(t *testing.T) {
	// The instance starts with Telegram off and becomes ready; one upstream
	// goes down. Switching on reports the outage that is going on, and does
	// not report "no healthy tunnel" (the readiness event used to be dropped,
	// so the start state looked like an outage).
	d := newDecider(t, false, "http://127.0.0.1:1")
	d.n.Instance(true, d.now)
	d.n.Started(2) // not an edge: dropped while off
	d.upstream("vpn-2", false)
	if got := d.after(time.Hour); len(got) != 0 {
		t.Fatalf("while off: %v", got)
	}
	d.enable(true)
	if got := d.after(time.Second); !same(got, KindUpstreamDown+" vpn-2") {
		t.Fatalf("after switching on: %v", got)
	}
	// Switched off while an outage is reported, recovered while off, switched
	// on: no late recovery message, no summary.
	d.enable(false)
	d.upstream("vpn-2", true)
	d.enable(true)
	if got := d.after(time.Hour); len(got) != 0 {
		t.Fatalf("late messages: %v", got)
	}
}

// A batch that is only the "N skipped" note, failing to go out, is retried
// with the usual backoff and dropped after max_attempts (it used to be
// retried every backoff base for ever, as "attempt 0").
func TestDroppedNoteBackoffAndLimit(t *testing.T) {
	api := newBotAPI(t)
	api.respond = func(int) (int, string) { return 500, `{"ok":false,"error_code":500,"description":"Internal"}` }
	d := newDecider(t, true, api.srv.URL)
	mem := d.n.store.mem
	mem.dropped = 4
	ctx := t.Context()
	claim := func(at time.Time) *Batch {
		b, err := mem.Claim(ctx, at)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	t0 := time.Now() // deliver stamps the retry with the wall clock
	b := claim(t0)
	if b == nil || b.Group != "" || b.Dropped != 4 {
		t.Fatalf("batch: %+v", b)
	}
	if wait, more := d.n.deliver(ctx, b, d.now); wait != 0 || more {
		t.Fatalf("first failure: wait %v, more %v", wait, more)
	}
	if mem.dropAttempts != 1 || mem.dropped != 4 {
		t.Fatalf("after the first failure: attempts %d, dropped %d", mem.dropAttempts, mem.dropped)
	}
	// Backoff: base (1 s) from the failure, then twice that.
	if due := mem.dropDue; due.Before(t0.Add(time.Second)) || due.After(time.Now().Add(time.Second)) {
		t.Fatalf("first backoff: due %v after the claim", due.Sub(t0))
	}
	if claim(mem.dropDue.Add(-time.Millisecond)) != nil {
		t.Fatal("claimed before the backoff expired")
	}
	if b = claim(mem.dropDue); b == nil {
		t.Fatal("not claimed after the backoff")
	}
	t1 := time.Now()
	d.n.deliver(ctx, b, d.now)
	if due := mem.dropDue; mem.dropAttempts != 2 || due.Before(t1.Add(2*time.Second)) || due.After(time.Now().Add(2*time.Second)) {
		t.Fatalf("second failure: attempts %d, due %v after the attempt", mem.dropAttempts, due.Sub(t1))
	}
	// The third failure is the last one (max_attempts 3): the note is given up.
	b = claim(mem.dropDue)
	if wait, more := d.n.deliver(ctx, b, d.now); wait != 0 || !more {
		t.Fatalf("last failure: wait %v, more %v", wait, more)
	}
	if mem.dropped != 0 || mem.dropAttempts != 0 || claim(t0.Add(time.Hour)) != nil {
		t.Fatalf("the note was not given up: dropped %d, attempts %d", mem.dropped, mem.dropAttempts)
	}
	if api.calls != 3 || testutil.ToFloat64(d.n.mMsgs.WithLabelValues("failed")) != 1 {
		t.Fatalf("%d calls, failed %v", api.calls, testutil.ToFloat64(d.n.mMsgs.WithLabelValues("failed")))
	}

	// A note that goes out after a failure starts the count again.
	mem.dropped = 2
	d.n.deliver(ctx, claim(time.Now()), d.now)
	api.mu.Lock()
	api.respond = nil
	api.mu.Unlock()
	if _, more := d.n.deliver(ctx, claim(mem.dropDue), d.now); !more || mem.dropped != 0 || mem.dropAttempts != 0 || !mem.dropDue.IsZero() {
		t.Fatalf("after delivery: dropped %d, attempts %d", mem.dropped, mem.dropAttempts)
	}
}

// The tests below check what the decider decides over hold and min_interval;
// they own the clock (hold 30 s, min_interval 10 min in newDecider).

func TestHoldSuppressesBlip(t *testing.T) {
	d := newDecider(t, true, "http://127.0.0.1:1")
	d.n.Instance(true, d.now)
	d.upstream("vpn-2", false)
	if got := d.after(29 * time.Second); len(got) != 0 { // shorter than the hold time
		t.Fatalf("before the hold time: %v", got)
	}
	d.upstream("vpn-2", true)
	if got := d.after(time.Hour); len(got) != 0 {
		t.Fatalf("a blip shorter than the hold time must not be reported: %v", got)
	}
}

func TestFlappingCollapsesIntoSummary(t *testing.T) {
	d := newDecider(t, true, "http://127.0.0.1:1")
	d.n.Instance(true, d.now)
	d.upstream("vpn-2", false)
	if got := d.after(time.Minute); !same(got, KindUpstreamDown+" vpn-2") {
		t.Fatalf("loss: %v", got)
	}
	d.upstream("vpn-2", true)
	if got := d.after(time.Second); !same(got, KindUpstreamUp+" vpn-2") {
		t.Fatalf("recovery: %v", got)
	}
	for range 3 { // within the interval: suppressed
		d.upstream("vpn-2", false)
		if got := d.after(time.Minute); len(got) != 0 {
			t.Fatalf("a loss within the interval: %v", got)
		}
		d.upstream("vpn-2", true)
		if got := d.after(10 * time.Second); len(got) != 0 {
			t.Fatalf("a recovery within the interval: %v", got)
		}
	}
	if got := d.after(10 * time.Minute); !same(got, KindUpstreamUnstable+" vpn-2") {
		t.Fatalf("summary: %v", got)
	}
	if s := d.last[0]; !strings.Contains(s.Detail, "3 connection losses") || !strings.Contains(s.Detail, "healthy now") || !s.Silent {
		t.Errorf("summary: %+v", s)
	}
	if got := d.after(time.Hour); len(got) != 0 {
		t.Errorf("more after the summary: %v", got)
	}
}

func TestRemovedUpstreamForgotten(t *testing.T) {
	d := newDecider(t, true, "http://127.0.0.1:1")
	d.n.Instance(true, d.now)
	d.upstream("old", false)
	d.n.Removed("old")
	d.pump()
	if got := d.after(time.Hour); len(got) != 0 {
		t.Fatalf("a removed upstream must not be reported: %v", got)
	}
}

// A removed upstream forgets its suppressed informational events.
func TestInfoForgottenOnRemove(t *testing.T) {
	d := newDecider(t, true, "http://127.0.0.1:1")
	d.n.Instance(true, d.now)
	d.n.ExitChanged("vpn-1", "A", "B", "", d.now)
	d.pump()
	if got := d.after(time.Second); !same(got, KindExitChanged+" vpn-1") {
		t.Fatalf("the first change: %v", got)
	}
	d.n.ExitChanged("vpn-1", "B", "C", "", d.now)
	d.n.Removed("vpn-1")
	d.pump()
	if got := d.after(time.Hour); len(got) != 0 {
		t.Fatalf("no summary is needed after the upstream is removed: %v", got)
	}
}

// notify.queue is set up at start; a reload that changes it is not applied,
// and says so: a WARN once per changed value and QueueRestartNeeded until
// the configuration is back or the instance restarts.
func TestQueueChangeNeedsRestart(t *testing.T) {
	h := setup(t, nil)
	nc := config.Notify{Telegram: h.cfg, Queue: h.queue}
	warns := func() int { return strings.Count(h.logs.String(), "notify.queue changed, NOT applied") }

	h.n.SetConfig(nc) // the same queue: nothing to say
	nc.Telegram.Prefix = "cluster-b"
	h.n.SetConfig(nc) // Telegram settings are applied on the fly
	if h.n.QueueRestartNeeded() || warns() != 0 {
		t.Fatalf("restart needed without a queue change (warnings: %d)", warns())
	}

	nc.Queue.Store = config.QueueRedis
	nc.Queue.Redis.Addr = "redis.example.com:6379"
	h.n.SetConfig(nc)
	if configured, active := h.n.StoreState(); !h.n.QueueRestartNeeded() || warns() != 1 || configured != config.QueueMemory || active != config.QueueMemory {
		t.Fatalf("after the change: needed %v, warnings %d, store %s/%s", h.n.QueueRestartNeeded(), warns(), configured, active)
	}
	if !strings.Contains(h.logs.String(), `"store_configured":"redis"`) || !strings.Contains(h.logs.String(), `"store_in_use":"memory"`) {
		t.Errorf("the warning does not name the stores: %s", h.logs.String())
	}
	h.n.SetConfig(nc) // the same pending change: no second warning
	if warns() != 1 {
		t.Fatalf("%d warnings for one change", warns())
	}
	nc.Queue.Redis.TLS.Enabled = true // another change: another warning
	h.n.SetConfig(nc)
	if !h.n.QueueRestartNeeded() || warns() != 2 {
		t.Fatalf("a second change: needed %v, warnings %d", h.n.QueueRestartNeeded(), warns())
	}
	nc.Queue = h.queue // back to what runs
	h.n.SetConfig(nc)
	if h.n.QueueRestartNeeded() || !strings.Contains(h.logs.String(), "no restart is needed") {
		t.Fatal("still needed after the configuration is back")
	}
}
