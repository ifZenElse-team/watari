package operator

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/controller"
)

// Version skew during an upgrade: the operator of the next version must not
// hand its configuration to pods of the previous one (configs.go). The tests
// below run two operators, "old" (image v1.6.0) and "new" (v1.7.0), against
// one fake API server.

const newImage = "example.com/watari:v1.7.0"

func operatorOf(t *testing.T, api *fakeAPI, eng *fakeEngine, image string) *Operator {
	t.Helper()
	return operatorBuild(t, api, eng, image, "")
}

// operatorBuild is operatorOf for a build version (New sees it, as at start).
func operatorBuild(t *testing.T, api *fakeAPI, eng *fakeEngine, image, version string) *Operator {
	t.Helper()
	clk := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	op := New(api.client(t), Options{OperatorNamespace: "watari-system", Image: image, Version: version,
		ControllerRole: "watari-operator-controller", Identity: "op-0",
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		StatusURL: func(string, string) string { return eng.srv.URL + "/status" },
		Now:       func() time.Time { return clk }})
	op.synced[""] = true // reconciled by hand: the watch scope counts as listed
	op.pendingHold = 0   // the clock stands still: no pending would ever end
	return op
}

func genName(base, image string) string { return generationName(base, configGeneration(image, "")) }

func mustReconcile(t *testing.T, op *Operator) {
	t.Helper()
	if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
		t.Fatal(err)
	}
}

func cmData(t *testing.T, api *fakeAPI, name, key string) string {
	t.Helper()
	cm := api.get(path("", "configmaps", name))
	if cm == nil {
		t.Fatalf("ConfigMap %s is missing", name)
	}
	return cm["data"].(map[string]any)[key].(string)
}

// mounted is the ConfigMap the pod template of a workload mounts.
func mounted(t *testing.T, api *fakeAPI, group, res, name string) string {
	t.Helper()
	b, _ := json.Marshal(api.get(path(group, res, name))["spec"].(map[string]any)["template"])
	return configVolume(b)
}

func annotation(api *fakeAPI, group, res, name, key string) string {
	ann, _ := api.get(path(group, res, name))["metadata"].(map[string]any)["annotations"].(map[string]any)
	s, _ := ann[key].(string)
	return s
}

// settle makes the fake cluster look like after a finished rollout: the
// Deployment and the StatefulSet have every pod on their live template, and
// the controller reports every instance on that template (instances) and the
// pods it lists: the controller pods mount only the live controller
// configuration, the instances the live one (instances) or, besides, the
// previous ones (not replaced yet).
func settle(t *testing.T, api *fakeAPI, eng *fakeEngine, instances bool) {
	t.Helper()
	api.mu.Lock()
	for _, p := range []string{path("apps", "statefulsets", "egress"), path("apps", "deployments", "egress-controller")} {
		o := api.objs[p]
		o["status"] = map[string]any{"observedGeneration": o["metadata"].(map[string]any)["generation"], "replicas": 2, "updatedReplicas": 2, "readyReplicas": 2}
	}
	tmpl, _ := json.Marshal(api.objs[path("apps", "statefulsets", "egress")]["spec"].(map[string]any)["template"])
	api.mu.Unlock()
	ctl := []string{mounted(t, api, "apps", "deployments", "egress-controller")}
	inst := []string{mounted(t, api, "apps", "statefulsets", "egress")}
	if !instances {
		if prev := annotation(api, "apps", "statefulsets", "egress", AnnPreviousConfigs); prev != "" {
			inst = append(inst, strings.Split(prev, ",")...)
		}
		eng.set(`{"verdict":"ok","summary":{"instances_expected":2,"instances_visible":2,"instances_ready":2},` + mountsJSON(inst, ctl) + `}`)
		return
	}
	eng.set(fmt.Sprintf(`{"verdict":"ok","summary":{"instances_expected":2,"instances_visible":2,"instances_ready":2},%s,
		"rollout":{"phase":"idle","updated":2,"total":2,"target":{"version":"v1.7.0","template_hash":%q}}}`, mountsJSON(inst, ctl), controller.TemplateHash(tmpl)))
}

// mountsJSON is the scaling block of a controller report that lists the
// ConfigMaps the instance and controller pods mount (nil: that list is not
// known).
func mountsJSON(inst, ctl []string) string {
	m := controller.ScalingConfigMounts{InstancesKnown: inst != nil, Instances: inst, ControllersKnown: ctl != nil, Controllers: ctl}
	b, _ := json.Marshal(map[string]any{"config_mounts": m})
	return `"scaling":` + string(b)
}

func reconciledMessage(t *testing.T, api *fakeAPI) string {
	t.Helper()
	c := condition(api.egress(t, "egress", "egress").Status, v1.CondReconciled)
	if c == nil || c.Status != "True" {
		t.Fatalf("Reconciled: %+v", c)
	}
	return c.Message
}

// The generation is a function of the operator's image and build version,
// and the ConfigMap names carry it.
func TestConfigGeneration(t *testing.T) {
	a, b := configGeneration(testImage, ""), configGeneration(newImage, "")
	if a == b || len(a) != 10 || a != configGeneration(testImage, "") {
		t.Fatalf("generations %q %q", a, b)
	}
	// A rebuilt image under the same tag is another generation.
	if configGeneration(testImage, "1.6.0") == configGeneration(testImage, "1.6.1") {
		t.Fatal("the build version is not part of the generation")
	}
	in := sampleInput(sampleEgress())
	in.configGen = a
	if in.copiesCM() != "egress-config-"+a || in.controllerCM() != "egress-controller-config-"+a {
		t.Fatalf("names %q %q", in.copiesCM(), in.controllerCM())
	}
	objs, err := render(in)
	if err != nil {
		t.Fatal(err)
	}
	// The configurations come before the workloads that mount them.
	var order []string
	for _, d := range objs {
		if d.kind() == "ConfigMap" || d.kind() == "StatefulSet" || d.kind() == "Deployment" {
			order = append(order, d.kind()+"/"+d.name)
		}
	}
	want := []string{"ConfigMap/egress-config-" + a, "ConfigMap/egress-controller-config-" + a, "StatefulSet/egress", "Deployment/egress-controller"}
	if !slices.Equal(order, want) {
		t.Fatalf("order %v", order)
	}
	for _, d := range objs {
		if d.kind() != "StatefulSet" && d.kind() != "Deployment" {
			continue
		}
		b, _ := json.Marshal(d.body["spec"].(obj)["template"])
		if got := configVolume(b); !strings.HasSuffix(got, "-"+a) {
			t.Errorf("%s mounts %q", d.kind(), got)
		}
		// The controller watches the ConfigMap it mounts through the API:
		// WATARI_CONFIGMAP names exactly that one (namespace/name).
		if d.kind() == "Deployment" {
			want := `{"name":"WATARI_CONFIGMAP","value":"` + in.n.ns + `/` + configVolume(b) + `"}`
			if !strings.Contains(string(b), want) {
				t.Errorf("controller env lacks %s: %s", want, b)
			}
		}
	}
}

// An upgrade of the operator (and with it of the images) while the instances
// wait for the promotion and the controller Deployment is still rolling:
//   - the ConfigMaps of the old pods are not touched: byte for byte what the
//     old operator wrote, so an old container that restarts in place reads a
//     file of its own version;
//   - the new templates mount new ConfigMaps;
//   - a change of spec made during the wait reaches only the new ones, and
//     the object says so;
//   - the old ConfigMaps are deleted only when no pod can read them.
func TestUpgradeKeepsConfigOfOldPods(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	api.setEgress(t, sampleEgress())
	eng.set(engineOK)
	mustReconcile(t, operatorOf(t, api, eng, testImage))
	oldCM, oldCtlCM := genName("egress-config", testImage), genName("egress-controller-config", testImage)
	newCM, newCtlCM := genName("egress-config", newImage), genName("egress-controller-config", newImage)
	oldCfg, oldCtl := cmData(t, api, oldCM, "config.yaml"), cmData(t, api, oldCtlCM, "controller.yaml")
	if got := mounted(t, api, "apps", "statefulsets", "egress"); got != oldCM {
		t.Fatalf("StatefulSet mounts %q", got)
	}
	if msg := reconciledMessage(t, api); strings.Contains(msg, "keep the configuration") {
		t.Fatalf("nothing is pending on a fresh installation: %q", msg)
	}

	// The upgrade. The pods are not replaced yet (the fake has no status).
	next := operatorOf(t, api, eng, newImage)
	mustReconcile(t, next)
	if got := mounted(t, api, "apps", "statefulsets", "egress"); got != newCM {
		t.Fatalf("StatefulSet mounts %q, want %q", got, newCM)
	}
	if got := mounted(t, api, "apps", "deployments", "egress-controller"); got != newCtlCM {
		t.Fatalf("Deployment mounts %q, want %q", got, newCtlCM)
	}
	if got := annotation(api, "apps", "statefulsets", "egress", AnnPreviousConfigs); got != oldCM {
		t.Fatalf("StatefulSet %s: %q", AnnPreviousConfigs, got)
	}
	if got := annotation(api, "apps", "deployments", "egress-controller", AnnPreviousConfigs); got != oldCtlCM {
		t.Fatalf("Deployment %s: %q", AnnPreviousConfigs, got)
	}
	if msg := reconciledMessage(t, api); !strings.Contains(msg, "instances that are not on the target version yet keep the configuration") {
		t.Fatalf("the object does not say that old instances keep their configuration: %q", msg)
	}

	// A spec change while the canary awaits promotion: a new key appears in
	// both configurations (listen.metrics, metrics_listen).
	eg := api.egress(t, "egress", "egress")
	eg.Spec.Metrics.Enabled = true
	eg.Metadata.Generation = 2
	api.setEgress(t, eg)
	mustReconcile(t, next)
	if !strings.Contains(cmData(t, api, newCM, "config.yaml"), "metrics:") || !strings.Contains(cmData(t, api, newCtlCM, "controller.yaml"), "metrics_listen") {
		t.Fatal("the change did not reach the configuration of the new pods")
	}
	if cmData(t, api, oldCM, "config.yaml") != oldCfg || cmData(t, api, oldCtlCM, "controller.yaml") != oldCtl {
		t.Fatal("the configuration of the old pods was rewritten by the new operator")
	}
	// What an old container reads when it restarts in place is still a file
	// its own (strict) parser accepts.
	if _, err := config.Parse([]byte(cmData(t, api, oldCM, "config.yaml"))); err != nil {
		t.Fatal(err)
	}
	if _, err := controller.ParseConfig([]byte(cmData(t, api, oldCtlCM, "controller.yaml"))); err != nil {
		t.Fatal(err)
	}
	if msg := reconciledMessage(t, api); !strings.Contains(msg, "generation 2") || !strings.Contains(msg, "spec changes reach them when the rollout replaces them") {
		t.Fatalf("message: %q", msg)
	}

	// The controller Deployment has rolled, the instances have not: only the
	// controller's previous configuration goes.
	settle(t, api, eng, false)
	mustReconcile(t, next)
	if api.get(path("", "configmaps", oldCtlCM)) != nil {
		t.Fatal("the previous controller configuration is kept although no replica reads it")
	}
	if api.get(path("", "configmaps", oldCM)) == nil {
		t.Fatal("the configuration of the old instances was deleted while they await promotion")
	}
	if msg := reconciledMessage(t, api); !strings.Contains(msg, "instances that are not on the target version yet") {
		t.Fatalf("message: %q", msg)
	}

	// The rollout is finished: every instance is on the live template.
	settle(t, api, eng, true)
	mustReconcile(t, next)
	if api.get(path("", "configmaps", oldCM)) != nil {
		t.Fatal("the previous instance configuration is kept after the rollout")
	}
	if api.get(path("", "configmaps", newCM)) == nil || api.get(path("", "configmaps", newCtlCM)) == nil {
		t.Fatal("a current configuration was deleted")
	}
	mustReconcile(t, next)
	if msg := reconciledMessage(t, api); strings.Contains(msg, "keep the configuration") {
		t.Fatalf("nothing is pending after the rollout: %q", msg)
	}
}

// The previous instance configuration is deleted only on positive evidence:
// a fresh answer of the controller that every instance is on the live
// template. Each of these leaves it in place.
func TestPreviousConfigKeptUntilEveryInstanceIsReplaced(t *testing.T) {
	for name, c := range map[string]struct {
		report func(hash string) string
		status func(generation any) map[string]any
	}{
		"controller does not answer": {report: func(string) string { return "" }},
		"canary awaits promotion": {report: func(h string) string {
			return fmt.Sprintf(`{"rollout":{"phase":"waiting_promotion","updated":1,"total":2,"target":{"template_hash":%q}}}`, h)
		}},
		"report about another template": {report: func(string) string {
			return `{"rollout":{"phase":"idle","updated":2,"total":2,"target":{"template_hash":"0123456789abcdef"}}}`
		}},
		"report without the hash": {report: func(string) string {
			return `{"rollout":{"phase":"idle","updated":2,"total":2,"target":{"version":"v1.7.0"}}}`
		}},
		"planned change in progress": {report: func(h string) string {
			return fmt.Sprintf(`{"changing":true,"rollout":{"phase":"idle","updated":2,"total":2,"target":{"template_hash":%q}}}`, h)
		}},
		"statefulset has pods of an old revision": {
			report: func(h string) string {
				return fmt.Sprintf(`{"rollout":{"phase":"idle","updated":2,"total":2,"target":{"template_hash":%q}}}`, h)
			},
			status: func(g any) map[string]any {
				return map[string]any{"observedGeneration": g, "replicas": 2, "updatedReplicas": 1}
			},
		},
		"statefulset not observed yet": {
			report: func(h string) string {
				return fmt.Sprintf(`{"rollout":{"phase":"idle","updated":2,"total":2,"target":{"template_hash":%q}}}`, h)
			},
			status: func(g any) map[string]any {
				return map[string]any{"observedGeneration": g.(float64) - 1, "replicas": 2, "updatedReplicas": 2}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			api, eng := newFakeAPI(t), newFakeEngine(t)
			api.setEgress(t, sampleEgress())
			eng.set(engineOK)
			mustReconcile(t, operatorOf(t, api, eng, testImage))
			next := operatorOf(t, api, eng, newImage)
			mustReconcile(t, next)
			settle(t, api, eng, true)
			api.mu.Lock()
			sts := api.objs[path("apps", "statefulsets", "egress")]
			if c.status != nil {
				sts["status"] = c.status(sts["metadata"].(map[string]any)["generation"])
			}
			tmpl, _ := json.Marshal(sts["spec"].(map[string]any)["template"])
			api.mu.Unlock()
			eng.set(c.report(controller.TemplateHash(tmpl)))
			mustReconcile(t, next)
			mustReconcile(t, next)
			if api.get(path("", "configmaps", genName("egress-config", testImage))) == nil {
				t.Fatal("the previous instance configuration was deleted")
			}
			if got := annotation(api, "apps", "statefulsets", "egress", AnnPreviousConfigs); got != genName("egress-config", testImage) {
				t.Fatalf("annotation: %q", got)
			}
		})
	}
}

// A ConfigMap listed in the annotation that does not belong to the Egress is
// kept in the list while the pods of the previous generation run and is
// never deleted; the previous generation's own ConfigMaps are deleted after
// the rollout.
func TestForeignConfigMapNeverRetired(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	eg := sampleEgress()
	api.setEgress(t, eg)
	eng.set(engineOK)
	const oldImage = "example.com/watari:v1.8.0"
	in := sampleInput(eg)
	in.copiesImage, in.controllerImage = oldImage, oldImage
	in.configGen = configGeneration(oldImage, "")
	objs, err := render(in)
	if err != nil {
		t.Fatal(err)
	}
	api.mu.Lock()
	for _, d := range objs {
		api.put(path(d.group, d.resource, d.name), clone(d.body))
	}
	api.put(path("", "configmaps", "foreign"), map[string]any{"metadata": map[string]any{"name": "foreign"}, "data": map[string]any{"k": "v"}})
	sts := api.objs[path("apps", "statefulsets", "egress")]
	sts["metadata"].(map[string]any)["annotations"] = map[string]any{AnnPreviousConfigs: "foreign"}
	api.mu.Unlock()
	oldCM, oldCtlCM := genName("egress-config", oldImage), genName("egress-controller-config", oldImage)
	before := cmData(t, api, oldCM, "config.yaml")

	op := operatorOf(t, api, eng, newImage)
	mustReconcile(t, op)
	if cmData(t, api, oldCM, "config.yaml") != before {
		t.Fatal("the configuration of the previous operator's pods was rewritten")
	}
	if got := annotation(api, "apps", "statefulsets", "egress", AnnPreviousConfigs); got != oldCM+",foreign" {
		t.Fatalf("annotation: %q", got)
	}
	settle(t, api, eng, true)
	mustReconcile(t, op)
	if api.get(path("", "configmaps", oldCM)) != nil || api.get(path("", "configmaps", oldCtlCM)) != nil {
		t.Fatal("the previous ConfigMaps are kept after the rollout")
	}
	if api.get(path("", "configmaps", "foreign")) == nil {
		t.Fatal("a ConfigMap that does not belong to the Egress was deleted")
	}
}

// A rollback (helm rollback: the previous operator runs again). The pods of
// the newer version keep their ConfigMap; the older operator writes its own
// again, also when it had been deleted, and removes the newer one after its
// rollout.
func TestRollbackToPreviousOperator(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	api.setEgress(t, sampleEgress())
	eng.set(engineOK)
	prev, next := operatorOf(t, api, eng, testImage), operatorOf(t, api, eng, newImage)
	oldCM, newCM := genName("egress-config", testImage), genName("egress-config", newImage)
	mustReconcile(t, prev)
	mustReconcile(t, next)
	settle(t, api, eng, true)
	mustReconcile(t, next)
	if api.get(path("", "configmaps", oldCM)) != nil {
		t.Fatal("precondition: the upgrade is complete")
	}
	newCfg := cmData(t, api, newCM, "config.yaml")

	eng.set(engineOK)
	mustReconcile(t, prev)
	if got := mounted(t, api, "apps", "statefulsets", "egress"); got != oldCM {
		t.Fatalf("StatefulSet mounts %q after the rollback", got)
	}
	if api.get(path("", "configmaps", oldCM)) == nil {
		t.Fatal("the rolled-back operator did not write its configuration")
	}
	if cmData(t, api, newCM, "config.yaml") != newCfg {
		t.Fatal("the configuration of the newer pods was rewritten by the older operator")
	}
	if got := annotation(api, "apps", "statefulsets", "egress", AnnPreviousConfigs); !slices.Contains(strings.Split(got, ","), newCM) {
		t.Fatalf("annotation: %q", got)
	}
	settle(t, api, eng, true)
	mustReconcile(t, prev)
	if api.get(path("", "configmaps", newCM)) != nil {
		t.Fatal("the newer configuration is kept after the rollback finished")
	}
}

// Within one generation nothing changes: the same ConfigMap is updated in
// place (the pods reload it without a restart) and the template is stable.
func TestSpecChangeWithinGenerationIsInPlace(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	api.setEgress(t, sampleEgress())
	eng.set(engineOK)
	op := operatorOf(t, api, eng, testImage)
	mustReconcile(t, op)
	name := genName("egress-config", testImage)
	before := mounted(t, api, "apps", "statefulsets", "egress")
	eg := api.egress(t, "egress", "egress")
	eg.Spec.Health.Targets = []string{"https://probe.example.com/"}
	api.setEgress(t, eg)
	mustReconcile(t, op)
	if !strings.Contains(cmData(t, api, name, "config.yaml"), "probe.example.com") {
		t.Fatal("the change is not in the ConfigMap the pods read")
	}
	if got := mounted(t, api, "apps", "statefulsets", "egress"); got != before || got != name {
		t.Fatalf("the template moved to %q", got)
	}
	if got := annotation(api, "apps", "statefulsets", "egress", AnnPreviousConfigs); got != "" {
		t.Fatalf("annotation: %q", got)
	}
}

// The operator has no permission to delete ConfigMaps (a chart older than
// the operator): the previous configuration stays listed and is retried,
// nothing else is affected.
func TestRetireForbiddenIsRetried(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	api.setEgress(t, sampleEgress())
	eng.set(engineOK)
	mustReconcile(t, operatorOf(t, api, eng, testImage))
	next := operatorOf(t, api, eng, newImage)
	mustReconcile(t, next)
	oldCM := genName("egress-config", testImage)
	api.mu.Lock()
	api.forbid[http.MethodDelete+" "+path("", "configmaps", oldCM)] = true
	api.mu.Unlock()
	settle(t, api, eng, true)
	mustReconcile(t, next)
	if api.get(path("", "configmaps", oldCM)) == nil {
		t.Fatal("deleted despite the refusal")
	}
	if c := condition(api.egress(t, "egress", "egress").Status, v1.CondReconciled); c == nil || c.Status != "True" {
		t.Fatalf("Reconciled: %+v", c)
	}
	if got := annotation(api, "apps", "statefulsets", "egress", AnnPreviousConfigs); got != oldCM {
		t.Fatalf("annotation: %q", got)
	}
	api.mu.Lock()
	delete(api.forbid, http.MethodDelete+" "+path("", "configmaps", oldCM))
	api.mu.Unlock()
	mustReconcile(t, next)
	if api.get(path("", "configmaps", oldCM)) != nil {
		t.Fatal("not deleted on the retry")
	}
}

// Deletion right after an operator upgrade: the Deployment still mounts the
// ConfigMap of the previous generation (finalize does not apply the
// Deployment), so decommission is written there, where the running
// controller reads it.
func TestFinalizeWritesToMountedConfig(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	api.setEgress(t, sampleEgress())
	eng.set(engineOK)
	mustReconcile(t, operatorOf(t, api, eng, testImage))
	eg := api.egress(t, "egress", "egress")
	ts := "2026-12-10T11:59:00Z"
	eg.Metadata.DeletionTimestamp = &ts
	api.setEgress(t, eg)
	eng.set(`{"verdict":"ok","accounts":{"enabled":true,"decommission":false}}`)
	mustReconcile(t, operatorOf(t, api, eng, newImage))
	if !strings.Contains(cmData(t, api, genName("egress-controller-config", testImage), "controller.yaml"), "decommission: true") {
		t.Fatal("no decommission in the configuration the controller reads")
	}
	if api.get(path("", "configmaps", genName("egress-controller-config", newImage))) != nil {
		t.Fatal("decommission written to a ConfigMap nobody mounts")
	}
}

// #63: the previous configuration of the instances was deleted while old
// instance pods still mounted it (FailedMount events, 1.9.0 → 1.9.1,
// daemonset). The controller restarted by the upgrade had not read the pods
// yet, so its rollout report counted every instance as being on the live
// template (no pod: "it will be created from the current one"), and in
// daemonset mode the StatefulSet has no pods to say otherwise. A previous
// ConfigMap is now deleted only when the controller's pod lists, read and
// fresh, show no pod mounting it: instance pods (StatefulSet and DaemonSet)
// and controller pods, a terminating one included.
func TestPreviousConfigDeletedOnlyAfterLastPod(t *testing.T) {
	for _, mode := range []string{"fixed", "daemonset"} {
		t.Run(mode, func(t *testing.T) {
			api, eng := newFakeAPI(t), newFakeEngine(t)
			eg := sampleEgress()
			if mode == "daemonset" {
				eg.Spec.Copies.Mode, eg.Spec.Copies.Count = "daemonset", 0
			}
			api.setEgress(t, eg)
			eng.set(engineOK)
			mustReconcile(t, operatorOf(t, api, eng, testImage))
			next := operatorOf(t, api, eng, newImage)
			mustReconcile(t, next)
			oldCM, oldCtlCM := genName("egress-config", testImage), genName("egress-controller-config", testImage)
			newCM, newCtlCM := genName("egress-config", newImage), genName("egress-controller-config", newImage)

			// Both workloads on their live templates by their status (in
			// daemonset mode the StatefulSet has no pods at all).
			settle(t, api, eng, true)
			if mode == "daemonset" {
				api.mu.Lock()
				sts := api.objs[path("apps", "statefulsets", "egress")]
				sts["status"] = map[string]any{"observedGeneration": sts["metadata"].(map[string]any)["generation"], "replicas": 0, "updatedReplicas": 0}
				api.mu.Unlock()
			}
			hash := func() string {
				b, _ := json.Marshal(api.get(path("apps", "statefulsets", "egress"))["spec"].(map[string]any)["template"])
				return controller.TemplateHash(b)
			}
			report := func(mounts string) {
				r := fmt.Sprintf(`{"verdict":"ok","summary":{"instances_expected":3,"instances_visible":3,"instances_ready":3},
					"rollout":{"phase":"idle","updated":3,"total":3,"target":{"version":"v1.7.0","template_hash":%q}}`, hash())
				if mounts != "" {
					r += "," + mounts
				}
				eng.set(r + "}")
			}
			kept := func(step string, names ...string) {
				t.Helper()
				for _, n := range names {
					if api.get(path("", "configmaps", n)) == nil {
						t.Fatalf("%s: %s was deleted", step, n)
					}
				}
			}
			gone := func(step string, names ...string) {
				t.Helper()
				for _, n := range names {
					if api.get(path("", "configmaps", n)) != nil {
						t.Fatalf("%s: %s is still there", step, n)
					}
				}
			}

			// 1. The controller has just been replaced: its report says every
			// instance is on the live template (it has not read the pods),
			// and it reports the pod lists as not known, or not at all (a
			// controller older than 1.9.2).
			for _, mounts := range []string{"", mountsJSON(nil, nil)} {
				report(mounts)
				mustReconcile(t, next)
				mustReconcile(t, next)
				kept("pods not read yet", oldCM, oldCtlCM)
				if got := annotation(api, "apps", "statefulsets", "egress", AnnPreviousConfigs); got != oldCM {
					t.Fatalf("pods not read yet: StatefulSet annotation %q", got)
				}
			}

			// 2. The lists are read: an old instance pod and an old controller
			// pod are still there (terminating, or waiting for their turn).
			report(mountsJSON([]string{newCM, oldCM}, []string{newCtlCM, oldCtlCM}))
			mustReconcile(t, next)
			kept("old pods listed", oldCM, oldCtlCM)
			if msg := reconciledMessage(t, api); !strings.Contains(msg, "instances that are not on the target version yet keep the configuration") {
				t.Fatalf("old pods listed: message %q", msg)
			}

			// 3. The old controller pod is gone: only its configuration goes.
			report(mountsJSON([]string{newCM, oldCM}, []string{newCtlCM}))
			mustReconcile(t, next)
			gone("old controller pod gone", oldCtlCM)
			kept("old controller pod gone", oldCM, newCM, newCtlCM)

			// 4. The last old instance pod is gone.
			report(mountsJSON([]string{newCM}, []string{newCtlCM}))
			mustReconcile(t, next)
			gone("last old pod gone", oldCM)
			kept("last old pod gone", newCM, newCtlCM)
			mustReconcile(t, next)
			if msg := reconciledMessage(t, api); strings.Contains(msg, "keep the configuration") {
				t.Fatalf("nothing is pending: %q", msg)
			}
		})
	}
}

// A previous controller configuration stays while the Deployment says it
// is done but a terminating controller pod still mounts it (the Deployment
// status does not count terminating pods).
func TestPreviousControllerConfigKeptForTerminatingPod(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	api.setEgress(t, sampleEgress())
	eng.set(engineOK)
	mustReconcile(t, operatorOf(t, api, eng, testImage))
	next := operatorOf(t, api, eng, newImage)
	mustReconcile(t, next)
	oldCM, oldCtlCM := genName("egress-config", testImage), genName("egress-controller-config", testImage)
	newCtlCM := genName("egress-controller-config", newImage)
	settle(t, api, eng, false) // the Deployment is done, the instances are not
	eng.set(`{"verdict":"ok",` + mountsJSON([]string{oldCM}, []string{newCtlCM, oldCtlCM}) + `}`)
	mustReconcile(t, next)
	if api.get(path("", "configmaps", oldCtlCM)) == nil {
		t.Fatal("deleted while a terminating controller pod mounts it")
	}
	if msg := reconciledMessage(t, api); !strings.Contains(msg, "keep the configuration") {
		t.Fatalf("message %q", msg)
	}
	eng.set(`{"verdict":"ok",` + mountsJSON([]string{oldCM}, []string{newCtlCM}) + `}`)
	mustReconcile(t, next)
	if api.get(path("", "configmaps", oldCtlCM)) != nil {
		t.Fatal("kept after the last controller pod that mounts it is gone")
	}
	if api.get(path("", "configmaps", oldCM)) == nil {
		t.Fatal("the instance configuration was deleted while the instances mount it")
	}
}

// The controller is told the selector of its own pods (the Deployment's),
// so that it can list them; its own parser accepts the key.
func TestControllerConfigNamesControllerSelector(t *testing.T) {
	in := sampleInput(sampleEgress())
	text, err := controllerConfig(in)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := controller.ParseConfig([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Scaling == nil || len(in.controllerSelector) == 0 || !maps.Equal(cfg.Scaling.ControllerSelector, in.controllerSelector) {
		t.Fatalf("controller_selector %v, Deployment selector %v", cfg.Scaling, in.controllerSelector)
	}
}

// #64: the instances' pod template names the build of their image when it
// is the operator's own (the controller shows it as the target when the
// image tag names another version); not for an image of spec.image, whose
// build the operator does not know.
func TestInstancesTemplateNamesBuild(t *testing.T) {
	const image = "example.com/watari:v1.9.0@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for _, c := range []struct {
		name string
		img  v1.ImageSpec
		want string
	}{
		{"own image", v1.ImageSpec{}, "v1.9.1"},
		{"spec.image", v1.ImageSpec{Tag: "v1.8.0"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			api, eng := newFakeAPI(t), newFakeEngine(t)
			eg := sampleEgress()
			eg.Spec.Image = c.img
			api.setEgress(t, eg)
			eng.set(engineOK)
			op := operatorOf(t, api, eng, image)
			op.opt.Version = "v1.9.1"
			mustReconcile(t, op)
			tmpl := api.get(path("apps", "statefulsets", "egress"))["spec"].(map[string]any)["template"].(map[string]any)
			ann, _ := tmpl["metadata"].(map[string]any)["annotations"].(map[string]any)
			if got, _ := ann[controller.AnnVersion].(string); got != c.want {
				t.Fatalf("%s: %q, want %q", controller.AnnVersion, got, c.want)
			}
		})
	}
}

// #67: the image tag of a reference with a digest is the build version.
func TestCanonicalImage(t *testing.T) {
	const dg = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for _, c := range []struct{ image, version, want string }{
		// Flux applied the new digest with the previous chart's tag.
		{"example.com/watari:v1.9.2@" + dg, "v1.9.3", "example.com/watari:v1.9.3@" + dg},
		{"example.com/watari:v1.9.3@" + dg, "v1.9.3", "example.com/watari:v1.9.3@" + dg},
		{"example.com/watari@" + dg, "v1.9.3", "example.com/watari:v1.9.3@" + dg},
		{"registry.example.com:5000/team/watari:latest@" + dg, "v1.9.3", "registry.example.com:5000/team/watari:v1.9.3@" + dg},
		{"example.com/watari:v1.9.2@" + dg, "e2e-0123abc", "example.com/watari:e2e-0123abc@" + dg},
		// Without a digest the tag is what runs.
		{"example.com/watari:v1.9.2", "v1.9.3", "example.com/watari:v1.9.2"},
		{"registry.example.com:5000/watari", "v1.9.3", "registry.example.com:5000/watari"},
		// A build without a version, or with one that is no tag.
		{"example.com/watari:v1.9.2@" + dg, "dev", "example.com/watari:v1.9.2@" + dg},
		{"example.com/watari:v1.9.2@" + dg, "", "example.com/watari:v1.9.2@" + dg},
		{"example.com/watari:v1.9.2@" + dg, "v1.9.3+build", "example.com/watari:v1.9.2@" + dg},
	} {
		if got := canonicalImage(c.image, c.version); got != c.want {
			t.Errorf("canonicalImage(%q, %q) = %q, want %q", c.image, c.version, got, c.want)
		}
	}
}

// #67: a GitOps update applies the new image digest with the previous
// chart's tag first and the new chart seconds later, so the same build
// starts twice under two image references. Both render the same: the
// second start changes no ConfigMap name and no pod template (no second
// rollout of the controller Deployment or of the instances), and leaves no
// intermediate generation behind.
func TestSameBuildUnderAnotherTagRendersTheSame(t *testing.T) {
	const dg = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for _, c := range []struct {
		name string
		img  v1.ImageSpec
	}{
		{"own image", v1.ImageSpec{}},
		{"spec.image.tag pinned to the new version", v1.ImageSpec{Tag: "v1.9.3"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			api, eng := newFakeAPI(t), newFakeEngine(t)
			eg := sampleEgress()
			eg.Spec.Image = c.img
			api.setEgress(t, eg)
			eng.set(engineOK)
			mustReconcile(t, operatorBuild(t, api, eng, "example.com/watari:v1.9.2@sha256:"+strings.Repeat("e", 64), "v1.9.2"))
			template := func(group, res, name string) string {
				b, _ := json.Marshal(api.get(path(group, res, name))["spec"].(map[string]any)["template"])
				return string(b)
			}
			// The values first: the new build under the previous tag.
			mustReconcile(t, operatorBuild(t, api, eng, "example.com/watari:v1.9.2@"+dg, "v1.9.3"))
			sts, dep := template("apps", "statefulsets", "egress"), template("apps", "deployments", "egress-controller")
			cms := api.names(path("", "configmaps", ""))
			if !strings.Contains(sts, `"example.com/watari:v1.9.3@`+dg+`"`) {
				t.Fatalf("instances' image: %s", sts)
			}
			// Then the new chart: the same build under its own tag.
			mustReconcile(t, operatorBuild(t, api, eng, "example.com/watari:v1.9.3@"+dg, "v1.9.3"))
			if got := template("apps", "statefulsets", "egress"); got != sts {
				t.Errorf("the instances' template changed again:\n%s\n%s", sts, got)
			}
			if got := template("apps", "deployments", "egress-controller"); got != dep {
				t.Errorf("the controller's template changed again:\n%s\n%s", dep, got)
			}
			if got := api.names(path("", "configmaps", "")); !slices.Equal(got, cms) {
				t.Errorf("ConfigMaps %v, then %v", cms, got)
			}
		})
	}
}
