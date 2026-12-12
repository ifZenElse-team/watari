package operator

import (
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/kube"
)

const engineOK = `{"verdict":"ok","reason":"all good","changing":false,"issues":[],
 "summary":{"instances_expected":3,"instances_visible":3,"instances_ready":3},
 "upstreams":[{"name":"vpn-1","state":"healthy","healthy_instances":3,"total_instances":3,"exit":{"ip":"203.0.113.5","country":"NL"},"agent":{"reachable":true}}],
 "accounts":{"enabled":true,"servers":1,"servers_reachable":1,"client_key_fingerprint":"sha256:abc"},
 "scaling":{"mode":"fixed"},
 "rollout":{"phase":"waiting_promotion","phase_text":"awaiting promotion","canary":"egress-2","updated":1,"total":3,
   "promote_hint":"kubectl annotate …","target":{"version":"v1.6.0"}},
 "versions":[{"version":"v1.5.0"},{"version":"v1.6.0"}]}`

func path(group, res, name string) string { return kube.Path(group, "v1", "egress", res, name) }

// A new object: the finalizer, all objects with an owner, the StatefulSet
// created with the initial number of instances and the field handed over to
// a separate manager, the client key pair Secret created, status from the
// controller state.
func TestReconcileCreatesEverything(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	eg := sampleEgress()
	eg.Spec.Peers.ClientSecretName = ""
	api.setEgress(t, eg)
	eng.set(engineOK)
	if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
		t.Fatal(err)
	}
	got := api.egress(t, "egress", "egress")
	if !slices.Contains(got.Metadata.Finalizers, Finalizer) {
		t.Fatalf("finalizer: %v", got.Metadata.Finalizers)
	}
	for _, p := range []string{
		path("", "configmaps", cmName("egress-config")), path("", "configmaps", cmName("egress-controller-config")),
		path("apps", "statefulsets", "egress"), path("apps", "deployments", "egress-controller"),
		path("", "services", "egress"), path("", "services", "egress-headless"), path("", "services", "egress-controller"),
		path("", "services", "egress-controller-headless"), path("policy", "poddisruptionbudgets", "egress"),
		path("networking.k8s.io", "networkpolicies", "egress-clients"), path("", "secrets", "egress-peers-client"),
	} {
		o := api.get(p)
		if o == nil {
			t.Errorf("missing %s", p)
			continue
		}
		refs, _ := o["metadata"].(map[string]any)["ownerReferences"].([]any)
		if len(refs) != 1 {
			t.Errorf("%s: owner %v", p, refs)
		}
	}
	sts := api.get(path("apps", "statefulsets", "egress"))
	if r := sts["spec"].(map[string]any)["replicas"]; r != float64(3) {
		t.Errorf("initial number of instances: %v", r)
	}
	if m := api.applyBy[path("apps", "statefulsets", "egress")]; !slices.Contains(m, replicasOwner) {
		t.Errorf("spec.replicas not handed over to manager %s: %v", replicasOwner, m)
	}
	if pdb := api.get(path("policy", "poddisruptionbudgets", "egress")); pdb["spec"].(map[string]any)["minAvailable"] != float64(2) {
		t.Errorf("PDB: %v", pdb["spec"])
	}
	st := got.Status
	if st == nil || st.Verdict != "ok" || st.Ready != "3/3" || st.Version != "v1.6.0" || st.Rollout.Phase != "waiting_promotion" {
		t.Fatalf("status: %+v", st)
	}
	if st.Peers == nil || st.Peers.ClientKeyFingerprint != "sha256:abc" || st.Peers.ClientSecretName != "egress-peers-client" {
		t.Fatalf("status.peers: %+v", st.Peers)
	}
	if c := condition(st, v1.CondProgressing); c == nil || c.Reason != "RolloutWaitingPromotion" || c.Status != "True" {
		t.Fatalf("Progressing: %+v", c)
	}
	if c := condition(st, v1.CondReconciled); c == nil || c.Status != "True" {
		t.Fatalf("Reconciled: %+v", c)
	}
	// Another reconciliation: the StatefulSet is applied without replicas (the
	// controller owns the number).
	api.mu.Lock()
	api.objs[path("apps", "statefulsets", "egress")]["spec"].(map[string]any)["replicas"] = float64(5)
	api.mu.Unlock()
	if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
		t.Fatal(err)
	}
	if r := api.get(path("apps", "statefulsets", "egress"))["spec"].(map[string]any)["replicas"]; r != float64(5) {
		t.Errorf("another reconciliation touched replicas: %v", r)
	}
}

// An object without an owner (created by hand or by another tool) is not
// taken over: Reconciled=False OwnedByOther, nothing applied.
func TestReconcileLeavesUnowned(t *testing.T) {
	for _, it := range []struct{ group, res, name string }{
		{"apps", "statefulsets", "egress"},
		{"", "services", "egress-headless"},
	} {
		t.Run(it.res, func(t *testing.T) {
			api, eng := newFakeAPI(t), newFakeEngine(t)
			op := newTestOperator(t, api, eng)
			api.mu.Lock()
			api.put(path(it.group, it.res, it.name), map[string]any{"metadata": map[string]any{"name": it.name},
				"spec": map[string]any{"selector": map[string]any{"matchLabels": map[string]any{"app": "mine"}}}})
			api.mu.Unlock()
			api.setEgress(t, sampleEgress())
			if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
				t.Fatal(err)
			}
			c := condition(api.egress(t, "egress", "egress").Status, v1.CondReconciled)
			if c == nil || c.Status != "False" || c.Reason != "OwnedByOther" || !strings.Contains(c.Message, "does not belong") {
				t.Fatalf("Reconciled: %+v", c)
			}
			o := api.get(path(it.group, it.res, it.name))
			if refs := o["metadata"].(map[string]any)["ownerReferences"]; refs != nil {
				t.Fatalf("the object was taken over: %v", refs)
			}
		})
	}
}

// An object with another owner is left alone: Reconciled=False OwnedByOther.
func TestReconcileOwnedByOther(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	yes := true
	api.mu.Lock()
	api.put(path("apps", "statefulsets", "egress"), map[string]any{"metadata": map[string]any{"name": "egress",
		"ownerReferences": []any{map[string]any{"kind": "Egress", "name": "other", "uid": "other-uid", "controller": yes}}}})
	api.mu.Unlock()
	api.setEgress(t, sampleEgress())
	if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
		t.Fatal(err)
	}
	c := condition(api.egress(t, "egress", "egress").Status, v1.CondReconciled)
	if c == nil || c.Status != "False" || c.Reason != "OwnedByOther" || !strings.Contains(c.Message, "Egress/other") {
		t.Fatalf("Reconciled: %+v", c)
	}
	if api.get(path("", "configmaps", cmName("egress-config"))) != nil {
		t.Fatal("ConfigMap created although the StatefulSet belongs to someone else")
	}
}

// Deletion: decommission in the controller config; the finalizer is removed
// once the controller reports "slots released"; without a connection to the
// agents, at once.
func TestFinalizeReleasesSlots(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	api.setEgress(t, sampleEgress())
	eng.set(engineOK)
	if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
		t.Fatal(err)
	}
	eg := api.egress(t, "egress", "egress")
	ts := "2026-12-10T11:59:00Z"
	eg.Metadata.DeletionTimestamp = &ts
	api.setEgress(t, eg)
	eng.set(`{"verdict":"ok","accounts":{"enabled":true,"decommission":false}}`)
	after, err := op.reconcile(t.Context(), "egress", "egress")
	if err != nil || after == 0 {
		t.Fatalf("expected to wait for slot release: %v %v", after, err)
	}
	cm := api.get(path("", "configmaps", cmName("egress-controller-config")))
	if !strings.Contains(cm["data"].(map[string]any)["controller.yaml"].(string), "decommission: true") {
		t.Fatal("no decommission in the controller config")
	}
	if !slices.Contains(api.egress(t, "egress", "egress").Metadata.Finalizers, Finalizer) {
		t.Fatal("finalizer removed too early")
	}
	eng.set(`{"verdict":"ok","accounts":{"enabled":true,"decommission":true,"decommissioned":true}}`)
	if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(api.egress(t, "egress", "egress").Metadata.Finalizers, Finalizer) {
		t.Fatal("finalizer not removed after the slots were released")
	}
	if !slices.ContainsFunc(api.events, func(e map[string]any) bool { return e["reason"] == "SlotsReleased" }) {
		t.Fatal("no SlotsReleased event")
	}
}

func TestFinalizeTimeout(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	eg := sampleEgress()
	eg.Metadata.Finalizers = []string{Finalizer}
	ts := op.now().Add(-6 * time.Minute).Format(time.RFC3339)
	eg.Metadata.DeletionTimestamp = &ts
	api.setEgress(t, eg)
	// The controller's Deployment exists (it is not being deleted): the full
	// deletion.timeout applies.
	api.mu.Lock()
	api.put(path("apps", "deployments", "egress-controller"), map[string]any{"metadata": map[string]any{"name": "egress-controller"}})
	api.mu.Unlock()
	if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
		t.Fatal(err)
	}
	if len(api.egress(t, "egress", "egress").Metadata.Finalizers) != 0 {
		t.Fatal("finalizer not removed after the timeout")
	}
	if !slices.ContainsFunc(api.events, func(e map[string]any) bool { return e["reason"] == "SlotsReleaseTimeout" }) {
		t.Fatal("no SlotsReleaseTimeout event")
	}
}

// Where the controller reported slots is remembered in status.peers.slotsHeldAt
// (also after the controller stops reporting them); on deletion those servers
// are marked held in the controller config, and the timeout event names them
// with the command that removes what is left.
func TestFinalizeRemembersWhereSlotsWere(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	api.setEgress(t, sampleEgress())
	eng.set(strings.Replace(engineOK, `"agent":{"reachable":true}`, `"agent":{"reachable":true,"slots":2}`, 1))
	if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
		t.Fatal(err)
	}
	eng.set(engineOK) // the slots are gone from the report: still remembered
	if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
		t.Fatal(err)
	}
	eg := api.egress(t, "egress", "egress")
	if got := eg.Status.Peers.SlotsHeldAt; !slices.Equal(got, []string{"vpn-1"}) {
		t.Fatalf("status.peers.slotsHeldAt: %v", got)
	}
	// While the object works the controller is told too: a refusal there
	// is a lost registration, not one awaited (#32).
	if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
		t.Fatal(err)
	}
	if cm := api.get(path("", "configmaps", cmName("egress-controller-config")))["data"].(map[string]any)["controller.yaml"].(string); !strings.Contains(cm, "held: true") {
		t.Fatalf("controller config of a working object:\n%s", cm)
	}
	ts := op.now().Add(-6 * time.Minute).Format(time.RFC3339)
	eg.Metadata.DeletionTimestamp = &ts
	api.setEgress(t, eg)
	eng.set(`{"verdict":"ok","accounts":{"enabled":true,"decommission":true,"decommissioned":false,"decommission_text":"vpn-1: not answering"}}`)
	if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
		t.Fatal(err)
	}
	cm := api.get(path("", "configmaps", cmName("egress-controller-config")))["data"].(map[string]any)["controller.yaml"].(string)
	if !strings.Contains(cm, "decommission: true") || !strings.Contains(cm, "held: true") {
		t.Fatalf("controller config on deletion:\n%s", cm)
	}
	i := slices.IndexFunc(api.events, func(e map[string]any) bool { return e["reason"] == "SlotsReleaseTimeout" })
	if i < 0 {
		t.Fatal("no SlotsReleaseTimeout event")
	}
	msg, _ := api.events[i]["message"].(string)
	if !strings.Contains(msg, "vpn-1") || !strings.Contains(msg, "runuser -u bannin -- bannin delete -cluster demo -yes") {
		t.Fatalf("timeout event: %q", msg)
	}
}

// status.peers.registerCommand carries the slot limit the controller
// computes (-max-slots), and keeps it while the controller does not tell it.
func TestRegisterCommandSlotLimit(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	api.setEgress(t, sampleEgress())
	eng.set(strings.Replace(engineOK, `"client_key_fingerprint":"sha256:abc"`, `"client_key_fingerprint":"sha256:abc","register_slots":6`, 1))
	if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
		t.Fatal(err)
	}
	st := api.egress(t, "egress", "egress").Status
	want := "bannin client add -name demo -key sha256:abc -cluster demo -max-slots 6 -source <address>"
	if st.Peers.RegisterCommand != want {
		t.Fatalf("registerCommand %q, want %q", st.Peers.RegisterCommand, want)
	}
	if got := registerSlots(nil, st); got != 6 {
		t.Fatalf("limit kept from the last status: %d", got)
	}
}

// A controller whose certificate is issued by a CA (1.9.0+) tells its
// identity: status.peers gets the kind and the URI SAN, and the register
// command identifies the cluster by -uri, not by the fingerprint of today's
// key; while the controller is silent the identity stays. A controller of
// 1.8.0 (engineOK, TestRegisterCommandSlotLimit) tells none: -key, as before.
func TestRegisterCommandIdentity(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	api.setEgress(t, sampleEgress())
	eng.set(strings.Replace(engineOK, `"client_key_fingerprint":"sha256:abc"`,
		`"client_key_fingerprint":"sha256:abc","register_slots":8,"client_identity_kind":"uri","client_identity":"spiffe://example.com/ns/egress/watari"`, 1))
	if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
		t.Fatal(err)
	}
	st := api.egress(t, "egress", "egress").Status
	want := "bannin client add -name demo -uri spiffe://example.com/ns/egress/watari -cluster demo -max-slots 8 -source <address>"
	if st.Peers.RegisterCommand != want || st.Peers.ClientIdentityKind != "uri" || st.Peers.ClientIdentity != "spiffe://example.com/ns/egress/watari" ||
		st.Peers.ClientKeyFingerprint != "sha256:abc" {
		t.Fatalf("peers: %+v", st.Peers)
	}
	p := &v1.PeersStatus{}
	keepPeers(p, st.Peers)
	p.Cluster = "demo"
	registerCommand(p, 8)
	if p.RegisterCommand != want {
		t.Fatalf("kept while the controller is silent: %+v", p)
	}
}

// The promote annotation overrides spec.rollout.promote; with the UI disabled
// the UI Service (our own) is deleted; invalid fingerprints give InvalidSpec.
func TestReconcilePromoteUIAndValidation(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	eg := sampleEgress()
	eg.Metadata.Annotations = map[string]string{AnnPromote: "v1.7.0"}
	eg.Spec.UI.Enabled = true
	eg.Spec.UI.PasswordSecretRef = &v1.SecretKeyRef{Name: "ui", Key: "password"}
	api.setEgress(t, eg)
	if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
		t.Fatal(err)
	}
	cm := api.get(path("", "configmaps", cmName("egress-controller-config")))["data"].(map[string]any)["controller.yaml"].(string)
	if !strings.Contains(cm, "promote: v1.7.0") || !strings.Contains(cm, "promote_source: annotation") {
		t.Fatalf("promote annotation not applied:\n%s", cm)
	}
	if api.get(path("", "services", "egress-controller-ui")) == nil || api.get(path("", "secrets", "egress-controller-ui-session")) == nil {
		t.Fatal("no UI Service or session Secret")
	}
	cur := api.egress(t, "egress", "egress")
	cur.Spec.UI.Enabled = false
	cur.Spec.Servers[0].Agent.Pins = []string{"sha256:not-a-fingerprint"}
	api.setEgress(t, cur)
	if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
		t.Fatal(err)
	}
	c := condition(api.egress(t, "egress", "egress").Status, v1.CondReconciled)
	if c == nil || c.Reason != "InvalidSpec" {
		t.Fatalf("invalid fingerprint: %+v", c)
	}
	cur = api.egress(t, "egress", "egress")
	cur.Spec.Servers[0].Agent.Pins = sampleEgress().Spec.Servers[0].Agent.Pins
	api.setEgress(t, cur)
	if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
		t.Fatal(err)
	}
	if api.get(path("", "services", "egress-controller-ui")) != nil {
		t.Fatal("Service of the disabled UI not deleted")
	}
}

// "More instances requested than nodes" is a warning that leaves the verdict
// ok: the object shows it as the CapacityLimited condition with a Warning
// event, and says so again (a Normal event) when the limit is gone. The first
// status of an object that fits makes no event.
func TestCapacityLimitedCondition(t *testing.T) {
	if issueScalingCapacity != controller.IssueScalingCapacity {
		t.Fatalf("issue kind %q differs from the controller's %q", issueScalingCapacity, controller.IssueScalingCapacity)
	}
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	api.setEgress(t, sampleEgress())
	events := func(reason string) (n int, kind string) {
		for _, e := range api.events {
			if e["reason"] == reason {
				n++
				kind, _ = e["type"].(string)
			}
		}
		return
	}
	step := func(report, status, reason string) *v1.Condition {
		t.Helper()
		eng.set(report)
		if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
			t.Fatal(err)
		}
		st := api.egress(t, "egress", "egress").Status
		c := condition(st, v1.CondCapacityLimited)
		if c == nil || c.Status != status || c.Reason != reason {
			t.Fatalf("CapacityLimited: %+v, want %s %s", c, status, reason)
		}
		if st.Verdict != "ok" || condition(st, v1.CondReady).Status != "True" {
			t.Fatalf("the warning must not change the verdict: %s", st.Verdict)
		}
		return c
	}
	const fits = `{"verdict":"ok","summary":{"instances_expected":3,"instances_visible":3,"instances_ready":3}}`
	const limited = `{"verdict":"ok","issues":[{"severity":"warning","kind":"scaling_capacity","text":"scaling: requested 5, fits 3"}],
		"summary":{"instances_expected":3,"instances_visible":3,"instances_ready":3}}`
	step(fits, "False", ReasonCapacityFits)
	if n, _ := events(ReasonCapacityFits); n != 0 {
		t.Errorf("%d CapacityFits events on the first status, want none", n)
	}
	if c := step(limited, "True", ReasonScalingCapacity); c.Message != "scaling: requested 5, fits 3" {
		t.Errorf("message %q", c.Message)
	}
	if n, kind := events(ReasonScalingCapacity); n != 1 || kind != "Warning" {
		t.Errorf("ScalingCapacity events: %d %s, want 1 Warning", n, kind)
	}
	step(limited, "True", ReasonScalingCapacity)
	if n, _ := events(ReasonScalingCapacity); n != 1 {
		t.Errorf("the event repeated: %d", n)
	}
	step(fits, "False", ReasonCapacityFits)
	if n, kind := events(ReasonCapacityFits); n != 1 || kind != "Normal" {
		t.Errorf("CapacityFits events: %d %s, want 1 Normal", n, kind)
	}
}

// kubectl get egress must not hide a shortage: with four instances requested
// and three placed, READY (status.ready) is "3/4" and copies.requested is 4,
// while copies.desired stays what the controller keeps and the verdict ok.
func TestReadyShowsRequested(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	api.setEgress(t, sampleEgress())
	for _, tt := range []struct {
		name, report, ready string
		desired, requested  int32
	}{
		{"fixed, capacity limits the count", `{"verdict":"ok","scaling":{"mode":"fixed","requested":4},
			"issues":[{"severity":"warning","kind":"scaling_capacity","text":"scaling: requested 4, fits 3"}],
			"summary":{"instances_expected":3,"instances_visible":3,"instances_ready":3}}`, "3/4", 3, 4},
		{"fixed, everything fits", `{"verdict":"ok","scaling":{"mode":"fixed","requested":3},
			"summary":{"instances_expected":3,"instances_visible":3,"instances_ready":3}}`, "3/3", 3, 3},
		{"fixed, going up", `{"verdict":"ok","changing":true,"scaling":{"mode":"fixed","requested":4},
			"summary":{"instances_expected":3,"instances_visible":3,"instances_ready":3}}`, "3/4", 3, 4},
		{"fixed, going down: the current number stays the denominator", `{"verdict":"ok","changing":true,"scaling":{"mode":"fixed","requested":3},
			"summary":{"instances_expected":4,"instances_visible":4,"instances_ready":4}}`, "4/4", 4, 3},
		{"daemonset: requested is the number of eligible nodes", `{"verdict":"ok","scaling":{"mode":"daemonset","requested":null},
			"summary":{"instances_expected":3,"instances_visible":3,"instances_ready":2}}`, "2/3", 3, 3},
		{"a controller without the scaling block", `{"verdict":"ok","summary":{"instances_expected":2,"instances_visible":2,"instances_ready":2}}`, "2/2", 2, 2},
	} {
		eng.set(tt.report)
		if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
			t.Fatal(err)
		}
		st := api.egress(t, "egress", "egress").Status
		if st.Ready != tt.ready || st.Copies.Desired != tt.desired || st.Copies.Requested != tt.requested || st.Verdict != "ok" {
			t.Errorf("%s: ready %q, copies %+v, verdict %s; want %q, desired %d, requested %d", tt.name, st.Ready, st.Copies, st.Verdict,
				tt.ready, tt.desired, tt.requested)
		}
	}
}

func TestCamel(t *testing.T) {
	if camel("no_healthy_tunnels") != "NoHealthyTunnels" || camel("") != "" {
		t.Fatal(camel("no_healthy_tunnels"))
	}
}

// The outcome of a join token is in status.servers[] and makes one event per
// change: AgentJoinFailed (Warning), then AgentJoined (Normal).
func TestJoinTokenStatusAndEvents(t *testing.T) {
	if joinJoined != controller.JoinJoined || joinFailed != controller.JoinFailed {
		t.Fatal("join states differ from the controller's")
	}
	if camel(controller.IssueAgentJoinFailed) != ReasonAgentJoinFailed {
		t.Fatalf("the issue kind gives reason %q", camel(controller.IssueAgentJoinFailed))
	}
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	eg := sampleEgress()
	eg.Spec.Servers[0].Agent.JoinTokenSecretRef = &v1.JoinTokenSecretRef{Name: "vpn-1-join", Key: "token"}
	api.setEgress(t, eg)
	events := func(reason string) (n int, kind, msg string) {
		for _, e := range api.events {
			if e["reason"] == reason {
				n++
				kind, _ = e["type"].(string)
				msg, _ = e["message"].(string)
			}
		}
		return
	}
	step := func(join string) v1.ServerStatus {
		t.Helper()
		eng.set(`{"verdict":"ok","accounts":{"enabled":true,"servers":1},"summary":{"instances_expected":3,"instances_visible":3,"instances_ready":3},
			"upstreams":[{"name":"vpn-1","state":"healthy","agent":{"reachable":false,"join":` + join + `}}]}`)
		if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
			t.Fatal(err)
		}
		return api.egress(t, "egress", "egress").Status.Servers[0]
	}
	if s := step(`{"state":"","error":""}`); s.AgentJoin != "" || s.AgentJoinMessage != "" {
		t.Fatalf("status: %+v", s)
	}
	const failed = `{"state":"failed","code":"invalid_join_token","error":"HTTP 403 invalid_join_token: not accepted"}`
	if s := step(failed); s.AgentJoin != "failed" || !strings.Contains(s.AgentJoinMessage, "invalid_join_token") {
		t.Fatalf("status: %+v", s)
	}
	step(failed)
	if n, kind, msg := events(ReasonAgentJoinFailed); n != 1 || kind != "Warning" || !strings.Contains(msg, "vpn-1") || !strings.Contains(msg, "invalid_join_token") {
		t.Fatalf("AgentJoinFailed events: %d %s %q", n, kind, msg)
	}
	if s := step(`{"state":"joined","error":""}`); s.AgentJoin != "joined" || s.AgentJoinMessage != "" {
		t.Fatalf("status: %+v", s)
	}
	step(`{"state":"joined","error":""}`)
	if n, kind, msg := events(ReasonAgentJoined); n != 1 || kind != "Normal" || !strings.Contains(msg, "vpn-1") {
		t.Fatalf("AgentJoined events: %d %s %q", n, kind, msg)
	}
	// no join block (an older controller): nothing
	if s := step(`null`); s.AgentJoin != "" {
		t.Fatalf("status: %+v", s)
	}
	if n, _, _ := events(ReasonAgentJoined); n != 1 {
		t.Fatalf("events: %d", n)
	}
}
