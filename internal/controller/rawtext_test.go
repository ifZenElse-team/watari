package controller

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// rawValueRe matches what a text looks like when a parameter was printed as
// a Go or JSON value instead of being rendered: a map, an encoded nested
// message ("{rollout.verify.healthy map[…]}"), an encoded duration or number.
var rawValueRe = regexp.MustCompile(`map\[|\{[a-z_]+\.[a-z_.]+ |duration_ms|\{"number"|\{"code"|%!`)

// rawTexts walks v (anything JSON can hold) and returns the strings that
// look like raw values, with their paths. X_params fields are the transport
// form of the texts and are skipped.
func rawTexts(v any, path string, out *[]string) {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			if strings.HasSuffix(k, "_params") {
				continue
			}
			rawTexts(e, path+"."+k, out)
		}
	case []any:
		for _, e := range x {
			rawTexts(e, path+"[]", out)
		}
	case string:
		if rawValueRe.MatchString(x) {
			*out = append(*out, path+": "+x)
		}
	}
}

// noRawTexts fails the test if any text of v, as JSON, holds a raw value.
func noRawTexts(t *testing.T, what string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var tree any
	if err := json.Unmarshal(b, &tree); err != nil {
		t.Fatal(err)
	}
	var bad []string
	rawTexts(tree, "", &bad)
	if len(bad) > 0 {
		t.Fatalf("%s: raw values in texts:\n%s", what, strings.Join(bad, "\n"))
	}
}

func TestRawValueGuard(t *testing.T) {
	for _, s := range []string{
		"verifying n1 — {rollout.verify.healthy map[for:map[duration_ms:54643 style:0] need:map[duration_ms:120000 style:0]]}",
		`slot limit reached ({"number":1200})`, "x %!v(MISSING)",
	} {
		if !rawValueRe.MatchString(s) {
			t.Errorf("not caught: %q", s)
		}
	}
	for _, s := range []string{"rollout v2: promoting, updated 3 of 3; verifying n1 — healthy for 54s of 2m", "egress-0 [vpn-1] {instance}"} {
		if rawValueRe.MatchString(s) {
			t.Errorf("a clean text caught: %q", s)
		}
	}
}

// A whole rollout, step by step: no text of the report (issues, notes,
// planned changes, rollout, scaling) holds an un-rendered parameter, in
// English or Russian, at the replica that computed it, at a reader of its
// codes in the same process, and at a follower that received them over JSON.
// The texts of the verification carry nested messages with durations
// ("verifying X — healthy for 54s of 2m"), the scaling actions nested
// messages with numbers.
func TestNoRawValuesInTexts(t *testing.T) {
	e := newRolloutEnv(t, "rollout: {promote: auto, soak: 1m, pause: 40s}\n")
	e.setVersion("v2", fixAntiAffinity)
	sawVerify, sawPlanned := false, false
	check := func(r Report) {
		t.Helper()
		if r.Rollout.Phase == RolloutVerify && strings.Contains(r.Rollout.PhaseText, "healthy for") {
			sawVerify = true
		}
		for _, l := range []i18n.Lang{i18n.EN, i18n.RU} {
			rep := e.tc.ReportIn(l)
			noRawTexts(t, "report in "+string(l), rep)
			for _, is := range rep.Issues {
				if is.Kind == IssuePlannedChange && rep.Rollout.Phase == RolloutVerify {
					sawPlanned = true
				}
			}
			// The same process reads the codes it wrote (no JSON in between).
			noRawTexts(t, "rollout from its codes in "+string(l), stripRolloutMessages(rep.Rollout).In(l))

			// A follower: the leader's state over JSON, rendered in the
			// follower reader's language, equals the leader's own text.
			raw, err := json.Marshal(e.tc.ownReplicaStateIn(i18n.EN))
			if err != nil {
				t.Fatal(err)
			}
			var st ReplicaState
			if err := json.Unmarshal(raw, &st); err != nil {
				t.Fatal(err)
			}
			if st.Scaling.Rollout != nil {
				// Rendered twice, as a follower does (its own language first,
				// then the reader's): the second pass reads the codes the
				// first one wrote back, without JSON in between.
				relayed := st.Scaling.Rollout.In(i18n.EN).In(l)
				noRawTexts(t, "relayed rollout in "+string(l), relayed)
				if relayed.PhaseText != rep.Rollout.PhaseText {
					t.Fatalf("relayed phase text in %s: %q, the leader's own: %q", l, relayed.PhaseText, rep.Rollout.PhaseText)
				}
			}
			for _, a := range st.Scaling.Actions {
				noRawTexts(t, "relayed action in "+string(l), []string{a.ReasonMsg().In(l), a.CauseMsg().In(l), a.ErrorMsg().In(l)})
			}
		}
	}
	e.run(80, 20*time.Second, check, func(r Report) bool { return r.Rollout.Phase == RolloutDone })
	if !sawVerify || !sawPlanned {
		t.Fatalf("the run did not show a verification with durations (verify %v, planned change %v)", sawVerify, sawPlanned)
	}
}

// stripRolloutMessages returns the block as a reader without the producer's
// in-memory messages has it: only texts, codes and parameters — with the
// parameters exactly as Encode returned them (not through JSON).
func stripRolloutMessages(ri RolloutInfo) RolloutInfo {
	ri.msg = rolloutTexts{}
	return ri
}
