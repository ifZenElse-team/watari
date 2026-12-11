package kube

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// leaseServer is a fake API: one Lease, PUT with a resourceVersion check.
type leaseServer struct {
	mu   sync.Mutex
	obj  map[string]any
	rv   int
	down atomic.Bool
}

func (s *leaseServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down.Load() {
		w.WriteHeader(503)
		return
	}
	body, _ := io.ReadAll(r.Body)
	var in map[string]any
	_ = json.Unmarshal(body, &in)
	switch r.Method {
	case http.MethodGet:
		if s.obj == nil {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"reason":"NotFound"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(s.obj)
	case http.MethodPost:
		if s.obj != nil {
			w.WriteHeader(409)
			_, _ = w.Write([]byte(`{"reason":"AlreadyExists"}`))
			return
		}
		s.rv++
		in["metadata"].(map[string]any)["resourceVersion"] = strconv.Itoa(s.rv)
		s.obj = in
		w.WriteHeader(201)
	case http.MethodPut:
		if in["metadata"].(map[string]any)["resourceVersion"] != s.obj["metadata"].(map[string]any)["resourceVersion"] {
			w.WriteHeader(409)
			_, _ = w.Write([]byte(`{"reason":"Conflict"}`))
			return
		}
		s.rv++
		in["metadata"].(map[string]any)["resourceVersion"] = strconv.Itoa(s.rv)
		s.obj = in
	}
}

func elector(t *testing.T, srv *httptest.Server, id string) *Elector {
	kc, err := New(Config{Server: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return &Elector{Client: kc, Namespace: "ns", Name: "lease", Identity: id, LeaseDuration: time.Second,
		RenewDeadline: 700 * time.Millisecond, RetryPeriod: 100 * time.Millisecond, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

// There is one leader; when it stops, another one takes the lease; when the
// API is unavailable, the leader stops considering itself the leader.
func TestElector(t *testing.T) {
	ls := &leaseServer{}
	srv := httptest.NewServer(ls)
	defer srv.Close()
	a, b := elector(t, srv, "a"), elector(t, srv, "b")
	var leadsA, leadsB atomic.Int32
	ctxA, stopA := context.WithCancel(context.Background())
	ctxB, stopB := context.WithCancel(context.Background())
	defer stopB()
	doneA := make(chan struct{})
	go func() { a.Run(ctxA, func(ctx context.Context) { leadsA.Add(1); <-ctx.Done() }); close(doneA) }()
	waitFor(t, "a is the leader", a.IsLeader)
	go b.Run(ctxB, func(ctx context.Context) { leadsB.Add(1); <-ctx.Done() })
	time.Sleep(300 * time.Millisecond)
	if b.IsLeader() || b.Holder() != "a" {
		t.Fatalf("two leaders: b=%v holder=%q", b.IsLeader(), b.Holder())
	}
	stopA()
	<-doneA
	waitFor(t, "b is the leader after a stopped (lease released)", b.IsLeader)
	ls.down.Store(true)
	waitFor(t, "b is not the leader without the API", func() bool { return !b.IsLeader() })
	if leadsA.Load() != 1 || leadsB.Load() != 1 {
		t.Fatalf("work starts: a=%d b=%d", leadsA.Load(), leadsB.Load())
	}
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	end := time.Now().Add(5 * time.Second)
	for time.Now().Before(end) {
		if f() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out waiting for: " + what)
}

// hangServer wraps the fake API: while hang is set, requests are held until
// the client gives up (a connection that neither answers nor closes).
type hangServer struct {
	leaseServer
	hang atomic.Bool
	// onPut is called with the holder of every accepted PUT.
	onPut func(holder string)
}

func (s *hangServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.hang.Load() {
		<-r.Context().Done()
		return
	}
	if r.Method == http.MethodPut && s.onPut != nil {
		body, _ := io.ReadAll(r.Body)
		var in struct {
			Spec struct {
				HolderIdentity string `json:"holderIdentity"`
			} `json:"spec"`
		}
		_ = json.Unmarshal(body, &in)
		s.onPut(in.Spec.HolderIdentity)
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	s.leaseServer.ServeHTTP(w, r)
}

// An API that accepts the connection and never answers: the leader steps
// down by the renew deadline, not when the (much longer) client timeout of
// the hanging request expires.
func TestElectorStepsDownOnHangingAPI(t *testing.T) {
	hs := &hangServer{}
	srv := httptest.NewServer(hs)
	defer func() { hs.hang.Store(false); srv.Close() }()
	a := elector(t, srv, "a")
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	workStopped := make(chan time.Time, 1)
	go a.Run(ctx, func(ctx context.Context) { <-ctx.Done(); workStopped <- time.Now() })
	waitFor(t, "a is the leader", a.IsLeader)
	time.Sleep(150 * time.Millisecond) // at least one renewal
	hs.hang.Store(true)
	hungAt := time.Now()
	select {
	case at := <-workStopped:
		// RenewDeadline is 700 ms; the client timeout is 15 s.
		if d := at.Sub(hungAt); d > 2*time.Second {
			t.Fatalf("the leader's work was stopped %v after the API hung", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the leader kept leading on a hanging API")
	}
	if a.IsLeader() {
		t.Fatal("still the leader after its work was stopped")
	}
}

// The holder's clock is far behind: its renewTime always looks expired. As
// long as the record keeps changing the lease is alive and is not taken;
// once it stops changing for the lease duration it is.
func TestElectorIgnoresHolderClock(t *testing.T) {
	ls := &leaseServer{}
	srv := httptest.NewServer(ls)
	defer srv.Close()
	renewAs := func(n int) {
		ls.mu.Lock()
		defer ls.mu.Unlock()
		ls.rv++
		ts := time.Now().Add(-time.Hour).Add(time.Duration(n) * time.Millisecond).UTC().Format(microTime)
		ls.obj = map[string]any{"apiVersion": "coordination.k8s.io/v1", "kind": "Lease",
			"metadata": map[string]any{"name": "lease", "namespace": "ns", "resourceVersion": strconv.Itoa(ls.rv)},
			"spec":     map[string]any{"holderIdentity": "other", "leaseDurationSeconds": 1, "acquireTime": ts, "renewTime": ts}}
	}
	renewAs(0)
	b := elector(t, srv, "b")
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go b.Run(ctx, func(ctx context.Context) { <-ctx.Done() })
	for i := range 20 { // two lease durations of a live holder
		time.Sleep(100 * time.Millisecond)
		if b.IsLeader() {
			t.Fatalf("a live lease was taken from a holder with a slow clock (after %d renewals)", i)
		}
		renewAs(i + 1)
	}
	waitFor(t, "b takes the lease after the holder stopped renewing", b.IsLeader)
}

// The leader's work is one at a time and is over before the lease is given
// up: a lease lost and acquired again does not start a second copy next to
// one that is still stopping, and on a stop the lease is released only
// after the work has ended.
func TestElectorJoinsLeaderWork(t *testing.T) {
	hs := &hangServer{}
	var active, maxActive, starts atomic.Int32
	var workEnded, released atomic.Int64
	hs.onPut = func(holder string) {
		if holder == "" {
			released.Store(time.Now().UnixNano())
		}
	}
	srv := httptest.NewServer(hs)
	defer srv.Close()
	a := elector(t, srv, "a")
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		a.Run(ctx, func(ctx context.Context) {
			starts.Add(1)
			if n := active.Add(1); n > maxActive.Load() {
				maxActive.Store(n)
			}
			<-ctx.Done()
			time.Sleep(400 * time.Millisecond) // the work takes a while to stop
			active.Add(-1)
			workEnded.Store(time.Now().UnixNano())
		})
		close(done)
	}()
	waitFor(t, "a is the leader", a.IsLeader)
	hs.down.Store(true)
	waitFor(t, "a lost the lease", func() bool { return !a.IsLeader() })
	hs.down.Store(false) // the API is back while the previous work is still stopping
	waitFor(t, "a is the leader again", func() bool { return a.IsLeader() && starts.Load() == 2 })
	if maxActive.Load() != 1 {
		t.Fatalf("%d copies of the leader's work ran at once", maxActive.Load())
	}
	stop()
	<-done
	if active.Load() != 0 {
		t.Fatal("Run returned while the leader's work was still running")
	}
	if released.Load() == 0 {
		t.Fatal("the lease was not released on a stop")
	}
	if released.Load() < workEnded.Load() {
		t.Fatal("the lease was released before the leader's work ended")
	}
}
