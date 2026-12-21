package webui

import (
	"testing"

	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// A server being added is shown "down (being added)", as information, not
// as an outage; the state code stays down (#122).
func TestViewServerIntroducing(t *testing.T) {
	rep := controller.Report{Verdict: controller.VerdictOK, Upstreams: []controller.UpstreamReport{
		{Name: "vpn-1", State: controller.UpstreamHealthy},
		{Name: "vpn-3", State: controller.UpstreamDown, Introducing: true},
	}}
	for _, l := range []i18n.Lang{i18n.EN, i18n.RU} {
		v := buildView(l, &rep, "demo", "", nil, false)
		got := v.Upstreams[1].State
		want := i18n.T(l, "ui.state.upstream.introducing", "state", i18n.T(l, "ui.state.upstream.down"))
		if got.Code != controller.UpstreamDown || got.Label != want || got.Class != "info" {
			t.Fatalf("%s: %+v, want label %q", l, got, want)
		}
		if h := v.Upstreams[0].State; h.Class != "ok" {
			t.Fatalf("%s: a healthy server: %+v", l, h)
		}
	}
}
