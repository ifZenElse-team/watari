package api_test

import (
	"strings"
	"testing"
)

// Round 3 of 1.9.0-rc.4: a reload that changed nothing logged "config
// reloaded: no changes applicable live", which reads as if there were
// changes that could not be applied. Now: "config reloaded: no changes"
// when nothing changed, a distinct line when the only changes need a
// restart (config.RestartOnly), "config reloaded and applied" otherwise.
func TestReloadLogSaysWhatHappened(t *testing.T) {
	e := newPinnedEnv(t)
	clients := clientsPinned(e.ctlPin)
	lines := func() []string { return strings.Split(strings.TrimSpace(e.logs.String()), "\n") }
	last := func() string { l := lines(); return l[len(l)-1] }

	if err := e.reload(tlsPinned, clients, ""); err != nil {
		t.Fatal(err)
	}
	if l := last(); !strings.Contains(l, `"msg":"config reloaded: no changes"`) {
		t.Fatalf("the same config: %s", l)
	}
	if err := e.reload(tlsPinned, clients, "peers: {reconcile_interval: 7m}\n"); err != nil {
		t.Fatal(err)
	}
	if l := last(); !strings.Contains(l, `"msg":"config reloaded: changes need a restart, nothing applied"`) ||
		!strings.Contains(l, "peers.reconcile_interval") {
		t.Fatalf("a restart-only change: %s", l)
	}
	if err := e.reload(tlsPinned, clients, "peers: {reconcile_interval: 7m}\nlimits: {requests_per_minute: 77}\n"); err != nil {
		t.Fatal(err)
	}
	if l := last(); !strings.Contains(l, `"msg":"config reloaded and applied"`) {
		t.Fatalf("a live change: %s", l)
	}
	if strings.Contains(e.logs.String(), "applicable live") {
		t.Fatal("the old wording is still logged")
	}
}
