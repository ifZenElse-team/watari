package controller

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/internal/app"
)

const unknownKeysWarning = "configuration has keys this version does not know"

func issuesOf(r Report, kind string) []Issue {
	var out []Issue
	for _, is := range r.Issues {
		if is.Kind == kind {
			out = append(out, is)
		}
	}
	return out
}

// The strict parser (`controller -check`, the operator) refuses an unknown
// key; the tolerant one, which the running controller uses, skips it and
// names it, and still refuses everything else.
func TestParseConfigTolerant(t *testing.T) {
	text := staticConfig(1, "127.0.0.1:1") + "future_block: {a: 1}\nrollout_extra: [x]\n"
	text = strings.Replace(text, "poll: {interval: 1s,", "poll: {jitter: 2s, interval: 1s,", 1)
	if _, err := ParseConfig([]byte(text)); err == nil {
		t.Fatal("the strict parser must refuse unknown keys")
	}
	cfg, unknown, err := ParseConfigTolerant([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"poll.jitter", "future_block", "rollout_extra"}; !slices.Equal(unknown, want) {
		t.Fatalf("unknown keys: %v, want %v", unknown, want)
	}
	strict, err := ParseConfig([]byte(staticConfig(1, "127.0.0.1:1")))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Poll != strict.Poll || cfg.ExpectedInstances != 1 || len(cfg.Upstreams) != 2 {
		t.Fatalf("the known part differs from a strict parse: %+v", cfg.Poll)
	}
	for name, bad := range map[string]string{
		"validation": text + "verdict: {degrade_on: [bogus]}\n",
		"wrong type": text + "upstreams: 5\n",
	} {
		if cfg, unknown, err := ParseConfigTolerant([]byte(bad)); err == nil || cfg != nil || unknown != nil {
			t.Errorf("%s: accepted next to unknown keys", name)
		}
	}
}

// A controller whose configuration was written for a newer version starts
// (before, New failed and the container crash-looped), applies the rest and
// reports the skipped keys: one warning in the log, controller.
// config_unknown_keys and a note config_unknown_keys in /status. The verdict
// does not change.
func TestControllerStartsWithUnknownKeys(t *testing.T) {
	f := newFake(t, "egress-0", "v1", allUp)
	var log bytes.Buffer
	tc := newCtlOpts(t, staticConfig(1, f.addr())+"future_block: {a: 1}\n", Options{LogOutput: &log})
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictOK, "")
	if !slices.Equal(r.Controller.ConfigUnknownKeys, []string{"future_block"}) || r.Controller.ConfigError != "" {
		t.Fatalf("controller: unknown %v, error %q", r.Controller.ConfigUnknownKeys, r.Controller.ConfigError)
	}
	is := issuesOf(r, IssueConfigUnknownKeys)
	if len(is) != 1 || is[0].Severity != SeverityNote || !strings.Contains(is[0].Text, "future_block") {
		t.Fatalf("issues: %+v", r.Issues)
	}
	if n := strings.Count(log.String(), unknownKeysWarning); n != 1 || !strings.Contains(log.String(), `"unknown_keys":["future_block"]`) {
		t.Fatalf("want one warning with the keys, got %d:\n%s", n, log.String())
	}
}

// A reload that brings unknown keys is applied; the warning is logged once
// per content of the file; a known configuration clears the note.
func TestControllerReloadWithUnknownKeys(t *testing.T) {
	f := newFake(t, "egress-0", "v1", allUp)
	var log bytes.Buffer
	tc := newCtlOpts(t, staticConfig(1, f.addr()), Options{LogOutput: &log})
	wantVerdict(t, tc.cycleNow(t), VerdictOK, "")
	if r := tc.Report(); len(r.Controller.ConfigUnknownKeys) != 0 || len(issuesOf(r, IssueConfigUnknownKeys)) != 0 {
		t.Fatalf("a known configuration reports unknown keys: %+v", r.Controller)
	}

	writeConfig(t, tc.path, staticConfig(2, f.addr())+"scaling_v2: {mode: smart}\n")
	for range 3 {
		tc.reloadOnce()
	}
	r := tc.cycleNow(t)
	// The known part (expected_instances: 2) is in effect.
	wantVerdict(t, r, VerdictDegraded, "1 of 2 visible")
	if !slices.Equal(r.Controller.ConfigUnknownKeys, []string{"scaling_v2"}) || r.Controller.ConfigError != "" ||
		len(issuesOf(r, IssueConfigUnknownKeys)) != 1 || len(issuesOf(r, IssueControllerConfigError)) != 0 {
		t.Fatalf("controller: %+v\nissues: %+v", r.Controller, r.Issues)
	}
	if n := strings.Count(log.String(), unknownKeysWarning); n != 1 {
		t.Fatalf("the warning must be logged once per content, got %d", n)
	}

	// A real error next to the unknown key: refused, the active configuration
	// and its report stay.
	writeConfig(t, tc.path, staticConfig(2, f.addr())+"scaling_v2: {mode: smart}\nverdict: {degrade_on: [bogus]}\n")
	tc.reloadOnce()
	r = tc.cycleNow(t)
	if r.Controller.ConfigError == "" || !slices.Equal(r.Controller.ConfigUnknownKeys, []string{"scaling_v2"}) {
		t.Fatalf("after a refused reload: %+v", r.Controller)
	}

	writeConfig(t, tc.path, staticConfig(1, f.addr()))
	tc.reloadOnce()
	r = tc.cycleNow(t)
	wantVerdict(t, r, VerdictOK, "")
	if len(r.Controller.ConfigUnknownKeys) != 0 || len(issuesOf(r, IssueConfigUnknownKeys)) != 0 {
		t.Fatalf("the note must be cleared: %+v", r.Issues)
	}
}

// An instance whose notify.queue changed says restart_needed in /status; the
// controller relays it in instances[].notify and as one note naming it.
func TestInstanceNotifyRestartNeededRelayed(t *testing.T) {
	a := newFake(t, "egress-0", "v1", allUp)
	b := newFake(t, "egress-1", "v1", allUp)
	a.set(func(r *app.StatusReport) { r.Notify.RestartNeeded = true })
	tc := newCtl(t, staticConfig(2, a.addr(), b.addr()), nil)
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictOK, "")
	is := issuesOf(r, IssueNotifyRestartNeeded)
	if len(is) != 1 || is[0].Severity != SeverityNote || !slices.Equal(is[0].Instances, []string{"egress-0"}) ||
		!strings.Contains(is[0].Text, "egress-0") {
		t.Fatalf("issues: %+v", r.Issues)
	}
	for _, ir := range r.Instances {
		if ir.Notify == nil || ir.Notify.RestartNeeded != (ir.Name == "egress-0") {
			t.Errorf("%s: notify %+v", ir.Name, ir.Notify)
		}
	}
}

// Instances that skip keys of their configuration say so in their /status;
// the controller relays it: instances[].reload.unknown_config_keys and one
// note per set of keys naming the instances.
func TestInstanceUnknownKeysRelayed(t *testing.T) {
	a := newFake(t, "egress-0", "v1", allUp)
	b := newFake(t, "egress-1", "v1", allUp)
	a.set(func(r *app.StatusReport) {
		r.Reload.OK = true
		r.Reload.UnknownConfigKeys = []string{"listen.quic", "future"}
	})
	b.set(func(r *app.StatusReport) { r.Reload.OK = true })
	tc := newCtl(t, staticConfig(2, a.addr(), b.addr()), nil)
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictOK, "")
	is := issuesOf(r, IssueConfigUnknownKeys)
	if len(is) != 1 || is[0].Severity != SeverityNote || !slices.Equal(is[0].Instances, []string{"egress-0"}) ||
		!strings.Contains(is[0].Text, "listen.quic, future") || !strings.Contains(is[0].Text, "egress-0") {
		t.Fatalf("issues: %+v", r.Issues)
	}
	for _, ir := range r.Instances {
		want := 0
		if ir.Name == "egress-0" {
			want = 2
		}
		if ir.Reload == nil || len(ir.Reload.UnknownConfigKeys) != want {
			t.Errorf("%s: reload %+v", ir.Name, ir.Reload)
		}
	}
}
