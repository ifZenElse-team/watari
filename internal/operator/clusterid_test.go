package operator

import (
	"bytes"
	"log/slog"
	"regexp"
	"strings"
	"testing"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
)

const (
	testKubeUID = "3fa9c1d2-7b1e-4c55-9a0f-0123456789ab"
	testKubeID  = "3fa9c1"
)

// The default with the cluster identifier: always "<namespace>-<name>", the
// identifier at the end; with a cluster name the identifier is not used. A
// value longer than the agent allows is not shortened: it is returned whole
// and clusterTooLong rejects it.
func TestDefaultPeersClusterWithID(t *testing.T) {
	re := regexp.MustCompile(`^[a-z0-9-]{1,40}$`)
	for _, c := range []struct{ cn, id, ns, name, want string }{
		{"", testKubeID, "watari", "watari", "watari-watari-3fa9c1"},
		{"", testKubeID, "team-a", "watari", "team-a-watari-3fa9c1"},
		{"", testKubeID, "team-a", "out.eu", "team-a-out-eu-3fa9c1"},
		{"", "", "watari", "watari", "watari-watari"},
		{"", "", "team-a", "watari", "team-a-watari"},
		{"prod", testKubeID, "watari", "watari", "prod-watari-watari"},
		{"prod", "", "team-a", "watari", "prod-team-a-watari"},
		// exactly at the limit
		{"", testKubeID, "n", strings.Repeat("a", 31), "n-" + strings.Repeat("a", 31) + "-3fa9c1"},
		{"", testKubeID, strings.Repeat("a", 16), strings.Repeat("a", 16), strings.Repeat("a", 16) + "-" + strings.Repeat("a", 16) + "-3fa9c1"},
		{strings.Repeat("c", 20), "", strings.Repeat("a", 9), strings.Repeat("a", 9), strings.Repeat("c", 20) + "-" + strings.Repeat("a", 9) + "-" + strings.Repeat("a", 9)},
	} {
		got := defaultPeersCluster(c.cn, c.id, c.ns, c.name)
		if got != c.want || !re.MatchString(got) {
			t.Errorf("%+v: %q", c, got)
		}
		if err := clusterTooLong(egressIn(c.ns, c.name, "uid", ""), got); err != nil {
			t.Errorf("%+v: rejected: %v", c, err)
		}
	}
	const ns = "a-very-long-namespace-name-for-the-team"
	for _, c := range []struct{ cn, id, ns, name string }{
		{"", testKubeID, "n", strings.Repeat("a", 32)}, // one over the limit
		{"", testKubeID, ns, "egress-europe-primary"},
		{"", "", ns, "egress-europe-primary"},
		{"east", testKubeID, ns, "egress-europe-primary"},
		{strings.Repeat("c", 20), testKubeID, strings.Repeat("a", 9), strings.Repeat("a", 10)},
	} {
		got := defaultPeersCluster(c.cn, c.id, c.ns, c.name)
		if len(got) <= maxCluster || !strings.Contains(got, c.ns+"-"+c.name) {
			t.Errorf("%+v: shortened or reshaped: %q (%d)", c, got, len(got))
		}
		eg := egressIn(c.ns, c.name, "uid", "")
		err := clusterTooLong(eg, got)
		if err == nil || !strings.Contains(err.Error(), "spec.peers.cluster") || !strings.Contains(err.Error(), got) {
			t.Errorf("%+v: %v", c, err)
		}
		eg.Spec.Peers.Cluster = "explicit"
		if err := clusterTooLong(eg, got); err != nil {
			t.Errorf("%+v: an explicit spec.peers.cluster must not be judged by the default: %v", c, err)
		}
	}
}

func TestKubeIDFromUID(t *testing.T) {
	re := regexp.MustCompile(`^[0-9a-f]{6}$`)
	for uid, want := range map[string]string{testKubeUID: testKubeID, "3FA9C1D2-7B1E": testKubeID, "": ""} {
		if got := kubeIDFromUID(uid); got != want {
			t.Errorf("%q: %q, want %q", uid, got, want)
		}
	}
	// not a UUID: still six hex characters, stable, different for different UIDs
	a, b := kubeIDFromUID("kube-system-uid"), kubeIDFromUID("another-uid")
	if !re.MatchString(a) || !re.MatchString(b) || a == b || a != kubeIDFromUID("kube-system-uid") || !re.MatchString(kubeIDFromUID("ab")) {
		t.Fatalf("%q %q", a, b)
	}
}

// holding is an object whose controller was given cluster (status).
func holding(ns, name, uid, created, cluster string) *v1.Egress {
	eg := egressIn(ns, name, uid, created)
	eg.Status = &v1.EgressStatus{Peers: &v1.PeersStatus{Cluster: cluster}}
	return eg
}

func wantCluster(t *testing.T, api *fakeAPI, ns, name, want string) {
	t.Helper()
	got := api.egress(t, ns, name)
	if c := condition(got.Status, v1.CondReconciled); c == nil || c.Status != "True" {
		t.Fatalf("%s/%s: Reconciled %+v", ns, name, c)
	}
	if got.Status.Peers == nil || got.Status.Peers.Cluster != want {
		t.Fatalf("%s/%s: status.peers %+v, want %s", ns, name, got.Status.Peers, want)
	}
	if cm := appliedControllerConfig(t, api, ns, name); !strings.Contains(cm, "cluster: "+want+"\n") {
		t.Fatalf("%s/%s: controller config without cluster %s:\n%s", ns, name, want, cm)
	}
}

// A new object (no status) gets the new default: the cluster identifier of
// this Kubernetes cluster at the end; another Kubernetes cluster gives another
// value for the same namespace and name. The identifier is read once.
func TestNewObjectGetsClusterID(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	api.setKubeSystem(testKubeUID)
	eng.set(engineOK)
	op := newTestOperator(t, api, eng)
	a := egressIn("watari", "watari", "uid-a", "2026-12-10T10:00:00Z")
	b := egressIn("team-b", "watari", "uid-b", "2026-12-10T10:00:01Z")
	c := egressIn("team-c", "watari", "uid-c", "2026-12-10T10:00:02Z")
	c.Spec.Peers.Cluster = "explicit"
	reconcileAll(t, op, api, a, b, c)
	wantCluster(t, api, "watari", "watari", "watari-watari-3fa9c1")
	wantCluster(t, api, "team-b", "watari", "team-b-watari-3fa9c1")
	wantCluster(t, api, "team-c", "watari", "explicit")

	// read once: the same operator keeps its identifier whatever the API says later
	api.setKubeSystem("0b77e4aa-0000-4000-8000-000000000000")
	d := egressIn("team-d", "watari", "uid-d", "2026-12-10T10:00:03Z")
	reconcileAll(t, op, api, d, api.egress(t, "watari", "watari"))
	wantCluster(t, api, "team-d", "watari", "team-d-watari-3fa9c1")
	wantCluster(t, api, "watari", "watari", "watari-watari-3fa9c1")

	// another Kubernetes cluster, the same names
	api2, eng2 := newFakeAPI(t), newFakeEngine(t)
	api2.setKubeSystem("0b77e4aa-0000-4000-8000-000000000000")
	eng2.set(engineOK)
	reconcileAll(t, newTestOperator(t, api2, eng2), api2, egressIn("watari", "watari", "uid-a", "2026-12-10T10:00:00Z"))
	wantCluster(t, api2, "watari", "watari", "watari-watari-0b77e4")

	// with a cluster name the namespace is not read at all
	api3, eng3 := newFakeAPI(t), newFakeEngine(t)
	api3.fail["GET "+kubeSystemPath] = 500
	eng3.set(engineOK)
	named := newTestOperator(t, api3, eng3)
	named.opt.ClusterName = "prod"
	reconcileAll(t, named, api3, egressIn("watari", "watari", "uid-a", "2026-12-10T10:00:00Z"))
	wantCluster(t, api3, "watari", "watari", "prod-watari-watari")
}

// An explicit spec.peers.cluster wins over a held default; removed again, the
// object keeps the cluster it holds (the explicit one: the status is the
// memory). Naming the cluster later moves no running object: only new
// objects get the named form.
func TestHeldDefaultYieldsToSpecOnly(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	api.setKubeSystem(testKubeUID)
	eng.set(engineOK)
	op := newTestOperator(t, api, eng)
	// held without the identifier (given while the operator could not read it)
	a := holding("watari", "watari", "uid-a", "2026-12-10T10:00:00Z", "watari-watari")
	b := holding("team-b", "egress", "uid-b", "2026-12-10T10:00:01Z", "team-b-egress")
	reconcileAll(t, op, api, a, b)
	wantCluster(t, api, "watari", "watari", "watari-watari")
	wantCluster(t, api, "team-b", "egress", "team-b-egress")

	a = api.egress(t, "watari", "watari")
	a.Spec.Peers.Cluster = "explicit"
	reconcileAll(t, op, api, a)
	wantCluster(t, api, "watari", "watari", "explicit")
	a = api.egress(t, "watari", "watari")
	a.Spec.Peers.Cluster = ""
	reconcileAll(t, op, api, a)
	wantCluster(t, api, "watari", "watari", "explicit")

	named := newTestOperator(t, api, eng)
	named.opt.ClusterName = "prod"
	reconcileAll(t, named, api, api.egress(t, "watari", "watari"), api.egress(t, "team-b", "egress"),
		egressIn("team-c", "egress", "uid-c", "2026-12-10T10:00:02Z"))
	wantCluster(t, api, "watari", "watari", "explicit")
	wantCluster(t, api, "team-b", "egress", "team-b-egress")
	wantCluster(t, api, "team-c", "egress", "prod-team-c-egress")
}

// An operator that may not read kube-system (403) works without the
// identifier and says so once. A default given this way stays when the
// permission appears later: the cluster does not change under a working
// controller.
func TestClusterIDForbidden(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	api.setKubeSystem(testKubeUID)
	api.forbid["GET "+kubeSystemPath] = true
	eng.set(engineOK)
	op := newTestOperator(t, api, eng)
	var logs bytes.Buffer
	op.log = slog.New(slog.NewTextHandler(&logs, nil))
	a := egressIn("watari", "watari", "uid-a", "2026-12-10T10:00:00Z")
	b := egressIn("team-b", "watari", "uid-b", "2026-12-10T10:00:01Z")
	reconcileAll(t, op, api, a, b)
	reconcileAll(t, op, api, api.egress(t, "watari", "watari"), api.egress(t, "team-b", "watari"))
	wantCluster(t, api, "watari", "watari", "watari-watari")
	wantCluster(t, api, "team-b", "watari", "team-b-watari")
	if n := strings.Count(logs.String(), "no cluster identifier"); n != 1 {
		t.Fatalf("the log line about the missing identifier: %d times\n%s", n, logs.String())
	}
	if !strings.Contains(logs.String(), "clusterName") || !strings.Contains(logs.String(), "HTTP 403") {
		t.Fatalf("the log line must name the reason and the way out:\n%s", logs.String())
	}

	delete(api.forbid, "GET "+kubeSystemPath)
	allowed := newTestOperator(t, api, eng)
	c := egressIn("team-c", "watari", "uid-c", "2026-12-10T10:00:02Z")
	reconcileAll(t, allowed, api, api.egress(t, "watari", "watari"), api.egress(t, "team-b", "watari"), c)
	wantCluster(t, api, "watari", "watari", "watari-watari")
	wantCluster(t, api, "team-b", "watari", "team-b-watari")
	wantCluster(t, api, "team-c", "watari", "team-c-watari-3fa9c1")
}

// A passing error is not "no identifier": nothing is decided or applied until
// the namespace is read (an expired token, 401, is such an error too).
func TestClusterIDRetried(t *testing.T) {
	for _, code := range []int{500, 401} {
		api, eng := newFakeAPI(t), newFakeEngine(t)
		api.setKubeSystem(testKubeUID)
		api.fail["GET "+kubeSystemPath] = code
		eng.set(engineOK)
		op := newTestOperator(t, api, eng)
		a := egressIn("watari", "watari", "uid-a", "2026-12-10T10:00:00Z")
		api.setEgress(t, a)
		op.cached("watari/watari", api.egress(t, "watari", "watari"))
		for range 2 {
			if _, err := op.reconcile(t.Context(), "watari", "watari"); err == nil || !strings.Contains(err.Error(), "cluster identifier") {
				t.Fatalf("HTTP %d: reconciled without the identifier: %v", code, err)
			}
		}
		if got := api.egress(t, "watari", "watari"); got.Status != nil || len(got.Metadata.Finalizers) != 0 ||
			api.get(nsPath("watari", "", "configmaps", cmName("watari-controller-config"))) != nil {
			t.Fatalf("HTTP %d: something was applied: %+v", code, got)
		}
		delete(api.fail, "GET "+kubeSystemPath)
		reconcileAll(t, op, api, a)
		wantCluster(t, api, "watari", "watari", "watari-watari-3fa9c1")
	}
}

// Coinciding defaults are still caught by the conflict check: "a"/"b-c" and
// "a-b"/"c", "x"/"y-z" and "x-y"/"z", and a
// new object against one that holds the cluster.
func TestDefaultCoincidencesConflict(t *testing.T) {
	conflict := func(t *testing.T, api *fakeAPI, ns, name, other, cluster string) {
		t.Helper()
		got := api.egress(t, ns, name)
		c := condition(got.Status, v1.CondReconciled)
		if c == nil || c.Reason != ReasonPeersClusterConflict || !strings.Contains(c.Message, other) || !strings.Contains(c.Message, cluster+" ") {
			t.Fatalf("%s/%s: %+v", ns, name, c)
		}
		if got.Status.Peers == nil || got.Status.Peers.Cluster != "" || api.get(nsPath(ns, "", "configmaps", cmName(name+"-controller-config"))) != nil {
			t.Fatalf("%s/%s applied despite the conflict: %+v", ns, name, got.Status.Peers)
		}
	}
	for _, uid := range []string{testKubeUID, ""} { // with the identifier and without
		suffix := ""
		api, eng := newFakeAPI(t), newFakeEngine(t)
		if uid != "" {
			api.setKubeSystem(uid)
			suffix = "-" + testKubeID
		}
		eng.set(engineOK)
		op := newTestOperator(t, api, eng)
		reconcileAll(t, op, api,
			egressIn("a", "b-c", "uid-1", "2026-12-10T10:00:00Z"), egressIn("a-b", "c", "uid-2", "2026-12-10T10:00:01Z"),
			egressIn("x", "y-z", "uid-3", "2026-12-10T10:00:02Z"), egressIn("x-y", "z", "uid-4", "2026-12-10T10:00:03Z"))
		wantCluster(t, api, "a", "b-c", "a-b-c"+suffix)
		conflict(t, api, "a-b", "c", "a/b-c", "a-b-c"+suffix)
		wantCluster(t, api, "x", "y-z", "x-y-z"+suffix)
		conflict(t, api, "x-y", "z", "x/y-z", "x-y-z"+suffix)

		// An object that holds "team-f-out": another one asking for that
		// value (explicitly, or by its own default when there is no
		// identifier) does not get it, whatever its age.
		h := holding("watari", "watari", "uid-5", "2026-12-10T10:00:04Z", "team-f-out")
		h.Spec.Peers.Cluster = "team-f-out"
		reconcileAll(t, op, api, h)
		wantCluster(t, api, "watari", "watari", "team-f-out")
		e := egressIn("team-e", "out", "uid-6", "2026-12-01T00:00:00Z")
		e.Spec.Peers.Cluster = "team-f-out"
		f := egressIn("team-f", "out", "uid-7", "2026-12-01T00:00:01Z")
		reconcileAll(t, op, api, e, f)
		conflict(t, api, "team-e", "out", "watari/watari", "team-f-out")
		if uid == "" {
			// (the message names the first object in its way, here team-e/out)
			conflict(t, api, "team-f", "out", "", "team-f-out")
		} else {
			wantCluster(t, api, "team-f", "out", "team-f-out"+suffix)
		}
		// the holder is not disturbed by them
		reconcileAll(t, op, api, api.egress(t, "watari", "watari"))
		wantCluster(t, api, "watari", "watari", "team-f-out")
	}
}

// Deletion releases the cluster the controller was given: the default it
// holds (here without the identifier), not the default a new object would
// get.
func TestFinalizeReleasesHeldCluster(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	api.setKubeSystem(testKubeUID)
	eng.set(engineOK)
	reconcileAll(t, newTestOperator(t, api, eng), api, holding("watari", "watari", "uid-a", "2026-12-10T10:00:00Z", "watari-watari"))
	wantCluster(t, api, "watari", "watari", "watari-watari")
	del := api.egress(t, "watari", "watari")
	ts := "2026-12-10T11:59:00Z"
	del.Metadata.DeletionTimestamp = &ts
	api.setEgress(t, del)
	for _, name := range []string{"", "prod"} { // a restarted operator, then one with a cluster name
		op := newTestOperator(t, api, eng)
		op.opt.ClusterName = name
		eng.set(`{"verdict":"ok","accounts":{"enabled":true,"decommission":false}}`)
		if _, err := op.reconcile(t.Context(), "watari", "watari"); err != nil {
			t.Fatal(err)
		}
		if cm := appliedControllerConfig(t, api, "watari", "watari"); !strings.Contains(cm, "decommission: true") || !strings.Contains(cm, "cluster: watari-watari\n") {
			t.Fatalf("cluster name %q: deletion must release the held cluster:\n%s", name, cm)
		}
	}
}

// The operator read the identifier once and the object holds the default
// with it; then the permission is taken away (or the operator restarts
// without it). The held value stays: the cluster does not move under a
// working controller. A value that only looks similar is not kept.
func TestHeldDefaultWithIDKeptWithoutIdentifier(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	api.setKubeSystem(testKubeUID)
	eng.set(engineOK)
	op := newTestOperator(t, api, eng)
	long := "team-payments-prod"
	reconcileAll(t, op, api, egressIn("watari", "watari", "uid-a", "2026-12-10T10:00:00Z"),
		egressIn(long, "egress-europe", "uid-b", "2026-12-10T10:00:01Z"))
	wantCluster(t, api, "watari", "watari", "watari-watari-"+testKubeID)
	longHeld := api.egress(t, long, "egress-europe").Status.Peers.Cluster
	if longHeld != long+"-egress-europe-"+testKubeID {
		t.Fatalf("long default: %q", longHeld)
	}

	api.forbid["GET "+kubeSystemPath] = true
	denied := newTestOperator(t, api, eng)
	reconcileAll(t, denied, api, api.egress(t, "watari", "watari"), api.egress(t, long, "egress-europe"))
	wantCluster(t, api, "watari", "watari", "watari-watari-"+testKubeID)
	wantCluster(t, api, long, "egress-europe", longHeld)
}

// The default formula changes under a running object (an upgrade of a
// release candidate in place turned "watari-3fa9c1" into
// "watari-watari-3fa9c1"): the object keeps the cluster it holds, whatever
// its form — the controller config is not touched, so nothing has to be
// registered again at the agents and deletion releases the slots it really
// has. Only a recreated object gets the current default.
func TestFormulaChangeKeepsHeldCluster(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	api.setKubeSystem(testKubeUID)
	eng.set(engineOK)
	op := newTestOperator(t, api, eng)
	// held in a form no current formula gives: the old "<name>-<id>"
	old := "watari-" + testKubeID
	reconcileAll(t, op, api, holding("watari", "watari", "uid-a", "2026-12-10T10:00:00Z", old))
	wantCluster(t, api, "watari", "watari", old)
	before := appliedControllerConfig(t, api, "watari", "watari")
	if !strings.Contains(before, "cluster: "+old+"\n") {
		t.Fatalf("controller config:\n%s", before)
	}
	// a restarted operator, also one that names the cluster now
	named := newTestOperator(t, api, eng)
	named.opt.ClusterName = "east"
	reconcileAll(t, named, api, api.egress(t, "watari", "watari"))
	wantCluster(t, api, "watari", "watari", old)
	if got := appliedControllerConfig(t, api, "watari", "watari"); got != before {
		t.Fatalf("the controller config changed:\n%s", got)
	}
	// deletion releases the held cluster
	del := api.egress(t, "watari", "watari")
	ts := "2026-12-10T11:59:00Z"
	del.Metadata.DeletionTimestamp = &ts
	api.setEgress(t, del)
	eng.set(`{"verdict":"ok","accounts":{"enabled":true,"decommission":false}}`)
	if _, err := named.reconcile(t.Context(), "watari", "watari"); err != nil {
		t.Fatal(err)
	}
	if cm := appliedControllerConfig(t, api, "watari", "watari"); !strings.Contains(cm, "decommission: true") || !strings.Contains(cm, "cluster: "+old+"\n") {
		t.Fatalf("deletion must release the held cluster:\n%s", cm)
	}
	// a new object gets the current default
	reconcileAll(t, named, api, egressIn("team-b", "egress", "uid-b", "2026-12-10T10:00:01Z"))
	wantCluster(t, api, "team-b", "egress", "east-team-b-egress")
}

// "Forbidden" is not for ever: the operator asks for the identifier again
// every kubeIDRetry (not on every reconciliation) and says "no identifier"
// once.
func TestClusterIDForbiddenRetried(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	api.setKubeSystem(testKubeUID)
	api.forbid["GET "+kubeSystemPath] = true
	op := newTestOperator(t, api, eng)
	var logs bytes.Buffer
	op.log = slog.New(slog.NewTextHandler(&logs, nil))
	now := op.now()
	op.now = func() time.Time { return now }
	resolve := func() string {
		t.Helper()
		if err := op.resolveKubeID(t.Context()); err != nil {
			t.Fatal(err)
		}
		return op.kubeID()
	}
	if id := resolve(); id != "" {
		t.Fatalf("identifier despite 403: %q", id)
	}
	now = now.Add(kubeIDRetry)
	if id := resolve(); id != "" { // asked again, still forbidden
		t.Fatalf("identifier despite 403: %q", id)
	}
	if n := strings.Count(logs.String(), "no cluster identifier"); n != 1 {
		t.Fatalf("the log line about the missing identifier: %d times", n)
	}
	api.mu.Lock()
	delete(api.forbid, "GET "+kubeSystemPath)
	api.mu.Unlock()
	if id := resolve(); id != "" {
		t.Fatalf("asked again before kubeIDRetry passed: %q", id)
	}
	now = now.Add(kubeIDRetry)
	if id := resolve(); id != testKubeID {
		t.Fatalf("identifier after the permission was given: %q, want %q", id, testKubeID)
	}
}

// A default peers cluster longer than the agent allows is not shortened: the
// object is not applied (InvalidSpec naming spec.peers.cluster and the
// value), and an explicit spec.peers.cluster makes it work. Deleted while it
// was never applied, it goes at once: there is nothing to release.
func TestDefaultPeersClusterTooLong(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	api.setKubeSystem(testKubeUID)
	eng.set(engineOK)
	op := newTestOperator(t, api, eng)
	const ns, name = "team-payments-production", "egress-europe"
	reconcileAll(t, op, api, egressIn(ns, name, "uid-a", "2026-12-10T10:00:00Z"))
	got := api.egress(t, ns, name)
	c := condition(got.Status, v1.CondReconciled)
	want := ns + "-" + name + "-" + testKubeID
	if c == nil || c.Status != "False" || c.Reason != ReasonInvalidSpec || !strings.Contains(c.Message, "spec.peers.cluster") || !strings.Contains(c.Message, want) {
		t.Fatalf("Reconciled: %+v", c)
	}
	if api.get(nsPath(ns, "", "configmaps", cmName(name+"-controller-config"))) != nil || (got.Status.Peers != nil && got.Status.Peers.Cluster != "") {
		t.Fatalf("applied with a cluster the agent refuses: %+v", got.Status.Peers)
	}

	got.Spec.Peers.Cluster = "payments-eu"
	reconcileAll(t, op, api, got)
	wantCluster(t, api, ns, name, "payments-eu")

	// never applied, then deleted: no wait for a controller that never ran
	other := egressIn(ns, "egress-america", "uid-b", "2026-12-10T10:00:01Z")
	reconcileAll(t, op, api, other)
	del := api.egress(t, ns, "egress-america")
	ts := op.now().Format(time.RFC3339)
	del.Metadata.DeletionTimestamp = &ts
	api.setEgress(t, del)
	if after, err := op.reconcile(t.Context(), ns, "egress-america"); err != nil || after != 0 {
		t.Fatalf("deletion waits: %v %v", after, err)
	}
	if fin := api.egress(t, ns, "egress-america").Metadata.Finalizers; len(fin) != 0 {
		t.Fatalf("finalizer kept: %v", fin)
	}
}
