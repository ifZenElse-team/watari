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
// rollout in phase at the target (version, template hash): updated of its 3
// instances on the target, each with its pod.
func rolloutReport(phase, version, hash string, updated int) string {
	copies := ""
	for i := range 3 {
		if i > 0 {
			copies += ","
		}
		copies += fmt.Sprintf(`{"name":"node-%d","set":"daemonset","pod":"egress-%d","on_target":%v}`, i, i, i < updated)
	}
	return fmt.Sprintf(`{"verdict":"ok","reason":"3 of 3 instances ready","issues":[],
 "summary":{"instances_expected":3,"instances_visible":3,"instances_ready":3},
 "scaling":{"mode":"daemonset"},
 "rollout":{"mode":"controller","phase":%q,"updated":%d,"total":3,"target":{"version":%q,"template_hash":%q},"copies":[%s]}}`,
		phase, updated, version, hash, copies)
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
	if st.Rollout.Phase != controller.RolloutPending || st.Rollout.Target != "v1.7.0" || st.Version != "v1.6.0" || st.Rollout.Message == "" {
		t.Fatalf("the new template written, the controller at the previous target: %+v (version %s, want the running v1.6.0)", st.Rollout, st.Version)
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
		want := "v1.7.0" // the canary runs it
		if ph == controller.RolloutPending {
			want = "v1.6.0"
		}
		if st.Rollout.Phase != ph || st.Rollout.Target != "v1.7.0" || st.Version != want {
			t.Fatalf("controller %s: %+v (version %s, want %s)", ph, st.Rollout, st.Version, want)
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
	sameVersion := rep(controller.RolloutDone, "")
	sameVersion.Rollout.Target.Version = "v1.7.0"
	for _, tt := range []struct {
		name string
		r    *engineReport
		tmpl json.RawMessage
		want bool
	}{
		{"no template hash, this version (an older controller)", sameVersion, tmpl, false},
		{"done at another template", rep(controller.RolloutDone, "0123456789abcdef"), tmpl, true},
		{"idle at another template", rep(controller.RolloutIdle, "0123456789abcdef"), tmpl, true},
		{"done at this template", rep(controller.RolloutDone, hash), tmpl, false},
		{"canary of another template (the controller decides)", rep(controller.RolloutCanary, "0123456789abcdef"), tmpl, false},
		{"waiting for promotion", rep(controller.RolloutWaiting, "0123456789abcdef"), tmpl, false},
		{"no template hash, another version (an older controller)", rep(controller.RolloutDone, ""), tmpl, true},
		{"template not known", rep(controller.RolloutDone, "0123456789abcdef"), nil, false},
		{"no report", nil, tmpl, false},
	} {
		v, got := templatePending(tt.r, tt.tmpl)
		if got != tt.want || got && v != "v1.7.0" {
			t.Errorf("%s: %q %v, want %v", tt.name, v, got, tt.want)
		}
	}
}

// #85 in production (rc.4 → rc.5, DaemonSet mode, two controller replicas,
// Flux with image.digest): "done" with the previous target while the new
// ConfigMaps existed, then "canary", never "pending". The operator writes
// the new template and the new controller Deployment in one
// reconciliation; when its status of that reconciliation is not stored
// (the operator of the values-first step of Flux replaced before it wrote
// it, or a write conflict) the next reconciliations read the controllers
// that the same upgrade is replacing: not reachable, just started, or
// started and not evaluated yet (rollout phase unknown). Each of those kept
// the last known rollout, "done" at the previous target, until the new
// leader reported its canary. The kept rollout now says pending as well
// when the template is not the one it was at rest on.

// upgradeKept stores "done" at v1.6.0 (the old operator and controller),
// writes the v1.7.0 template with an operator that does not store its
// status, and returns a fresh v1.7.0 operator (an operator replica that has
// just taken the lease: no memory) and the hash of the new template.
func upgradeKept(t *testing.T, api *fakeAPI, eng *fakeEngine) (*Operator, string) {
	t.Helper()
	api.setEgress(t, sampleEgress())
	eng.set(engineOK)
	mustReconcile(t, operatorOf(t, api, eng, testImage))
	oldHash := controller.TemplateHash(stsTemplate(t, api))
	eng.set(rolloutReport(controller.RolloutDone, "v1.6.0", oldHash, 3))
	mustReconcile(t, operatorOf(t, api, eng, testImage))
	stored := api.egress(t, "egress", "egress").Status
	if stored.Rollout.Phase != controller.RolloutDone || stored.Rollout.Target != "v1.6.0" {
		t.Fatalf("before the upgrade: %+v", stored.Rollout)
	}
	// The new template and controller are applied; the status of that
	// reconciliation is lost: the stored one is put back.
	mustReconcile(t, operatorOf(t, api, eng, newImage))
	newHash := controller.TemplateHash(stsTemplate(t, api))
	if newHash == oldHash {
		t.Fatal("the template did not change")
	}
	eg := api.egress(t, "egress", "egress")
	eg.Status = stored
	api.setEgress(t, eg)
	return operatorOf(t, api, eng, newImage), newHash
}

func TestRolloutPendingWhileTheControllersAreReplaced(t *testing.T) {
	notEvaluated := `{"verdict":"ok","reason":"3 of 3 instances ready","issues":[],
 "summary":{"instances_expected":3,"instances_visible":3,"instances_ready":3},
 "scaling":{"mode":"daemonset"},"rollout":{"mode":"unknown","phase":"unknown","target":{"version":"","template_hash":""}}}`
	for _, tt := range []struct {
		name, report string
	}{
		{"not reachable", ""},
		{"just started (lists pending)", startLists},
		{"just started (no poll yet)", startNoPoll},
		{"started, rollout not evaluated yet", notEvaluated},
	} {
		t.Run(tt.name, func(t *testing.T) {
			api, eng := newFakeAPI(t), newFakeEngine(t)
			next, newHash := upgradeKept(t, api, eng)
			eng.set(tt.report)
			mustReconcile(t, next)
			st := api.egress(t, "egress", "egress").Status
			if st.Rollout.Phase != controller.RolloutPending || st.Rollout.Target != "v1.7.0" || st.Version != "v1.6.0" || st.Rollout.Message == "" {
				t.Fatalf("the controller replaced by the upgrade (%s): %+v (version %s), want pending v1.7.0 with v1.6.0 running", tt.name, st.Rollout, st.Version)
			}
			if atTarget(st) {
				t.Fatal("a pending rollout is not at target")
			}
			// Again (the controller still silent): the phase stays.
			mustReconcile(t, next)
			if st = api.egress(t, "egress", "egress").Status; st.Rollout.Phase != controller.RolloutPending {
				t.Fatalf("still replaced: %+v", st.Rollout)
			}
			// The new controller reports the rollout.
			eng.set(rolloutReport(controller.RolloutCanary, "v1.7.0", newHash, 1))
			mustReconcile(t, next)
			if st = api.egress(t, "egress", "egress").Status; st.Rollout.Phase != controller.RolloutCanary || st.Rollout.Target != "v1.7.0" {
				t.Fatalf("the canary: %+v", st.Rollout)
			}
		})
	}
}

// A controller restart without a new template keeps "done": nothing is
// pending.
func TestRolloutKeptWithoutANewTemplate(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	api.setEgress(t, sampleEgress())
	eng.set(engineOK)
	op := operatorOf(t, api, eng, testImage)
	mustReconcile(t, op)
	eng.set(rolloutReport(controller.RolloutDone, "v1.6.0", controller.TemplateHash(stsTemplate(t, api)), 3))
	mustReconcile(t, op)
	for _, fresh := range []bool{false, true} {
		o := op
		if fresh {
			o = operatorOf(t, api, eng, testImage) // a new operator replica: no memory
		}
		for _, rep := range []string{"", startLists} {
			eng.set(rep)
			mustReconcile(t, o)
			if st := api.egress(t, "egress", "egress").Status; st.Rollout.Phase != controller.RolloutDone || st.Rollout.Target != "v1.6.0" {
				t.Fatalf("a controller restart (fresh operator %v): %+v", fresh, st.Rollout)
			}
		}
	}
}

// A template change that keeps the version (a spec edit) while the
// controller restarts: the operator knows the template hash the controller
// was at rest on.
func TestRolloutPendingSameVersionByRestHash(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	api.setEgress(t, sampleEgress())
	eng.set(engineOK)
	op := operatorOf(t, api, eng, testImage)
	mustReconcile(t, op)
	oldHash := controller.TemplateHash(stsTemplate(t, api))
	eng.set(rolloutReport(controller.RolloutDone, "v1.6.0", oldHash, 3))
	mustReconcile(t, op)
	eng.set(startLists)
	eg := api.egress(t, "egress", "egress")
	eg.Spec.Copies.PodAnnotations = map[string]string{"example.com/edit": "1"}
	eg.Metadata.Generation++
	api.setEgress(t, eg)
	mustReconcile(t, op)
	if controller.TemplateHash(stsTemplate(t, api)) == oldHash {
		t.Fatal("the template did not change")
	}
	if st := api.egress(t, "egress", "egress").Status; st.Rollout.Phase != controller.RolloutPending || st.Rollout.Target != "v1.6.0" {
		t.Fatalf("a new template of the same version while the controller restarts: %+v", st.Rollout)
	}
}

// keptTemplatePending and restHash, by their inputs.
func TestKeptTemplatePending(t *testing.T) {
	tmpl := json.RawMessage(`{"metadata":{"annotations":{"` + controller.AnnVersion + `":"v1.7.0"}},"spec":{"containers":[{"name":"watari","image":"example.com/watari:v1.7.0"}]}}`)
	hash := controller.TemplateHash(tmpl)
	kept := func(phase, target string) v1.RolloutStatus { return v1.RolloutStatus{Phase: phase, Target: target} }
	for _, tt := range []struct {
		name string
		kept v1.RolloutStatus
		rest string
		tmpl json.RawMessage
		want bool
	}{
		{"done at the previous version, no memory", kept(controller.RolloutDone, "v1.6.0"), "", tmpl, true},
		{"idle at the previous version, no memory", kept(controller.RolloutIdle, "v1.6.0"), "", tmpl, true},
		{"done at this version, no memory", kept(controller.RolloutDone, "v1.7.0"), "", tmpl, false},
		{"done, at rest on another template", kept(controller.RolloutDone, "v1.7.0"), "0123456789abcdef", tmpl, true},
		{"done, at rest on this template", kept(controller.RolloutDone, "v1.6.0"), hash, tmpl, false},
		{"a rollout in progress", kept(controller.RolloutCanary, "v1.6.0"), "", tmpl, false},
		{"already pending", kept(controller.RolloutPending, "v1.7.0"), "", tmpl, false},
		{"no rollout known", kept("", ""), "", tmpl, false},
		{"template not known", kept(controller.RolloutDone, "v1.6.0"), "", nil, false},
	} {
		v, got := keptTemplatePending(tt.kept, tt.rest, tt.tmpl)
		if got != tt.want || got && v != "v1.7.0" {
			t.Errorf("%s: %q %v, want %v", tt.name, v, got, tt.want)
		}
	}
	report := func(body string) *engineReport {
		if body == "" {
			return nil
		}
		var r engineReport
		if err := json.Unmarshal([]byte(body), &r); err != nil {
			t.Fatal(err)
		}
		return &r
	}
	for _, tt := range []struct {
		name, body, want string
		ok               bool
	}{
		{"no report", "", "", false},
		{"just started", startLists, "", false},
		{"at rest", rolloutReport(controller.RolloutDone, "v1.6.0", "0123456789abcdef", 3), "0123456789abcdef", true},
		{"a rollout", rolloutReport(controller.RolloutCanary, "v1.7.0", "fedcba9876543210", 1), "", true},
		{"phase unknown", rolloutReport(controller.RolloutUnknown, "", "", 0), "", false},
	} {
		if h, ok := restHash(report(tt.body)); h != tt.want || ok != tt.ok {
			t.Errorf("restHash %s: %q %v, want %q %v", tt.name, h, ok, tt.want, tt.ok)
		}
	}
}
