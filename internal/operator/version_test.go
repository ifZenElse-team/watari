package operator

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/internal/controller"
)

// #92: in the production update 1.10.0-rc.6 → rc.7 status.version went
// rc.7 → rc.6 (twice, seconds apart) → rc.7 while the rollout was pending
// (target rc.7 all the time). Two writers alternated: the pending rollout
// the operator writes itself (#85) set the version to the target of the
// new template, and so did the controller's own pending (it reports the
// new target while it brings the set to the new template); a controller
// that had just started (phase unknown: no target yet) gave the single
// version the instances report, the previous one. status.version is now
// the version the instances run: the previous one until an instance of the
// new version runs (the canary), then the new one, once.

// unknownReport is a controller that has polled its instances (all on
// versions) but has not read the StatefulSet yet: rollout phase unknown,
// no target.
func unknownReport(versions ...string) string {
	vs := make([]string, len(versions))
	for i, v := range versions {
		vs[i] = `{"version":"` + v + `","instances":["i` + v + `"]}`
	}
	return `{"verdict":"ok","reason":"3 of 3 instances ready","issues":[],
 "summary":{"instances_expected":3,"instances_visible":3,"instances_ready":3},
 "scaling":{"mode":"daemonset"},"rollout":{"mode":"unknown","phase":"unknown","target":{"version":"","template_hash":""}},
 "versions":[` + strings.Join(vs, ",") + `]}`
}

// canaryReplaced is the canary phase while the canary's pod is being
// replaced: on the target, no pod.
func canaryReplaced(hash string) string {
	return `{"verdict":"ok","reason":"3 of 3 instances ready","issues":[],
 "summary":{"instances_expected":3,"instances_visible":2,"instances_ready":2},
 "scaling":{"mode":"daemonset"},
 "rollout":{"mode":"controller","phase":"canary","updated":1,"total":3,"target":{"version":"v1.7.0","template_hash":"` + hash + `"},
  "copies":[{"name":"node-0","pod":"","on_target":true},{"name":"node-1","pod":"egress-1","on_target":false},{"name":"node-2","pod":"egress-2","on_target":false}]}}`
}

func TestVersionChangesOnceInARollout(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	api.setEgress(t, sampleEgress())
	eng.set(engineOK)
	mustReconcile(t, operatorOf(t, api, eng, testImage))
	oldHash := controller.TemplateHash(stsTemplate(t, api))
	eng.set(rolloutReport(controller.RolloutDone, "v1.6.0", oldHash, 3))
	mustReconcile(t, operatorOf(t, api, eng, testImage))
	if st := api.egress(t, "egress", "egress").Status; st.Version != "v1.6.0" {
		t.Fatalf("before the upgrade: version %q", st.Version)
	}
	next := operatorOf(t, api, eng, newImage)
	mustReconcile(t, next) // writes the v1.7.0 template
	newHash := controller.TemplateHash(stsTemplate(t, api))
	if newHash == oldHash {
		t.Fatal("the template did not change")
	}
	steps := []struct {
		name, report, phase, version string
	}{
		{"the previous controller, at rest on the previous template", rolloutReport(controller.RolloutDone, "v1.6.0", oldHash, 3), controller.RolloutPending, "v1.6.0"},
		{"the previous controller brings the set to the new template", rolloutReport(controller.RolloutPending, "v1.7.0", newHash, 0), controller.RolloutPending, "v1.6.0"},
		{"the new controller has just started", startLists, controller.RolloutPending, "v1.6.0"},
		{"the new controller, rollout not read yet", unknownReport("v1.6.0"), controller.RolloutPending, "v1.6.0"},
		{"the new controller brings the set to the new template", rolloutReport(controller.RolloutPending, "v1.7.0", newHash, 0), controller.RolloutPending, "v1.6.0"},
		{"not reachable", "", controller.RolloutPending, "v1.6.0"},
		{"the new controller again", rolloutReport(controller.RolloutPending, "v1.7.0", newHash, 0), controller.RolloutPending, "v1.6.0"},
		{"the canary runs v1.7.0", rolloutReport(controller.RolloutCanary, "v1.7.0", newHash, 1), controller.RolloutCanary, "v1.7.0"},
		{"a controller restart in the canary", unknownReport("v1.6.0", "v1.7.0"), controller.RolloutCanary, "v1.7.0"},
		{"the controller restarts (just started)", startLists, controller.RolloutCanary, "v1.7.0"},
		{"the canary's pod is replaced", canaryReplaced(newHash), controller.RolloutCanary, "v1.7.0"},
		{"waiting for the promotion", rolloutReport(controller.RolloutWaiting, "v1.7.0", newHash, 1), controller.RolloutWaiting, "v1.7.0"},
		{"promoting", rolloutReport(controller.RolloutPromoting, "v1.7.0", newHash, 2), controller.RolloutPromoting, "v1.7.0"},
		{"done", rolloutReport(controller.RolloutDone, "v1.7.0", newHash, 3), controller.RolloutDone, "v1.7.0"},
	}
	var seen []string
	for _, s := range steps {
		eng.set(s.report)
		mustReconcile(t, next)
		st := api.egress(t, "egress", "egress").Status
		if st.Rollout.Phase != s.phase || st.Version != s.version {
			t.Errorf("%s: phase %s, version %q; want %s, %q", s.name, st.Rollout.Phase, st.Version, s.phase, s.version)
		}
		if len(seen) == 0 || seen[len(seen)-1] != st.Version {
			seen = append(seen, st.Version)
		}
	}
	if len(seen) != 2 {
		t.Errorf("status.version during the rollout: %v; want v1.6.0, then v1.7.0 once", seen)
	}
}

// runningVersion, by its inputs.
func TestRunningVersion(t *testing.T) {
	rep := func(body string) *engineReport {
		var r engineReport
		if err := json.Unmarshal([]byte(body), &r); err != nil {
			t.Fatal(err)
		}
		return &r
	}
	noTarget := func(phase string, versions ...string) *engineReport {
		r := rep(unknownReport(versions...))
		r.Rollout.Phase = phase
		return r
	}
	for _, tt := range []struct {
		name string
		r    *engineReport
		prev string
		want string
	}{
		{"done: the target runs", rep(rolloutReport(controller.RolloutDone, "v1.7.0", "h", 3)), "v1.6.0", "v1.7.0"},
		{"idle at the previous target (a new template not taken yet)", rep(rolloutReport(controller.RolloutIdle, "v1.6.0", "h", 3)), "v1.6.0", "v1.6.0"},
		{"pending, nothing on the target", rep(rolloutReport(controller.RolloutPending, "v1.7.0", "h", 0)), "v1.6.0", "v1.6.0"},
		{"canary on the target with its pod", rep(rolloutReport(controller.RolloutCanary, "v1.7.0", "h", 1)), "v1.6.0", "v1.7.0"},
		{"canary, its pod being replaced, not shown yet", rep(canaryReplaced("h")), "v1.6.0", "v1.6.0"},
		{"canary, its pod being replaced, shown already", rep(canaryReplaced("h")), "v1.7.0", "v1.7.0"},
		{"blocked, nothing on the target", rep(rolloutReport(controller.RolloutBlocked, "v1.7.0", "h", 0)), "v1.6.0", "v1.6.0"},
		{"a new object: the target", rep(rolloutReport(controller.RolloutPending, "v1.7.0", "h", 0)), "", "v1.7.0"},
		{"phase unknown: the last version", noTarget(controller.RolloutUnknown, "v1.6.0"), "v1.7.0", "v1.7.0"},
		{"phase unknown, a new object: the instances' version", noTarget(controller.RolloutUnknown, "v1.6.0"), "", "v1.6.0"},
		{"no rollout block (an older controller): the instances' version", noTarget("", "v1.6.0"), "v1.5.0", "v1.6.0"},
		{"no target, two versions: the last version", noTarget("", "v1.6.0", "v1.7.0"), "v1.6.0", "v1.6.0"},
		{"in a rollout without a target: the last version", noTarget(controller.RolloutCanary, "v1.6.0", "v1.7.0"), "v1.6.0", "v1.6.0"},
	} {
		if got := runningVersion(tt.r, tt.prev); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
}
