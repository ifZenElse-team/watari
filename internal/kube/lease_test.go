package kube

import (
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
