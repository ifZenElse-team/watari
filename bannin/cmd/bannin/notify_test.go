package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestMain keeps the commands from telling a service on this machine's
// default local port (127.0.0.1:9201) about the test's config files: by
// default nothing answers. A test of the notice replaces notifyService.
func TestMain(m *testing.M) {
	notifyService = func(string) int { return notifyNone }
	// The lists of the tests are of mid-December 2026: the age limit of
	// `bannin rejected` is counted from a fixed day, not from the day the
	// tests run.
	rejectedNow = func() time.Time { return time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC) }
	os.Exit(m.Run())
}

// localConfig is a pinned config whose local port is addr.
func localConfig(t *testing.T, addr string) string {
	t.Helper()
	cfg := pinnedConfig(t, true)
	raw, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	if strings.Contains(body, "listen:") {
		t.Fatalf("the test config already sets listen:\n%s", body)
	}
	body += "\nlisten:\n  local: " + addr + "\n"
	if err := os.WriteFile(cfg, []byte(body), 0o640); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// `bannin client add` and `remove` tell the running service on its local
// port (POST /reload) and say that it applies the change now; a service
// that does not take the request (older) applies it by its poll, and
// nothing answering is said as such — the command succeeds either way.
func TestClientAddNotifiesService(t *testing.T) {
	saved := notifyService
	t.Cleanup(func() { notifyService = saved })
	notifyService = realNotify

	var posts atomic.Int32
	newer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/reload" {
			posts.Add(1)
			w.WriteHeader(http.StatusAccepted)
			return
		}
		http.NotFound(w, r)
	}))
	defer newer.Close()
	older := httptest.NewServer(http.NotFoundHandler())
	defer older.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	none := ln.Addr().String()
	_ = ln.Close()

	for _, tc := range []struct {
		name, addr, want string
		posts            int32
	}{
		{"running", strings.TrimPrefix(newer.URL, "http://"), "the running service was told and applies the change now", 1},
		{"older", strings.TrimPrefix(older.URL, "http://"), "applies the change by itself within 10s (at once: systemctl reload bannin)", 0},
		{"none", none, "the service does not answer on " + none + " (not running?)", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			posts.Store(0)
			cfg := localConfig(t, tc.addr)
			code, out, errs := bannin(t, "client", "add", "-config", cfg, "-name", "east", "-key", testPin("B"),
				"-cluster", "east-egress-egress", "-source", "198.51.100.7/32")
			if code != 0 || !strings.Contains(out, tc.want) || posts.Load() != tc.posts {
				t.Fatalf("add: %d posts %d\n%s%s", code, posts.Load(), out, errs)
			}
			code, out, errs = bannin(t, "client", "remove", "-config", cfg, "east")
			if code != 0 || !strings.Contains(out, tc.want) || posts.Load() != 2*tc.posts {
				t.Fatalf("remove: %d posts %d\n%s%s", code, posts.Load(), out, errs)
			}
		})
	}
}
