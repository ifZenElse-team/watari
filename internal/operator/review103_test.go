package operator

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
)

// deletingEgress is an Egress of team-a being deleted for some seconds,
// with a peers cluster to release.
func deletingEgress(t *testing.T, op *Operator) *v1.Egress {
	t.Helper()
	eg := egressIn("team-a", "egress", "uid-a", "")
	eg.Metadata.Finalizers = []string{Finalizer}
	eg.Status = &v1.EgressStatus{Peers: &v1.PeersStatus{Cluster: "team-a-egress"}}
	ts := op.now().Add(-10 * time.Second).Format(time.RFC3339)
	eg.Metadata.DeletionTimestamp = &ts
	return eg
}

func controllerYAML(api *fakeAPI, name string) string {
	cm := api.get(nsPath("team-a", "", "configmaps", name))
	if cm == nil {
		return ""
	}
	s, _ := cm["data"].(map[string]any)["controller.yaml"].(string)
	return s
}

// Deleting an object whose spec the operator refuses (a check beyond the
// schema, a security context, a RoleBinding of another owner) still writes
// the controller configuration with decommission: the slots are released,
// not left with the agents until the deletion times out.
func TestFinalizeInvalidSpecDecommissions(t *testing.T) {
	cases := map[string]func(api *fakeAPI, eg *v1.Egress){
		"unsafe security context": func(_ *fakeAPI, eg *v1.Egress) {
			eg.Spec.Copies.SecurityContext = json.RawMessage(`{"privileged":true}`)
		},
		"spec check": func(_ *fakeAPI, eg *v1.Egress) {
			eg.Spec.Notifications.Language = "de"
		},
		"RoleBinding of another owner": func(api *fakeAPI, eg *v1.Egress) {
			n := names{ns: "team-a", egress: "egress"}
			api.mu.Lock()
			api.put(nsPath("team-a", "rbac.authorization.k8s.io", "rolebindings", n.controllerSA()), map[string]any{
				"metadata": map[string]any{"name": n.controllerSA(), "namespace": "team-a"},
				"roleRef":  map[string]any{"kind": "ClusterRole", "name": "admin"}})
			api.mu.Unlock()
		},
	}
	for name, spoil := range cases {
		t.Run(name, func(t *testing.T) {
			api, eng := newFakeAPI(t), newFakeEngine(t)
			op := newTestOperator(t, api, eng)
			eg := deletingEgress(t, op)
			spoil(api, eg)
			api.setEgress(t, eg)
			if after, err := op.reconcile(t.Context(), "team-a", "egress"); err != nil || after == 0 {
				t.Fatalf("reconcile: %v %v", after, err)
			}
			cm := controllerYAML(api, cmName("egress-controller-config"))
			if !strings.Contains(cm, "decommission: true") || !strings.Contains(cm, "cluster: team-a-egress") {
				t.Fatalf("no decommission config:\n%s", cm)
			}
			// Nothing else is created for an object that is going away.
			for _, p := range []string{nsPath("team-a", "apps", "statefulsets", "egress"), nsPath("team-a", "", "serviceaccounts", "egress-controller")} {
				if api.get(p) != nil {
					t.Errorf("created on deletion: %s", p)
				}
			}
		})
	}
}

// liveDeployment puts the controller Deployment of team-a/egress, owned by
// the object, mounting the ConfigMap cm.
func liveDeployment(api *fakeAPI, cm string) {
	api.mu.Lock()
	defer api.mu.Unlock()
	api.put(nsPath("team-a", "apps", "deployments", "egress-controller"), map[string]any{
		"metadata": map[string]any{"name": "egress-controller", "namespace": "team-a",
			"ownerReferences": []any{map[string]any{"apiVersion": v1.APIVersion, "kind": v1.Kind, "name": "egress", "uid": "uid-a", "controller": true}}},
		"spec": map[string]any{"selector": map[string]any{"matchLabels": map[string]any{"app": "x"}},
			"template": map[string]any{"spec": map[string]any{"volumes": []any{
				map[string]any{"name": "config", "configMap": map[string]any{"name": cm}}}}}},
	})
}

// The ConfigMap the live Deployment mounts gets the decommission
// configuration only when it is this object's: one of another owner (the
// volume edited by hand) is left alone, and so is a name that is not a
// controller configuration of this object.
func TestFinalizeForeignLiveConfig(t *testing.T) {
	t.Run("another owner", func(t *testing.T) {
		api, eng := newFakeAPI(t), newFakeEngine(t)
		op := newTestOperator(t, api, eng)
		live := "egress-controller-config-0123456789"
		liveDeployment(api, live)
		api.mu.Lock()
		api.put(nsPath("team-a", "", "configmaps", live), map[string]any{
			"metadata": map[string]any{"name": live, "namespace": "team-a"},
			"data":     map[string]any{"controller.yaml": "foreign: true\n"}})
		api.mu.Unlock()
		api.setEgress(t, deletingEgress(t, op))
		if _, err := op.reconcile(t.Context(), "team-a", "egress"); err != nil {
			t.Fatal(err)
		}
		cm := api.get(nsPath("team-a", "", "configmaps", live))
		if cm["data"].(map[string]any)["controller.yaml"] != "foreign: true\n" || cm["metadata"].(map[string]any)["ownerReferences"] != nil {
			t.Fatalf("a ConfigMap of another owner was written: %v", cm)
		}
		if slices.Contains(api.applyBy[nsPath("team-a", "", "configmaps", live)], "watari-operator") {
			t.Fatal("applied to a ConfigMap of another owner")
		}
	})
	t.Run("not a controller configuration", func(t *testing.T) {
		api, eng := newFakeAPI(t), newFakeEngine(t)
		op := newTestOperator(t, api, eng)
		liveDeployment(api, "kube-root-ca.crt")
		api.setEgress(t, deletingEgress(t, op))
		if _, err := op.reconcile(t.Context(), "team-a", "egress"); err != nil {
			t.Fatal(err)
		}
		if api.get(nsPath("team-a", "", "configmaps", "kube-root-ca.crt")) != nil {
			t.Fatal("wrote the ConfigMap named in an edited volume")
		}
		if cm := controllerYAML(api, cmName("egress-controller-config")); !strings.Contains(cm, "decommission: true") {
			t.Fatalf("no decommission config of this generation:\n%s", cm)
		}
	})
	t.Run("own previous generation", func(t *testing.T) {
		api, eng := newFakeAPI(t), newFakeEngine(t)
		op := newTestOperator(t, api, eng)
		live := "egress-controller-config-0123456789"
		liveDeployment(api, live)
		api.setEgress(t, deletingEgress(t, op))
		if _, err := op.reconcile(t.Context(), "team-a", "egress"); err != nil {
			t.Fatal(err)
		}
		if cm := controllerYAML(api, live); !strings.Contains(cm, "decommission: true") {
			t.Fatalf("the live configuration did not get decommission:\n%s", cm)
		}
	})
}

func TestLiveControllerConfig(t *testing.T) {
	n := names{ns: "team-a", egress: "egress"}
	tpl := func(cm string) json.RawMessage {
		return json.RawMessage(`{"spec":{"volumes":[{"name":"config","configMap":{"name":"` + cm + `"}}]}}`)
	}
	for cm, want := range map[string]string{
		"egress-controller-config":              "egress-controller-config",
		"egress-controller-config-0123456789":   "egress-controller-config-0123456789",
		"egress-controller-config-012345678":    "",
		"egress-controller-config-0123456789ab": "",
		"egress-controller-config-ABCDEF0123":   "",
		"other-controller-config":               "",
		"egress-config-0123456789":              "",
	} {
		if got := liveControllerConfig(n, tpl(cm)); got != want {
			t.Errorf("%s: %q, want %q", cm, got, want)
		}
	}
}

// appliedAgents takes nothing from a ConfigMap of another owner named in
// the live Deployment.
func TestAppliedAgentsForeignConfig(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	eg := egressIn("team-a", "egress", "uid-a", "")
	live := "egress-controller-config-0123456789"
	api.mu.Lock()
	api.put(nsPath("team-a", "", "configmaps", live), map[string]any{
		"metadata": map[string]any{"name": live, "namespace": "team-a"},
		"data":     map[string]any{"controller.yaml": "accounts:\n  servers:\n    - upstream: x\n      agent: https://x\n"}})
	api.mu.Unlock()
	in := &renderInput{eg: eg, n: names{ns: "team-a", egress: "egress"}, controllerLiveConfig: live}
	got, err := op.appliedAgents(t.Context(), in)
	if err != nil || len(got) != 0 {
		t.Fatalf("taken from another owner's ConfigMap: %v %v", got, err)
	}
	api.mu.Lock()
	api.objs[nsPath("team-a", "", "configmaps", live)]["metadata"].(map[string]any)["ownerReferences"] = []any{
		map[string]any{"apiVersion": v1.APIVersion, "kind": v1.Kind, "name": "egress", "uid": "uid-a", "controller": true}}
	api.mu.Unlock()
	if got, err := op.appliedAgents(t.Context(), in); err != nil || len(got) != 1 {
		t.Fatalf("own ConfigMap: %v %v", got, err)
	}
}

// The node-reader binding names only controller ServiceAccounts that belong
// to their Egress: one of the same name made by someone else (which
// ensureControllerRBAC refuses) gets no node read.
func TestSyncNodeReadersOwnedOnly(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	op.opt.NodesClusterRoleBinding = "nodes"
	crb := nsPath("", "rbac.authorization.k8s.io", "clusterrolebindings", "nodes")
	api.mu.Lock()
	api.put(crb, map[string]any{"metadata": map[string]any{"name": "nodes"},
		"roleRef": map[string]any{"kind": "ClusterRole", "name": "nodes"}})
	sa := func(ns, owner string) {
		md := map[string]any{"name": "egress-controller", "namespace": ns}
		if owner != "" {
			md["ownerReferences"] = []any{map[string]any{"apiVersion": v1.APIVersion, "kind": v1.Kind, "name": "egress", "uid": owner, "controller": true}}
		}
		api.put(nsPath(ns, "", "serviceaccounts", "egress-controller"), map[string]any{"metadata": md})
	}
	sa("team-a", "uid-a")       // its own
	sa("team-b", "")            // made by hand
	sa("team-c", "uid-earlier") // of a deleted object of the same name
	api.mu.Unlock()
	op.relisted("", []v1.Egress{*egressIn("team-a", "egress", "uid-a", ""), *egressIn("team-b", "egress", "uid-b", ""),
		*egressIn("team-c", "egress", "uid-c", ""), *egressIn("team-d", "egress", "uid-d", "")})
	if err := op.syncNodeReaders(t.Context()); err != nil {
		t.Fatal(err)
	}
	var got []string
	subjects, _ := api.get(crb)["subjects"].([]any)
	for _, s := range subjects {
		m := s.(map[string]any)
		got = append(got, m["namespace"].(string)+"/"+m["name"].(string))
	}
	if !slices.Equal(got, []string{"team-a/egress-controller"}) {
		t.Fatalf("subjects: %v", got)
	}
}

// Creating the controller ServiceAccount marks the node-reader binding for
// an update (it has just become eligible).
func TestControllerSACreationMarksNodeReaders(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	eg := egressIn("team-a", "egress", "uid-a", "")
	api.setEgress(t, eg)
	op.nodesDirty = false
	if reason, m := op.ensureControllerRBAC(t.Context(), eg, names{ns: "team-a", egress: "egress"}); reason != "" {
		t.Fatal(reason, m)
	}
	if !op.nodesDirty {
		t.Fatal("binding not marked for an update after the ServiceAccount was created")
	}
}

// A StatefulSet whose spec.replicas only the operator owns (the hand-over
// at creation failed) gets the hand-over before the next apply, which
// leaves the field out: otherwise the field would be removed and the
// StatefulSet reset to one replica.
func TestReplicasHandOverRepeated(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	eg := sampleEgress()
	api.setEgress(t, eg)
	eng.set(engineOK)
	stsPath := path("apps", "statefulsets", "egress")
	if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
		t.Fatal(err)
	}
	// As the API server records it when the hand-over at creation failed:
	// the operator is the only owner of spec.replicas.
	api.mu.Lock()
	sts := api.objs[stsPath]
	sts["metadata"].(map[string]any)["managedFields"] = []any{
		map[string]any{"manager": "watari-operator", "operation": "Apply",
			"fieldsV1": map[string]any{"f:spec": map[string]any{"f:replicas": map[string]any{}, "f:template": map[string]any{}}}}}
	sts["spec"].(map[string]any)["replicas"] = float64(3)
	api.applyBy[stsPath] = nil
	api.mu.Unlock()
	if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
		t.Fatal(err)
	}
	m := api.applyBy[stsPath]
	if len(m) < 2 || m[0] != replicasOwner {
		t.Fatalf("no hand-over before the apply: %v", m)
	}
	// Handed over: nothing more.
	api.mu.Lock()
	api.objs[stsPath]["metadata"].(map[string]any)["managedFields"] = []any{
		map[string]any{"manager": "watari-operator", "operation": "Apply", "fieldsV1": map[string]any{"f:spec": map[string]any{"f:template": map[string]any{}}}},
		map[string]any{"manager": replicasOwner, "operation": "Apply", "fieldsV1": map[string]any{"f:spec": map[string]any{"f:replicas": map[string]any{}}}}}
	api.applyBy[stsPath] = nil
	api.mu.Unlock()
	if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
		t.Fatal(err)
	}
	if m := api.applyBy[stsPath]; slices.Contains(m, replicasOwner) {
		t.Fatalf("handed over again: %v", m)
	}
}

func TestReplicasHandedOver(t *testing.T) {
	mf := func(entries ...[2]string) *existing {
		var ex existing
		var list []any
		for _, e := range entries {
			list = append(list, map[string]any{"manager": e[0], "fieldsV1": json.RawMessage(e[1])})
		}
		b, _ := json.Marshal(map[string]any{"metadata": map[string]any{"managedFields": list}})
		_ = json.Unmarshal(b, &ex)
		return &ex
	}
	const rep, tpl = `{"f:spec":{"f:replicas":{}}}`, `{"f:spec":{"f:template":{}}}`
	for name, c := range map[string]struct {
		ex   *existing
		want bool
	}{
		"no managedFields":       {mf(), true},
		"operator only":          {mf([2]string{"watari-operator", `{"f:spec":{"f:replicas":{},"f:template":{}}}`}), false},
		"handed over":            {mf([2]string{"watari-operator", tpl}, [2]string{replicasOwner, rep}), true},
		"shared":                 {mf([2]string{"watari-operator", rep}, [2]string{replicasOwner, rep}), true},
		"scaled by another tool": {mf([2]string{"watari-operator", tpl}, [2]string{"kube-controller-manager", rep}), true},
	} {
		if got := replicasHandedOver(c.ex, "watari-operator"); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}
