package webui

import (
	"html"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// TestRenderAgentRefusalsAndLimits — the agent card shows the slots the
// agent refuses (the controller's text with the command, and the cause as a
// code) and the slot limits with their use, in both languages; an agent
// without them (older, or nothing refused) shows neither row.
func TestRenderAgentRefusalsAndLimits(t *testing.T) {
	tm := parseTemplates(func() time.Time { return time.Date(2026, 12, 9, 22, 35, 0, 0, time.UTC) })
	const text = "vpn-2: the bannin agent https://vpn2.example.net:7443 refuses a slot for egress-1: … run: bannin client add -update -name cluster-a -key sha256:x -cluster cluster-a -max-slots 4"
	for _, l := range i18n.Supported {
		rep := scenario(t, "ok")
		plain := renderPage(t, tm, l, rep)
		if strings.Contains(plain, i18n.T(l, "ui.agent.refusals")) || strings.Contains(plain, i18n.T(l, "ui.agent.limits")) {
			t.Fatalf("%s: rows without data", l)
		}
		for i := range rep.Upstreams {
			u := &rep.Upstreams[i]
			if u.Name != "vpn-2" || u.Agent == nil {
				continue
			}
			u.Agent.SlotRefusals = []controller.AgentSlotRefusal{{Kind: controller.IssueAgentSlotLimit, Code: "slot_limit",
				Instances: []string{"egress-1"}, Text: text}}
			u.Agent.Limits = &controller.AgentLimits{Client: "cluster-a", Clusters: []string{"cluster-a"}, MaxSlots: 1, Slots: 1,
				ServerMaxSlots: 32, ServerSlots: 7, ReadOnly: true}
		}
		all := html.UnescapeString(renderPage(t, tm, l, rep))
		for _, want := range []string{
			i18n.T(l, "ui.agent.refusals"), text, controller.IssueAgentSlotLimit,
			i18n.T(l, "ui.agent.limits"), i18n.T(l, "ui.agent.limits_client", "used", 1, "max", 1),
			i18n.T(l, "ui.agent.limits_server", "used", 7, "max", 32), i18n.T(l, "ui.agent.read_only"),
		} {
			if !strings.Contains(all, want) {
				t.Errorf("%s: missing %q", l, want)
			}
		}
	}
}
