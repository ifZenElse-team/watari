package notify

import (
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

func TestManagedWaitingText(t *testing.T) {
	since := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	run := []Event{
		{Kind: KindManagedWaiting, Upstream: "vpn-1", Instance: "egress-0", Since: since},
		{Kind: KindManagedWaiting, Upstream: "vpn-1", Instance: "egress-1", Since: since},
	}
	run[0].setDetail(i18n.M("managed.waiting"), i18n.RU)
	got := runText(i18n.EN, "cluster-a", run, 10*time.Minute)
	for _, want := range []string{"⚠️ cluster-a: upstream vpn-1 on a managed key has not received parameters from the controller",
		"egress-0 since 2026-12-10 09:00:00 UTC", "egress-1", "waiting for registration with the controller"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in %q", want, got)
		}
	}
	if d := describe(i18n.EN, run[0]); !strings.Contains(d, "waiting for parameters from the controller") {
		t.Errorf("describe: %q", d)
	}
}
