package notify

import (
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Event kinds.
const (
	KindUpstreamDown     = "upstream_down"
	KindUpstreamUp       = "upstream_up"
	KindUpstreamUnstable = "upstream_unstable"
	KindInstanceDown     = "instance_down"
	KindInstanceUp       = "instance_up"
	KindInstanceUnstable = "instance_unstable"
	KindStart            = "start"
	// Informational (ℹ️, silent): the server address of a tunnel changed, the
	// exit address changed.
	KindEndpointChanged = "endpoint_changed"
	KindExitChanged     = "exit_changed"
	// ⚠️ (with sound): a managed upstream has been waiting for parameters from
	// the controller for a long time.
	KindManagedWaiting = "managed_waiting"
)

// Event is an event to notify about. It is stored in the queue (in memory or
// in Redis), so it is serializable; it holds no secrets and no client
// addresses.
//
// Detail is a human-readable text rendered in the language of the instance
// that emitted the event; DetailCode and DetailParams (i18n.Encode) let the
// instance that delivers the message (possibly another one, with the shared
// Redis queue) render it in the notification language. An event without a
// code (an older version) is shown with Detail as is.
type Event struct {
	ID           string         `json:"id"`
	Kind         string         `json:"kind"`
	Upstream     string         `json:"upstream,omitempty"`
	Instance     string         `json:"instance"`
	At           time.Time      `json:"at"`              // when it happened (for a loss, its start)
	Since        time.Time      `json:"since,omitzero"`  // for a recovery, the start of the outage
	Emitted      time.Time      `json:"emitted"`         // when it was queued
	Error        string         `json:"error,omitempty"` // the last probe error, short
	Detail       string         `json:"detail,omitempty"`
	DetailCode   string         `json:"detail_code,omitempty"`
	DetailParams map[string]any `json:"detail_params,omitempty"`
	Silent       bool           `json:"silent,omitempty"`
	// For informational events: the previous and the new address, the
	// server name, the reason (dns — the name started to resolve to another
	// address, config — the address was changed in the configuration), the
	// country of the new exit.
	From    string `json:"from,omitempty"`
	To      string `json:"to,omitempty"`
	Host    string `json:"host,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Country string `json:"country,omitempty"`
}

// setDetail stores a detail message: its text in language l and its code.
func (e *Event) setDetail(m i18n.Message, l i18n.Lang) {
	e.Detail = m.In(l)
	e.DetailCode, e.DetailParams = i18n.Encode(m)
}

// detail is the detail text in language l (as received without a code).
func (e Event) detail(l i18n.Lang) string {
	if e.Detail == "" && e.DetailCode == "" {
		return ""
	}
	return i18n.Decode(e.DetailCode, e.DetailParams, e.Detail).In(l)
}

// Group is the group key. Events of one group are delivered in order by one
// instance: the loss and the recovery of an upstream are never swapped.
func (e Event) Group() string {
	switch {
	case e.Upstream != "":
		return "upstream:" + e.Upstream
	case e.Kind == KindStart:
		return "start"
	default:
		return "instance"
	}
}

type outMsg struct {
	text   string
	silent bool
	n      int  // how many events of the batch it covers (in order)
	drops  bool // this is the "N events skipped" message (Batch.Dropped)
}

func fmtTime(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05 UTC") }

func fmtClock(t time.Time) string { return t.UTC().Format("15:04:05") }

// fmtDur is a duration for messages: whole seconds under a minute, whole
// minutes from a minute on; rendered in the message language.
func fmtDur(d time.Duration) i18n.Duration {
	if d < time.Minute {
		return i18n.Age(d.Round(time.Second))
	}
	return i18n.Age(d.Round(time.Minute))
}

func short(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200]) + "…"
	}
	return s
}

// render turns a batch of events of one group into messages in language l:
// old ones (older than maxAge) as one summary, the rest as one message per
// run of consecutive events of the same kind, with the list of instances.
func render(l i18n.Lang, head string, b *Batch, now time.Time, maxAge, interval time.Duration) []outMsg {
	var out []outMsg
	if b.Dropped > 0 {
		out = append(out, outMsg{text: i18n.T(l, "notify.dropped", "head", head, "n", b.Dropped), drops: true})
	}
	ev := b.Events
	stale := 0
	for stale < len(ev) && now.Sub(ev[stale].Emitted) > maxAge {
		stale++
	}
	if stale > 0 {
		var lines []string
		for i, e := range ev[:stale] {
			if i == 10 {
				lines = append(lines, i18n.T(l, "notify.more", "n", stale-10))
				break
			}
			lines = append(lines, "• "+fmtClock(e.At)+" "+describe(l, e))
		}
		out = append(out, outMsg{
			text: i18n.T(l, "notify.stale", "head", head, "from", fmtTime(ev[0].At), "to", fmtTime(ev[stale-1].At),
				"n", stale, "lines", strings.Join(lines, "\n")),
			silent: true,
			n:      stale,
		})
	}
	for i := stale; i < len(ev); {
		j := i + 1
		for j < len(ev) && ev[j].Kind == ev[i].Kind {
			j++
		}
		run := ev[i:j]
		m := outMsg{text: runText(l, head, run, interval), silent: true, n: j - i}
		for _, e := range run {
			m.silent = m.silent && e.Silent
		}
		if d := now.Sub(run[0].Emitted); d > 30*time.Second {
			m.text += "\n" + i18n.T(l, "notify.delayed", "queued", fmtTime(run[0].Emitted), "delay", fmtDur(d))
		}
		out = append(out, m)
		i = j
	}
	return out
}

func instances(run []Event) string {
	var names []string
	seen := map[string]bool{}
	for _, e := range run {
		if !seen[e.Instance] {
			seen[e.Instance] = true
			names = append(names, e.Instance)
		}
	}
	return strings.Join(names, ", ")
}

func earliest(run []Event) time.Time {
	t := run[0].At
	for _, e := range run[1:] {
		if e.At.Before(t) {
			t = e.At
		}
	}
	return t
}

func downtimes(l i18n.Lang, run []Event) string {
	if len(run) == 1 {
		return i18n.T(l, "notify.downtime", "d", fmtDur(run[0].At.Sub(run[0].Since)))
	}
	var parts []string
	for _, e := range run {
		parts = append(parts, e.Instance+" — "+fmtDur(e.At.Sub(e.Since)).Localize(l))
	}
	return i18n.T(l, "notify.downtimes", "list", strings.Join(parts, ", "))
}

func runText(l i18n.Lang, head string, run []Event, interval time.Duration) string {
	e := run[0]
	switch e.Kind {
	case KindUpstreamDown:
		s := i18n.T(l, "notify.upstream_down", "head", head, "upstream", e.Upstream, "instances", instances(run), "since", fmtTime(earliest(run)))
		for _, x := range run {
			if x.Error != "" {
				s += " " + i18n.T(l, "notify.probe_error", "instance", x.Instance, "error", short(x.Error))
				break
			}
		}
		return s
	case KindUpstreamUp:
		return i18n.T(l, "notify.upstream_up", "head", head, "upstream", e.Upstream, "instances", instances(run), "downtime", downtimes(l, run))
	case KindInstanceDown:
		return i18n.T(l, "notify.instance_down", "head", head, "instances", instances(run), "since", fmtTime(earliest(run)))
	case KindInstanceUp:
		return i18n.T(l, "notify.instance_up", "head", head, "instances", instances(run), "downtime", downtimes(l, run))
	case KindUpstreamUnstable, KindInstanceUnstable:
		who := i18n.M("notify.who.instances")
		if e.Kind == KindUpstreamUnstable {
			who = i18n.M("notify.who.upstream", "upstream", e.Upstream)
		}
		var parts []string
		for _, x := range run {
			parts = append(parts, x.Instance+" — "+x.detail(l))
		}
		return i18n.T(l, "notify.unstable", "head", head, "who", who, "interval", fmtDur(interval), "parts", strings.Join(parts, "; "))
	case KindStart:
		var parts []string
		for _, x := range run {
			parts = append(parts, x.Instance+" ("+x.detail(l)+")")
		}
		return i18n.T(l, "notify.start", "head", head, "parts", strings.Join(parts, ", "))
	case KindEndpointChanged:
		server := i18n.M("notify.server", "upstream", e.Upstream)
		if e.Host != "" && !isAddr(e.Host) {
			server = i18n.M("notify.server_host", "upstream", e.Upstream, "host", e.Host)
		}
		s := i18n.T(l, "notify.endpoint_changed", "head", head, "server", server, "changes", changes(l, run, ""))
		if e.Reason == "config" {
			s += " " + i18n.T(l, "notify.endpoint_config")
		}
		return s + details(l, run)
	case KindExitChanged:
		return i18n.T(l, "notify.exit_changed", "head", head, "upstream", e.Upstream, "changes", changes(l, run, "country")) + details(l, run)
	case KindManagedWaiting:
		var parts []string
		for _, x := range run {
			parts = append(parts, i18n.T(l, "notify.instance_since", "instance", x.Instance, "since", fmtTime(x.Since)))
		}
		s := i18n.T(l, "notify.managed_waiting", "head", head, "upstream", e.Upstream, "parts", strings.Join(parts, ", "))
		if d := e.detail(l); d != "" {
			s += " " + short(d) + "."
		}
		return s + " " + i18n.T(l, "notify.managed_waiting_tail")
	}
	return head + ": " + describe(l, e)
}

func isAddr(s string) bool {
	_, err := netip.ParseAddr(s)
	return err == nil
}

// changes renders "A → B on egress-0, egress-1" (identical changes are
// merged), different ones separated by semicolons.
func changes(l i18n.Lang, run []Event, withCountry string) string {
	type key struct{ from, to, country string }
	var order []key
	who := map[key][]string{}
	for _, x := range run {
		k := key{x.From, x.To, ""}
		if withCountry != "" {
			k.country = x.Country
		}
		if _, ok := who[k]; !ok {
			order = append(order, k)
		}
		if !slices.Contains(who[k], x.Instance) {
			who[k] = append(who[k], x.Instance)
		}
	}
	parts := make([]string, 0, len(order))
	for _, k := range order {
		to := k.to
		if k.country != "" {
			to += " (" + k.country + ")"
		}
		from := k.from
		if from == "" {
			from = "—"
		}
		parts = append(parts, i18n.T(l, "notify.change", "from", from, "to", to, "instances", strings.Join(who[k], ", ")))
	}
	return strings.Join(parts, "; ")
}

// details is the summary of suppressed changes ("the address changed 3
// times"), if any.
func details(l i18n.Lang, run []Event) string {
	for _, x := range run {
		if d := x.detail(l); d != "" {
			return " " + d + "."
		}
	}
	return ""
}

func describe(l i18n.Lang, e Event) string {
	switch e.Kind {
	case KindUpstreamDown:
		return i18n.T(l, "notify.describe.upstream_down", "upstream", e.Upstream, "instance", e.Instance)
	case KindUpstreamUp:
		return i18n.T(l, "notify.describe.upstream_up", "upstream", e.Upstream, "instance", e.Instance, "d", fmtDur(e.At.Sub(e.Since)))
	case KindInstanceDown:
		return i18n.T(l, "notify.describe.instance_down", "instance", e.Instance)
	case KindInstanceUp:
		return i18n.T(l, "notify.describe.instance_up", "instance", e.Instance, "d", fmtDur(e.At.Sub(e.Since)))
	case KindUpstreamUnstable:
		return i18n.T(l, "notify.describe.upstream_unstable", "upstream", e.Upstream, "instance", e.Instance, "detail", e.detail(l))
	case KindInstanceUnstable:
		return i18n.T(l, "notify.describe.instance_unstable", "instance", e.Instance, "detail", e.detail(l))
	case KindStart:
		return i18n.T(l, "notify.describe.start", "instance", e.Instance, "detail", e.detail(l))
	case KindEndpointChanged:
		return i18n.T(l, "notify.describe.endpoint_changed", "upstream", e.Upstream, "instance", e.Instance, "from", e.From, "to", e.To)
	case KindExitChanged:
		return i18n.T(l, "notify.describe.exit_changed", "upstream", e.Upstream, "instance", e.Instance, "from", e.From, "to", e.To)
	case KindManagedWaiting:
		return i18n.T(l, "notify.describe.managed_waiting", "upstream", e.Upstream, "instance", e.Instance, "since", fmtTime(e.Since))
	}
	return e.Kind
}
