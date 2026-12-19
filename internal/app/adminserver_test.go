package app

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// The service port has the limits of the metrics port: a request whose body
// never arrives and an idle connection are closed, and headers are bounded.
func TestAdminServerLimits(t *testing.T) {
	s := adminServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			http.Error(w, "body", http.StatusBadRequest)
		}
	}))
	if s.ReadHeaderTimeout <= 0 || s.ReadTimeout <= 0 || s.WriteTimeout <= 0 || s.IdleTimeout <= 0 || s.MaxHeaderBytes <= 0 {
		t.Fatalf("limits: %+v", s)
	}
	if s.ReadTimeout > 10*time.Second || s.IdleTimeout > 2*time.Minute || s.MaxHeaderBytes > 16<<10 {
		t.Fatalf("looser than the metrics port: read %v idle %v headers %d", s.ReadTimeout, s.IdleTimeout, s.MaxHeaderBytes)
	}
	// A slow body: the connection is closed after ReadTimeout.
	s.ReadTimeout = 200 * time.Millisecond
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.Serve(ln) }()
	t.Cleanup(func() { _ = s.Close() })
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_, _ = c.Write([]byte("PUT /v1/tunnels/x HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n{"))
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	start := time.Now()
	_, _ = bufio.NewReader(c).ReadString('\n')
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("connection held %v", d)
	}
}
