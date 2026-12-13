package proxy_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ifZenElse-team/watari/internal/connstats"
	"github.com/ifZenElse-team/watari/internal/proxy"
	"github.com/ifZenElse-team/watari/internal/testwait"
)

// syncBuf is a log sink safe for concurrent writes.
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

// loggedProxy is a second proxy over the env's pool whose log is kept.
func loggedProxy(t *testing.T, e *env, idle time.Duration) (string, *syncBuf) {
	t.Helper()
	buf := &syncBuf{}
	p := e.policy
	p.IdleTimeout = idle
	srv := proxy.New(e.pool, p, proxy.Options{ReadHeaderTimeout: testwait.Budget(testwait.Default), Registerer: prometheus.NewRegistry()},
		slog.New(slog.NewJSONHandler(buf, nil)))
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.ServeHTTP(l) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	})
	return l.Addr().String(), buf
}

// destination listens and serves each connection with serve.
func destination(t *testing.T, serve func(net.Conn)) uint16 {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
	return uint16(l.Addr().(*net.TCPAddr).Port) //nolint:gosec // a port
}

func connStats(t *testing.T, e *env) *connstats.Stats {
	t.Helper()
	st := e.pool.Status()
	if len(st) != 1 || st[0].ConnStats == nil {
		t.Fatalf("no conn_stats: %+v", st)
	}
	return st[0].ConnStats
}

// TestConnStatsEnds: the ends a tunnelled connection can have are counted
// per upstream and written to the connection's log line.
func TestConnStatsEnds(t *testing.T) {
	silent := func(c net.Conn) { // reads the request and closes without a byte
		// All of it: data left unread would turn the close into a reset.
		_, _ = io.ReadFull(c, make([]byte, len("hello")))
		_ = c.Close()
	}
	reset := func(c net.Conn) { // reads the request and resets
		_, _ = io.ReadFull(c, make([]byte, len("hello")))
		_ = c.(*net.TCPConn).SetLinger(0)
		_ = c.Close()
	}
	cases := []struct {
		name  string
		serve func(net.Conn)
		cause string
	}{
		{"no_data", silent, connstats.CauseNoData},
		{"reset", reset, connstats.CauseReset},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := setup(t, opts{upstreams: []string{"a"}})
			port := destination(t, tc.serve)
			e.policy.ConnectPorts = append(e.policy.ConnectPorts, port)
			addr, logs := loggedProxy(t, e, time.Minute)
			code, c := connect(t, addr, "dst.test:"+strconv.Itoa(int(port)))
			if code != http.StatusOK {
				t.Fatalf("code %d", code)
			}
			_ = c.SetDeadline(ioDeadline())
			if _, err := c.Write([]byte("hello")); err != nil {
				t.Fatal(err)
			}
			_, _ = io.ReadAll(c) // the end comes from the destination
			_ = c.Close()
			testwait.For(t, "the abnormal end counted", func() bool { return connStats(t, e).Abnormal[tc.cause] == 1 })
			testwait.For(t, "the log line", func() bool { return strings.Contains(logs.String(), `"end":"`+tc.cause+`"`) })
			cs := connStats(t, e)
			if cs.Established != 1 || cs.Connect.Count != 1 || cs.FirstByte.Count != 0 {
				t.Errorf("stats: %+v", cs)
			}
			for _, other := range connstats.Causes {
				if other != tc.cause && cs.Abnormal[other] != 0 {
					t.Errorf("%s counted too: %v", other, cs.Abnormal)
				}
			}
			if !strings.Contains(logs.String(), `"connect_ms":`) || strings.Contains(logs.String(), `"first_byte_ms"`) {
				t.Errorf("log: %s", logs.String())
			}
		})
	}
}

// TestConnStatsNormalAndIdle: an echo exchange is a normal end with a first
// byte; a connection then left idle ends with idle_timeout.
func TestConnStatsNormalAndIdle(t *testing.T) {
	e := setup(t, opts{upstreams: []string{"a"}})
	addr, logs := loggedProxy(t, e, time.Minute)
	code, c := connect(t, addr, "dst.test:"+strconv.Itoa(int(e.echo)))
	if code != http.StatusOK {
		t.Fatal(code)
	}
	echoRoundTrip(t, c)
	_ = c.Close()
	testwait.For(t, "the log line", func() bool { return strings.Contains(logs.String(), `"first_byte_ms":`) })
	cs := connStats(t, e)
	if cs.FirstByte.Count != 1 || cs.Established != 1 {
		t.Errorf("stats: %+v", cs)
	}
	for _, cause := range connstats.Causes {
		if cs.Abnormal[cause] != 0 || strings.Contains(logs.String(), `"end"`) {
			t.Errorf("a normal end counted as %s: %v", cause, logs.String())
		}
	}

	// The idle timeout must not run out before the echo below has come back
	// (it would be no_data then): long enough for a slow machine, scaled.
	addr, logs = loggedProxy(t, e, testwait.Budget(time.Second))
	code, c = connect(t, addr, "dst.test:"+strconv.Itoa(int(e.echo)))
	if code != http.StatusOK {
		t.Fatal(code)
	}
	echoRoundTrip(t, c)
	_, _ = io.ReadAll(c) // until the proxy closes it for idleness
	testwait.For(t, "idle_timeout counted", func() bool { return connStats(t, e).Abnormal[connstats.CauseIdle] == 1 })
	testwait.For(t, "the log line", func() bool { return strings.Contains(logs.String(), `"end":"idle_timeout"`) })
}

// TestConnStatsResponseHeader: a plain HTTP request records its
// response-header time.
func TestConnStatsResponseHeader(t *testing.T) {
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	defer web.Close()
	e := setup(t, opts{upstreams: []string{"a"}})
	addr, logs := loggedProxy(t, e, time.Minute)
	pu, _ := url.Parse("http://" + addr)
	cl := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}
	resp, err := cl.Get(fmt.Sprintf("http://web.test:%d/", web.Listener.Addr().(*net.TCPAddr).Port))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	testwait.For(t, "the log line", func() bool { return strings.Contains(logs.String(), `"response_header_ms":`) })
	if cs := connStats(t, e); cs.ResponseHeader.Count != 1 || cs.Established != 1 || cs.FirstByte.Count != 1 {
		t.Errorf("stats: %+v", cs)
	}
}
