package controller

import (
	"context"
	"strconv"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Mutating calls of the DaemonSet and the rollout (leader only, manage: true).

// Actions in scaling.actions[] (in addition to scale_up / scale_down).
const (
	ActionDSCreate  = "daemonset_create"
	ActionDSUpdate  = "daemonset_update"
	ActionDSExclude = "daemonset_exclude"
	ActionDSDelete  = "daemonset_delete"
	ActionEvict     = "rollout_evict"
)

// setHealth stores the instance health snapshot after a poll cycle.
func (s *scaler) setHealth(hs healthSnap) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.health = hs
	s.noteHealthyLocked(hs)
}

// noteHealthyLocked remembers the pods whose instance has been ready since
// the pod was created (by pod UID; pods no longer listed are forgotten): a
// successor that has been ready once is no longer starting
// (startingGapsLocked), the rule of the tracker.
func (s *scaler) noteHealthyLocked(hs healthSnap) {
	sc := s.c.cfg.Load().Scaling
	if sc == nil || s.pods == nil {
		s.healthyPods = nil
		return
	}
	pods, _ := s.pods.snapshot()
	next := make(map[string]bool, len(pods))
	for i := range pods {
		p := &pods[i]
		uid := p.Metadata.UID
		if uid == "" || p.Metadata.DeletionTimestamp != nil {
			continue
		}
		name := p.Metadata.Name
		if ordinal(sc.StatefulSet, name) < 0 {
			if p.Metadata.Labels[LabelCopies] != CopiesDaemonSet {
				continue
			}
			name = podNodeIntent(p)
		}
		if h, ok := hs.copies[name]; s.healthyPods[uid] || name != "" && ok && h.Fresh && h.Ready && !staleProcess(h, p) {
			next[uid] = true
		}
	}
	s.healthyPods = next
}

// record appends an action (failed if err is set) to the history.
func (s *scaler) record(a ScalingAction, err error) {
	if err != nil {
		a.setError(err)
	}
	s.m.actions.WithLabelValues(a.Action, a.Result).Inc()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.actions = append([]ScalingAction{a}, s.actions...)
	if len(s.actions) > maxScaleEvents {
		s.actions = s.actions[:maxScaleEvents]
	}
}

// applyDS creates, updates (template, excluded node) or deletes the DaemonSet.
func (s *scaler) applyDS(ctx context.Context, cfg *Config, plan scalePlan) {
	sc := cfg.Scaling
	s.mu.Lock()
	kc := s.kc
	s.mu.Unlock()
	if kc == nil {
		return
	}
	a := plan.DSAction
	v := plan.DS
	now := s.c.now()
	var err error
	var action string
	var cause i18n.Message
	from, to := len(v.Pods), len(v.Pods)
	switch a.Kind {
	case DSCreate:
		action, from, to = ActionDSCreate, 0, len(v.Expected)
		cause = i18n.M("fleet.cause.daemonset_mode", "setting", sc.setting("mode"))
		err = kc.createDaemonSet(ctx, s.dsPath(""), a.desired.obj)
		if isAlreadyExists(err) {
			s.c.log.Info("scaling: DaemonSet appeared concurrently (409), re-evaluating")
			return
		}
	case DSUpdate:
		action = ActionDSUpdate
		cause = i18n.M("fleet.cause.template")
		if sc.fromEgress() {
			cause = i18n.M("fleet.cause.template_egress")
		}
		err = kc.updateDaemonSet(ctx, s.dsPath(sc.DaemonSet), v.Obj.Metadata.ResourceVersion, a.desired.obj)
	case DSExclude:
		action, to = ActionDSExclude, len(v.Pods)-1
		cause = i18n.M("fleet.cause.switch_to", "mode", sc.Mode, "setting", sc.setting("mode"))
		err = kc.updateDaemonSet(ctx, s.dsPath(sc.DaemonSet), v.Obj.Metadata.ResourceVersion, a.desired.obj)
	case DSDelete:
		action, to = ActionDSDelete, 0
		cause = i18n.M("fleet.cause.switch_to", "mode", sc.Mode, "setting", sc.setting("mode"))
		err = kc.deleteDaemonSet(ctx, s.dsPath(sc.DaemonSet), v.Obj.Metadata.UID)
		if isNotFound(err) {
			err = nil
		}
	default:
		return
	}
	act := newScalingAction(now, action, from, to, a.Reason, cause, InitConfig, s.c.acc.identity)
	if isConflict(err) && !isAlreadyExists(err) {
		s.c.log.Info("scaling: DaemonSet changed concurrently (409), re-evaluating", "error", err)
		return
	}
	if err != nil {
		s.m.apiErrors.WithLabelValues("daemonset").Inc()
		s.c.log.Warn("scaling: DaemonSet not changed", "action", act.Action, "error", err)
		s.mu.Lock()
		s.dsErrAt, s.dsErr = now, err // retry not earlier than after the backoff
		s.mu.Unlock()
	} else {
		s.c.log.Info("scaling: DaemonSet changed", "action", act.Action, "daemonset", sc.DaemonSet, "node", a.Node, "reason", a.Reason.String())
		s.mu.Lock()
		s.dsChangeAt, s.dsErrAt, s.dsErr = now, time.Time{}, nil
		s.mu.Unlock()
	}
	s.record(act, err)
}

// applyEvict evicts an instance's pod (rollout): Kubernetes creates a new
// one from the current template. 429: the PDB does not allow it now: retry
// on the next evaluation.
func (s *scaler) applyEvict(ctx context.Context, cfg *Config, plan scalePlan) {
	s.mu.Lock()
	kc, ns := s.kc, s.ns
	s.mu.Unlock()
	if kc == nil {
		return
	}
	r := plan.RO
	now := s.c.now()
	err := kc.evictPod(ctx, ns, r.Evict, r.EvictUID)
	if isTooMany(err) {
		s.c.log.Info("rollout: PDB does not allow evicting the pod now, will retry", "pod", r.Evict, "error", err)
		s.mu.Lock()
		s.ro.pdbAt, s.ro.pdbErr = now, err.Error()
		s.mu.Unlock()
		return
	}
	if isNotFound(err) {
		return
	}
	if isConflict(err) {
		// The pod is no longer the one the decision was made on (its UID
		// changed: a successor of the same name): nothing is evicted, the
		// next evaluation decides again on the fresh lists (#102).
		s.c.log.Info("rollout: the pod changed since the decision, not evicted; re-evaluating", "pod", r.Evict, "error", err)
		return
	}
	act := newScalingAction(now, ActionEvict, r.Updated, r.Updated+1, r.Reason, i18n.M("planned.cause.rollout_version", "version", versionMsg(r.Version)),
		InitRollout, s.c.acc.identity)
	if err != nil {
		s.m.apiErrors.WithLabelValues("eviction").Inc()
		s.c.log.Warn("rollout: pod not evicted", "pod", r.Evict, "error", err)
	} else {
		s.c.log.Info("rollout: instance is being recreated", "copy", r.EvictCopy, "pod", r.Evict, "version", r.Version, "phase", r.Phase)
		s.mu.Lock()
		s.ro.evicted[r.EvictCopy] = now
		// A planned transition at once: until the next evaluation the report
		// already does not count the instance being recreated as lost.
		dl := now.Add(max(s.pl.stopGrace+s.pl.startGrace, cfg.rollout().VerifyTimeout.D()))
		s.pl.transit[r.EvictCopy] = newRolloutTransit(r.Version, now, dl)
		s.mu.Unlock()
	}
	s.record(act, err)
}

// rolloutGapsLocked are the instances a controller-run rollout is replacing,
// by the fresh lists (under s.mu; see plannedTransit):
//
//   - expected in the set being rolled out, with the pod terminating or gone
//     (the successor is not there yet), while the last evaluation says the
//     rollout is in progress;
//   - with a successor pod that is starting: on the target version and
//     created within the start grace, while the last evaluation says the
//     rollout is in progress, or the fresh lists show it (other pods of the
//     set are still on another version). The second needs no evaluation of
//     this process: a follower between two of its evaluations, or a
//     controller that has just started (an upgrade replaces the controller
//     pods seconds before the canary is evicted), sees the canary starting
//     from its first poll.
func (s *scaler) rolloutGapsLocked(cfg *Config, now time.Time) map[string]transitRec {
	if cfg.Scaling == nil || s.pods == nil {
		return nil
	}
	pods, st := s.pods.snapshot()
	if !st.fresh(now, cfg.Scaling.Kubernetes.StaleAfter.D()) {
		return nil
	}
	out := s.missingGapsLocked(cfg, now, pods)
	s.startingGapsLocked(cfg, now, pods, out)
	return out
}

// missingGapsLocked: the instances of a rollout in progress whose pod is
// terminating or gone (rolloutGapsLocked).
func (s *scaler) missingGapsLocked(cfg *Config, now time.Time, pods []kPod) map[string]transitRec {
	out := map[string]transitRec{}
	ro := s.plan.RO
	if ro.Mode != "controller" || !ro.active() {
		return out
	}
	var expected []string
	switch {
	case ro.Set == SetDaemonSet:
		expected = s.plan.DS.Expected
	case s.plan.StatefulSet != nil:
		for i := range s.plan.StatefulSet.replicas() {
			expected = append(expected, cfg.Scaling.StatefulSet+"-"+strconv.Itoa(i))
		}
	}
	if len(expected) == 0 {
		return out
	}
	byName := map[string]*kPod{}
	for i := range pods {
		p := &pods[i]
		name := p.Metadata.Name
		if ro.Set == SetDaemonSet {
			if p.Metadata.Labels[LabelCopies] != CopiesDaemonSet {
				continue
			}
			name = podNodeIntent(p)
		} else if ordinal(cfg.Scaling.StatefulSet, name) < 0 {
			continue
		}
		if q := byName[name]; q == nil || q.Metadata.DeletionTimestamp != nil {
			byName[name] = p // a running pod wins over a terminating one
		}
	}
	grace := max(s.pl.stopGrace+s.pl.startGrace, s.pl.rolloutGrace)
	for _, name := range expected {
		p := byName[name]
		switch {
		case p == nil:
			out[name] = newRolloutTransit(ro.Version, now, now.Add(grace))
		case p.Metadata.DeletionTimestamp != nil:
			since := now
			if p.Metadata.DeletionTimestamp.Before(now) {
				since = *p.Metadata.DeletionTimestamp
			}
			r := newRolloutTransit(ro.Version, since, since.Add(grace))
			r.setPhase(i18n.M("planned.phase.stopping_update"))
			out[name] = r
		}
	}
	return out
}

// startingGapsLocked adds to out the instances whose successor pod a
// rollout has just started (rolloutGapsLocked): not terminating, on the
// target version, created within the start grace (with a controller-run
// rollout, the verification time if longer: the tracker gives the same), not
// ready by the last poll and never ready since the pod was created, and the
// rollout is seen in progress: by the fresh lists (another pod of the set is
// still on another version: the canary and the instances updated before the
// last one), or by the last evaluation, which named the instance as the one
// being verified, evicted or next (the last instance of a rollout, whose
// pods are then all on the target).
func (s *scaler) startingGapsLocked(cfg *Config, now time.Time, pods []kPod, out map[string]transitRec) {
	sc := cfg.Scaling
	ro := s.plan.RO
	named := func(set, name string) bool {
		return ro.Mode == "controller" && ro.active() && ro.Set == set && name != "" &&
			(name == ro.Focus || name == ro.Next || name == ro.EvictCopy)
	}
	grace := max(sc.StartGrace.D(), cfg.rollout().VerifyTimeout.D())
	stale := sc.Kubernetes.StaleAfter.D()
	add := func(name string, p *kPod, version string) {
		if _, ok := out[name]; ok || name == "" || p.Metadata.CreationTimestamp == nil || s.healthyPods[p.Metadata.UID] {
			return
		}
		if h, ok := s.health.copies[name]; ok && h.Fresh && h.Ready && !staleProcess(h, p) {
			return // it works: nothing to cover, and its tunnels count
		}
		created := *p.Metadata.CreationTimestamp
		if now.Sub(created) >= grace || created.After(now) {
			return
		}
		if ro.Version != "" && ro.active() {
			version = ro.Version
		}
		r := newRolloutTransit(version, created, created.Add(grace))
		r.setPhase(i18n.M("planned.phase.starting_updated"))
		out[name] = r
	}
	type cand struct {
		name string
		p    *kPod
	}
	// StatefulSet: the target is its update revision.
	if s.sts != nil {
		items, st := s.sts.snapshot()
		if len(items) == 1 && st.fresh(now, stale) && items[0].Spec.UpdateStrategy.Type == "OnDelete" && items[0].Status.UpdateRevision != "" {
			target, n := items[0].Status.UpdateRevision, items[0].replicas()
			mixed := false
			var onTarget []cand
			for i := range pods {
				p := &pods[i]
				ord := ordinal(sc.StatefulSet, p.Metadata.Name)
				if ord < 0 || ord >= n || p.Metadata.DeletionTimestamp != nil {
					continue
				}
				if p.Metadata.Labels["controller-revision-hash"] != target {
					mixed = true
					continue
				}
				onTarget = append(onTarget, cand{p.Metadata.Name, p})
			}
			for _, c := range onTarget {
				if mixed || named(SetStatefulSet, c.name) {
					add(c.name, c.p, labelRevision+target)
				}
			}
		}
	}
	// DaemonSet: the target is the template hash the controller wrote on it.
	if s.ds != nil {
		items, st := s.ds.snapshot()
		if len(items) == 1 && st.fresh(now, stale) && items[0].ours() && items[0].Metadata.Annotations[AnnTemplateHash] != "" {
			target := items[0].Metadata.Annotations[AnnTemplateHash]
			mixed := false
			var onTarget []cand
			for i := range pods {
				p := &pods[i]
				if p.Metadata.Labels[LabelCopies] != CopiesDaemonSet || p.Metadata.DeletionTimestamp != nil {
					continue
				}
				if p.Metadata.Annotations[AnnTemplateHash] != target {
					mixed = true
					continue
				}
				onTarget = append(onTarget, cand{podNodeIntent(p), p})
			}
			for _, c := range onTarget {
				if mixed || named(SetDaemonSet, c.name) {
					add(c.name, c.p, labelTemplate+target)
				}
			}
		}
	}
}

// ipNames maps a pod address to the instance name (for the StatefulSet the
// pod name, for the DaemonSet the node) by the last pod list. SRV discovery
// gives names only to StatefulSet pods; otherwise a DaemonSet instance would
// be seen under its address until its first response and would not get into
// a planned transition. A terminating pod keeps its name (#82): a
// controller started while a rollout stops an instance has never had an
// answer from it, and under its address the instance's "not answering"
// matched no transition (degraded on a planned rollout), while a controller
// that had polled it knew the name and suppressed it. A running pod with
// the same address wins.
func (s *scaler) ipNames(cfg *Config) map[string]string {
	if cfg.Scaling == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pods == nil {
		return nil
	}
	pods, _ := s.pods.snapshot()
	out := map[string]string{}
	live := map[string]bool{}
	for i := range pods {
		p := &pods[i]
		ip := p.Status.PodIP
		if ip == "" || live[ip] {
			continue
		}
		name := p.Metadata.Name
		if ordinal(cfg.Scaling.StatefulSet, name) < 0 {
			if p.Metadata.Labels[LabelCopies] != CopiesDaemonSet {
				continue
			}
			name = podNodeIntent(p)
		}
		if name == "" {
			continue
		}
		if p.Metadata.DeletionTimestamp == nil {
			live[ip] = true
		} else if _, ok := out[ip]; ok {
			continue
		}
		out[ip] = name
	}
	return out
}

// podCreated maps an instance name to the creation time of its current pod
// (for "transition finished": only by a response of the new pod).
func (s *scaler) podCreated(cfg *Config) map[string]time.Time {
	if cfg.Scaling == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pods == nil {
		return nil
	}
	pods, _ := s.pods.snapshot()
	out := map[string]time.Time{}
	for i := range pods {
		p := &pods[i]
		if p.Metadata.CreationTimestamp == nil || p.Metadata.DeletionTimestamp != nil {
			continue
		}
		name := p.Metadata.Name
		if ordinal(cfg.Scaling.StatefulSet, name) < 0 {
			if p.Metadata.Labels[LabelCopies] != CopiesDaemonSet {
				continue
			}
			name = podNodeIntent(p)
		}
		if name != "" {
			out[name] = *p.Metadata.CreationTimestamp
		}
	}
	return out
}
