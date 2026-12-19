package operator

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/kube"
)

// egressIn is sampleEgress in another namespace/name, with its own uid and
// creation time.
func egressIn(ns, name, uid, created string) *v1.Egress {
	eg := sampleEgress()
	eg.Metadata.Namespace, eg.Metadata.Name, eg.Metadata.UID, eg.Metadata.CreationTimestamp = ns, name, uid, created
	eg.Spec.Peers.Cluster = ""
	eg.Spec.Peers.ClientSecretName = "client"
	return eg
}

func nsPath(ns, group, res, name string) string { return kube.Path(group, "v1", ns, res, name) }

// reconcileAll stores the objects in the fake API and in the operator cache
// (as the watch would) and reconciles them in order.
func reconcileAll(t *testing.T, op *Operator, api *fakeAPI, egs ...*v1.Egress) {
	t.Helper()
	for _, eg := range egs {
		api.setEgress(t, eg)
	}
	for _, eg := range egs {
		cur := api.egress(t, eg.Metadata.Namespace, eg.Metadata.Name)
		op.cached(key(cur.Metadata.Namespace, cur.Metadata.Name), cur)
	}
	for _, eg := range egs {
		if _, err := op.reconcile(t.Context(), eg.Metadata.Namespace, eg.Metadata.Name); err != nil {
			t.Fatal(err)
		}
		cur := api.egress(t, eg.Metadata.Namespace, eg.Metadata.Name)
		op.cached(key(cur.Metadata.Namespace, cur.Metadata.Name), cur)
	}
}

// The default peers cluster without a cluster name and without the cluster
// identifier: always <namespace>-<name> (also when the namespace has the
// object's name), dots become dashes; a value longer than the agent allows is
// kept whole (clusterTooLong rejects it), never shortened.
func TestDefaultPeersCluster(t *testing.T) {
	if got := defaultPeersCluster("", "", "watari", "watari"); got != "watari-watari" {
		t.Fatalf("namespace == name: %q", got)
	}
	if got := defaultPeersCluster("", "", "team-a", "out.eu"); got != "team-a-out-eu" {
		t.Fatalf("dots: %q", got)
	}
	long := defaultPeersCluster("", "", "a-very-long-namespace-name-for-the-team", "egress-europe-primary")
	if long != "a-very-long-namespace-name-for-the-team-egress-europe-primary" {
		t.Fatalf("long: %q", long)
	}
}

// The default layout: the operator in its own namespace, the objects in
// others. Every Egress gets its own controller ServiceAccount and RoleBinding
// (to the controller role) in its namespace, owned by it; two objects with the
// same name in different namespaces do not clash; the controller
// NetworkPolicy admits the operator pods of the operator namespace; the
// object status shows the default peers cluster.
func TestLayoutObjectsInOtherNamespaces(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	eng.set(engineOK)
	a := egressIn("team-a", "egress", "uid-a", "2026-12-10T10:00:00Z")
	b := egressIn("team-b", "egress", "uid-b", "2026-12-10T10:00:01Z")
	b.Spec.Servers[0].Agent.URL = "https://vpn-9.example.com:7443"
	b.Spec.Servers[0].ServerPublicKey = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbA="
	reconcileAll(t, op, api, a, b)
	for _, eg := range []*v1.Egress{a, b} {
		ns := eg.Metadata.Namespace
		got := api.egress(t, ns, "egress")
		if c := condition(got.Status, v1.CondReconciled); c == nil || c.Status != "True" {
			t.Fatalf("%s: Reconciled %+v", ns, c)
		}
		if got.Status.Peers == nil || got.Status.Peers.Cluster != ns+"-egress" {
			t.Fatalf("%s: status.peers %+v", ns, got.Status.Peers)
		}
		sa := api.get(nsPath(ns, "", "serviceaccounts", "egress-controller"))
		rb := api.get(nsPath(ns, "rbac.authorization.k8s.io", "rolebindings", "egress-controller"))
		if sa == nil || rb == nil {
			t.Fatalf("%s: ServiceAccount %v, RoleBinding %v", ns, sa != nil, rb != nil)
		}
		for _, o := range []map[string]any{sa, rb} {
			refs, _ := o["metadata"].(map[string]any)["ownerReferences"].([]any)
			if len(refs) != 1 || refs[0].(map[string]any)["uid"] != eg.Metadata.UID {
				t.Fatalf("%s: owner %v", ns, refs)
			}
		}
		ref := rb["roleRef"].(map[string]any)
		subj := rb["subjects"].([]any)[0].(map[string]any)
		if ref["kind"] != "ClusterRole" || ref["name"] != "watari-operator-controller" || subj["name"] != "egress-controller" || subj["namespace"] != ns {
			t.Fatalf("%s: RoleBinding %v %v", ns, ref, subj)
		}
		dep := api.get(nsPath(ns, "apps", "deployments", "egress-controller"))
		if sa := dep["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["serviceAccountName"]; sa != "egress-controller" {
			t.Fatalf("%s: controller ServiceAccount %v", ns, sa)
		}
		cm := api.get(nsPath(ns, "", "configmaps", cmName("egress-controller-config")))["data"].(map[string]any)["controller.yaml"].(string)
		if !strings.Contains(cm, "cluster: "+ns+"-egress") || !strings.Contains(cm, "kubectl -n "+ns+" annotate "+Resource+" egress") {
			t.Fatalf("%s: controller config:\n%s", ns, cm)
		}
		np := api.get(nsPath(ns, "networking.k8s.io", "networkpolicies", "egress-controller"))
		from := np["spec"].(map[string]any)["ingress"].([]any)[0].(map[string]any)["from"].([]any)
		op := from[1].(map[string]any)
		if op["namespaceSelector"].(map[string]any)["matchLabels"].(map[string]any)["kubernetes.io/metadata.name"] != "watari-system" ||
			op["podSelector"].(map[string]any)["matchLabels"].(map[string]any)["app.kubernetes.io/name"] != "watari-operator" {
			t.Fatalf("%s: operator peer %v", ns, op)
		}
	}
}

// The controller ServiceAccount is "<object>-controller", the name of its
// Deployment, and the chart's admission policies use the same suffix.
func TestControllerSAName(t *testing.T) {
	if got := (names{ns: "egress", egress: "nl"}).controllerSA(); got != "nl-controller" {
		t.Fatalf("controller ServiceAccount: %q", got)
	}
	tpl, err := os.ReadFile("../../charts/watari/templates/_helpers.tpl")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(tpl), `define "watari.controllerSASuffix" -}}`+ControllerSASuffix+`{{- end -}}`) {
		t.Fatalf("the chart's watari.controllerSASuffix differs from %q", ControllerSASuffix)
	}
}

// An existing RoleBinding with the controller's name that belongs to someone
// else, or that a previous release bound to another role, stops the
// reconciliation with a clear reason (the operator cannot change
// RoleBindings).
func TestControllerRBACConflicts(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	eg := egressIn("team-a", "egress", "uid-a", "2026-12-10T10:00:00Z")
	api.mu.Lock()
	api.put(nsPath("team-a", "", "serviceaccounts", "egress-controller"), map[string]any{"metadata": map[string]any{"name": "egress-controller"}})
	api.mu.Unlock()
	reconcileAll(t, op, api, eg)
	if c := condition(api.egress(t, "team-a", "egress").Status, v1.CondReconciled); c == nil || c.Reason != ReasonOwnedByOther {
		t.Fatalf("foreign ServiceAccount: %+v", c)
	}
	api.mu.Lock()
	delete(api.objs, nsPath("team-a", "", "serviceaccounts", "egress-controller"))
	api.put(nsPath("team-a", "rbac.authorization.k8s.io", "rolebindings", "egress-controller"), map[string]any{
		"metadata": map[string]any{"name": "egress-controller", "ownerReferences": []any{map[string]any{"kind": "Egress", "name": "egress", "uid": "uid-a", "controller": true}}},
		"roleRef":  map[string]any{"kind": "ClusterRole", "name": "old-release-controller"}})
	api.mu.Unlock()
	reconcileAll(t, op, api, api.egress(t, "team-a", "egress"))
	c := condition(api.egress(t, "team-a", "egress").Status, v1.CondReconciled)
	if c == nil || c.Reason != ReasonApplyFailed || !strings.Contains(c.Message, "old-release-controller") {
		t.Fatalf("RoleBinding to another role: %+v", c)
	}
}

// Two objects with the same peers cluster and a common agent: the first
// (older) works, the second gets PeersClusterConflict and nothing of it is
// applied; with no common agent there is no conflict. The object that already
// holds the cluster keeps it even when it is the newer one.
func TestPeersClusterConflict(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	eng.set(engineOK)
	a := egressIn("team-a", "egress", "uid-a", "2026-12-10T10:00:00Z")
	a.Spec.Peers.Cluster = "shared"
	b := egressIn("team-b", "out", "uid-b", "2026-12-10T10:00:05Z")
	b.Spec.Peers.Cluster = "shared"
	b.Spec.Servers[0].Agent.URL = "https://VPN-1.example.com" // the same agent: case and default port
	c := egressIn("team-c", "out", "uid-c", "2026-12-10T10:00:06Z")
	c.Spec.Peers.Cluster = "shared"
	c.Spec.Servers[0].Agent.URL = "https://vpn-7.example.com:7443"
	c.Spec.Servers[0].ServerPublicKey = "ccccccccccccccccccccccccccccccccccccccccccA="
	reconcileAll(t, op, api, b, a, c) // the newer one first: the cache still decides by age
	ga, gb, gc := api.egress(t, "team-a", "egress"), api.egress(t, "team-b", "out"), api.egress(t, "team-c", "out")
	if cond := condition(ga.Status, v1.CondReconciled); cond == nil || cond.Status != "True" || ga.Status.Peers.Cluster != "shared" {
		t.Fatalf("first object: %+v %+v", cond, ga.Status.Peers)
	}
	cond := condition(gb.Status, v1.CondReconciled)
	if cond == nil || cond.Reason != ReasonPeersClusterConflict || !strings.Contains(cond.Message, "team-a/egress") || !strings.Contains(cond.Message, "shared") {
		t.Fatalf("second object: %+v", cond)
	}
	if gb.Status.Peers == nil || gb.Status.Peers.Cluster != "" {
		t.Fatalf("second object claims the cluster: %+v", gb.Status.Peers)
	}
	for _, p := range []string{nsPath("team-b", "", "configmaps", cmName("out-controller-config")), nsPath("team-b", "apps", "deployments", "out-controller"),
		nsPath("team-b", "", "serviceaccounts", "egress-controller-out")} {
		if api.get(p) != nil {
			t.Fatalf("applied despite the conflict: %s", p)
		}
	}
	if !slices.ContainsFunc(api.events, func(e map[string]any) bool { return e["reason"] == ReasonPeersClusterConflict }) {
		t.Fatal("no PeersClusterConflict event")
	}
	if cond := condition(gc.Status, v1.CondReconciled); cond == nil || cond.Status != "True" {
		t.Fatalf("no common agent, still blocked: %+v", cond)
	}
	// Deleting the blocked object: it never had a cluster, so nothing is
	// released (releasing "shared" would delete the first object's slots).
	ts := "2026-12-10T11:59:00Z"
	gb.Metadata.DeletionTimestamp = &ts
	api.setEgress(t, gb)
	if _, err := op.reconcile(t.Context(), "team-b", "out"); err != nil {
		t.Fatal(err)
	}
	if len(api.egress(t, "team-b", "out").Metadata.Finalizers) != 0 || api.get(nsPath("team-b", "", "configmaps", cmName("out-controller-config"))) != nil {
		t.Fatal("blocked object: finalizer kept or decommission config written")
	}

	// The holder wins over age: d (older) now asks for c's cluster.
	d := egressIn("team-d", "old", "uid-d", "2026-12-01T00:00:00Z")
	d.Spec.Peers.Cluster = "shared"
	d.Spec.Servers[0] = c.Spec.Servers[0]
	reconcileAll(t, op, api, d)
	if cond := condition(api.egress(t, "team-d", "old").Status, v1.CondReconciled); cond == nil || cond.Reason != ReasonPeersClusterConflict || !strings.Contains(cond.Message, "team-c/out") {
		t.Fatalf("older object took a held cluster: %+v", cond)
	}
}

// The node-reader ClusterRoleBinding lists exactly the controllers of the
// objects the operator sees; an object that disappears (deleted, or its
// namespace deleted) disappears from the list.
func TestSyncNodeReaders(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	op.opt.NodesClusterRoleBinding = "watari-operator-controller-nodes"
	crb := kube.Path("rbac.authorization.k8s.io", "v1", "", "clusterrolebindings", "watari-operator-controller-nodes")
	api.mu.Lock()
	api.put(crb, map[string]any{"metadata": map[string]any{"name": "watari-operator-controller-nodes"},
		"roleRef":  map[string]any{"kind": "ClusterRole", "name": "watari-operator-controller-nodes"},
		"subjects": []any{map[string]any{"kind": "ServiceAccount", "name": "stale", "namespace": "gone"}}})
	// The controller ServiceAccounts, as ensureControllerRBAC creates them.
	for ns, uid := range map[string]string{"team-a": "uid-a", "team-b": "uid-b"} {
		api.put(nsPath(ns, "", "serviceaccounts", "egress-controller"), map[string]any{"metadata": map[string]any{
			"name": "egress-controller", "namespace": ns,
			"ownerReferences": []any{map[string]any{"apiVersion": v1.APIVersion, "kind": v1.Kind, "name": "egress", "uid": uid, "controller": true}}}})
	}
	api.mu.Unlock()
	a, b := egressIn("team-a", "egress", "uid-a", ""), egressIn("team-b", "egress", "uid-b", "")
	op.relisted("", []v1.Egress{*a, *b})
	if err := op.syncNodeReaders(t.Context()); err != nil {
		t.Fatal(err)
	}
	subjects := func() []string {
		var out []string
		for _, s := range api.get(crb)["subjects"].([]any) {
			m := s.(map[string]any)
			out = append(out, m["namespace"].(string)+"/"+m["name"].(string))
		}
		return out
	}
	if got := subjects(); !slices.Equal(got, []string{"team-a/egress-controller", "team-b/egress-controller"}) {
		t.Fatalf("subjects: %v", got)
	}
	if ref := api.get(crb)["roleRef"].(map[string]any); ref["name"] != "watari-operator-controller-nodes" {
		t.Fatalf("roleRef changed: %v", ref)
	}
	op.cached(key("team-a", "egress"), nil)
	if err := op.syncNodeReaders(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := subjects(); !slices.Equal(got, []string{"team-b/egress-controller"}) {
		t.Fatalf("after deletion: %v", got)
	}
	// Watching several namespaces: nothing is written until every scope has
	// been listed (an incomplete cache would drop subjects).
	op2 := newTestOperator(t, api, eng)
	op2.opt.NodesClusterRoleBinding, op2.opt.WatchNamespaces = "watari-operator-controller-nodes", []string{"team-a", "team-b"}
	op2.relisted("team-a", nil)
	if err := op2.syncNodeReaders(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := subjects(); len(got) != 1 {
		t.Fatalf("written before every scope was listed: %v", got)
	}
}

// Namespace deletion: the controller's Deployment is deleted together with
// the object, so the finalizer waits only a short grace, not
// deletion.timeout, and never blocks the namespace for long.
func TestFinalizeControllerGone(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	eg := egressIn("team-a", "egress", "uid-a", "")
	eg.Metadata.Finalizers = []string{Finalizer}
	eg.Status = &v1.EgressStatus{Peers: &v1.PeersStatus{Cluster: "team-a-egress"}}
	ts := op.now().Add(-10 * time.Second).Format(time.RFC3339)
	eg.Metadata.DeletionTimestamp = &ts
	api.setEgress(t, eg)
	if after, err := op.reconcile(t.Context(), "team-a", "egress"); err != nil || after == 0 {
		t.Fatalf("within the grace: %v %v", after, err)
	}
	cm := api.get(nsPath("team-a", "", "configmaps", cmName("egress-controller-config")))["data"].(map[string]any)["controller.yaml"].(string)
	if !strings.Contains(cm, "decommission: true") || !strings.Contains(cm, "cluster: team-a-egress") {
		t.Fatalf("decommission config:\n%s", cm)
	}
	ts = op.now().Add(-controllerGoneGrace - time.Second).Format(time.RFC3339)
	cur := api.egress(t, "team-a", "egress")
	cur.Metadata.DeletionTimestamp = &ts
	api.setEgress(t, cur)
	if _, err := op.reconcile(t.Context(), "team-a", "egress"); err != nil {
		t.Fatal(err)
	}
	if len(api.egress(t, "team-a", "egress").Metadata.Finalizers) != 0 {
		t.Fatal("finalizer kept although the controller is gone")
	}
	if !slices.ContainsFunc(api.events, func(e map[string]any) bool { return e["reason"] == ReasonSlotsReleaseAbandoned }) {
		t.Fatal("no SlotsReleaseAbandoned event")
	}
}
