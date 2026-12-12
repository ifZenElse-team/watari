package webui

import (
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// "Planned changes" lists a change of the number of instances that waits
// (planned.waiting: why and until when), with its own badge, instead of
// "No planned changes right now".
func TestPlannedListsWaitingChange(t *testing.T) {
	tm := parseTemplates(time.Now)
	for _, l := range []i18n.Lang{i18n.EN, i18n.RU} {
		rep, _ := loadFleet(t, "rollout-waiting", l)
		rep.Planned.Enabled, rep.Planned.Changes = true, nil
		two, three := 2, 3
		text := "instance count 2 → 3: waiting, not earlier than 14:02:10 UTC — at least 2m between changes (spec.copies.changeInterval)"
		rep.Planned.Waiting = []controller.PlannedChange{{Kind: controller.ScaleUp, Initiator: controller.InitConfig, From: &two, To: &three,
			BlockedBy: controller.BlockInterval, Text: text}}
		v := buildView(l, &rep, "demo", "", nil, true)
		secs, err := renderSections(tm.in(l), v)
		if err != nil {
			t.Fatal(err)
		}
		html := secs["planned"]
		if !strings.Contains(html, "14:02:10 UTC") || !strings.Contains(html, i18n.T(l, "ui.planned.state_waiting")) {
			t.Errorf("%s: the waiting change is not listed:\n%s", l, html)
		}
		if strings.Contains(html, i18n.T(l, "ui.planned.none")) {
			t.Errorf("%s: \"no planned changes\" next to a waiting one", l)
		}
		if v.Changing.Label != "" && strings.Contains(v.ChangingText, "14:02:10") {
			t.Errorf("%s: a waiting change is shown as in progress", l)
		}
	}
}

// The capacity warning names the setting the person edits: under the
// operator (scaling.setting_names: egress) only spec.copies.count of the
// Egress object, otherwise only scaling.count of the controller
// configuration, as the other scaling texts do.
func TestCapacityWarningNamesOneSetting(t *testing.T) {
	five, three := 5, 3
	rep := &controller.Report{}
	rep.Scaling.Requested, rep.Scaling.Desired = &five, &three
	iv := issueView{Issue: controller.Issue{Severity: controller.SeverityWarning, Kind: controller.IssueScalingCapacity, Text: "scaling: capacity"}}
	for _, l := range []i18n.Lang{i18n.EN, i18n.RU} {
		for _, egress := range []bool{true, false} {
			w := warningOf(l, rep, iv, egress)
			text := strings.Join(append(append([]string{}, w.Details...), w.Fix...), "\n")
			want, not := "scaling.count", "spec.copies"
			if egress {
				want, not = "spec.copies.count", "scaling."
			}
			if strings.Count(text, want) != 2 || strings.Contains(text, not) {
				t.Errorf("%s, egress=%v: want %q in the requested number and in the fix, and no %q:\n%s", l, egress, want, not, text)
			}
		}
	}
}
