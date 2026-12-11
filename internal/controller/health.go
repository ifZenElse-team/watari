package controller

import (
	"slices"
	"strings"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Instance health for control decisions (mode switch, rollout): from the
// last report, the same that a person sees. The snapshot is refreshed after
// every poll cycle.
//
// Reasons are kept as messages: the snapshot is taken from a report in the
// controller language (the string form RolloutCheck.Text is in that
// language), and a report in another language re-renders them (checksIn).

// copyHealth is the health of one instance by its /status and connections.
type copyHealth struct {
	Fresh   bool // fresh data from the instance (it answers)
	Ready   bool
	Version string
	Node    string
	Started time.Time // start of the instance process (by its /status)
	// Healthy: healthy upstreams and since when (by the instance's clock).
	Healthy map[string]time.Time
	// Bad: unhealthy upstreams and why.
	Bad map[string]i18n.Message
	// Pending: managed upstreams whose slot is not ready yet (registration,
	// parameter delivery), and why.
	Pending map[string]i18n.Message
}

// healthSnap is a snapshot over all instances.
type healthSnap struct {
	at     time.Time
	copies map[string]copyHealth
	// up: upstreams healthy on at least one instance; only those are
	// required from a new one (an upstream that is down everywhere is not
	// the new version's fault).
	up map[string]bool
	// lang: the language of the string forms of the verdicts (the report's).
	lang i18n.Lang
}

func healthOf(rep *Report, now time.Time) healthSnap {
	hs := healthSnap{at: now, copies: map[string]copyHealth{}, up: map[string]bool{}, lang: rep.Lang()}
	for _, ir := range rep.Instances {
		var started time.Time
		if ir.StartedAt != nil {
			started = *ir.StartedAt
		}
		hs.copies[ir.Name] = copyHealth{Fresh: ir.Reachable, Ready: ir.Ready, Version: ir.Version, Node: ir.Node, Started: started,
			Healthy: map[string]time.Time{}, Bad: map[string]i18n.Message{}, Pending: map[string]i18n.Message{}}
	}
	for _, t := range rep.Tunnels {
		h, ok := hs.copies[t.Instance]
		if !ok {
			continue
		}
		if t.Healthy && !t.Stale {
			since := now
			if t.Since != nil {
				since = *t.Since
			}
			h.Healthy[t.Upstream] = since
			hs.up[t.Upstream] = true
		} else {
			why := t.statusMsg
			switch {
			case t.Stale:
				why = i18n.M("health.copy_stale")
			case why.IsZero() && t.StatusText != "":
				why = i18n.Plain(t.StatusText)
			case why.IsZero():
				why = i18n.Plain(t.State)
			}
			h.Bad[t.Upstream] = why
		}
		if a := t.Account; a != nil && a.KeySource == "managed" && a.State != "active" {
			h.Pending[t.Upstream] = i18n.Plain(a.StatusText)
		}
	}
	return hs
}

// RolloutCheck is one check of an instance (for /status and the web UI).
// Text is in the language of the snapshot it came from; checksIn
// re-renders a list in another language. TextCode and TextParams carry the
// text to the follower (the leader's rollout), which renders it in its own
// reader's language.
type RolloutCheck struct {
	Name       string         `json:"name"`
	OK         bool           `json:"ok"`
	Text       string         `json:"text"`
	TextCode   string         `json:"text_code,omitempty"`
	TextParams map[string]any `json:"text_params,omitempty"`

	msg i18n.Message // Text as a message (zero: received, rebuilt from the code)
}

// newCheck builds a check with its text rendered in l and its code.
func newCheck(name string, ok bool, m i18n.Message, l i18n.Lang) RolloutCheck {
	c := RolloutCheck{Name: name, OK: ok, msg: m}
	c.Text, c.TextCode, c.TextParams = wireText(l, m)
	return c
}

// message is the check's text as a Message (also for a check received from
// the leader: rebuilt from its code, or the text as received).
func (c RolloutCheck) message() i18n.Message {
	if !c.msg.IsZero() {
		return c.msg
	}
	return i18n.Decode(c.TextCode, c.TextParams, c.Text)
}

// checksIn returns the checks with their texts rendered in l (a copy).
func checksIn(cs []RolloutCheck, l i18n.Lang) []RolloutCheck {
	if cs == nil {
		return nil
	}
	out := slices.Clone(cs)
	for i := range out {
		out[i].Text = out[i].message().In(l)
	}
	return out
}

// copyVerdict tells whether an instance is healthy for decisions and since
// when.
type copyVerdict struct {
	ok     bool
	since  time.Time // since when it is healthy (pod readiness, tunnels)
	checks []RolloutCheck
	why    i18n.Message // the first failed check (zero: all passed)
}

// judge checks instance name: the pod is ready, the instance answers, is
// ready, all required upstreams are healthy, connections are registered.
func (hs healthSnap) judge(name string, pod *kPod, now time.Time) copyVerdict {
	var v copyVerdict
	l := hs.lang
	if l == "" {
		l = i18n.Default
	}
	failed := false
	add := func(n string, ok bool, m i18n.Message) {
		v.checks = append(v.checks, newCheck(n, ok, m, l))
		if !ok && !failed {
			failed, v.why = true, m
		}
	}
	readyAt := time.Time{}
	switch {
	case pod == nil:
		add("pod", false, i18n.M("health.pod.none"))
	case pod.Metadata.DeletionTimestamp != nil:
		add("pod", false, i18n.M("health.pod.terminating"))
	default:
		readyAt = podReadySince(pod)
		if readyAt.IsZero() && podIsReady(pod) {
			readyAt = now
		}
		if prob := podProblemMsg(pod); !prob.IsZero() {
			add("pod", false, prob)
		} else if !podIsReady(pod) {
			add("pod", false, i18n.M("health.pod.not_ready"))
		} else {
			add("pod", true, i18n.M("health.pod.ready"))
		}
	}
	h, ok := hs.copies[name]
	switch {
	case !ok:
		add("status", false, i18n.M("health.status.not_answered_yet"))
	case !h.Fresh:
		add("status", false, i18n.M("health.status.not_answering"))
	case staleProcess(h, pod):
		add("status", false, i18n.M("health.status.stale_process"))
	case !h.Ready:
		add("status", false, i18n.M("health.status.not_ready"))
	default:
		add("status", true, i18n.M("health.status.ok", "version", h.Version))
	}
	since := readyAt
	var bad, pend []i18n.Message
	for _, u := range sortedKeysOf(hs.up) {
		s, good := h.Healthy[u]
		if !good {
			why := h.Bad[u]
			if why.IsZero() {
				why = i18n.M("health.no_data")
			}
			bad = append(bad, i18n.M("health.item", "name", u, "why", why))
			continue
		}
		if s.After(since) {
			since = s
		}
	}
	switch {
	case len(hs.up) == 0:
		add("tunnels", false, i18n.M("health.tunnels.none"))
	case len(bad) > 0:
		add("tunnels", false, i18n.M("health.tunnels.bad", "list", joinMsgs(bad, "; ")))
	default:
		add("tunnels", true, i18n.M("health.tunnels.ok", "upstreams", strings.Join(sortedKeysOf(hs.up), ", ")))
	}
	for _, u := range sortedKeysOf(h.Pending) {
		pend = append(pend, i18n.M("health.item", "name", u, "why", h.Pending[u]))
	}
	if len(pend) > 0 {
		add("accounts", false, i18n.M("health.accounts.pending", "list", joinMsgs(pend, "; ")))
	} else if ok {
		add("accounts", true, i18n.M("health.accounts.ok"))
	}
	v.ok = !failed
	if v.ok {
		v.since = since
		if since.After(now) || since.IsZero() {
			v.since = now
		}
	}
	return v
}

func podIsReady(p *kPod) bool {
	c := p.cond("Ready")
	return c != nil && c.Status == "True"
}

// setVerdict reports whether all instances of the set are healthy (the gate
// of a mode switch); bad lists "name: why", ordered by name.
func (hs healthSnap) setVerdict(names []string, pods map[string]*kPod, now time.Time) (ok bool, good int, bad []i18n.Message) {
	for _, n := range slices.Sorted(slices.Values(names)) {
		v := hs.judge(n, pods[n], now)
		if v.ok {
			good++
		} else {
			bad = append(bad, i18n.M("health.item", "name", n, "why", v.why))
		}
	}
	return len(bad) == 0 && len(names) > 0, good, bad
}

// staleProcess reports whether the instance's answer comes from the
// previous process: the pod was created later than the answering process
// started (the previous pod's row is still in the report).
func staleProcess(h copyHealth, pod *kPod) bool {
	if pod == nil || pod.Metadata.CreationTimestamp == nil || h.Started.IsZero() {
		return false
	}
	return h.Started.Before(pod.Metadata.CreationTimestamp.Add(-2 * time.Second))
}

// msgJoin is a message parameter that renders a list of messages in the
// reader's language, joined with sep.
type msgJoin struct {
	items []i18n.Message
	sep   string
}

func joinMsgs(items []i18n.Message, sep string) msgJoin { return msgJoin{items: items, sep: sep} }

// Localize implements i18n.Localizer.
func (j msgJoin) Localize(l i18n.Lang) string { return i18n.Join(l, j.items, j.sep) }

// String renders the list in English.
func (j msgJoin) String() string { return j.Localize(i18n.Default) }
