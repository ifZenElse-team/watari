package operator

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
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

// oldDefault is the default peers cluster of the releases before the cluster
// identifier, written out independently of the code: legacyPeersCluster must
// give exactly this for ever.
func oldDefault(ns, name string) string {
	s := strings.ToLower(ns + "-" + strings.ReplaceAll(name, ".", "-"))
	if len(s) <= 40 {
		return s
	}
	h := sha256.Sum256([]byte(ns + "/" + name))
	return strings.TrimRight(s[:33], "-") + "-" + hex.EncodeToString(h[:3])
}

// The previous default is frozen, and an object whose namespace and name
// differ gets the same value from the new formula when there is neither a
// cluster name nor an identifier.
func TestLegacyPeersClusterFrozen(t *testing.T) {
	for in, want := range map[[2]string]string{
		{"watari", "watari"}: "watari-watari",
		{"egress", "egress"}: "egress-egress",
		{"Team-A", "out.eu"}: "team-a-out-eu",
		{"team-a", "egress"}: "team-a-egress",
		{"a-very-long-namespace-name-for-the-team", "egress-europe-primary"}: "a-very-long-namespace-name-for-th-" +
			func() string {
				h := sha256.Sum256([]byte("a-very-long-namespace-name-for-the-team/egress-europe-primary"))
				return hex.EncodeToString(h[:3])
			}(),
	} {
		if got := legacyPeersCluster(in[0], in[1]); got != want {
			t.Errorf("%v: %q, want %q", in, got, want)
		}
	}
	const long = "a-very-long-namespace-name-for-the-team"
	for _, p := range [][2]string{{"watari", "watari"}, {"Team-A", "out.eu"}, {long, "egress-europe-primary"},
		{strings.Repeat("n", 32) + "-", "x-long-name"}, {strings.Repeat("x", 41), strings.Repeat("x", 41)}} {
		if got, want := legacyPeersCluster(p[0], p[1]), oldDefault(p[0], p[1]); got != want {
			t.Errorf("%v: %q, was %q", p, got, want)
		}
		if p[0] == p[1] {
			continue
		}
		if got, want := defaultPeersCluster("", "", p[0], p[1]), oldDefault(p[0], p[1]); got != want {
			t.Errorf("%v without a cluster name and an identifier: %q, was %q", p, got, want)
		}
	}
}

// The default with the cluster identifier: no doubled name, the identifier
// at the end, also after the shortening; with a cluster name the identifier
// is not used.
func TestDefaultPeersClusterWithID(t *testing.T) {
	re := regexp.MustCompile(`^[a-z0-9-]{1,40}$`)
	for _, c := range []struct{ cn, id, ns, name, want string }{
		{"", testKubeID, "watari", "watari", "watari-3fa9c1"},
		{"", testKubeID, "team-a", "watari", "team-a-watari-3fa9c1"},
		{"", testKubeID, "team-a", "out.eu", "team-a-out-eu-3fa9c1"},
		{"", "", "watari", "watari", "watari"},
		{"", "", "team-a", "watari", "team-a-watari"},
		{"prod", testKubeID, "watari", "watari", "prod-watari"},
		{"prod", "", "team-a", "watari", "prod-team-a-watari"},
		// exactly at the limit: not shortened
		{"", testKubeID, "n", strings.Repeat("a", 31), "n-" + strings.Repeat("a", 31) + "-3fa9c1"},
		{"", testKubeID, strings.Repeat("a", 33), strings.Repeat("a", 33), strings.Repeat("a", 33) + "-3fa9c1"},
		{strings.Repeat("c", 20), "", strings.Repeat("a", 19), strings.Repeat("a", 19), strings.Repeat("c", 20) + "-" + strings.Repeat("a", 19)},
	} {
		got := defaultPeersCluster(c.cn, c.id, c.ns, c.name)
		if got != c.want || !re.MatchString(got) {
			t.Errorf("%+v: %q", c, got)
		}
	}
	const ns = "a-very-long-namespace-name-for-the-team"
	seen := map[string]bool{}
	for _, c := range []struct{ cn, id, ns, name string }{
		{"", testKubeID, ns, "egress-europe-primary"},
		{"", testKubeID, ns, "egress-europe-secondary"},
		{"", "0b77e4", ns, "egress-europe-primary"}, // another Kubernetes cluster
		{"", testKubeID, ns, ns},                    // namespace == name, one over the limit
		{"", "", ns, "egress-europe-primary"},
		{"", "", strings.Repeat("x", 41), strings.Repeat("x", 41)},
		{"east", testKubeID, ns, "egress-europe-primary"},
		{strings.Repeat("c", 20), testKubeID, ns, "egress-europe-primary"},
	} {
		got := defaultPeersCluster(c.cn, c.id, c.ns, c.name)
		if !re.MatchString(got) || len(got) < 38 {
			t.Errorf("%+v: %q (%d)", c, got, len(got))
		}
		switch {
		case c.cn != "":
			if !strings.HasPrefix(got, c.cn+"-a-very") || strings.HasSuffix(got, "-"+c.id) {
				t.Errorf("%+v: the cluster name must survive and the identifier must not be added: %q", c, got)
			}
		case c.id != "":
			if !strings.HasSuffix(got, "-"+c.id) || !strings.HasPrefix(got, "a-very-long-namespace") {
				t.Errorf("%+v: the identifier and a readable start must survive: %q", c, got)
			}
		}
		if seen[got] {
			t.Errorf("%+v: the same default as another case: %q", c, got)
		}
		seen[got] = true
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

func heldLegacy(ns, name, uid, created string) *v1.Egress {
	eg := egressIn(ns, name, uid, created)
	eg.Status = &v1.EgressStatus{Peers: &v1.PeersStatus{Cluster: legacyPeersCluster(ns, name)}}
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
	wantCluster(t, api, "watari", "watari", "watari-3fa9c1")
	wantCluster(t, api, "team-b", "watari", "team-b-watari-3fa9c1")
	wantCluster(t, api, "team-c", "watari", "explicit")

	// read once: the same operator keeps its identifier whatever the API says later
	api.setKubeSystem("0b77e4aa-0000-4000-8000-000000000000")
	d := egressIn("team-d", "watari", "uid-d", "2026-12-10T10:00:03Z")
	reconcileAll(t, op, api, d, api.egress(t, "watari", "watari"))
	wantCluster(t, api, "team-d", "watari", "team-d-watari-3fa9c1")
	wantCluster(t, api, "watari", "watari", "watari-3fa9c1")

	// another Kubernetes cluster, the same names
	api2, eng2 := newFakeAPI(t), newFakeEngine(t)
	api2.setKubeSystem("0b77e4aa-0000-4000-8000-000000000000")
	eng2.set(engineOK)
	reconcileAll(t, newTestOperator(t, api2, eng2), api2, egressIn("watari", "watari", "uid-a", "2026-12-10T10:00:00Z"))
	wantCluster(t, api2, "watari", "watari", "watari-0b77e4")

	// with a cluster name the namespace is not read at all
	api3, eng3 := newFakeAPI(t), newFakeEngine(t)
	api3.fail["GET "+kubeSystemPath] = 500
	eng3.set(engineOK)
	named := newTestOperator(t, api3, eng3)
	named.opt.ClusterName = "prod"
	reconcileAll(t, named, api3, egressIn("watari", "watari", "uid-a", "2026-12-10T10:00:00Z"))
	wantCluster(t, api3, "watari", "watari", "prod-watari")
}

// An existing installation does not change: an object that holds the previous
// default keeps it through an upgrade and operator restarts, although the
// operator now knows the cluster identifier. An explicit spec.peers.cluster
// wins; so does naming the cluster (which also drops the doubled name).
func TestLegacyDefaultKept(t *testing.T) {
	const long = "a-very-long-namespace-name-for-the-team"
	api, eng := newFakeAPI(t), newFakeEngine(t)
	api.setKubeSystem(testKubeUID)
	eng.set(engineOK)
	a := heldLegacy("watari", "watari", "uid-a", "2026-12-10T10:00:00Z")
	b := heldLegacy("team-b", "egress", "uid-b", "2026-12-10T10:00:01Z")
	c := heldLegacy(long, "egress-europe-primary", "uid-c", "2026-12-10T10:00:02Z")
	longLegacy := legacyPeersCluster(long, "egress-europe-primary")
	for range 2 { // the upgrade, then a restart
		reconcileAll(t, newTestOperator(t, api, eng), api, a, b, c)
		wantCluster(t, api, "watari", "watari", "watari-watari")
		wantCluster(t, api, "team-b", "egress", "team-b-egress")
		wantCluster(t, api, long, "egress-europe-primary", longLegacy)
		a, b, c = api.egress(t, "watari", "watari"), api.egress(t, "team-b", "egress"), api.egress(t, long, "egress-europe-primary")
	}
	// a new object next to them gets the new default
	n := egressIn("team-n", "team-n", "uid-n", "2026-12-10T10:00:03Z")
	op := newTestOperator(t, api, eng)
	reconcileAll(t, op, api, a, b, c, n)
	wantCluster(t, api, "team-n", "team-n", "team-n-3fa9c1")
	wantCluster(t, api, "watari", "watari", "watari-watari")

	// spec.peers.cluster added to an object that holds the previous default
	a = api.egress(t, "watari", "watari")
	a.Spec.Peers.Cluster = "explicit"
	reconcileAll(t, op, api, a)
	wantCluster(t, api, "watari", "watari", "explicit")
	// ...and removed again: the object no longer holds a default, so it gets
	// the current one
	a = api.egress(t, "watari", "watari")
	a.Spec.Peers.Cluster = ""
	reconcileAll(t, op, api, a)
	wantCluster(t, api, "watari", "watari", "watari-3fa9c1")

	// the cluster gets a name: every default moves to the named form
	named := newTestOperator(t, api, eng)
	named.opt.ClusterName = "prod"
	reconcileAll(t, named, api, api.egress(t, "watari", "watari"), api.egress(t, "team-b", "egress"))
	wantCluster(t, api, "watari", "watari", "prod-watari")
	wantCluster(t, api, "team-b", "egress", "prod-team-b-egress")

	api2, eng2 := newFakeAPI(t), newFakeEngine(t)
	api2.setKubeSystem(testKubeUID)
	eng2.set(engineOK)
	named2 := newTestOperator(t, api2, eng2)
	named2.opt.ClusterName = "prod"
	reconcileAll(t, named2, api2, heldLegacy("watari", "watari", "uid-a", "2026-12-10T10:00:00Z"))
	wantCluster(t, api2, "watari", "watari", "prod-watari")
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
	wantCluster(t, api, "watari", "watari", "watari")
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
	wantCluster(t, api, "watari", "watari", "watari")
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
		wantCluster(t, api, "watari", "watari", "watari-3fa9c1")
	}
}

// Coinciding defaults are still caught by the conflict check: "a"/"b-c" and
// "a-b"/"c", "x"/"y" and "x-y"/"x-y" (a namespace named as the object gives
// the name alone), and a new object against one that holds a previous
// default.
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
			egressIn("x", "y", "uid-3", "2026-12-10T10:00:02Z"), egressIn("x-y", "x-y", "uid-4", "2026-12-10T10:00:03Z"))
		wantCluster(t, api, "a", "b-c", "a-b-c"+suffix)
		conflict(t, api, "a-b", "c", "a/b-c", "a-b-c"+suffix)
		wantCluster(t, api, "x", "y", "x-y"+suffix)
		conflict(t, api, "x-y", "x-y", "x/y", "x-y"+suffix)

		// An object that holds the previous default "watari-watari": another
		// one asking for that value (explicitly, or by its own default when
		// there is no identifier) does not get it, whatever its age.
		reconcileAll(t, op, api, heldLegacy("watari", "watari", "uid-5", "2026-12-10T10:00:04Z"))
		wantCluster(t, api, "watari", "watari", "watari-watari")
		e := egressIn("team-e", "out", "uid-6", "2026-12-01T00:00:00Z")
		e.Spec.Peers.Cluster = "watari-watari"
		f := egressIn("watari-watari", "watari-watari", "uid-7", "2026-12-01T00:00:01Z")
		reconcileAll(t, op, api, e, f)
		conflict(t, api, "team-e", "out", "watari/watari", "watari-watari")
		if uid == "" {
			// (the message names the first object in its way, here team-e/out)
			conflict(t, api, "watari-watari", "watari-watari", "", "watari-watari")
		} else {
			wantCluster(t, api, "watari-watari", "watari-watari", "watari-watari"+suffix)
		}
		// the holder is not disturbed by them
		reconcileAll(t, op, api, api.egress(t, "watari", "watari"))
		wantCluster(t, api, "watari", "watari", "watari-watari")
	}
}

// Deletion releases the cluster the controller was given: the previous
// default an object holds, not the default a new object would get.
func TestFinalizeReleasesHeldLegacy(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	api.setKubeSystem(testKubeUID)
	eng.set(engineOK)
	reconcileAll(t, newTestOperator(t, api, eng), api, heldLegacy("watari", "watari", "uid-a", "2026-12-10T10:00:00Z"))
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
	long := "a-very-long-namespace-name-for-the-team"
	reconcileAll(t, op, api, egressIn("watari", "watari", "uid-a", "2026-12-10T10:00:00Z"),
		egressIn(long, "egress-europe-primary", "uid-b", "2026-12-10T10:00:01Z"))
	wantCluster(t, api, "watari", "watari", "watari-"+testKubeID)
	longHeld := api.egress(t, long, "egress-europe-primary").Status.Peers.Cluster
	if !strings.HasSuffix(longHeld, "-"+testKubeID) {
		t.Fatalf("long default: %q", longHeld)
	}

	api.forbid["GET "+kubeSystemPath] = true
	denied := newTestOperator(t, api, eng)
	reconcileAll(t, denied, api, api.egress(t, "watari", "watari"), api.egress(t, long, "egress-europe-primary"))
	wantCluster(t, api, "watari", "watari", "watari-"+testKubeID)
	wantCluster(t, api, long, "egress-europe-primary", longHeld)

	for held, want := range map[string]bool{
		"watari-3fa9c1": true, "watari-000000": true,
		"watari-3fa9c": false, "watari-3fa9cz": false, "other-3fa9c1": false, "watari3fa9c1": false, "3fa9c1": false,
	} {
		if got := heldDefaultWithID(held, "watari", "watari"); got != want {
			t.Errorf("heldDefaultWithID(%q) = %v, want %v", held, got, want)
		}
	}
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
