package notify

import (
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// A server address change is an informational ℹ️ message without sound; the
// following changes within min_interval are suppressed and come as one
// summary.
func TestEndpointChangedInfo(t *testing.T) {
	h := setup(t, func(c *config.Telegram) { c.MinInterval = config.Duration(600 * time.Millisecond) })
	h.n.EndpointChanged("vpn-2", "amnezia-02.example", "198.51.100.1:33355", "198.51.100.2:33355", "dns", time.Now())
	m := waitMsgs(t, h, 1)
	want := "ℹ️ cluster-a: server vpn-2 (amnezia-02.example) changed its address: 198.51.100.1:33355 → 198.51.100.2:33355 on egress-0."
	if m[0].Text != want || !m[0].Silent {
		t.Fatalf("message: %q silent=%v\nwant %q", m[0].Text, m[0].Silent, want)
	}
	// Flapping: two more changes at once are suppressed, then one summary.
	h.n.EndpointChanged("vpn-2", "amnezia-02.example", "198.51.100.2:33355", "198.51.100.3:33355", "dns", time.Now())
	h.n.EndpointChanged("vpn-2", "amnezia-02.example", "198.51.100.3:33355", "198.51.100.4:33355", "config", time.Now())
	time.Sleep(200 * time.Millisecond)
	if n := len(h.api.messages()); n != 1 {
		t.Fatalf("%d messages within min_interval, want 1", n)
	}
	m = waitMsgs(t, h, 2)
	s := m[1].Text
	for _, w := range []string{"ℹ️ cluster-a: server vpn-2", "198.51.100.2:33355 → 198.51.100.4:33355", "The address was changed in the configuration.", "Address changes in the last", ": 2, now 198.51.100.4:33355"} {
		if !strings.Contains(s, w) {
			t.Errorf("no %q in the summary: %s", w, s)
		}
	}
	// Another upstream has its own window.
	h.n.EndpointChanged("vpn-3", "203.0.113.5", "203.0.113.5:1", "203.0.113.5:2", "config", time.Now())
	m = waitMsgs(t, h, 3)
	if !strings.HasPrefix(m[2].Text, "ℹ️ cluster-a: server vpn-3 changed its address") {
		t.Errorf("an address instead of a name must not be repeated in parentheses: %q", m[2].Text)
	}
}

func TestExitChangedInfo(t *testing.T) {
	h := setup(t, nil)
	h.n.ExitChanged("vpn-1", "198.51.100.1", "198.51.100.9", "DE", time.Now())
	m := waitMsgs(t, h, 1)
	want := "ℹ️ cluster-a: upstream vpn-1 now reaches the internet from another address: 198.51.100.1 → 198.51.100.9 (DE) on egress-0."
	if m[0].Text != want || !m[0].Silent {
		t.Errorf("message: %q", m[0].Text)
	}
}

// Identical changes from different instances are merged, different ones are listed.
func TestInfoRenderMerge(t *testing.T) {
	ev := func(inst, from, to string) Event {
		return Event{Kind: KindEndpointChanged, Upstream: "vpn-2", Instance: inst, Host: "amnezia-02.example", From: from, To: to, Reason: "dns", Emitted: time.Now(), Silent: true}
	}
	b := &Batch{Events: []Event{ev("egress-0", "A", "B"), ev("egress-1", "A", "B"), ev("egress-2", "C", "B")}}
	msgs := render(i18n.EN, "cluster-a", b, time.Now(), time.Hour, time.Minute)
	if len(msgs) != 1 {
		t.Fatalf("%d messages", len(msgs))
	}
	want := "ℹ️ cluster-a: server vpn-2 (amnezia-02.example) changed its address: A → B on egress-0, egress-1; C → B on egress-2."
	if msgs[0].text != want || !msgs[0].silent {
		t.Errorf("%q", msgs[0].text)
	}
	if d := describe(i18n.EN, ev("egress-0", "A", "B")); d != "server vpn-2 changed its address on egress-0: A → B" {
		t.Errorf("describe: %q", d)
	}
}

// A removed upstream forgets its suppressed informational events.
func TestInfoForgottenOnRemove(t *testing.T) {
	h := setup(t, func(c *config.Telegram) { c.MinInterval = config.Duration(300 * time.Millisecond) })
	h.n.ExitChanged("vpn-1", "A", "B", "", time.Now())
	waitMsgs(t, h, 1)
	h.n.ExitChanged("vpn-1", "B", "C", "", time.Now())
	h.n.Removed("vpn-1")
	time.Sleep(600 * time.Millisecond)
	if n := len(h.api.messages()); n != 1 {
		t.Errorf("no summary is needed after the upstream is removed: %d messages", n)
	}
}
