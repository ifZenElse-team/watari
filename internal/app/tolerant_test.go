package app

import (
	"bytes"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// syncBuffer is a log sink written by the instance's goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

const unknownKeysWarning = "configuration has keys this version does not know"

// An instance whose configuration was written for a newer version (keys it
// does not know) starts, applies the rest, and says which keys it skipped:
// once in the log and in /status. Before, it exited and the container
// crash-looped.
func TestStartWithUnknownKeys(t *testing.T) {
	var log syncBuffer
	ta := startAppWith(t, "future_block: {a: 1}\n", &log)
	waitFor(t, "both healthy", func() bool { return ta.pool.HealthyCount() == 2 })
	r := ta.status(t)
	if !r.Reload.OK || !slices.Equal(r.Reload.UnknownConfigKeys, []string{"future_block"}) {
		t.Fatalf("reload: %+v", r.Reload)
	}
	if n := strings.Count(log.String(), unknownKeysWarning); n != 1 {
		t.Fatalf("the warning must be logged once at start, got %d:\n%s", n, log.String())
	}
	if !strings.Contains(log.String(), `"unknown_keys":["future_block"]`) || !strings.Contains(log.String(), `"level":"WARN"`) {
		t.Fatalf("the warning does not list the keys:\n%s", log.String())
	}
}

// A reload that brings unknown keys is applied (not refused): the known part
// takes effect, the keys are reported, the warning is logged once per
// content of the file; a file without them clears the report.
func TestReloadWithUnknownKeys(t *testing.T) {
	var log syncBuffer
	ta := startAppWith(t, "", &log)
	waitFor(t, "both healthy", func() bool { return ta.pool.HealthyCount() == 2 })
	base, _ := readFile(ta.cfg)
	next := strings.Replace(base, "policy: round_robin", "policy: least_latency", 1) +
		"future_block: {a: 1}\nlisten_extra: 1\n"
	next = strings.Replace(next, "  - name: b\n", "  - name: b\n    weight: 2\n", 1)
	writeFile(t, ta.cfg, next)
	waitFor(t, "the known part applied", func() bool { return ta.status(t).Policy == "least_latency" })
	r := ta.status(t)
	if want := []string{"upstreams[1].weight", "future_block", "listen_extra"}; !r.Reload.OK || !slices.Equal(r.Reload.UnknownConfigKeys, want) {
		t.Fatalf("reload: %+v, want unknown keys %v", r.Reload, want)
	}
	if v := testutil.ToFloat64(ta.mReloadOK); v != 1 {
		t.Errorf("a reload with unknown keys is a success, metric %v", v)
	}
	// Several reload ticks (50 ms each) later the warning is still there once.
	time.Sleep(300 * time.Millisecond)
	if n := strings.Count(log.String(), unknownKeysWarning); n != 1 {
		t.Fatalf("the warning must be logged once per content, got %d", n)
	}
	// A real error next to an unknown key is still refused, and the report
	// keeps describing the active configuration.
	writeFile(t, ta.cfg, strings.Replace(next, "policy: least_latency", "policy: nope", 1))
	waitFor(t, "reload error", func() bool { return !ta.status(t).Reload.OK })
	if r := ta.status(t); r.Policy != "least_latency" || len(r.Reload.UnknownConfigKeys) != 3 {
		t.Fatalf("after a refused reload: policy %q, unknown %v", r.Policy, r.Reload.UnknownConfigKeys)
	}
	writeFile(t, ta.cfg, base)
	waitFor(t, "back to a known configuration", func() bool {
		r := ta.status(t)
		return r.Reload.OK && r.Policy == "round_robin" && len(r.Reload.UnknownConfigKeys) == 0
	})
}
