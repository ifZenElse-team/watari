package operator

import (
	"encoding/json"
	"fmt"
	"testing"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/controller"
)

// #85: the rollout phase "pending" was not seen in the production update
// 1.10.0-rc.3 → rc.4, although the status was read every second: "done"
// with the previous target, then "canary" with the new one, while the new
// ConfigMaps had existed for 15 s. The controller says "pending" only from
// the evaluation that sees the new template to its next one (it updates
// the DaemonSet in the same step: about a second), and the operator had
// read the report before it applied the template, wrote "done" and, at
// target, came back only on the resync. The operator now says "pending"
// itself while the template it holds is not the target the controller
// reports at rest.

// rolloutReport is a controller report of a daemonset object with the
// rollout in phase at the target (version, template hash).
func rolloutReport(phase, version, hash string, updated int) string {
	return fmt.Sprintf(`{"verdict":"ok","reason":"3 of 3 instances ready","issues":[],
 "summary":{"instances_expected":3,"instances_visible":3,"instances_ready":3},
 "scaling":{"mode":"daemonset"},
 "rollout":{"mode":"controller","phase":%q,"updated":%d,"total":3,"target":{"version":%q,"template_hash":%q}}}`, phase, updated, version, hash)
}

func stsTemplate(t *testing.T, api *fakeAPI) json.RawMessage {
	t.Helper()
	api.mu.Lock()
	defer api.mu.Unlock()
	b, err := json.Marshal(api.objs[path("apps", "statefulsets", "egress")]["spec"].(map[string]any)["template"])
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRolloutPendingWhileTheControllerHasNotTakenTheTemplate(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	api.setEgress(t, sampleEgress())
	eng.set(engineOK)
	mustReconcile(t, operatorOf(t, api, eng, testImage))
	oldHash := controller.TemplateHash(stsTemplate(t, api))
	eng.set(rolloutReport(controller.RolloutDone, "v1.6.0", oldHash, 3))
	old := operatorOf(t, api, eng, testImage)
	mustReconcile(t, old)
	st := api.egress(t, "egress", "egress").Status
	if st.Rollout.Phase != controller.RolloutDone || st.Rollout.Target != "v1.6.0" {
		t.Fatalf("before the upgrade: %+v", st.Rollout)
	}

	// The operator of the next version writes the new template; the
	// controller (the previous one, or the new one that has not evaluated
	// yet) still reports the previous target at rest.
	next := operatorOf(t, api, eng, newImage)
	after, err := next.reconcile(t.Context(), "egress", "egress")
	if err != nil {
		t.Fatal(err)
	}
	newHash := controller.TemplateHash(stsTemplate(t, api))
	if newHash == oldHash {
		t.Fatal("the template did not change")
	}
	st = api.egress(t, "egress", "egress").Status
	if st.Rollout.Phase != controller.RolloutPending || st.Rollout.Target != "v1.7.0" || st.Version != "v1.7.0" || st.Rollout.Message == "" {
		t.Fatalf("the new template written, the controller at the previous target: %+v (version %s)", st.Rollout, st.Version)
	}
	wantCond(t, st, v1.CondProgressing, "True", ReasonRolloutInProgress)
	if atTarget(st) || after <= 0 || after > statusFollow {
		t.Fatalf("a pending rollout is followed: next reconciliation in %v", after)
	}
	// Until the controller takes it, the phase stays.
	mustReconcile(t, next)
	if st = api.egress(t, "egress", "egress").Status; st.Rollout.Phase != controller.RolloutPending {
		t.Fatalf("the controller still at the previous target: %+v", st.Rollout)
	}

	// The controller's own pending, then the canary, then done.
	for _, ph := range []string{controller.RolloutPending, controller.RolloutCanary, controller.RolloutDone} {
		updated := 0
		switch ph {
		case controller.RolloutCanary:
			updated = 1
		case controller.RolloutDone:
			updated = 3
		}
		eng.set(rolloutReport(ph, "v1.7.0", newHash, updated))
		mustReconcile(t, next)
		st = api.egress(t, "egress", "egress").Status
		if st.Rollout.Phase != ph || st.Rollout.Target != "v1.7.0" {
			t.Fatalf("controller %s: %+v", ph, st.Rollout)
		}
	}
	if !atTarget(st) {
		t.Fatalf("done at the new target is at target: %+v", st)
	}
}

// templatePending, by its inputs.
func TestTemplatePending(t *testing.T) {
	tmpl := json.RawMessage(`{"metadata":{"annotations":{"` + controller.AnnVersion + `":"v1.7.0"}},"spec":{"containers":[{"name":"watari","image":"example.com/watari:v1.7.0"}]}}`)
	hash := controller.TemplateHash(tmpl)
	rep := func(phase, h string) *engineReport {
		var r engineReport
		if err := json.Unmarshal([]byte(rolloutReport(phase, "v1.6.0", h, 3)), &r); err != nil {
			t.Fatal(err)
		}
		return &r
	}
	for _, tt := range []struct {
		name string
		r    *engineReport
		tmpl json.RawMessage
		want bool
	}{
		{"done at another template", rep(controller.RolloutDone, "0123456789abcdef"), tmpl, true},
		{"idle at another template", rep(controller.RolloutIdle, "0123456789abcdef"), tmpl, true},
		{"done at this template", rep(controller.RolloutDone, hash), tmpl, false},
		{"canary of another template (the controller decides)", rep(controller.RolloutCanary, "0123456789abcdef"), tmpl, false},
		{"waiting for promotion", rep(controller.RolloutWaiting, "0123456789abcdef"), tmpl, false},
		{"no template hash (an older controller)", rep(controller.RolloutDone, ""), tmpl, false},
		{"template not known", rep(controller.RolloutDone, "0123456789abcdef"), nil, false},
		{"no report", nil, tmpl, false},
	} {
		v, got := templatePending(tt.r, tt.tmpl)
		if got != tt.want || got && v != "v1.7.0" {
			t.Errorf("%s: %q %v, want %v", tt.name, v, got, tt.want)
		}
	}
}
