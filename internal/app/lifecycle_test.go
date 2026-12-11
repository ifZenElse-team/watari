package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/upstream"
)

// Shutdown during an active transfer: the client connection is closed at the
// deadline, the tunnels are not closed (the process exit closes them), no
// panic.
func TestShutdownWithActiveRelayLeavesTunnelsOpen(t *testing.T) {
	ta := startApp(t)
	waitFor(t, "ready", func() bool { return ta.status(t).HealthyUpstreams == 2 })
	c, err := net.Dial("tcp", ta.Addr("http"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		time.Sleep(10 * time.Second) // a long answer: an "active transfer"
	})}
	hl, _ := net.Listen("tcp", "127.0.0.1:0")
	go func() { _ = srv.Serve(hl) }()
	defer func() { _ = srv.Close() }()
	_, _ = fmt.Fprintf(c, "GET http://%s/slow HTTP/1.1\r\nHost: x\r\n\r\n", hl.Addr())
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("answer: %v %v", resp, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	ta.Shutdown(ctx)
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("shutdown took %s", d)
	}
	for _, n := range []string{"a", "b"} {
		if ta.b.Tunnel(n).Closed() {
			t.Errorf("tunnel %s closed on shutdown", n)
		}
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err = io.Copy(io.Discard, c)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Error("the client connection was not closed at the shutdown deadline")
	}
}

// The key file is gone: the tunnel works for missing_key_reloads more reloads
// (with a clear reason), then the upstream is unavailable; the reload is not
// marked as failed (reading a file is not a configuration error).
func TestMissingKeyFileGraceInApp(t *testing.T) {
	ta := startApp(t)
	waitFor(t, "ready", func() bool { return ta.status(t).HealthyUpstreams == 2 })
	key := filepath.Join(ta.dir, "egress-0.a.conf")
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "reason visible, tunnel works", func() bool {
		st := upstreamState(ta.status(t), "a")
		return strings.Contains(st.Problem, "the previous key is in use") && st.Healthy
	})
	waitFor(t, "unavailable after several reloads", func() bool {
		return upstreamState(ta.status(t), "a").State == upstream.StateUnavailable
	})
	if !ta.status(t).Reload.OK {
		t.Error("a missing key file marked the reload as failed")
	}
	writeFile(t, key, "fake:a")
	waitFor(t, "file is back", func() bool { return upstreamState(ta.status(t), "a").Healthy })
}
