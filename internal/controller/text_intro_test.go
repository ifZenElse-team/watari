package controller

import (
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// A server being added reads "down (being added)" in the text view, not as
// an outage; its state stays down (#122).
func TestTextServerIntroducing(t *testing.T) {
	r := Report{Verdict: VerdictOK, Upstreams: []UpstreamReport{
		{Name: "vpn-1", Title: "vpn-1", State: UpstreamHealthy, StatusText: "healthy on 3 of 3"},
		{Name: "vpn-3", Title: "vpn-3", State: UpstreamDown, StatusText: "down on all 3 instances", Introducing: true},
	}}
	en := RenderText(r, i18n.EN)
	if !strings.Contains(en, iconIntro+" vpn-3: down on all 3 instances (being added)") || strings.Contains(en, iconBad+" vpn-3") {
		t.Fatalf("en:\n%s", en)
	}
	if ru := RenderText(r, i18n.RU); !strings.Contains(ru, iconIntro+" vpn-3: "+i18n.T(i18n.RU, "text.upstream.introducing", "status", "down on all 3 instances")) {
		t.Fatalf("ru:\n%s", ru)
	}
}
