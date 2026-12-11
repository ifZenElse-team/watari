package controller

import (
	"slices"
	"testing"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// /check?release= says where the target version comes from: git (the
// configuration file) or, under the operator, the Egress object, where
// there is no git to speak of.
func TestCheckReleaseMismatchWording(t *testing.T) {
	ro := RolloutInfo{Mode: "controller", Phase: RolloutIdle, Updated: 3, Total: 3,
		Target: RolloutVersion{Version: "v2", Image: "registry.example.com/watari:v2"}}
	cases := []struct {
		egress bool
		lang   i18n.Lang
		want   string
	}{
		{false, i18n.EN, "git has version v2, v1 required"},
		{true, i18n.EN, "the Egress object has version v2, v1 required"},
		{false, i18n.RU, i18n.T(i18n.RU, "check.http.release_mismatch", "version", "v2", "need", "v1")},
		{true, i18n.RU, i18n.T(i18n.RU, "check.http.release_mismatch_egress", "version", "v2", "need", "v1")},
	}
	for _, c := range cases {
		k := checkCond{release: "v1", egress: c.egress}
		if got := k.rolloutUnmet(c.lang, ro); !slices.Equal(got, []string{c.want}) {
			t.Errorf("egress=%v %s: %q, want %q", c.egress, c.lang, got, c.want)
		}
		k.release = "v2"
		if got := k.rolloutUnmet(c.lang, ro); len(got) != 0 {
			t.Errorf("egress=%v %s: the matching release is unmet: %q", c.egress, c.lang, got)
		}
	}
}
