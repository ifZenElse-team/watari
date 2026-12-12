package operator

import (
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/controller"
)

// waitingUp: spec.copies.count 2 → 3, the controller accepted it and waits
// for change_interval (the case seen on a cluster: VERDICT ok, READY 2/3,
// and nothing said that the third instance was coming, why and when).
const waitingUp = `{"verdict":"ok","reason":"2 of 2 instances ready","issues":[],
 "summary":{"instances_expected":2,"instances_visible":2,"instances_ready":2},
 "scaling":{"mode":"fixed","requested":3},
 "planned":{"changes":[],"waiting":[{"kind":"scale_up","from":2,"to":3,"blocked_by":"interval","not_before":"2026-12-10T12:02:10Z",
   "text":"instance count 2 → 3: waiting, not earlier than 12:02:10 UTC — at least 2m between changes (spec.copies.changeInterval)"}]}}`

// waitingUpConverging: the same change, now waiting for the previous one
// to finish (the reason moved, the change is the same).
const waitingUpConverging = `{"verdict":"ok","reason":"2 of 2 instances ready","issues":[],
 "summary":{"instances_expected":2,"instances_visible":2,"instances_ready":2},
 "scaling":{"mode":"fixed","requested":3},
 "planned":{"changes":[],"waiting":[{"kind":"scale_up","from":2,"to":3,"blocked_by":"converging",
   "text":"instance count 2 → 3: waiting — the previous change is still being carried out (an instance is still starting or being removed)"}]}}`

// doneThree: the change is made.
const doneThree = `{"verdict":"ok","reason":"3 of 3 instances ready","issues":[],
 "summary":{"instances_expected":3,"instances_visible":3,"instances_ready":3},
 "scaling":{"mode":"fixed","requested":3},"planned":{"changes":[],"waiting":[]}}`

// A change of the number of instances that waits is visible on the object:
// status.copies.pending (from, to, the controller's code, until when, in
// words), status.message, the Progressing condition (ScalingPostponed),
// and one Normal event per postponed change — not one per reconciliation,
// and not another one when only its reason moves.
func TestPendingScalingChangeIsVisible(t *testing.T) {
	if blockedDryRun != controller.BlockDryRun {
		t.Fatalf("blockedDryRun %q differs from the controller's %q", blockedDryRun, controller.BlockDryRun)
	}
	e := newStartEnv(t)
	e.step(doneThree)
	e.add(10 * time.Second)
	st := e.step(waitingUp)
	pc := st.Copies.Pending
	if pc == nil || pc.From != 2 || pc.To != 3 || pc.BlockedBy != "interval" || pc.NotBefore != "2026-12-10T12:02:10Z" ||
		!strings.Contains(pc.Message, "not earlier than 12:02:10 UTC") {
		t.Fatalf("copies.pending: %+v", pc)
	}
	if st.Verdict != "ok" || st.Ready != "2/3" {
		t.Errorf("verdict %s, ready %s", st.Verdict, st.Ready)
	}
	if !strings.Contains(st.Message, "2 of 2 instances ready") || !strings.Contains(st.Message, pc.Message) {
		t.Errorf("status.message: %q", st.Message)
	}
	c := wantCond(t, st, v1.CondProgressing, "True", ReasonScalingPostponed)
	if !strings.Contains(c.Message, pc.Message) {
		t.Errorf("Progressing: %q", c.Message)
	}
	if atTarget(st) {
		t.Error("a waiting change is not at target: the object follows it")
	}
	for range 3 {
		e.add(5 * time.Second)
		e.step(waitingUp)
	}
	e.add(5 * time.Second)
	st = e.step(waitingUpConverging)
	if st.Copies.Pending == nil || st.Copies.Pending.BlockedBy != "converging" || st.Copies.Pending.NotBefore != "" {
		t.Fatalf("copies.pending: %+v", st.Copies.Pending)
	}
	e.add(5 * time.Second)
	st = e.step(doneThree)
	if st.Copies.Pending != nil || strings.Contains(st.Message, "waiting") {
		t.Errorf("after the change: pending %+v, message %q", st.Copies.Pending, st.Message)
	}
	wantCond(t, st, v1.CondProgressing, "False", ReasonStable)
	n := 0
	for _, ev := range e.events() {
		if ev == "Normal/"+ReasonScalingPostponed {
			n++
		}
	}
	if n != 1 {
		t.Errorf("ScalingPostponed events: %d, want 1 (%v)", n, e.events())
	}
	// A new postponed change is news again.
	e.add(5 * time.Second)
	e.step(strings.ReplaceAll(strings.ReplaceAll(waitingUp, `"from":2,"to":3`, `"from":3,"to":2`), "2 → 3", "3 → 2"))
	if got := slices.DeleteFunc(e.events(), func(s string) bool { return s != "Normal/"+ReasonScalingPostponed }); len(got) != 2 {
		t.Errorf("events after a new postponed change: %v", e.events())
	}
}

// A dry run (spec.copies.manage: false) is not a change on its way: the
// object shows it in copies.pending, but Progressing stays Stable and the
// object is at target.
func TestPendingDryRunIsNotProgressing(t *testing.T) {
	rep := engineFrom(t, map[string]any{"verdict": "ok", "reason": "", "issues": []any{},
		"scaling": map[string]any{"mode": "fixed", "requested": 2},
		"summary": map[string]any{"instances_expected": 3, "instances_visible": 3, "instances_ready": 3},
		"planned": map[string]any{"waiting": []map[string]any{{"kind": "scale_down", "from": 3, "to": 2, "blocked_by": "dry_run",
			"text": "instance count 3 → 2: not done — spec.copies.manage is false: the controller only shows what it would do"}}}})
	st := buildStatus(statusInput{eg: sampleEgress(), rep: rep, ctlReady: 2, applyReason: ReasonReconciled,
		now: time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)})
	if st.Copies.Pending == nil || st.Copies.Pending.BlockedBy != "dry_run" {
		t.Fatalf("copies.pending: %+v", st.Copies.Pending)
	}
	if c := condition(st, v1.CondProgressing); c == nil || c.Reason != ReasonStable {
		t.Errorf("Progressing: %+v", c)
	}
	if !atTarget(st) {
		t.Error("a dry run is at target")
	}
}
