package operator

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// The agent_unreachable text of the controller carries a countdown to the
// next attempt, so it differs between polls. It is a note: it is neither the
// verdict nor the top issue, so the object status built from two such
// reports is the same — no status write and no event per countdown step.
func TestStatusIgnoresNoteCountdown(t *testing.T) {
	report := func(note string) *engineReport {
		raw, err := json.Marshal(map[string]any{
			"verdict": "ok", "reason": "",
			"issues":  []map[string]any{{"severity": "note", "kind": "agent_unreachable", "text": note}},
			"summary": map[string]any{"instances_expected": 2, "instances_visible": 2, "instances_ready": 2},
			"upstreams": []map[string]any{{"name": "vpn-1", "state": "healthy", "healthy_instances": 2, "total_instances": 2,
				"agent": map[string]any{"reachable": false, "unreachable_since": "2026-12-09T12:00:00Z", "attempts": 3,
					"next_try_at": "2026-12-09T12:05:30Z"}}},
			"accounts": map[string]any{"enabled": true, "servers": 1, "servers_reachable": 0},
		})
		if err != nil {
			t.Fatal(err)
		}
		rep := &engineReport{}
		if err := json.Unmarshal(raw, rep); err != nil {
			t.Fatal(err)
		}
		return rep
	}
	eg := sampleEgress()
	now := time.Date(2026, 12, 9, 12, 2, 0, 0, time.UTC)
	build := func(note string, at time.Time) statusInput {
		return statusInput{eg: eg, rep: report(note), ctlReady: 2, applyReason: ReasonReconciled, now: at, lang: i18n.EN}
	}
	a := buildStatus(build("vpn-1: bannin agent unreachable: timeout; next attempt in 4m", now))
	in := build("vpn-1: bannin agent unreachable: timeout; next attempt in less than a minute", now.Add(3*time.Minute))
	in.prev = a
	b := buildStatus(in)
	if !sameStatus(a, b) {
		t.Fatalf("the status follows the countdown of a note:\n%+v\n%+v", a, b)
	}
	if a.Verdict != "ok" || len(a.Servers) != 1 || a.Servers[0].AgentReachable == nil || *a.Servers[0].AgentReachable {
		t.Fatalf("status: %+v", a)
	}
}

// status.message does not contradict READY (ready/requested): when the
// requested number differs from the number the controller keeps, the
// message names it too ("3 of 3 instances ready (4 requested)" next to
// "3/4"); when they are the same, it stays short.
func TestStatusMessageNamesRequested(t *testing.T) {
	build := func(requested *int, expected int, l i18n.Lang) statusInput {
		sc := map[string]any{"mode": "fixed"}
		if requested != nil {
			sc["requested"] = *requested
		}
		raw, err := json.Marshal(map[string]any{"verdict": "ok", "reason": "", "issues": []any{}, "scaling": sc,
			"summary": map[string]any{"instances_expected": expected, "instances_visible": expected, "instances_ready": expected}})
		if err != nil {
			t.Fatal(err)
		}
		rep := &engineReport{}
		if err := json.Unmarshal(raw, rep); err != nil {
			t.Fatal(err)
		}
		return statusInput{eg: sampleEgress(), rep: rep, ctlReady: 2, applyReason: ReasonReconciled,
			now: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC), lang: l}
	}
	four, three := 4, 3
	for _, tt := range []struct {
		name      string
		requested *int
		expected  int
		ready     string
		msg       string
	}{
		{"capacity limits the count", &four, 3, "3/4", "egress is up: 3 of 3 instances ready (4 requested), all upstreams healthy"},
		{"going down", &three, 4, "4/4", "egress is up: 4 of 4 instances ready (3 requested), all upstreams healthy"},
		{"everything fits", &three, 3, "3/3", "egress is up: 3 of 3 instances ready, all upstreams healthy"},
		{"no requested number (daemonset)", nil, 3, "3/3", "egress is up: 3 of 3 instances ready, all upstreams healthy"},
	} {
		st := buildStatus(build(tt.requested, tt.expected, i18n.EN))
		if st.Ready != tt.ready || st.Message != tt.msg {
			t.Errorf("%s: ready %q, message %q; want %q, %q", tt.name, st.Ready, st.Message, tt.ready, tt.msg)
		}
		if c := condition(st, "Ready"); c == nil || c.Message != tt.msg {
			t.Errorf("%s: Ready condition %+v", tt.name, c)
		}
	}
	ru := buildStatus(build(&four, 3, i18n.RU))
	if want := i18n.T(i18n.RU, "op.all_healthy_requested", "ready", 3, "desired", 3, "requested", 4); ru.Message != want {
		t.Errorf("ru: %q, want %q", ru.Message, want)
	}
}

// engineFrom decodes a controller report given as a JSON-like map.
func engineFrom(t *testing.T, m map[string]any) *engineReport {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	rep := &engineReport{}
	if err := json.Unmarshal(raw, rep); err != nil {
		t.Fatal(err)
	}
	return rep
}

// An operator upgrade replaces the controller: the new one reports the
// rollout phase "unknown" until it has read the StatefulSet. The object
// keeps the last known phase meanwhile (never "off", which reads as
// "rollouts are switched off"); a status without a previous phase says
// "unknown", and such an object is followed closely, not at target.
func TestStatusKeepsRolloutPhaseWhileControllerStarts(t *testing.T) {
	report := func(phase string, target bool) *engineReport {
		ro := map[string]any{"phase": phase}
		if target {
			ro["target"] = map[string]any{"version": "v1.2.0", "template_hash": "abc"}
		}
		return engineFrom(t, map[string]any{"verdict": "ok", "reason": "", "issues": []any{},
			"scaling": map[string]any{"mode": "fixed", "requested": 2},
			"summary": map[string]any{"instances_expected": 2, "instances_visible": 2, "instances_ready": 2},
			"rollout": ro})
	}
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	prev := buildStatus(statusInput{eg: sampleEgress(), rep: report("done", true), ctlReady: 2, applyReason: ReasonReconciled, now: now, lang: i18n.EN})
	if prev.Rollout.Phase != "done" || prev.Version != "v1.2.0" {
		t.Fatalf("before: %+v, version %q", prev.Rollout, prev.Version)
	}
	st := buildStatus(statusInput{eg: sampleEgress(), rep: report("unknown", false), ctlReady: 1, applyReason: ReasonReconciled,
		now: now.Add(4 * time.Second), lang: i18n.EN, prev: prev})
	if st.Rollout != prev.Rollout || st.Version != "v1.2.0" {
		t.Fatalf("while the controller starts: rollout %+v, version %q; want %+v", st.Rollout, st.Version, prev.Rollout)
	}
	if c := condition(st, "Progressing"); c == nil || c.Reason != ReasonStable {
		t.Errorf("Progressing: %+v", c)
	}
	first := buildStatus(statusInput{eg: sampleEgress(), rep: report("unknown", false), ctlReady: 1, applyReason: ReasonReconciled, now: now, lang: i18n.EN})
	if first.Rollout.Phase != "unknown" {
		t.Errorf("no previous status: phase %q, want unknown", first.Rollout.Phase)
	}
	if atTarget(first) {
		t.Error("an unknown phase is not at target: the object is followed until the controller tells it")
	}
}
