package notify

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/testwait"
)

type node struct {
	n       *Notifier
	healthy atomic.Bool
	logs    *syncBuf
}

func redisQueue(addr string) config.Queue {
	q := config.Default().Notify.Queue
	q.Store = config.QueueRedis
	q.Redis.Addr = addr
	q.Redis.KeyPrefix = "test:"
	q.MergeWindow = config.Duration(300 * time.Millisecond)
	// A slow answer of Redis is an outage for the notifier (it moves the
	// queue to memory for redisRecheck): with a short timeout a loaded
	// machine (-race, CI) "loses" the local miniredis and the tests of the
	// shared queue fail. Neither the timeout nor the lease is what these
	// tests exercise (lease expiry is tested with its own lease and
	// FastForward), so both are generous.
	q.Lease = config.Duration(testwait.Budget(30 * time.Second))
	q.Redis.Timeout = config.Duration(testwait.Budget(5 * time.Second))
	return q
}

// startNode starts a notifier instance with a shared queue in Redis.
func startNode(t *testing.T, inst string, api *botAPI, q config.Queue) *node {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(testToken), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default().Notify.Telegram
	cfg.Enabled, cfg.TokenFile, cfg.ChatID, cfg.APIURL, cfg.Prefix = true, tokenFile, "-1", api.srv.URL, "cluster-a"
	cfg.Hold = config.Duration(50 * time.Millisecond)
	cfg.MinInterval = config.Duration(time.Second)
	nd := &node{logs: &syncBuf{}}
	nd.healthy.Store(true)
	var d net.Dialer
	nd.n = New(config.Notify{Telegram: cfg, Queue: q}, Options{
		Instance: inst, Version: "test", Healthy: nd.healthy.Load,
		Dial: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
			return d.DialContext(ctx, "tcp", net.JoinHostPort(host, itoa(port)))
		},
		Log:         slog.New(slog.NewJSONHandler(nd.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Tick:        10 * time.Millisecond,
		BackoffBase: 20 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { nd.n.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		<-done
		nd.n.Close()
		if strings.Contains(nd.logs.String(), testToken) {
			t.Errorf("%s: token in the log", inst)
		}
	})
	nd.n.Instance(true, time.Now())
	testwait.For(t, inst+": Redis connected", func() bool {
		_, active := nd.n.StoreState()
		return active == config.QueueRedis
	})
	return nd
}

// groupLen is the number of events waiting in a group of the shared queue.
func groupLen(t *testing.T, mr *miniredis.Miniredis, group string) int {
	t.Helper()
	l, err := mr.List("test:notify:group:" + group)
	if err != nil && !errors.Is(err, miniredis.ErrKeyNotFound) {
		t.Fatal(err)
	}
	return len(l)
}

func TestRedisThreeInstancesDedupe(t *testing.T) {
	mr := miniredis.RunT(t)
	api := newBotAPI(t)
	q := redisQueue(mr.Addr())
	nodes := []*node{startNode(t, "egress-0", api, q), startNode(t, "egress-1", api, q), startNode(t, "egress-2", api, q)}
	// Identical events of the instances are merged when they are in the
	// group together when it is taken. In production they arrive within the
	// merge window; here the deciders of the three instances may be
	// scheduled far apart, so nobody may deliver (no healthy tunnel) until
	// all three events are in Redis: what is tested is the merge and that
	// exactly one instance delivers, not the scheduler.
	setHealthy := func(v bool) {
		for _, nd := range nodes {
			nd.healthy.Store(v)
		}
	}

	setHealthy(false)
	for _, nd := range nodes {
		nd.n.Upstream("vpn-2", false, time.Now(), "dial tcp: i/o timeout")
	}
	testwait.For(t, "three loss events in the group", func() bool { return groupLen(t, mr, "upstream:vpn-2") == 3 })
	setHealthy(true)
	m := waitAPI(t, api, 1)
	if !strings.Contains(m[0].Text, "upstream vpn-2 is unhealthy on egress-0, egress-1, egress-2") &&
		!containsAll(m[0].Text, "upstream vpn-2 is unhealthy on", "egress-0", "egress-1", "egress-2") {
		t.Fatalf("merge: %s", m[0].Text)
	}
	testwait.For(t, "the loss group acknowledged", func() bool { return groupLen(t, mr, "upstream:vpn-2") == 0 })
	setHealthy(false)
	for _, nd := range nodes {
		nd.n.Upstream("vpn-2", true, time.Now(), "")
	}
	testwait.For(t, "three recovery events in the group", func() bool { return groupLen(t, mr, "upstream:vpn-2") == 3 })
	setHealthy(true)
	m = waitAPI(t, api, 2)
	if !containsAll(m[1].Text, "upstream vpn-2 recovered on", "egress-0", "egress-1", "egress-2") {
		t.Fatalf("recovery: %s", m[1].Text)
	}
	time.Sleep(700 * time.Millisecond)
	if got := len(api.messages()); got != 2 {
		t.Fatalf("%d messages, want exactly 2 (no duplicates): %+v", got, api.messages())
	}
	if !strings.Contains(m[0].Text, "unhealthy") || !strings.Contains(m[1].Text, "recovered") {
		t.Error("loss and recovery swapped")
	}
}

func TestRedisDeliveredByAnotherInstance(t *testing.T) {
	mr := miniredis.RunT(t)
	api := newBotAPI(t)
	q := redisQueue(mr.Addr())
	lonely := startNode(t, "egress-0", api, q)
	startNode(t, "egress-1", api, q)
	lonely.healthy.Store(false) // egress-0 has no tunnels and cannot send itself
	lonely.n.Instance(false, time.Now())
	m := waitAPI(t, api, 1)
	if !strings.Contains(m[0].Text, "no healthy tunnel on egress-0") {
		t.Fatalf("message: %s", m[0].Text)
	}
}

func TestRedisLeaseExpiryAndExclusiveClaim(t *testing.T) {
	mr := miniredis.RunT(t)
	q := redisQueue(mr.Addr())
	q.Lease = config.Duration(5 * time.Second)
	a, err := newRedisStore(q, "egress-0")
	if err != nil {
		t.Fatal(err)
	}
	defer a.close()
	ctx := context.Background()
	now := time.Now()
	ev := Event{Kind: KindUpstreamDown, Upstream: "vpn-2", Instance: "egress-0", At: now, Emitted: now}
	if err := a.Push(ctx, ev); err != nil {
		t.Fatal(err)
	}
	later := now.Add(time.Second)

	// Ten instances claim at once: exactly one gets it.
	stores := make([]*redisStore, 10)
	for i := range stores {
		stores[i], _ = newRedisStore(q, "egress-x")
		defer stores[i].close()
	}
	var got atomic.Int32
	var winner *redisStore
	var winBatch *Batch
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, s := range stores {
		wg.Go(func() {
			b, err := s.Claim(ctx, later)
			if err != nil {
				t.Error(err)
				return
			}
			if b != nil {
				got.Add(1)
				mu.Lock()
				winner, winBatch = s, b
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if got.Load() != 1 {
		t.Fatalf("%d instances took the group, want 1", got.Load())
	}
	// The taker "died" without acknowledging. While the lease is alive, nobody takes it.
	if b, _ := a.Claim(ctx, later); b != nil {
		t.Fatal("the group was taken again while the lease is alive")
	}
	mr.FastForward(6 * time.Second)
	b, err := a.Claim(ctx, later)
	if err != nil || b == nil || len(b.Events) != 1 || b.Events[0].Upstream != "vpn-2" {
		t.Fatalf("the event must come back after the lease expires: %+v %v", b, err)
	}
	// The late "dead" one cannot acknowledge someone else's group.
	if err := winner.Ack(ctx, winBatch, 1, later); err != errLeaseLost {
		t.Errorf("acknowledgement with an expired lease: %v", err)
	}
	if err := a.Ack(ctx, b, 1, later); err != nil {
		t.Fatal(err)
	}
	if b, _ := a.Claim(ctx, later.Add(time.Hour)); b != nil {
		t.Error("the group must disappear after the acknowledgement")
	}
	if keys := mr.Keys(); len(keys) != 0 {
		t.Errorf("keys left: %v", keys)
	}
}

func TestRedisNackBackoffAndDrop(t *testing.T) {
	mr := miniredis.RunT(t)
	s, err := newRedisStore(redisQueue(mr.Addr()), "egress-0")
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	ctx := context.Background()
	now := time.Now()
	for i := range 2 {
		_ = s.Push(ctx, Event{Kind: KindUpstreamDown, Upstream: "a", Instance: itoa(uint16(i)), At: now, Emitted: now})
	}
	r := Retry{Base: time.Second, Cap: time.Minute, MaxAttempts: 2}
	b, err := s.Claim(ctx, now.Add(time.Second))
	if err != nil || b == nil || len(b.Events) != 2 {
		t.Fatalf("claim: %+v %v", b, err)
	}
	res, err := s.Nack(ctx, b, 1, now, r) // the first delivered, the second not
	if err != nil || res.Attempts != 1 || res.Wait != time.Second || res.Dropped {
		t.Fatalf("first failure: %+v %v", res, err)
	}
	if b2, _ := s.Claim(ctx, now.Add(500*time.Millisecond)); b2 != nil {
		t.Fatal("taken before the backoff")
	}
	b, err = s.Claim(ctx, now.Add(2*time.Second))
	if err != nil || b == nil || len(b.Events) != 1 {
		t.Fatalf("one event must remain after the backoff: %+v %v", b, err)
	}
	res, err = s.Nack(ctx, b, 0, now, r)
	if err != nil || !res.Dropped {
		t.Fatalf("the rest must be dropped after max_attempts: %+v", res)
	}
	if len(mr.Keys()) != 0 {
		t.Errorf("keys: %v", mr.Keys())
	}
}

func TestRedisDownFallsBackToMemoryAndBack(t *testing.T) {
	mr := miniredis.RunT(t)
	api := newBotAPI(t)
	nd := startNode(t, "egress-0", api, redisQueue(mr.Addr()))

	mr.Close() // Redis is gone
	nd.n.Upstream("vpn-2", false, time.Now(), "error")
	m := waitAPI(t, api, 1) // delivered from memory
	if !strings.Contains(m[0].Text, "upstream vpn-2 is unhealthy on egress-0") {
		t.Fatalf("message: %s", m[0].Text)
	}
	if _, active := nd.n.StoreState(); active != config.QueueMemory {
		t.Fatalf("active store %s, want memory", active)
	}
	if !strings.Contains(nd.logs.String(), "Redis unavailable") {
		t.Error("the switch to memory is not in the log")
	}

	// While there is no Redis and no tunnels, the event waits in memory.
	nd.healthy.Store(false)
	nd.n.Upstream("vpn-2", true, time.Now(), "")
	waitCond(t, "event in memory", func() bool { return nd.n.QueueLen() == 1 })

	if err := mr.Restart(); err != nil {
		t.Fatal(err)
	}
	waitCond(t, "back to Redis", func() bool { _, a := nd.n.StoreState(); return a == config.QueueRedis })
	if nd.n.QueueLen() != 0 {
		t.Error("events from memory were not forwarded to Redis")
	}
	nd.healthy.Store(true)
	m = waitAPI(t, api, 2)
	if !strings.Contains(m[1].Text, "recovered on egress-0") {
		t.Fatalf("after coming back: %s", m[1].Text)
	}
	time.Sleep(300 * time.Millisecond)
	if len(api.messages()) != 2 {
		t.Errorf("duplicates after coming back to Redis: %d", len(api.messages()))
	}
}

func TestRedisUnreachableAtStart(t *testing.T) {
	api := newBotAPI(t)
	q := redisQueue("127.0.0.1:1") // nobody listens
	tokenFile := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(tokenFile, []byte(testToken), 0o600)
	cfg := config.Default().Notify.Telegram
	cfg.Enabled, cfg.TokenFile, cfg.ChatID, cfg.APIURL = true, tokenFile, "1", api.srv.URL
	cfg.Hold = config.Duration(20 * time.Millisecond)
	var d net.Dialer
	start := time.Now()
	n := New(config.Notify{Telegram: cfg, Queue: q}, Options{Instance: "egress-0", Healthy: func() bool { return true },
		Tick: 10 * time.Millisecond, Log: slog.New(slog.NewTextHandler(&syncBuf{}, nil)),
		Dial: func(ctx context.Context, host string, port uint16) (net.Conn, error) {
			return d.DialContext(ctx, "tcp", net.JoinHostPort(host, itoa(port)))
		}})
	if time.Since(start) > 100*time.Millisecond {
		t.Error("creating the notifier waits for Redis")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go n.Run(ctx)
	defer n.Close()
	n.Instance(true, time.Now())
	n.Upstream("vpn-2", false, time.Now(), "x")
	waitAPI(t, api, 1)
}

func TestRenderStaleAndMerge(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Hour)
	b := &Batch{Events: []Event{
		{Kind: KindUpstreamDown, Upstream: "vpn-2", Instance: "egress-0", At: old, Emitted: old},
		{Kind: KindUpstreamUp, Upstream: "vpn-2", Instance: "egress-0", At: old.Add(time.Minute), Since: old, Emitted: old.Add(time.Minute)},
		{Kind: KindUpstreamDown, Upstream: "vpn-2", Instance: "egress-1", At: now, Emitted: now, Error: "timeout"},
		{Kind: KindUpstreamDown, Upstream: "vpn-2", Instance: "egress-2", At: now, Emitted: now},
		{Kind: KindUpstreamUp, Upstream: "vpn-2", Instance: "egress-1", At: now, Since: now.Add(-3 * time.Minute), Emitted: now, Silent: true},
	}}
	out := render(i18n.EN, "fp", b, now, 15*time.Minute, time.Minute)
	if len(out) != 3 {
		t.Fatalf("%d messages: %+v", len(out), out)
	}
	if !strings.Contains(out[0].text, "while notifications were unavailable") || out[0].n != 2 || !strings.Contains(out[0].text, "recovered on egress-0") {
		t.Errorf("summary of old ones: %+v", out[0])
	}
	if !strings.Contains(out[1].text, "is unhealthy on egress-1, egress-2") || !strings.Contains(out[1].text, "Probe error (egress-1): timeout") || out[1].n != 2 || out[1].silent {
		t.Errorf("merge: %+v", out[1])
	}
	if !strings.Contains(out[2].text, "recovered on egress-1, downtime 3m") || !out[2].silent {
		t.Errorf("recovery: %+v", out[2])
	}
}

func containsAll(s string, subs ...string) bool {
	for _, x := range subs {
		if !strings.Contains(s, x) {
			return false
		}
	}
	return true
}

func waitAPI(t *testing.T, api *botAPI, n int) []sent {
	t.Helper()
	if !testwait.Poll(t, testwait.Default, func() bool { return len(api.messages()) >= n }) {
		t.Fatalf("want %d messages, got %d: %+v", n, len(api.messages()), api.messages())
	}
	return api.messages()
}

func waitCond(t *testing.T, what string, f func() bool) {
	t.Helper()
	testwait.For(t, what, f)
}

// A group is read at most queue.size events at a time, even if the list in
// Redis is longer (an instance with another size wrote it).
func TestRedisClaimLimitedBySize(t *testing.T) {
	mr := miniredis.RunT(t)
	q := redisQueue(mr.Addr())
	q.Size = 3
	s, err := newRedisStore(q, "egress-0")
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	ctx := context.Background()
	now := time.Now()
	big := q
	big.Size = 100
	w, _ := newRedisStore(big, "egress-1")
	defer w.close()
	for i := range 10 {
		ev := Event{Kind: KindUpstreamDown, Upstream: "vpn-2", Instance: "egress-1", At: now, Emitted: now, ID: itoa(uint16(i))}
		if err := w.Push(ctx, ev); err != nil {
			t.Fatal(err)
		}
	}
	b, err := s.Claim(ctx, now.Add(time.Second))
	if err != nil || b == nil {
		t.Fatalf("%v %v", b, err)
	}
	if len(b.Events) != 3 || b.Events[0].ID != "0" {
		t.Fatalf("%d events taken (the first %q), want the first 3", len(b.Events), b.Events[0].ID)
	}
	if err := s.Ack(ctx, b, len(b.Events), now); err != nil {
		t.Fatal(err)
	}
	if n, _ := mr.List("test:notify:group:upstream:vpn-2"); len(n) != 7 {
		t.Errorf("%d left after acknowledging three, want 7", len(n))
	}
}

// A lease without expiry or longer than queue.lease is not honoured: it is
// cut, the finding goes to the callback (log and metric), and after the cut
// lease the group is delivered.
func TestRedisForeignLeaseClamped(t *testing.T) {
	mr := miniredis.RunT(t)
	q := redisQueue(mr.Addr())
	q.Lease = config.Duration(2 * time.Second)
	s, err := newRedisStore(q, "egress-0")
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	type hit struct {
		g   string
		ttl time.Duration
	}
	var hits []hit
	s.onForeign = func(g string, ttl time.Duration) { hits = append(hits, hit{g, ttl}) }
	ctx := context.Background()
	now := time.Now()
	for _, up := range []string{"vpn-1", "vpn-2", "vpn-3"} {
		if err := s.Push(ctx, Event{Kind: KindUpstreamDown, Upstream: up, Instance: "egress-0", At: now, Emitted: now}); err != nil {
			t.Fatal(err)
		}
	}
	// vpn-1: a lease without expiry, vpn-2: an hour, vpn-3: a fair own one (1 s).
	_ = mr.Set("test:notify:lease:upstream:vpn-1", "foreign")
	_ = mr.Set("test:notify:lease:upstream:vpn-2", "foreign")
	mr.SetTTL("test:notify:lease:upstream:vpn-2", time.Hour)
	_ = mr.Set("test:notify:lease:upstream:vpn-3", "egress-1/abcd")
	mr.SetTTL("test:notify:lease:upstream:vpn-3", time.Second)

	if b, err := s.Claim(ctx, now.Add(time.Second)); err != nil || b != nil {
		t.Fatalf("all groups are busy, nothing must be taken: %+v %v", b, err)
	}
	if len(hits) != 2 || hits[0].g != "upstream:vpn-1" || hits[0].ttl >= 0 || hits[1].g != "upstream:vpn-2" || hits[1].ttl <= 2*time.Second {
		t.Fatalf("foreign lease findings: %+v", hits)
	}
	for _, k := range []string{"test:notify:lease:upstream:vpn-1", "test:notify:lease:upstream:vpn-2"} {
		if ttl := mr.TTL(k); ttl <= 0 || ttl > 2*time.Second {
			t.Errorf("%s: TTL %v, want it cut to queue.lease", k, ttl)
		}
	}
	if ttl := mr.TTL("test:notify:lease:upstream:vpn-3"); ttl != time.Second {
		t.Errorf("a fair lease was touched: %v", ttl)
	}
	// A repeated Claim no longer counts them as foreign (the TTL is within the lease).
	hits = nil
	_, _ = s.Claim(ctx, now.Add(time.Second))
	if len(hits) != 0 {
		t.Errorf("repeated finding: %+v", hits)
	}
	mr.FastForward(3 * time.Second)
	got := map[string]bool{}
	for range 3 {
		b, err := s.Claim(ctx, now.Add(time.Second))
		if err != nil || b == nil {
			break
		}
		got[b.Group] = true
	}
	if len(got) != 3 {
		t.Errorf("groups delivered after the cut lease: %v, want all three", got)
	}
}
