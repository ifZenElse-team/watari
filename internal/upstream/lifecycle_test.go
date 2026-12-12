package upstream_test

// Lifecycle of connections and tunnels: closing connections before closing
// the tunnel, an unhealthy tunnel and stalled connections, restarting one at a
// time, checking and rolling back a new key, a missing key file, shutdown
// without closing tunnels.

import (
	"errors"
	"io"
	"io/fs"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ifZenElse-team/watari/internal/upstream"
	"github.com/ifZenElse-team/watari/internal/upstream/upstreamtest"
)

func keyData(name, data string) upstream.Desired {
	return upstream.Desired{Name: name, Path: "/keys/" + name, Data: []byte(data)}
}

// dialEcho dials the echo server through the pool and checks the connection is alive.
func dialEcho(t *testing.T, p *upstream.Pool, port uint16) net.Conn {
	t.Helper()
	c, err := p.Dial(t.Context(), "dst.test", port)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	echoOnce(t, c)
	return c
}

func echoOnce(t *testing.T, c net.Conn) {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	defer func() { _ = c.SetDeadline(time.Time{}) }()
	if _, err := c.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Fatalf("echo: %v", err)
	}
}

// closedSoon reports whether the connection is closed (a read returns an error) within d.
func closedSoon(c net.Conn, d time.Duration) bool {
	_ = c.SetReadDeadline(time.Now().Add(d))
	_, err := c.Read(make([]byte, 1))
	var ne net.Error
	return err != nil && (!errors.As(err, &ne) || !ne.Timeout())
}

// A key change: the pool closes this upstream's connections before closing
// the tunnel (at Close the tunnel has no open connections), the active counter
// is zero; connections of another upstream are left alone.
func TestConnsClosedBeforeTunnelClose(t *testing.T) {
	defer upstream.SetDrain(50*time.Millisecond, time.Second)()
	dst := echoServer(t)
	b := upstreamtest.NewBackend()
	s := settings(probeServer(t))
	p := newPool(t, b, s, "a", "b")
	waitFor(t, "two healthy", func() bool { return p.HealthyCount() == 2 })
	var ca, cb []net.Conn
	for len(ca) < 3 || len(cb) < 1 {
		c := dialEcho(t, p, dst)
		if upstream.UpstreamOf(c) == "a" {
			ca = append(ca, c)
		} else {
			cb = append(cb, c)
		}
		if len(ca)+len(cb) > 50 {
			t.Fatal("connections are not spread across upstreams")
		}
	}
	old := b.Tunnel("a")
	d := desired("a", "b")
	d[0].Data = []byte("fake:a-v2")
	if err := p.Apply(t.Context(), d, s); err != nil {
		t.Fatal(err)
	}
	if !old.Closed() {
		t.Fatal("the old tunnel was not closed")
	}
	if n := old.ConnsAtClose(); n != 0 {
		t.Errorf("connections open when the tunnel was closed: %d, want 0 (close them before Close)", n)
	}
	for _, c := range ca {
		if !closedSoon(c, time.Second) {
			t.Error("a connection through the old tunnel was not closed")
		}
	}
	if st := statusOf(p, "a"); st.ConnectionsActive != 0 {
		t.Errorf("connections_active of upstream a = %d", st.ConnectionsActive)
	}
	for _, c := range cb {
		echoOnce(t, c) // the other upstream's connection is alive
	}
}

// Stop (process shutdown) stops probes but does not close tunnels.
func TestStopLeavesTunnelsOpen(t *testing.T) {
	b := upstreamtest.NewBackend()
	p := newPool(t, b, settings(probeServer(t)), "a", "b")
	waitFor(t, "two healthy", func() bool { return p.HealthyCount() == 2 })
	p.Stop()
	n := statusOf(p, "a").ProbesOK
	time.Sleep(150 * time.Millisecond)
	if b.Tunnel("a").Closed() || b.Tunnel("b").Closed() {
		t.Fatal("Stop closed a tunnel")
	}
	if statusOf(p, "a").ProbesOK != n {
		t.Error("probes continue after Stop")
	}
}

// An unhealthy tunnel: connections without incoming data for longer than
// health.timeout are closed, live ones are not; with the setting off, none is closed.
func TestStalledConnsClosedWhenUnhealthy(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(map[bool]string{true: "enabled", false: "disabled"}[enabled], func(t *testing.T) {
			dst := echoServer(t)
			b := upstreamtest.NewBackend()
			s := settings(probeServer(t))
			s.CloseStalled = enabled
			// health.timeout is the idle limit of a stalled connection: what
			// is tested. The live connection gets data every 20 ms.
			s.Timeout = 500 * time.Millisecond
			p := newPool(t, b, s, "a")
			waitFor(t, "healthy", func() bool { return p.HealthyCount() == 1 })
			stalled := dialEcho(t, p, dst)
			live := dialEcho(t, p, dst)
			if n := len(b.Tunnel("a").Conns()); n != 2 {
				t.Fatalf("tunnel connections %d", n)
			}
			stallMatching(t, b.Tunnel("a"), stalled) // stall only one

			stop := make(chan struct{})
			var liveErr atomic.Value
			go func() { // a live connection: data flows all the time
				for {
					select {
					case <-stop:
						return
					case <-time.After(20 * time.Millisecond):
					}
					_ = live.SetDeadline(time.Now().Add(time.Second))
					if _, err := live.Write([]byte("ping")); err != nil {
						liveErr.Store(err)
						return
					}
					if _, err := io.ReadFull(live, make([]byte, 4)); err != nil {
						liveErr.Store(err)
						return
					}
				}
			}()
			defer close(stop)
			b.SetMode("a", upstreamtest.Fail) // new connections and probes fail
			waitFor(t, "unhealthy", func() bool { return statusOf(p, "a").State == upstream.StateUnhealthy })
			time.Sleep(2 * s.Timeout)
			got := closedSoon(stalled, time.Second)
			if got != enabled {
				t.Errorf("stalled connection closed=%v, want %v", got, enabled)
			}
			if e := liveErr.Load(); e != nil {
				t.Errorf("the live connection was hurt: %v", e)
			}
			want := uint64(0)
			if enabled {
				want = 1
			}
			if n := statusOf(p, "a").StalledClosed; n != want {
				t.Errorf("stalled_connections_closed = %d, want %d", n, want)
			}
		})
	}
}

// stallMatching stalls the fake tunnel connection that matches the client
// connection c (by local address).
func stallMatching(t *testing.T, tun *upstreamtest.Tunnel, c net.Conn) {
	t.Helper()
	for _, fc := range tun.Conns() {
		if fc.LocalAddr().String() == c.LocalAddr().String() {
			fc.Stall()
			return
		}
	}
	t.Fatal("fake connection not found")
}

// An MTU change (affects all tunnels): restart one at a time, the pool is
// never without healthy tunnels, not even for a moment.
func TestRestartInTurn(t *testing.T) {
	b := upstreamtest.NewBackend()
	s := settings(probeServer(t))
	p := newPool(t, b, s, "a", "b", "c")
	waitFor(t, "three healthy", func() bool { return p.HealthyCount() == 3 })
	var minHealthy atomic.Int64
	minHealthy.Store(3)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if n := int64(p.HealthyCount()); n < minHealthy.Load() {
				minHealthy.Store(n)
			}
			select {
			case <-stop:
				return
			default:
				time.Sleep(time.Millisecond)
			}
		}
	}()
	s.MTU = 1400
	if err := p.Apply(t.Context(), desired("a", "b", "c"), s); err != nil {
		t.Fatal(err)
	}
	close(stop)
	<-done
	for _, n := range []string{"a", "b", "c"} {
		if b.Starts(n) != 2 {
			t.Errorf("%s: starts %d, want 2", n, b.Starts(n))
		}
	}
	if m := minHealthy.Load(); m < 2 {
		t.Errorf("healthy during the restart: %d (want at least 2: one at a time)", m)
	}
}

// Unhealthy ones restart first and without waiting.
func TestRestartInTurnUnhealthyFirst(t *testing.T) {
	b := upstreamtest.NewBackend()
	s := settings(probeServer(t))
	p := newPool(t, b, s, "a", "b")
	waitFor(t, "two healthy", func() bool { return p.HealthyCount() == 2 })
	b.SetMode("b", upstreamtest.Fail)
	waitFor(t, "b unhealthy", func() bool { return statusOf(p, "b").State == upstream.StateUnhealthy })
	b.SetMode("b", upstreamtest.Up)
	before := b.Tunnel("a")
	s.MTU = 1400
	start := time.Now()
	if err := p.Apply(t.Context(), desired("a", "b"), s); err != nil {
		t.Fatal(err)
	}
	if !before.Closed() || b.Starts("a") != 2 || b.Starts("b") != 2 {
		t.Fatal("not all restarted")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("the restart took %s", d)
	}
}

// A new key rejected by the device check without start: the working tunnel
// does not stop.
func TestNewKeyRejectedByCheckKeepsTunnel(t *testing.T) {
	b := upstreamtest.NewBackend()
	b.CheckErr = func(k string) error {
		if k == "fake:a-v2" {
			return errors.New("device configuration rejected: jc")
		}
		return nil
	}
	s := settings(probeServer(t))
	p := newPool(t, b, s, "a")
	waitFor(t, "healthy", func() bool { return p.HealthyCount() == 1 })
	old := b.Tunnel("a")
	err := p.Apply(t.Context(), []upstream.Desired{keyData("a", "fake:a-v2")}, s)
	if err == nil {
		t.Fatal("a rejected key must produce a reload error")
	}
	st := statusOf(p, "a")
	if old.Closed() || !st.Healthy || b.Starts("a") != 1 {
		t.Fatalf("the working tunnel was touched: closed=%v state=%s starts=%d", old.Closed(), st.State, b.Starts("a"))
	}
	if !strings.Contains(st.Problem, "rejected by the device, the previous one is in use") || st.KeyChecksFailed != 1 {
		t.Errorf("problem=%q key_checks_failed=%d", st.Problem, st.KeyChecksFailed)
	}
	// The same file is not checked again.
	n := b.Checks()
	_ = p.Apply(t.Context(), []upstream.Desired{keyData("a", "fake:a-v2")}, s)
	if b.Checks() != n {
		t.Error("the same rejected file is checked again")
	}
	// A fixed file is accepted.
	if err := p.Apply(t.Context(), []upstream.Desired{keyData("a", "fake:a-v3")}, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the new key works", func() bool {
		return b.Tunnel("a").Key == "fake:a-v3" && statusOf(p, "a").Healthy && statusOf(p, "a").Problem == ""
	})
}

// The new key passed the check but did not start: the previous tunnel comes back,
// problem explains, the reload fails.
func TestNewKeyFailsToStartRollsBack(t *testing.T) {
	defer upstream.SetStartBackoff(time.Hour, time.Hour)()
	b := upstreamtest.NewBackend()
	var tries atomic.Int32
	b.StartErr = func(k string) error {
		if k == "fake:a-v2" {
			tries.Add(1)
			return errors.New("device start: out of resources")
		}
		return nil
	}
	s := settings(probeServer(t))
	p := newPool(t, b, s, "a")
	waitFor(t, "healthy", func() bool { return p.HealthyCount() == 1 })
	err := p.Apply(t.Context(), []upstream.Desired{keyData("a", "fake:a-v2")}, s)
	if err == nil || !strings.Contains(err.Error(), "new key did not start") {
		t.Fatalf("reload error: %v", err)
	}
	if k := b.Tunnel("a").Key; k != "fake:a" {
		t.Fatalf("running key %q, want the previous one", k)
	}
	waitFor(t, "the previous one healthy", func() bool { return statusOf(p, "a").Healthy })
	st := statusOf(p, "a")
	if !strings.Contains(st.Problem, "new key did not start, the previous one is in use") || st.TunnelStartsFailed != 1 {
		t.Errorf("problem=%q starts_failed=%d", st.Problem, st.TunnelStartsFailed)
	}
	_ = p.Apply(t.Context(), []upstream.Desired{keyData("a", "fake:a-v2")}, s)
	if tries.Load() != 1 {
		t.Errorf("the rejected key was tried %d times, want 1 (until the file changes)", tries.Load())
	}
}

// A missing key file: a running tunnel lives for MissingKeyReloads reloads,
// then stops; if the file comes back earlier, nothing is
// restarted.
func TestMissingKeyGrace(t *testing.T) {
	b := upstreamtest.NewBackend()
	s := settings(probeServer(t))
	s.MissingKeyReloads = 3
	p := newPool(t, b, s, "a")
	waitFor(t, "healthy", func() bool { return p.HealthyCount() == 1 })
	gone := []upstream.Desired{{Name: "a", Path: "/keys/a", Err: fs.ErrNotExist}}
	tun := b.Tunnel("a")

	_ = p.Apply(t.Context(), gone, s)
	st := statusOf(p, "a")
	if tun.Closed() || !st.Healthy || !strings.Contains(st.Problem, "no such file; the previous key is in use") {
		t.Fatalf("after the first reload without the file: closed=%v %+v", tun.Closed(), st)
	}
	// The file came back (the same one): no restart, problem cleared.
	if err := p.Apply(t.Context(), desired("a"), s); err != nil {
		t.Fatal(err)
	}
	if b.Starts("a") != 1 || statusOf(p, "a").Problem != "" {
		t.Fatalf("file back: starts=%d problem=%q", b.Starts("a"), statusOf(p, "a").Problem)
	}
	for i := 1; i <= 3; i++ {
		_ = p.Apply(t.Context(), gone, s)
		if closed := tun.Closed(); closed != (i == 3) {
			t.Fatalf("reload %d without the file: closed=%v", i, closed)
		}
	}
	if st := statusOf(p, "a"); st.State != upstream.StateUnavailable || !strings.Contains(st.Problem, "no such file") {
		t.Errorf("after %d reloads: %+v", 3, st)
	}
	if err := p.Apply(t.Context(), desired("a"), s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "file back: the tunnel is up", func() bool { return statusOf(p, "a").Healthy })
}

// The tunnel start metric.
func TestTunnelStartsMetric(t *testing.T) {
	b := upstreamtest.NewBackend()
	p := newPool(t, b, settings(probeServer(t)), "a")
	waitFor(t, "healthy", func() bool { return p.HealthyCount() == 1 })
	// Labels in alphabetical order: result, upstream.
	if got := metricValue(t, p, "watari_upstream_tunnel_starts_total", "ok", "a"); got != 1 {
		t.Errorf("watari_upstream_tunnel_starts_total{result=ok} = %v", got)
	}
}

func metricValue(t *testing.T, p *upstream.Pool, name string, labels ...string) float64 {
	t.Helper()
	reg := prometheus.NewRegistry()
	reg.MustRegister(upstream.NewCollector(p))
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
	next:
		for _, m := range mf.GetMetric() {
			for i, l := range m.GetLabel() {
				if i < len(labels) && l.GetValue() != labels[i] {
					continue next
				}
			}
			return m.GetCounter().GetValue()
		}
	}
	t.Fatalf("metric %s%v not found", name, labels)
	return 0
}
