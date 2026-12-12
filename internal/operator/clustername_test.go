package operator

import (
	"strings"
	"testing"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
)

// The name of the Kubernetes cluster (Options.ClusterName) starts the
// default peers cluster and replaces the cluster identifier; different
// cluster names or objects give different defaults.
func TestDefaultPeersClusterWithName(t *testing.T) {
	if got := defaultPeersCluster("prod", "3fa9c1", "watari", "watari"); got != "prod-watari-watari" {
		t.Fatalf("namespace == name: %q", got)
	}
	if got := defaultPeersCluster("east", "3fa9c1", "team-a", "out.eu"); got != "east-team-a-out-eu" {
		t.Fatalf("dots: %q", got)
	}
	const ns, name = "team-a", "egress-eu"
	seen := map[string]bool{}
	for _, cn := range []string{"east", "west", strings.Repeat("c", 20)} {
		got := defaultPeersCluster(cn, "", ns, name)
		if got != cn+"-team-a-egress-eu" {
			t.Fatalf("%s: %q", cn, got)
		}
		seen[got] = true
	}
	seen[defaultPeersCluster("east", "", ns, "egress-us")] = true
	seen[defaultPeersCluster("", "", ns, name)] = true
	if len(seen) != 5 {
		t.Fatalf("different clusters or objects, same default: %v", seen)
	}
}

func TestValidClusterName(t *testing.T) {
	for _, v := range []string{"", "a", "east", "prod-eu-1", strings.Repeat("a", 20)} {
		if !ValidClusterName(v) {
			t.Errorf("%q must be accepted", v)
		}
	}
	for _, v := range []string{"East", "a.b", "a_b", "a b", "a/b", strings.Repeat("a", 21), " "} {
		if ValidClusterName(v) {
			t.Errorf("%q must be rejected", v)
		}
	}
}

func appliedControllerConfig(t *testing.T, api *fakeAPI, ns, name string) string {
	t.Helper()
	cm := api.get(nsPath(ns, "", "configmaps", cmName(name+"-controller-config")))
	if cm == nil {
		t.Fatalf("%s/%s: no controller config", ns, name)
	}
	return cm["data"].(map[string]any)["controller.yaml"].(string)
}

// With the option the default gets the prefix; an explicit
// spec.peers.cluster is taken as is.
func TestClusterNameDefaultAndExplicit(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	op.opt.ClusterName = "east"
	eng.set(engineOK)
	a := egressIn("team-a", "egress", "uid-a", "2026-12-10T10:00:00Z")
	b := egressIn("team-b", "egress", "uid-b", "2026-12-10T10:00:01Z")
	b.Spec.Peers.Cluster = "explicit"
	reconcileAll(t, op, api, a, b)
	for ns, want := range map[string]string{"team-a": "east-team-a-egress", "team-b": "explicit"} {
		got := api.egress(t, ns, "egress")
		if c := condition(got.Status, v1.CondReconciled); c == nil || c.Status != "True" {
			t.Fatalf("%s: Reconciled %+v", ns, c)
		}
		if got.Status.Peers == nil || got.Status.Peers.Cluster != want {
			t.Fatalf("%s: status.peers %+v, want %s", ns, got.Status.Peers, want)
		}
		if cm := appliedControllerConfig(t, api, ns, "egress"); !strings.Contains(cm, "cluster: "+want+"\n") {
			t.Fatalf("%s: controller config:\n%s", ns, cm)
		}
	}
	// the conflict check works on the prefixed default as on any other value
	c := egressIn("team-c", "egress", "uid-c", "2026-12-10T10:00:02Z")
	c.Spec.Peers.Cluster = "east-team-a-egress"
	reconcileAll(t, op, api, c)
	if cond := condition(api.egress(t, "team-c", "egress").Status, v1.CondReconciled); cond == nil || cond.Reason != ReasonPeersClusterConflict {
		t.Fatalf("an object asking for the default of another one: %+v", cond)
	}
}

// Setting the option on an existing installation moves no running object
// (the cluster it holds stays, the controller config is untouched); a new
// object gets the named form, the same controller config as with an
// explicit spec.peers.cluster; an object being deleted still releases the
// cluster it holds.
func TestClusterNameOnExistingInstallation(t *testing.T) {
	const want = "east-team-a-egress"
	// by the option
	api, eng := newFakeAPI(t), newFakeEngine(t)
	eng.set(engineOK)
	a := egressIn("team-a", "egress", "uid-a", "2026-12-10T10:00:00Z")
	reconcileAll(t, newTestOperator(t, api, eng), api, a)
	if got := api.egress(t, "team-a", "egress").Status.Peers.Cluster; got != "team-a-egress" {
		t.Fatalf("before: %q", got)
	}
	before := appliedControllerConfig(t, api, "team-a", "egress")
	// an upgrade without the option changes nothing
	reconcileAll(t, newTestOperator(t, api, eng), api, api.egress(t, "team-a", "egress"))
	if got := appliedControllerConfig(t, api, "team-a", "egress"); got != before {
		t.Fatalf("a new operator without the option changed the controller config:\n%s", got)
	}
	named := newTestOperator(t, api, eng) // the operator restarted with the option
	named.opt.ClusterName = "east"
	reconcileAll(t, named, api, api.egress(t, "team-a", "egress"))
	got := api.egress(t, "team-a", "egress")
	if c := condition(got.Status, v1.CondReconciled); c == nil || c.Status != "True" || got.Status.Peers.Cluster != "team-a-egress" {
		t.Fatalf("a running object keeps its cluster: %+v %+v", c, got.Status.Peers)
	}
	if after := appliedControllerConfig(t, api, "team-a", "egress"); after != before {
		t.Fatalf("the option changed the controller config of a running object:\n%s", after)
	}
	// a new object gets the named form
	api1, eng1 := newFakeAPI(t), newFakeEngine(t)
	eng1.set(engineOK)
	named1 := newTestOperator(t, api1, eng1)
	named1.opt.ClusterName = "east"
	reconcileAll(t, named1, api1, egressIn("team-a", "egress", "uid-a", "2026-12-10T10:00:00Z"))
	if got := api1.egress(t, "team-a", "egress").Status.Peers.Cluster; got != want {
		t.Fatalf("new object: %q", got)
	}
	byOption := appliedControllerConfig(t, api1, "team-a", "egress")
	if !strings.Contains(byOption, "cluster: "+want+"\n") {
		t.Fatalf("controller config:\n%s", byOption)
	}

	// by spec.peers.cluster, without the option
	api2, eng2 := newFakeAPI(t), newFakeEngine(t)
	eng2.set(engineOK)
	op2 := newTestOperator(t, api2, eng2)
	reconcileAll(t, op2, api2, egressIn("team-a", "egress", "uid-a", "2026-12-10T10:00:00Z"))
	cur := api2.egress(t, "team-a", "egress")
	cur.Spec.Peers.Cluster = want
	reconcileAll(t, op2, api2, cur)
	if got2 := api2.egress(t, "team-a", "egress"); got2.Status.Peers.Cluster != want {
		t.Fatalf("by spec: %+v", got2.Status.Peers)
	}
	if bySpec := appliedControllerConfig(t, api2, "team-a", "egress"); bySpec != byOption {
		t.Fatalf("the option and spec.peers.cluster give different controller configs:\n%s\n---\n%s", byOption, bySpec)
	}

	// An object that holds the previous cluster and is deleted before the
	// named operator applied anything releases what it holds.
	api3, eng3 := newFakeAPI(t), newFakeEngine(t)
	eng3.set(engineOK)
	reconcileAll(t, newTestOperator(t, api3, eng3), api3, egressIn("team-a", "egress", "uid-a", "2026-12-10T10:00:00Z"))
	del := api3.egress(t, "team-a", "egress")
	ts := "2026-12-10T11:59:00Z"
	del.Metadata.DeletionTimestamp = &ts
	api3.setEgress(t, del)
	named3 := newTestOperator(t, api3, eng3)
	named3.opt.ClusterName = "east"
	eng3.set(`{"verdict":"ok","accounts":{"enabled":true,"decommission":false}}`)
	if _, err := named3.reconcile(t.Context(), "team-a", "egress"); err != nil {
		t.Fatal(err)
	}
	if cm := appliedControllerConfig(t, api3, "team-a", "egress"); !strings.Contains(cm, "decommission: true") || !strings.Contains(cm, "cluster: team-a-egress\n") {
		t.Fatalf("deletion must release the held cluster:\n%s", cm)
	}
}
