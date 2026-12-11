package notify

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// The notification language: notify.telegram.language, otherwise the
// instance language (Options.Lang); changes with SetConfig.
func TestNotifierLang(t *testing.T) {
	inst := i18n.RU
	n := New(config.Notify{Telegram: config.Default().Notify.Telegram, Queue: config.Default().Notify.Queue},
		Options{Instance: "egress-0", Lang: func() i18n.Lang { return inst }})
	if n.Lang() != i18n.RU {
		t.Errorf("instance language: %s", n.Lang())
	}
	inst = i18n.EN
	if n.Lang() != i18n.EN {
		t.Errorf("instance language after reload: %s", n.Lang())
	}
	tg := config.Default().Notify.Telegram
	tg.Language = "ru"
	n.SetConfig(config.Notify{Telegram: tg})
	if n.Lang() != i18n.RU {
		t.Errorf("notify.telegram.language: %s", n.Lang())
	}
}

// A message is delivered in the notification language.
func TestMessagesInConfiguredLanguage(t *testing.T) {
	h := setup(t, func(c *config.Telegram) { c.Language = "ru"; c.NotifyStart = true })
	h.n.Started(3)
	m := waitMsgs(t, h, 1)
	want := i18n.T(i18n.RU, "notify.start", "head", "cluster-a",
		"parts", "egress-0 ("+i18n.T(i18n.RU, "notify.start_detail", "version", "test", "n", 3)+")")
	if m[0].Text != want {
		t.Errorf("got  %q\nwant %q", m[0].Text, want)
	}
}

// The Russian catalog keeps the Russian notification texts: the same
// messages in both languages differ, and the Russian ones use durations
// in Russian units.
func TestRussianRendering(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	up := []Event{{Kind: KindUpstreamUp, Instance: "egress-0", Upstream: "vpn-1", At: at, Since: at.Add(-3 * time.Minute)}}
	en, ru := runText(i18n.EN, "cluster-a", up, 0), runText(i18n.RU, "cluster-a", up, 0)
	if en != "🟢 cluster-a: upstream vpn-1 recovered on egress-0, downtime 3m." {
		t.Errorf("English: %q", en)
	}
	wantRU := i18n.T(i18n.RU, "notify.upstream_up", "head", "cluster-a", "upstream", "vpn-1", "instances", "egress-0",
		"downtime", i18n.T(i18n.RU, "notify.downtime", "d", i18n.FormatDuration(i18n.RU, 3*time.Minute, i18n.StyleAge)))
	if ru != wantRU || ru == en {
		t.Errorf("Russian:\n got %q\nwant %q", ru, wantRU)
	}
}

// Detail is rendered in the delivering instance's language from its code,
// even when the emitting instance used another language (shared Redis
// queue); an event without a code (an older version) keeps its text.
func TestDetailTravelsWithCode(t *testing.T) {
	e := Event{Kind: KindStart, Instance: "egress-1"}
	e.setDetail(i18n.M("notify.start_detail", "version", "v1", "n", 2), i18n.RU)
	b, _ := json.Marshal(e)
	var got Event
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if d := got.detail(i18n.EN); d != "version v1, 2 upstreams" {
		t.Errorf("English detail: %q", d)
	}
	if d := got.detail(i18n.RU); d != e.Detail {
		t.Errorf("Russian detail: %q, emitted %q", d, e.Detail)
	}
	old := Event{Kind: KindStart, Instance: "egress-2", Detail: "legacy text"}
	if d := old.detail(i18n.EN); d != "legacy text" {
		t.Errorf("legacy detail: %q", d)
	}
	if s := runText(i18n.EN, "fp", []Event{got, old}, 0); !strings.Contains(s, "egress-1 (version v1, 2 upstreams), egress-2 (legacy text)") {
		t.Errorf("start: %q", s)
	}
}
