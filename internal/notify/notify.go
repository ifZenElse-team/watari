// Package notify sends Telegram notifications about lost and restored
// connectivity.
//
// Design: two goroutines, separate from the proxy.
//   - The "decider" receives events (an upstream became healthy/unhealthy,
//     the instance has no healthy tunnels left / has one again) through a
//     buffered channel — the event source never blocks — and once per tick
//     decides what to report: a hold time, at most one loss message per
//     upstream per min_interval, one summary when flapping. Decisions are
//     structured events (Event) in the queue store;
//   - The "sender", while the instance has a healthy tunnel, takes a ready
//     group of events from the store, turns it into messages (identical
//     events of different instances become one message with a list) and
//     sends them to the Bot API through a healthy tunnel (the same pool as
//     the proxy). A Telegram error is retried with a growing backoff, at
//     most max_attempts times.
//
// The store is process memory or a shared Redis (see redis.go) with a
// transparent fallback to memory while Redis is unavailable (failover.go).
//
// Messages are rendered when they are sent, in the notification language:
// notify.telegram.language, or the instance language (Options.Lang).
//
// The bot token is read from a file on every send and never written
// anywhere: HTTP client errors (they contain the URL with the token) are
// scrubbed.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/oneline"
)

// Dialer opens a connection through a tunnel (the pool).
type Dialer func(ctx context.Context, host string, port uint16) (net.Conn, error)

// Options are the notifier dependencies.
type Options struct {
	Instance   string
	Version    string
	Dial       Dialer
	Healthy    func() bool // whether there is a healthy tunnel
	Log        *slog.Logger
	Registerer prometheus.Registerer
	// Lang is the instance language, used when notify.telegram.language is
	// not set (it may change on reload); nil — i18n.ServiceLang("").
	Lang func() i18n.Lang
	// Tick is the step of the "decider" and of queue polling; 0 — 1 s (less in tests).
	Tick time.Duration
	// BackoffBase is the first backoff after a send error; 0 — 2 s.
	BackoffBase time.Duration
	// Now is the clock (tests); nil — time.Now.
	Now func() time.Time
	// IntroGrace is how long an upstream added to a running instance
	// (Added) that has not been healthy yet may be down before its loss is
	// reported; 0 — DefaultIntroGrace.
	IntroGrace time.Duration
}

// DefaultIntroGrace is the start grace of an upstream added to the
// configuration of a running instance: until it has been healthy once, it
// is being introduced (registered at its agent, its tunnel coming up), not
// failing. The same as the default start grace of a new instance at the
// controller (scaling start_grace). Once healthy, or once the grace has
// passed, a loss is reported after notify.telegram.hold as usual. The
// upstreams of a starting instance get no grace: a server that is down
// when an instance (re)starts is reported as before.
const DefaultIntroGrace = 3 * time.Minute

const instanceKey = "\x00instance"

type kind int

const (
	evUpstream kind = iota
	evInstance
	evRemoved
	evAdded
	evStart
	evInfo
)

type event struct {
	kind    kind
	name    string
	healthy bool
	at      time.Time
	err     string
	count   int    // for a start, the number of upstreams
	info    *Event // an informational event (evInfo)
}

// infoState suppresses the noise of informational events of one kind for one
// upstream: at most one message per min_interval, the rest as a summary when
// it expires.
type infoState struct {
	lastSent time.Time
	pending  *Event // the last suppressed change (From: the address it started from)
	count    int    // how many changes were suppressed
}

// entity is the state of one upstream (or of the instance) as far as
// notifications are concerned.
type entity struct {
	down      bool
	downSince time.Time
	lastErr   string
	notified  bool // the loss is accounted for (reported or suppressed by the interval)
	sentDown  bool // the loss message (or the "unhealthy now" summary) went out
	lastSent  time.Time
	losses    int  // confirmed losses not yet in messages
	blips     int  // short outages shorter than the hold time
	summary   bool // a summary message is due
	initial   bool // instance: the initial "no tunnels" at start is not an outage
	// introAt — the upstream was added to the configuration of the running
	// instance then and has not been healthy since (zero: not being
	// introduced): its loss waits for IntroGrace from introAt.
	introAt time.Time
}

// Notifier is the notifier.
type Notifier struct {
	opt      Options
	cfg      atomic.Pointer[config.Telegram]
	queueCfg atomic.Pointer[config.Queue]
	// wantQueue is notify.queue of the configuration read last, when it
	// differs from the one the notifier was started with (queueCfg); nil when
	// they are the same.
	wantQueue atomic.Pointer[config.Queue]
	events    chan event
	client    *http.Client

	ents  map[string]*entity    // the "decider" goroutine only
	infos map[string]*infoState // the "decider" goroutine only
	// wasEnabled is notify.telegram.enabled as the decider last saw it (the
	// "decider" goroutine only).
	wasEnabled bool

	store *failoverStore
	wake  chan struct{}
	seq   atomic.Uint64

	mMsgs    *prometheus.CounterVec
	mQueue   prometheus.Gauge
	mEvents  *prometheus.CounterVec
	mStore   *prometheus.GaugeVec
	mForeign prometheus.Counter
}

// New creates a notifier; Run starts it.
func New(nc config.Notify, o Options) *Notifier {
	cfg := nc.Telegram
	if o.Tick <= 0 {
		o.Tick = time.Second
	}
	if o.BackoffBase <= 0 {
		o.BackoffBase = 2 * time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Lang == nil {
		o.Lang = func() i18n.Lang { return i18n.ServiceLang("") }
	}
	if o.IntroGrace <= 0 {
		o.IntroGrace = DefaultIntroGrace
	}
	n := &Notifier{
		opt:    o,
		events: make(chan event, 256),
		ents:   map[string]*entity{},
		infos:  map[string]*infoState{},
		wake:   make(chan struct{}, 1),
		mMsgs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "watari_notify_messages_total",
			Help: "Telegram messages: sent, failed (not sent after all attempts), dropped (pushed out of an overflowing queue).",
		}, []string{"result"}),
		mQueue: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "watari_notify_queue_length",
			Help: "Messages in the queue (waiting for a healthy tunnel or a retry).",
		}),
		mEvents: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "watari_notify_events_total",
			Help: "Events for notifications: accepted, overflow (lost: the event channel was full).",
		}, []string{"result"}),
		mForeign: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "watari_notify_foreign_leases_total",
			Help: "Queue groups in Redis held by a foreign lease longer than queue.lease (or without expiry); the lease was cut to queue.lease.",
		}),
		mStore: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "watari_notify_store_active",
			Help: "Which notification queue store is in use now (1 for the active one): memory or redis.",
		}, []string{"store"}),
	}
	if o.Registerer != nil {
		o.Registerer.MustRegister(n.mMsgs, n.mQueue, n.mEvents, n.mStore, n.mForeign)
	}
	n.store = n.newStore(nc.Queue)
	n.client = &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
				host, ps, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				p, err := strconv.ParseUint(ps, 10, 16)
				if err != nil {
					return nil, err
				}
				return o.Dial(ctx, host, uint16(p))
			},
			DisableKeepAlives:   true,
			TLSHandshakeTimeout: 10 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	n.cfg.Store(&cfg)
	return n
}

// newStore creates the queue store. A Redis setup error (for example, a
// missing password file) does not bring the service down: the queue stays in
// memory, the error goes to the log.
func (n *Notifier) newStore(q config.Queue) *failoverStore {
	window := time.Duration(0) // in the memory of one instance there is nothing to merge with
	if q.Store == config.QueueRedis {
		window = q.MergeWindow.D()
	}
	f := &failoverStore{
		mem: newMemoryStore(window, q.Size, func() { n.mMsgs.WithLabelValues("dropped").Inc() }),
		log: n.opt.Log,
		onState: func(up bool) {
			n.mStore.WithLabelValues(config.QueueRedis).Set(b2f(up))
			n.mStore.WithLabelValues(config.QueueMemory).Set(b2f(!up))
		},
	}
	n.mStore.WithLabelValues(config.QueueMemory).Set(1)
	if q.Store == config.QueueRedis {
		n.mStore.WithLabelValues(config.QueueRedis).Set(0)
		rs, err := newRedisStore(q, n.opt.Instance)
		if err != nil {
			n.opt.Log.Error("Redis for notifications not set up, the queue is in memory", "error", err)
		} else {
			rs.onForeign = func(group string, ttl time.Duration) {
				n.mForeign.Inc()
				ttlText := "none"
				if ttl > 0 {
					ttlText = ttl.String()
				}
				n.opt.Log.Warn("notification group held by a foreign lease longer than queue.lease, lease cut",
					"group", group, "lease_ttl", ttlText, "queue_lease", q.Lease.D().String())
			}
			f.rds = rs
		}
	}
	n.queueCfg.Store(&q)
	return f
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// SetConfig changes the Telegram settings on the fly (configuration reload).
// notify.queue (the store, its limits, the Redis address and TLS) is read
// once, at start: a change of it is not applied, and so that it is not
// silently ignored, it is reported in the log (once per changed value) and
// in QueueRestartNeeded until the configuration is back to what runs or the
// instance is restarted.
func (n *Notifier) SetConfig(nc config.Notify) {
	cfg := nc.Telegram
	n.cfg.Store(&cfg)
	q := nc.Queue
	if reflect.DeepEqual(q, *n.queueCfg.Load()) {
		if n.wantQueue.Swap(nil) != nil {
			n.opt.Log.Info("notify.queue is back to the settings in use, no restart is needed")
		}
		return
	}
	if prev := n.wantQueue.Swap(&q); prev == nil || !reflect.DeepEqual(*prev, q) {
		n.opt.Log.Warn("notify.queue changed, NOT applied: the notification queue is set up at start, restart the instance to apply",
			"store_in_use", n.queueCfg.Load().Store, "store_configured", q.Store)
	}
}

// QueueRestartNeeded reports whether notify.queue of the current
// configuration differs from the one in use (applied only by a restart).
func (n *Notifier) QueueRestartNeeded() bool { return n.wantQueue.Load() != nil }

// StoreState says which queue store is in use now.
func (n *Notifier) StoreState() (configured, active string) {
	q := n.queueCfg.Load()
	active = config.QueueMemory
	if n.store.redisUp() {
		active = config.QueueRedis
	}
	return q.Store, active
}

// Close releases the Redis connection.
func (n *Notifier) Close() {
	if n.store.rds != nil {
		n.store.rds.close()
	}
}

func (n *Notifier) conf() *config.Telegram { return n.cfg.Load() }

// Lang is the notification language: notify.telegram.language, otherwise
// the instance language.
func (n *Notifier) Lang() i18n.Lang {
	if l, ok := i18n.Parse(n.conf().Language); ok {
		return l
	}
	return n.opt.Lang()
}

// Enabled reports whether notifications are enabled.
func (n *Notifier) Enabled() bool { return n.conf().Enabled }

// push hands an event to the decider. Health edges (and removals) are taken
// while notifications are off too: the decider keeps the current state, so
// that switching Telegram on starts from what is true now, not from what was
// true when it was switched off. Everything else is only for a notification
// and is dropped while they are off.
func (n *Notifier) push(e event) {
	if !n.Enabled() && e.kind != evUpstream && e.kind != evInstance && e.kind != evRemoved {
		return
	}
	select {
	case n.events <- e:
		n.mEvents.WithLabelValues("accepted").Inc()
	default:
		n.mEvents.WithLabelValues("overflow").Inc()
	}
}

// Upstream: an upstream became healthy or unhealthy (after the probe hysteresis).
func (n *Notifier) Upstream(name string, healthy bool, at time.Time, errText string) {
	n.push(event{kind: evUpstream, name: name, healthy: healthy, at: at, err: errText})
}

// Added: the upstream was added to the configuration of the running
// instance (not at start): until it is healthy once, it is being
// introduced and its loss is reported only after IntroGrace.
func (n *Notifier) Added(name string) {
	n.push(event{kind: evAdded, name: name, at: n.opt.Now()})
}

// Removed: an upstream was removed from the configuration; its pending
// notifications are dropped.
func (n *Notifier) Removed(name string) { n.push(event{kind: evRemoved, name: name}) }

// Instance: the instance got its first healthy tunnel or lost its last one.
func (n *Notifier) Instance(ready bool, at time.Time) {
	n.push(event{kind: evInstance, healthy: ready, at: at})
}

// Started: the instance started (reported if notify_start).
func (n *Notifier) Started(upstreams int) {
	n.push(event{kind: evStart, at: n.opt.Now(), count: upstreams})
}

// EndpointChanged: the server address of a tunnel changed (informational,
// ℹ️, silent). reason: dns — the name started to resolve to another address,
// config — the address was changed in the configuration.
func (n *Notifier) EndpointChanged(upstream, host, from, to, reason string, at time.Time) {
	n.push(event{kind: evInfo, name: upstream, at: at, info: &Event{
		Kind: KindEndpointChanged, Upstream: upstream, At: at, Host: host, From: from, To: to, Reason: reason, Silent: true}})
}

// ExitChanged: the tunnel started to reach the internet from another address
// (informational).
func (n *Notifier) ExitChanged(upstream, from, to, country string, at time.Time) {
	n.push(event{kind: evInfo, name: upstream, at: at, info: &Event{
		Kind: KindExitChanged, Upstream: upstream, At: at, From: from, To: to, Country: country, Silent: true}})
}

// ManagedWaiting: a managed upstream has been waiting for parameters from
// the controller longer than managed.alert_after (⚠️, with sound). The caller
// reports once per waiting episode; repeats within min_interval are merged
// as for informational events.
func (n *Notifier) ManagedWaiting(upstream string, since time.Time, detail i18n.Message) {
	at := n.opt.Now()
	e := &Event{Kind: KindManagedWaiting, Upstream: upstream, At: at, Since: since}
	e.setDetail(detail, n.Lang())
	n.push(event{kind: evInfo, name: upstream, at: at, info: e})
}

// handleInfo: the first informational event of a kind for an upstream goes
// out at once; the following ones within min_interval accumulate and go out
// as one summary (tickInfo).
func (n *Notifier) handleInfo(ev event) {
	e := *ev.info
	key := e.Kind + "\x00" + e.Upstream
	st, ok := n.infos[key]
	if !ok {
		st = &infoState{}
		n.infos[key] = st
	}
	now := n.opt.Now()
	if st.lastSent.IsZero() || now.Sub(st.lastSent) >= n.conf().MinInterval.D() {
		n.emit(e)
		st.lastSent = now
		return
	}
	if st.pending == nil {
		p := e
		st.pending = &p
	} else {
		st.pending.To, st.pending.Country, st.pending.At = e.To, e.Country, e.At
		if e.Reason == "config" {
			st.pending.Reason = e.Reason
		}
	}
	st.count++
}

func (n *Notifier) tickInfo(now time.Time, interval time.Duration) {
	for _, st := range n.infos {
		if st.pending == nil || now.Sub(st.lastSent) < interval {
			continue
		}
		e := *st.pending
		if st.count > 1 && (e.Kind == KindEndpointChanged || e.Kind == KindExitChanged) {
			e.setDetail(i18n.M("notify.info_summary", "interval", fmtDur(interval), "n", st.count, "to", e.To), n.Lang())
		}
		n.emit(e)
		st.pending, st.count, st.lastSent = nil, 0, now
	}
}

// begin sets the decider's start state. The instance starts "without
// tunnels", but that is not an outage: it is reported only if readiness does
// not come within the hold time.
func (n *Notifier) begin() {
	n.ents[instanceKey] = &entity{down: true, downSince: n.opt.Now(), initial: true}
	n.wasEnabled = n.conf().Enabled
}

// Run works until ctx is cancelled.
func (n *Notifier) Run(ctx context.Context) {
	n.begin()
	var wg sync.WaitGroup
	wg.Go(func() { n.sender(ctx) })
	t := time.NewTicker(n.opt.Tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case e := <-n.events:
			n.handle(e)
		case <-t.C:
			n.tick()
		}
	}
}

func (n *Notifier) entity(name string) *entity {
	e, ok := n.ents[name]
	if !ok {
		e = &entity{}
		n.ents[name] = e
	}
	return e
}

// syncEnabled notices notify.telegram.enabled being switched and resets what
// the decider remembers about messages (sent, suppressed, due summaries):
// those describe the conversation before the switch. Whether an upstream is
// down, and since when, is kept: it is tracked while notifications are off
// too, so an outage that is still going on is reported after switching on,
// and a recovery nobody was told about is not.
func (n *Notifier) syncEnabled() bool {
	enabled := n.conf().Enabled
	if enabled == n.wasEnabled {
		return enabled
	}
	n.wasEnabled = enabled
	for _, e := range n.ents {
		e.notified, e.sentDown, e.summary = false, false, false
		e.losses, e.blips, e.lastSent = 0, 0, time.Time{}
	}
	clear(n.infos)
	return enabled
}

func (n *Notifier) handle(ev event) {
	enabled := n.syncEnabled()
	switch ev.kind {
	case evStart:
		if enabled && n.conf().NotifyStart {
			e := Event{Kind: KindStart, At: ev.at, Silent: true}
			e.setDetail(i18n.M("notify.start_detail", "version", n.opt.Version, "n", ev.count), n.Lang())
			n.emit(e)
		}
		return
	case evAdded:
		e := n.entity(ev.name)
		*e = entity{introAt: ev.at}
		return
	case evRemoved:
		delete(n.ents, ev.name)
		for k := range n.infos {
			if strings.HasSuffix(k, "\x00"+ev.name) {
				delete(n.infos, k)
			}
		}
		return
	case evInfo:
		if enabled {
			n.handleInfo(ev)
		}
		return
	}
	key := ev.name
	if ev.kind == evInstance {
		key = instanceKey
	}
	e := n.entity(key)
	if ev.healthy {
		e.introAt = time.Time{} // introduced: from now on a loss is a loss
	}
	if !ev.healthy {
		if ev.err != "" {
			e.lastErr = ev.err
		}
		if !e.down {
			e.down, e.downSince = true, ev.at
		}
		return
	}
	if !e.down {
		return
	}
	e.down = false
	if !enabled {
		// State only: nothing was reported, nothing is counted.
		e.initial = false
		return
	}
	switch {
	case e.notified && e.sentDown:
		up := Event{Kind: KindUpstreamUp, Upstream: key, At: ev.at, Since: e.downSince, Silent: n.conf().SilentRecovery}
		if key == instanceKey {
			up.Kind, up.Upstream = KindInstanceUp, ""
		}
		n.emit(up)
		e.lastSent = n.opt.Now()
	case e.notified:
		// The loss was not reported (suppressed by the interval): the summary will tell.
		e.summary = true
	case !e.initial:
		e.blips++
		if e.blips >= 3 {
			e.summary = true
		}
	}
	e.notified, e.sentDown, e.initial = false, false, false
}

func (n *Notifier) tick() {
	cfg := n.conf()
	if !n.syncEnabled() {
		return
	}
	now := n.opt.Now()
	n.tickInfo(now, cfg.MinInterval.D())
	for key, e := range n.ents {
		if e.down && !e.notified && !e.introAt.IsZero() && now.Sub(e.introAt) < n.opt.IntroGrace {
			continue // being introduced: not a loss yet
		}
		if e.down && !e.notified && now.Sub(e.downSince) >= cfg.Hold.D() {
			e.notified = true
			e.losses++
			if e.lastSent.IsZero() || now.Sub(e.lastSent) >= cfg.MinInterval.D() {
				down := Event{Kind: KindUpstreamDown, Upstream: key, At: e.downSince, Error: short(e.lastErr)}
				if key == instanceKey {
					down = Event{Kind: KindInstanceDown, At: e.downSince}
				}
				n.emit(down)
				e.sentDown, e.lastSent = true, now
				e.losses, e.blips, e.summary = 0, 0, false
			} else {
				e.summary = true
			}
		}
		if e.summary && now.Sub(e.lastSent) >= cfg.MinInterval.D() {
			detail := i18n.M("notify.unstable_up", "losses", e.losses, "blips", e.blips)
			if e.down {
				detail = i18n.M("notify.unstable_down", "losses", e.losses, "blips", e.blips, "since", fmtTime(e.downSince))
				if e.lastErr != "" && key != instanceKey {
					detail = i18n.M("notify.unstable_down_error", "losses", e.losses, "blips", e.blips, "since", fmtTime(e.downSince),
						"error", short(e.lastErr))
				}
			}
			ev := Event{Kind: KindUpstreamUnstable, Upstream: key, At: now, Silent: !e.down}
			ev.setDetail(detail, n.Lang())
			if key == instanceKey {
				ev.Kind, ev.Upstream = KindInstanceUnstable, ""
			}
			n.emit(ev)
			e.lastSent, e.summary = now, false
			e.losses, e.blips = 0, 0
			if e.down {
				e.sentDown = true // the recovery will be reported separately
			}
		}
	}
}

// emit puts an event into the queue store.
func (n *Notifier) emit(e Event) {
	e.Instance = n.opt.Instance
	e.Emitted = n.opt.Now()
	e.ID = fmt.Sprintf("%s-%d-%d", n.opt.Instance, e.Emitted.UnixNano(), n.seq.Add(1))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = n.store.Push(ctx, e) // on a Redis error the event goes to memory
	n.mQueue.Set(float64(n.store.Len()))
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

func (n *Notifier) head() string {
	if p := n.conf().Prefix; p != "" {
		return p
	}
	return "watari"
}

// QueueLen is the number of events in this instance's in-memory queue.
func (n *Notifier) QueueLen() int { return n.store.Len() }

func (n *Notifier) sender(ctx context.Context) {
	var notBefore time.Time
	t := time.NewTicker(n.opt.Tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-n.wake:
		case <-t.C:
		}
		n.store.maintain(ctx, time.Now())
		for ctx.Err() == nil && n.conf().Enabled {
			if time.Now().Before(notBefore) || !n.opt.Healthy() {
				break
			}
			now := n.opt.Now()
			b, err := n.store.Claim(ctx, now)
			if err != nil || b == nil {
				break
			}
			wait, more := n.deliver(ctx, b, now)
			n.mQueue.Set(float64(n.store.Len()))
			if !more {
				notBefore = time.Now().Add(wait)
				break
			}
		}
	}
}

// deliver sends the messages of a batch in order. It returns false and a
// backoff if sending failed and the batch was postponed.
func (n *Notifier) deliver(ctx context.Context, b *Batch, now time.Time) (time.Duration, bool) {
	cfg := n.conf()
	q := n.queueCfg.Load()
	msgs := render(n.Lang(), n.head(), b, now, q.MaxAge.D(), cfg.MinInterval.D())
	done := 0
	dropsSent := false // the "N skipped" message was sent (or rejected for good)
	for _, m := range msgs {
		retryAfter, permanent, err := n.send(ctx, m)
		if err == nil {
			n.mMsgs.WithLabelValues("sent").Inc()
			done += m.n
			dropsSent = dropsSent || m.drops
			continue
		}
		if permanent {
			n.mMsgs.WithLabelValues("failed").Inc()
			n.opt.Log.Error("notification rejected by the Bot API, message dropped", "error", err)
			done += m.n
			dropsSent = dropsSent || m.drops
			continue
		}
		if !dropsSent {
			// "N skipped" did not go out: the counter stays in the store until
			// the next attempt (Nack removes Batch.Dropped as delivered).
			b.Dropped = 0
		}
		res, nerr := n.store.Nack(ctx, b, done, time.Now(), Retry{
			Base: n.opt.BackoffBase, Cap: time.Minute, RetryAfter: retryAfter, MaxAttempts: cfg.MaxAttempts,
		})
		if nerr != nil {
			n.opt.Log.Warn("postponing delivery failed (the group returns when the lease expires)", "error", nerr)
			return time.Second, false
		}
		if res.Dropped {
			n.mMsgs.WithLabelValues("failed").Inc()
			n.opt.Log.Error("notification not sent, attempts exhausted, dropped", "attempts", res.Attempts, "error", err)
			return 0, true
		}
		n.opt.Log.Warn("notification not sent, retrying", "attempt", res.Attempts, "retry_in", res.Wait.String(), "error", err)
		return 0, false
	}
	if err := n.store.Ack(ctx, b, done, now); err != nil {
		n.opt.Log.Warn("delivery acknowledgement not written (the message may repeat)", "error", err)
	}
	return 0, true
}

type apiResponse struct {
	OK          bool   `json:"ok"`
	ErrorCode   int    `json:"error_code"`
	Description string `json:"description"`
	Parameters  struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

// send is one sendMessage call. The error never contains the token.
func (n *Notifier) send(ctx context.Context, m outMsg) (retryAfter time.Duration, permanent bool, err error) {
	cfg := n.conf()
	raw, err := os.ReadFile(cfg.TokenFile)
	if err != nil {
		return 0, false, fmt.Errorf("token file: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return 0, true, errors.New("token file is empty")
	}
	// A text over the Bot API limit is refused (400) and would be dropped:
	// it is cut at a character boundary, with a marker, instead (#121).
	text := oneline.CutUTF16(m.text, oneline.TelegramLimit)
	body := map[string]any{"chat_id": cfg.ChatID, "text": text, "disable_notification": m.silent}
	if cfg.ThreadID != 0 {
		body["message_thread_id"] = cfg.ThreadID
	}
	b, _ := json.Marshal(body)
	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout.D())
	defer cancel()
	endpoint := strings.TrimRight(cfg.APIURL, "/") + "/bot" + token + "/sendMessage"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(b))
	if err != nil {
		return 0, true, scrub(errors.New("invalid Bot API address"), token)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // url.Error holds the URL with the token
		}
		return 0, false, scrub(err, token)
	}
	defer func() { _ = resp.Body.Close() }()
	var ar apiResponse
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&ar)
	if resp.StatusCode == http.StatusOK && ar.OK {
		return 0, false, nil
	}
	err = scrub(fmt.Errorf("response of the Bot API: HTTP %d: %s", resp.StatusCode, short(ar.Description)), token)
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return time.Duration(ar.Parameters.RetryAfter) * time.Second, false, err
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		return 0, true, err // wrong chat, token, topic: retrying will not help
	}
	return 0, false, err
}

func scrub(err error, token string) error {
	if err == nil || token == "" || !strings.Contains(err.Error(), token) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), token, "***"))
}
