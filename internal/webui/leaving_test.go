package webui

import (
	"html"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// TestRenderLeavingServers — a server taken out of the egress whose slots
// are being released is listed under the servers with the controller's
// text, in both languages; without one the list is absent.
func TestRenderLeavingServers(t *testing.T) {
	now := time.Date(2026, 12, 9, 22, 35, 0, 0, time.UTC)
	tm := parseTemplates(func() time.Time { return now })
	const text = "vpn-3: 3 slots to release once the instances stop using the server (still reported by egress-0; at most 2m more)"
	for _, l := range i18n.Supported {
		rep := scenario(t, "ok")
		if strings.Contains(renderPage(t, tm, l, rep), i18n.T(l, "ui.servers.leaving")) {
			t.Fatalf("%s: the list without leaving servers", l)
		}
		since := now.Add(-time.Minute)
		rep.Accounts.Leaving = []controller.LeavingInfo{
			{Upstream: "vpn-3", Agent: "https://vpn-3.example.com:7443", Since: &since, Slots: 3, Instances: []string{"egress-0"}, Text: text},
			{Upstream: "vpn-4", Agent: "https://vpn-4.example.com:7443", Released: true, Outcome: controller.LeaveReleased, Text: "vpn-4: done"},
		}
		all := html.UnescapeString(renderPage(t, tm, l, rep))
		for _, want := range []string{
			i18n.T(l, "ui.servers.leaving"), text, "https://vpn-3.example.com:7443", i18n.T(l, "ui.servers.leaving_releasing"),
			i18n.T(l, "ui.servers.leaving_released"), "vpn-4: done",
		} {
			if !strings.Contains(all, want) {
				t.Errorf("%s: missing %q", l, want)
			}
		}
	}
}
