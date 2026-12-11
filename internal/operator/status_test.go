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
