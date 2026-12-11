package webui

import (
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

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
