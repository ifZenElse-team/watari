package controller

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

const plannedFixed = "  mode: fixed\n  count: %d\n  manage: true\n"

// scaledUpFirstSeenReady: 1 → 2, the new pod is ready the first time the
// controller sees it (it started between two computations).
func scaledUpFirstSeenReady(t *testing.T) (*plannedEnv, Report) {
	t.Helper()
	e := newPlannedEnv(t, 1, fmt.Sprintf(plannedFixed, 1), "node-a", "node-b", "node-c")
	e.step()
	e.scaling(fmt.Sprintf(plannedFixed, 2))
	e.step()
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{2}) {
		t.Fatalf("PUT scale: %v", got)
	}
	e.kube.reconcile() // the pod is created ready (no slowStart)
	e.visible("egress-0", "egress-1")
	return e, e.step()
}

// A new instance that is already ready the first time the controller sees
// it still completes the scale-up: the event is in recent, once.
func TestPlannedScaleUpFirstSeenReady(t *testing.T) {
	e, r := scaledUpFirstSeenReady(t)
	ev := eventOf(r, EventInstanceStarted, "egress-1")
	if ev == nil || !strings.Contains(ev.Text, "instance count 1 → 2") || ev.Initiator != InitConfig {
		t.Fatalf("recent: %+v", r.Planned.Recent)
	}
	r = e.step()
	n := 0
	for _, x := range r.Planned.Recent {
		if x.Kind == EventInstanceStarted && x.Instance == "egress-1" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d started events for egress-1: %+v", n, r.Planned.Recent)
	}
}

// On a follower the recent list is the leader's completed with what the
// follower saw itself: a leader that has not seen a change (it restarted or
// took over after it) does not hide it, and a change both saw is listed
// once, as the leader has it.
func TestPlannedRecentFollowerMergesOwn(t *testing.T) {
	e, r := scaledUpFirstSeenReady(t)
	own := eventOf(r, EventInstanceStarted, "egress-1")
	if own == nil {
		t.Fatal("no own event")
	}
	follower := func(lead []PlannedEvent) PlannedInfo {
		cfg := e.tc.cfg.Load()
		st := &ReplicaState{Scaling: ReplicaScaling{Enabled: true, Recent: lead}}
		in := buildInput{cfg: cfg, now: e.tc.clk.Now(), scale: e.tc.scale.view(cfg), lang: i18n.EN,
			lead: leaderInput{source: SourceLeader, state: st}}
		rep := Report{}
		applyPlanned(&rep, in, map[string]bool{}, map[string]transitRec{}, map[string]bool{})
		return rep.Planned
	}
	// The leader has seen nothing (restarted after the scale-up).
	p := follower([]PlannedEvent{})
	if p.RecentSource != SourceLeader || len(p.Recent) != 1 || p.Recent[0].Instance != "egress-1" {
		t.Fatalf("empty leader list: %+v", p.Recent)
	}
	// The leader has the same change a few seconds later, and one of its own.
	dup := *own
	dup.At = own.At.Add(5 * time.Second)
	dup.Text, dup.TextCode, dup.TextParams, dup.text = "the leader's text", "", nil, i18n.Message{} // as received
	slots := PlannedEvent{At: own.At.Add(10 * time.Second), Kind: EventSlotsRemoved, Instance: "egress-3", Text: "slots removed"}
	p = follower([]PlannedEvent{slots, dup})
	if len(p.Recent) != 2 || p.Recent[0].Kind != EventSlotsRemoved || p.Recent[1].Text != "the leader's text" {
		t.Fatalf("merged: %+v", p.Recent)
	}
}
