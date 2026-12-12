package operator

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/kube"
	"github.com/ifZenElse-team/watari/internal/testwait"
)

// Readiness of an operator replica (probeReady, /readyz). The attempts run
// on a virtual clock: the pause between them only advances it, so the tests
// measure how long a replica would stay unready without waiting for it.

// syncBuf is a log buffer written from several goroutines.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

// lines returns the log lines that contain every one of the substrings.
func (s *syncBuf) lines(subs ...string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
next:
	for l := range strings.SplitSeq(s.b.String(), "\n") {
		for _, sub := range subs {
			if !strings.Contains(l, sub) {
				continue next
			}
		}
		out = append(out, l)
	}
	return out
}

// readyEnv is an operator replica of watch scopes ns (none: all namespaces)
// whose readiness pauses advance elapsed and then call at (in the probing
// goroutine, before the next attempt).
type readyEnv struct {
	t       *testing.T
	api     *fakeAPI
	op      *Operator
	log     *syncBuf
	srv     *httptest.Server
	elapsed time.Duration
	at      func(elapsed time.Duration)
}

func newReadyEnv(t *testing.T, ns ...string) *readyEnv {
	t.Helper()
	e := &readyEnv{t: t, api: newFakeAPI(t), log: &syncBuf{}}
	e.op = New(e.api.client(t), Options{OperatorNamespace: "watari-system", Image: testImage,
		ControllerRole: "watari-operator-controller", Identity: "op-0", WatchNamespaces: ns,
		Log: slog.New(slog.NewTextHandler(e.log, nil))})
	e.op.wait = func(_ context.Context, d time.Duration) {
		e.elapsed += d
		if e.elapsed > time.Hour {
			t.Fatalf("not ready after %v of attempts", e.elapsed)
		}
		if e.at != nil {
			e.at(e.elapsed)
		}
	}
	e.srv = httptest.NewServer(e.op.Handler())
	t.Cleanup(e.srv.Close)
	return e
}

func listPath(scope string) string {
	return "GET " + kube.Path(v1.Group, v1.Version, scope, v1.Plural, "")
}

func (e *readyEnv) setForbid(scope string, on bool) {
	e.api.mu.Lock()
	defer e.api.mu.Unlock()
	if on {
		e.api.forbid[listPath(scope)] = true
	} else {
		delete(e.api.forbid, listPath(scope))
	}
}

func (e *readyEnv) setFail(scope string, code int) {
	e.api.mu.Lock()
	defer e.api.mu.Unlock()
	if code != 0 {
		e.api.fail[listPath(scope)] = code
	} else {
		delete(e.api.fail, listPath(scope))
	}
}

// readyz returns the status code and the body of /readyz.
func (e *readyEnv) readyz() (int, string) {
	e.t.Helper()
	resp, err := http.Get(e.srv.URL + "/readyz?lang=en") //nolint:gosec,noctx // the test server's address
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// probe runs probeReady to its end (the replica is ready).
func (e *readyEnv) probe() {
	e.t.Helper()
	e.op.probeReady(e.t.Context())
	if c, body := e.readyz(); c != http.StatusOK {
		e.t.Fatalf("probeReady returned, /readyz %d %q", c, body)
	}
}

// helm install creates the Deployment and the Roles of the watched
// namespaces at once, so the first lists of a replica may be forbidden for
// a while. Whenever the permission appears, the replica is ready at most
// 15 s later (the longest pause): the backoff does not keep it unready
// longer.
func TestReadyWithinBoundAfterListAllowed(t *testing.T) {
	for allow := time.Duration(0); allow <= 3*time.Minute; allow += 500 * time.Millisecond {
		e := newReadyEnv(t, "e2e-l1", "e2e-l2")
		if allow > 0 {
			e.setForbid("e2e-l1", true)
			e.setForbid("e2e-l2", true)
		}
		e.at = func(el time.Duration) {
			if el >= allow {
				e.setForbid("e2e-l1", false)
				e.setForbid("e2e-l2", false)
			}
		}
		e.probe()
		if late := e.elapsed - allow; late > 15*time.Second {
			t.Fatalf("list allowed at %v, ready at %v: %v later (bound 15s)", allow, e.elapsed, late)
		}
	}
}

// While a scope cannot be listed, /readyz names it with the last error, and
// the log tells it once per change of the error, not on every attempt.
func TestReadyzTellsUnlistedScope(t *testing.T) {
	e := newReadyEnv(t, "e2e-l1", "e2e-l2")
	e.setForbid("e2e-l2", true)
	e.at = func(el time.Duration) {
		switch {
		case el == time.Second:
			c, body := e.readyz()
			if c != http.StatusServiceUnavailable || !strings.Contains(body, "namespace e2e-l2") || !strings.Contains(body, "403") ||
				strings.Contains(body, "e2e-l1") {
				e.t.Fatalf("/readyz while e2e-l2 is forbidden: %d %q", c, body)
			}
		case el >= 30*time.Second && el < time.Minute:
			e.setForbid("e2e-l2", false)
			e.setFail("e2e-l2", http.StatusInternalServerError)
		case el >= time.Minute:
			e.setFail("e2e-l2", 0)
		}
	}
	e.probe()
	if got := e.log.lines("level=WARN", "namespace=e2e-l2"); len(got) != 2 {
		t.Fatalf("warnings for e2e-l2 (one per error: 403, then 500): %q", got)
	}
	if got := e.log.lines("level=WARN", "e2e-l1"); len(got) != 0 {
		t.Fatalf("warnings for the listed scope e2e-l1: %q", got)
	}
	if got := e.log.lines("level=INFO", "listed in watch scope", "namespace=e2e-l2"); len(got) != 1 {
		t.Fatalf("no line that e2e-l2 was listed in the end: %q", got)
	}
	if got := e.log.lines("level=INFO", "ready: Egress objects listed in every watch scope"); len(got) != 1 {
		t.Fatalf("ready lines: %q", got)
	}
}

// List mode with two namespaces, one of them fails once: the replica is
// ready after a single pause, and the scope that was listed is not listed
// again.
func TestReadyOneScopeFailsOnce(t *testing.T) {
	e := newReadyEnv(t, "e2e-l1", "e2e-l2")
	e.setFail("e2e-l2", http.StatusInternalServerError)
	e.at = func(time.Duration) {
		e.op.readyMu.Lock()
		listed := e.op.listed["e2e-l1"]
		e.op.readyMu.Unlock()
		if !listed {
			e.t.Fatal("e2e-l1 listed successfully but not marked")
		}
		e.setFail("e2e-l2", 0)
		e.setForbid("e2e-l1", true) // a second list of e2e-l1 would fail now
	}
	e.probe()
	if e.elapsed != time.Second {
		t.Fatalf("ready after %v of pauses, want 1s", e.elapsed)
	}
}

// The CRD is not installed (404 for the whole kind): not ready, /readyz says
// so for all namespaces; ready once the CRD appears.
func TestReadyAfterCRDInstalled(t *testing.T) {
	e := newReadyEnv(t)
	e.setFail("", http.StatusNotFound)
	c, body := e.readyz()
	if c != http.StatusServiceUnavailable || !strings.Contains(body, "all namespaces") || !strings.Contains(body, "first attempt") {
		t.Fatalf("/readyz before the first attempt: %d %q", c, body)
	}
	e.at = func(el time.Duration) {
		if el == time.Second {
			if c, body := e.readyz(); c != http.StatusServiceUnavailable || !strings.Contains(body, "all namespaces") || !strings.Contains(body, "404") {
				e.t.Fatalf("/readyz without the CRD: %d %q", c, body)
			}
		}
		if el >= 20*time.Second {
			e.setFail("", 0)
		}
	}
	e.probe()
}

// Leadership does not take readiness away: lead() starts with resetTerm,
// which clears the leader's own "listed" marks, but a replica that is
// already ready stays ready while it becomes the leader and lists again.
func TestReadyKeptWhenLeadershipStarts(t *testing.T) {
	e := newReadyEnv(t, "e2e-l1", "e2e-l2")
	e.probe()
	e.op.resetTerm()
	if c, body := e.readyz(); c != http.StatusOK {
		t.Fatalf("/readyz after resetTerm: %d %q", c, body)
	}
	// The leader's watch of e2e-l2 cannot list now; the replica stays ready.
	e.setForbid("e2e-l2", true)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.op.lead(ctx)
	}()
	testwait.For(t, "the leader lists e2e-l1", func() bool {
		e.op.mu.Lock()
		defer e.op.mu.Unlock()
		return e.op.synced["e2e-l1"]
	})
	if e.op.allSynced() {
		t.Fatal("e2e-l2 counted as listed by the leader although its list is forbidden")
	}
	if c, body := e.readyz(); c != http.StatusOK {
		t.Fatalf("/readyz of the new leader: %d %q", c, body)
	}
	cancel()
	<-done
}
