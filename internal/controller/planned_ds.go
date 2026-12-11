package controller

import (
	"slices"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Planned transitions of DaemonSet instances (the instance name is the
// node): creation (mode switch, a new node), recreation in a rollout,
// leaving (exclusion when switching back, the node is deleted or no longer
// suitable), a node under maintenance switched off.

// PlanKindModeSwitch is a mode switch (fixed ↔ daemonset).
const PlanKindModeSwitch = "mode_switch"

// updateDS tracks the transitions of DaemonSet instances. It returns true if
// an instance has just left for good (time to remove its slots).
func (t *plannedTracker) updateDS(in scaleInput, p scalePlan, now time.Time) bool {
	v := p.DS
	stopped := false
	if !v.Known || v.Obj == nil || !v.Ours {
		// No DaemonSet: the records of leaving instances are completed (stopped).
		for name, r := range t.depart {
			if !r.ds {
				continue
			}
			if r.stoppedAt.IsZero() {
				r.stoppedAt = now
				stopped = true
				t.addEvent(PlannedEvent{At: now.UTC(), Kind: EventInstanceStopped, Instance: name, Initiator: r.initiator},
					i18n.M("planned.event.ds_stopped_no_ds", "instance", name, "cause", r.cause, "took", i18n.Age(now.Sub(r.since))))
			}
			if now.Sub(r.stoppedAt) > t.keep {
				delete(t.depart, name)
				delete(t.dsOut, name)
			}
		}
		for k := range t.transit {
			if ordinal(t.prefix, k) < 0 {
				delete(t.transit, k)
			}
		}
		t.prevDS = map[string]bool{}
		t.dsExpected = nil
		if v.Known && v.Obj == nil {
			t.dsSeen = map[string]time.Time{}
		}
		return stopped
	}
	expected := map[string]bool{}
	for _, n := range v.Expected {
		expected[n] = true
	}
	prevExp := t.dsExpected
	t.dsExpected = slices.Clone(v.Expected)
	toDS := p.Switch.Active && p.Switch.To == SetDaemonSet
	fromDS := p.Switch.Active && p.Switch.From == SetDaemonSet
	// New nodes: when first expected (the first list after start has no "new" ones).
	for _, n := range v.Expected {
		if _, ok := t.dsSeen[n]; !ok {
			if t.dsTracked {
				t.dsSeen[n] = now
			} else {
				t.dsSeen[n] = time.Time{}
			}
		}
	}
	for n := range t.dsSeen {
		if !expected[n] {
			delete(t.dsSeen, n)
		}
	}
	t.dsTracked = true

	// Leaving instances: the pod exists, the node is outside the expected set.
	departCause := func(node string) (i18n.Message, string) {
		switch {
		case fromDS:
			return i18n.M("planned.cause.ds_switch_away", "mode", in.sc.Mode, "setting", in.sc.setting("mode")), InitConfig
		case slices.Contains(v.Excluded, node):
			return i18n.M("planned.cause.ds_excluded", "node", node), InitController
		}
		tr, ok := in.tracks[node]
		switch {
		case !ok || !tr.present:
			return i18n.M("planned.cause.ds_node_removed", "node", node), InitNode
		}
		return i18n.M("planned.cause.ds_node_unsuitable", "node", node), InitNode
	}
	for node, pod := range v.Pods {
		if expected[node] {
			continue
		}
		t.dsOut[node] = true
		r := t.depart[node]
		if r == nil {
			r = &departRec{since: now, ds: true, from: len(v.Pods), to: len(v.Expected)}
			if pod.Metadata.DeletionTimestamp != nil && pod.Metadata.DeletionTimestamp.Before(now) {
				r.since = *pod.Metadata.DeletionTimestamp
			}
			r.cause, r.initiator = departCause(node)
			t.depart[node] = r
		}
		r.podSeen = true
	}
	for node := range t.prevDS {
		if v.Pods[node] != nil || expected[node] || t.depart[node] != nil {
			continue
		}
		r := &departRec{since: now, ds: true, podSeen: true, from: len(v.Pods) + 1, to: len(v.Expected)}
		r.cause, r.initiator = departCause(node)
		t.depart[node] = r
		t.dsOut[node] = true
	}
	// It was expected, the pod is gone already (the node was deleted between two computations).
	for _, node := range prevExp {
		if expected[node] || v.Pods[node] != nil || t.depart[node] != nil {
			continue
		}
		r := &departRec{since: now, ds: true, podSeen: true, from: len(prevExp), to: len(v.Expected)}
		r.cause, r.initiator = departCause(node)
		t.depart[node] = r
		t.dsOut[node] = true
	}
	t.prevDS = map[string]bool{}
	for node := range v.Pods {
		t.prevDS[node] = true
	}
	for name, r := range t.depart {
		if !r.ds {
			continue
		}
		if expected[name] {
			delete(t.depart, name) // expected again
			delete(t.dsOut, name)
			continue
		}
		if v.Pods[name] != nil {
			continue
		}
		if r.stoppedAt.IsZero() {
			r.stoppedAt = now
			stopped = true
			if r.podSeen {
				t.addEvent(PlannedEvent{At: now.UTC(), Kind: EventInstanceStopped, Instance: name, Initiator: r.initiator},
					i18n.M("planned.event.ds_stopped", "instance", name, "cause", r.cause, "took", i18n.Age(now.Sub(r.since))))
			}
		}
		if now.Sub(r.stoppedAt) > t.keep {
			delete(t.depart, name)
			delete(t.dsOut, name)
		}
	}
	for name := range t.dsOut {
		if expected[name] {
			delete(t.dsOut, name)
		}
	}

	// A new node: by the node's creation time (a fact from the API, survives a
	// restart) or by when it was first expected (the controller's memory).
	nodeBorn := map[string]time.Time{}
	for i := range in.nodes {
		if ct := in.nodes[i].Metadata.CreationTimestamp; ct != nil {
			nodeBorn[in.nodes[i].Metadata.Name] = *ct
		}
	}
	// Expected instances: planned transitions.
	roDS := p.RO.Mode == "controller" && p.RO.Set == SetDaemonSet && p.RO.active()
	for _, node := range v.Expected {
		pod := v.Pods[node]
		prev, was := t.transit[node]
		tr := in.tracks[node]
		seen := t.dsSeen[node]
		if b, ok := nodeBorn[node]; ok && now.Sub(b) < t.startGrace && (seen.IsZero() || b.Before(seen)) {
			seen = b
		}
		newNode := !seen.IsZero() && now.Sub(seen) < t.startGrace
		var r transitRec
		ok := false
		mk := func(kind string, phase i18n.Message, since, deadline time.Time, cause i18n.Message, init string) transitRec {
			r := newTransit(kind, phase, cause, since, deadline, init)
			if was && prev.kind == kind {
				r.since = prev.since
				r.deadline = maxTime(prev.deadline, deadline)
			}
			return r
		}
		switchRec := func(phase i18n.Message) transitRec {
			return mk(PlanKindModeSwitch, phase, t.switchSince, t.switchDeadline, i18n.M("planned.cause.ds_switch_to", "setting", in.sc.setting("mode")), InitConfig)
		}
		created := now
		if pod != nil && pod.Metadata.CreationTimestamp != nil {
			created = *pod.Metadata.CreationTimestamp
		}
		onTarget := pod != nil && pod.Metadata.Annotations[AnnTemplateHash] == v.Desired.sourceHash
		roRec := func(phase i18n.Message, since time.Time) transitRec {
			return mk(PlanKindRollout, phase, since, since.Add(max(t.startGrace, t.rolloutGrace)),
				i18n.M("planned.cause.rollout_version", "version", versionMsg(p.TargetVersion)), InitRollout)
		}
		upRec := func(phase i18n.Message) transitRec {
			return mk(PlanKindScaleUp, phase, seen, seen.Add(t.startGrace), i18n.M("planned.cause.ds_node_fits", "node", node), InitNode)
		}
		maintDown := tr.present && tr.maint && !tr.ready
		if maintDown {
			if _, ok := t.dsMaintAt[node]; !ok {
				t.dsMaintAt[node] = now
			}
		} else {
			delete(t.dsMaintAt, node)
		}
		switch {
		case maintDown && pod != nil:
			at := t.dsMaintAt[node]
			r, ok = mk(PlanKindMaintenance, i18n.M("planned.phase.node_down"), at, at.Add(t.maintGrace),
				i18n.M("planned.node.maintenance", "node", node), InitNode), true
		case pod == nil:
			switch {
			case toDS && !t.switchSince.IsZero():
				r, ok = switchRec(i18n.M("planned.phase.creating")), true
			case roDS:
				r, ok = roRec(i18n.M("planned.phase.recreating"), now), true
			case newNode:
				r, ok = upRec(i18n.M("planned.phase.creating")), true
			case was && !now.After(prev.deadline):
				r, ok = prev, true
				r.setPhase(i18n.M("planned.phase.creating"))
			}
		case pod.Metadata.DeletionTimestamp != nil:
			switch {
			case roDS && !onTarget:
				r, ok = roRec(i18n.M("planned.phase.stopping_update"), *pod.Metadata.DeletionTimestamp), true
			case was && !now.After(prev.deadline):
				r, ok = prev, true
				r.setPhase(i18n.M("planned.phase.stopping"))
			}
		case podIsReady(pod):
			if was && !prev.podReady {
				took := i18n.Age(now.Sub(prev.since))
				switch prev.kind {
				case PlanKindRollout:
					t.addEvent(PlannedEvent{At: now.UTC(), Kind: EventInstanceUpdated, Instance: node, Initiator: prev.initiator},
						i18n.M("planned.event.ds_updated", "instance", node, "cause", prev.causeText(), "took", took))
				case PlanKindMaintenance:
					t.addEvent(PlannedEvent{At: now.UTC(), Kind: EventInstanceStarted, Instance: node, Initiator: prev.initiator},
						i18n.M("planned.event.ds_node_back", "node", node, "took", took))
				default:
					t.addEvent(PlannedEvent{At: now.UTC(), Kind: EventInstanceStarted, Instance: node, Initiator: prev.initiator},
						i18n.M("planned.event.ds_started", "instance", node, "cause", prev.causeText(), "took", took))
				}
				r, ok = prev, true
				r.podReady = true
				r.setPhase(i18n.M("planned.phase.checking"))
				if prev.kind != PlanKindModeSwitch && prev.kind != PlanKindMaintenance && prev.kind != PlanKindRollout {
					r.deadline = minTime(prev.deadline, maxTime(now.Add(t.startGrace), prev.deadline))
				}
			} else if was && !now.After(prev.deadline) {
				r, ok = prev, true
			}
		default: // starting
			switch {
			case toDS && !t.switchSince.IsZero():
				r, ok = switchRec(i18n.M("planned.phase.starting")), true
			case roDS && onTarget && now.Sub(created) < max(t.startGrace, t.rolloutGrace):
				r, ok = roRec(i18n.M("planned.phase.starting_updated"), created), true
			case newNode:
				r, ok = upRec(i18n.M("planned.phase.starting")), true
			case was && !now.After(prev.deadline):
				r, ok = prev, true
				r.setPhase(i18n.M("planned.phase.starting"))
			}
		}
		// Ready and healthy — the transition is over (otherwise an old
		// transition with a deadline at the end of the switch would cover a
		// future failure).
		if ok && pod != nil && pod.Metadata.DeletionTimestamp == nil && podIsReady(pod) && in.health.judge(node, pod, now).ok {
			ok = false
		}
		if ok && r.kind == PlanKindModeSwitch && !toDS {
			ok = false // the switch is over
		}
		if ok {
			t.transit[node] = r
		} else {
			delete(t.transit, node)
		}
	}
	for k := range t.transit {
		if ordinal(t.prefix, k) < 0 && !expected[k] {
			delete(t.transit, k)
		}
	}
	return stopped
}
