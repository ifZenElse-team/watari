package proxy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

type pipeDialer struct{}

func (pipeDialer) Dial(context.Context, string, uint16) (net.Conn, error) {
	a, b := net.Pipe()
	_ = b.Close()
	return a, nil
}

// hijackFails is a ResponseWriter whose Hijack fails.
type hijackFails struct{ *httptest.ResponseRecorder }

func (hijackFails) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, errors.New("hijack refused")
}

// A CONNECT whose client connection cannot be taken over still gets its
// finish line, with the error (#121).
func TestConnectHijackFailureIsLogged(t *testing.T) {
	for name, w := range map[string]http.ResponseWriter{
		"hijack error": hijackFails{httptest.NewRecorder()},
		"no hijacker":  httptest.NewRecorder(),
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			s := New(pipeDialer{}, Policy{ConnectPorts: []uint16{443}}, Options{Registerer: prometheus.NewRegistry()},
				slog.New(slog.NewTextHandler(&buf, nil)))
			r := httptest.NewRequest(http.MethodConnect, "http://example.com:443", nil)
			r.Host = "example.com:443"
			s.handleConnect(w, r)
			out := buf.String()
			if !strings.Contains(out, "connection refused or failed") || !strings.Contains(out, "dest=example.com:443") ||
				!strings.Contains(out, "result=upstream_error") || !strings.Contains(out, "error=") {
				t.Fatalf("no finish line for a failed takeover: %q", out)
			}
		})
	}
}
