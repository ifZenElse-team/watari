package api_test

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/api"
	"github.com/ifZenElse-team/watari/bannin/internal/host/fake"
)

// keepAlive is an HTTP client with one connection that is reused while the
// server keeps it open.
type keepAlive struct {
	t  *testing.T
	e  *apiEnv
	hc *http.Client
}

func (e *apiEnv) keepAlive(cert tls.Certificate) *keepAlive {
	return &keepAlive{t: e.t, e: e, hc: &http.Client{Timeout: 10 * time.Second,
		Transport: &http.Transport{TLSClientConfig: e.tlsConfig(&cert), MaxConnsPerHost: 1}}}
}

// get runs a request and reports its status, error code, whether it went
// over an already open connection and whether the server closes it after.
func (k *keepAlive) get(path string) (status int, code string, reused, closed bool) {
	k.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, "https://"+k.e.addr+path, nil)
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GotConn: func(i httptrace.GotConnInfo) { reused = i.Reused },
	}))
	resp, err := k.hc.Do(req)
	if err != nil {
		k.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var eb client.ErrorBody
	_ = json.Unmarshal(b, &eb)
	return resp.StatusCode, eb.Error.Code, reused, resp.Close
}

// replace writes a file of the environment as a new file (rename), as
// certificate tooling does.
func (e *apiEnv) replace(name string, b []byte) {
	e.t.Helper()
	tmp := filepath.Join(e.dir, name+".new")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(e.dir, name)); err != nil {
		e.t.Fatal(err)
	}
}

// #98: a new client CA refuses the requests of connections opened with a
// certificate of the old one, not only new handshakes.
func TestOpenConnectionRefusedAfterCAChange(t *testing.T) {
	defer api.SetCertCheckEvery(0)()
	e := newAPIEnv(t, "")
	k := e.keepAlive(e.clientCA.issue(t, "watari-controller", []string{ctlURI}, false, time.Now().Add(time.Hour)).tls(t))
	if st, _, _, _ := k.get("/v1/server"); st != http.StatusOK {
		t.Fatalf("before: %d", st)
	}
	if st, _, reused, _ := k.get("/v1/server"); st != http.StatusOK || !reused {
		t.Fatalf("the connection is kept open: %d reused=%v", st, reused)
	}
	next := newCA(t, "client-ca-2")
	e.replace("client-ca.crt", next.pem)
	st, code, reused, closed := k.get("/v1/server")
	if st != http.StatusForbidden || code != client.CodeUnauthenticated || !reused || !closed {
		t.Fatalf("after the CA change on the open connection: %d %s reused=%v closed=%v", st, code, reused, closed)
	}
	if !strings.Contains(e.logs.String(), "rejected: request on an open connection") {
		t.Fatalf("no log record:\n%s", e.logs.String())
	}
	// A certificate of the new CA is accepted.
	k2 := e.keepAlive(next.issue(t, "watari-controller", []string{ctlURI}, false, time.Now().Add(time.Hour)).tls(t))
	if st, _, _, _ := k2.get("/v1/server"); st != http.StatusOK {
		t.Fatalf("new CA: %d", st)
	}
}

// #98: a client certificate that expires while its connection is open is
// refused on that connection from then on, as in a new handshake; the
// refusal is logged once, with the expiry.
func TestOpenConnectionRefusedAfterCertExpiry(t *testing.T) {
	defer api.SetCertCloseMargin(0)()
	e := newAPIEnv(t, "")
	notAfter := time.Now().Add(2 * time.Second).Truncate(time.Second)
	k := e.keepAlive(e.clientCA.issue(t, "watari-controller", []string{ctlURI}, false, notAfter).tls(t))
	if st, _, _, closed := k.get("/v1/server"); st != http.StatusOK || closed {
		t.Fatalf("before the expiry: %d closed=%v", st, closed)
	}
	time.Sleep(time.Until(notAfter) + 1100*time.Millisecond)
	st, code, reused, closed := k.get("/v1/server")
	if st != http.StatusForbidden || code != client.CodeUnauthenticated || !reused || !closed {
		t.Fatalf("after the expiry: %d %s reused=%v closed=%v", st, code, reused, closed)
	}
	logs := e.logs.String()
	if !strings.Contains(logs, "rejected: request on an open connection") || !strings.Contains(logs, "certificate_expired_at") {
		t.Fatalf("log:\n%s", logs)
	}
}

// A connection whose client certificate expires soon is closed after each
// response: the client's next request opens a new one with the certificate
// it has by then, instead of being refused once the old one has expired.
func TestConnectionClosedBeforeCertExpiry(t *testing.T) {
	e := newAPIEnv(t, "")
	soon := e.keepAlive(e.clientCA.issue(t, "watari-controller", []string{ctlURI}, false, time.Now().Add(time.Minute)).tls(t))
	if st, _, _, closed := soon.get("/v1/server"); st != http.StatusOK || !closed {
		t.Fatalf("expires soon: %d closed=%v", st, closed)
	}
	later := e.keepAlive(e.clientCA.issue(t, "watari-controller", []string{ctlURI}, false, time.Now().Add(time.Hour)).tls(t))
	if st, _, _, closed := later.get("/v1/server"); st != http.StatusOK || closed {
		t.Fatalf("expires later: %d closed=%v", st, closed)
	}
}

// #98: while one request holds the agent lock (a slow docker exec), another
// client's request is answered 503 busy with Retry-After within the lock
// wait — the code the controller already shows as a passing note and retries.
func TestBusyAnswerWhileLockHeld(t *testing.T) {
	prev := api.LockWait
	api.LockWait = 300 * time.Millisecond
	defer func() { api.LockWait = prev }()
	e := newAPIEnv(t, "")
	started, release := make(chan struct{}), make(chan struct{})
	first := true
	e.fk.Fail = func([]string) error {
		if first {
			first = false
			close(started)
			<-release
		}
		return nil
	}
	done := make(chan error, 1)
	_, k0 := fake.GenKey()
	go func() {
		_, err := e.ctl().Put(context.Background(), slot("demo/egress-0"), client.PutRequest{PublicKey: k0})
		done <- err
	}()
	<-started
	_, k1 := fake.GenKey()
	t0 := time.Now()
	resp, body := e.raw(http.MethodPut, "/v1/peers/demo/egress-1", `{"public_key":"`+k1+`"}`)
	took := time.Since(t0)
	var eb client.ErrorBody
	_ = json.Unmarshal(body, &eb)
	if resp.StatusCode != http.StatusServiceUnavailable || eb.Error.Code != client.CodeBusy || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("%d %s %s", resp.StatusCode, resp.Header.Get("Retry-After"), body)
	}
	if took < api.LockWait || took > 3*time.Second {
		t.Fatalf("answered after %s (lock wait %s)", took, api.LockWait)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := e.ctl().Put(context.Background(), slot("demo/egress-1"), client.PutRequest{PublicKey: k1}); err != nil {
		t.Fatal(err)
	}
}

// #98: the API port holds at most MaxConnections connections; the next one
// waits (in the kernel backlog) until one closes, and is served then.
func TestConnectionLimit(t *testing.T) {
	defer api.SetMaxConnections(2)()
	e := newAPIEnv(t, "")
	var idle []net.Conn
	for range 2 {
		c, err := net.Dial("tcp", e.addr)
		if err != nil {
			t.Fatal(err)
		}
		idle = append(idle, c)
	}
	time.Sleep(200 * time.Millisecond) // both accepted
	c := e.ctl()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	_, err := c.Server(ctx)
	cancel()
	if err == nil {
		t.Fatal("a third connection was served over the limit of 2")
	}
	_ = idle[0].Close()
	// The same client: its connection, still being opened when the request
	// above gave up, is the one accepted now.
	ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	t0 := time.Now()
	if _, err := c.Server(ctx); err != nil {
		t.Fatalf("after a connection closed: %v (%s)", err, time.Since(t0))
	}
	_ = idle[1].Close()
}

func TestDefaultConnectionLimit(t *testing.T) {
	for nofile, want := range map[uint64]int{1024: 256, 4096: 256, 1 << 20: 256, 512: 128, 64: 16, 16: 16} {
		if got := api.ConnectionsFor(nofile); got != want {
			t.Errorf("LimitNOFILE %d: %d connections, want %d", nofile, got, want)
		}
	}
}
