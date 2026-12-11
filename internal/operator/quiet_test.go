package operator

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/kube"
)

const dsFive = `{"verdict":"ok","reason":"all good","issues":[],
 "summary":{"instances_expected":5,"instances_visible":5,"instances_ready":5},
 "accounts":{"enabled":true,"servers":1,"servers_reachable":1,"client_key_fingerprint":"sha256:abc"},
 "scaling":{"mode":"daemonset","requested":null}}`

const dsStarting = `{"verdict":"unknown","reason":"the instance poll has not completed even once yet",
 "issues":[{"severity":"unknown","kind":"no_poll_yet","text":"the instance poll has not completed even once yet"}],
 "summary":{"instances_expected":0,"instances_visible":0,"instances_ready":0},"scaling":{"mode":"daemonset"}}`

func dsEnv(t *testing.T) *startEnv {
	t.Helper()
	e := newStartEnv(t)
	eg := sampleEgress()
	eg.Spec.Copies.Mode, eg.Spec.Copies.Count = "daemonset", 0
	eg.Spec.Peers.ClientSecretName = ""
	e.api.setEgress(t, eg)
	return e
}

func minAvailable(t *testing.T, api *fakeAPI) any {
	t.Helper()
	pdb := api.get(path("policy", "poddisruptionbudgets", "egress"))
	if pdb == nil {
		t.Fatal("no PodDisruptionBudget of the instances")
	}
	return pdb["spec"].(map[string]any)["minAvailable"]
}

// daemonset mode: the budget of the instances is "expected - 1" by the
// controller's number. A controller that is not reachable or has just
// started does not know the number; the budget keeps the last known one
// (also across an operator restart: from the object status) instead of
// dropping to 1.
func TestInstancePDBKeptWhileControllerSilent(t *testing.T) {
	e := dsEnv(t)
	e.step(dsFive)
	e.step(dsFive) // the first reconciliation applies before the report is known to the PDB
	if got := minAvailable(t, e.api); got != float64(4) {
		t.Fatalf("with a live controller: minAvailable %v, want 4", got)
	}
	for _, tt := range []struct{ name, report string }{{"controller unreachable", ""}, {"controller just started", dsStarting}} {
		e.step(tt.report)
		if got := minAvailable(t, e.api); got != float64(4) {
			t.Fatalf("%s: minAvailable %v, want 4 kept", tt.name, got)
		}
	}
	// A new operator process (nothing in memory), the controller still silent.
	op2 := New(e.api.client(t), e.op.opt)
	op2.synced[""] = true
	e.op = op2
	e.step("")
	if got := minAvailable(t, e.api); got != float64(4) {
		t.Fatalf("after an operator restart with the controller unreachable: minAvailable %v, want 4 kept", got)
	}
	e.add(2 * controllerQuietHold) // also after the hold of the state is over
	e.step("")
	if got := minAvailable(t, e.api); got != float64(4) {
		t.Fatalf("controller unreachable for long: minAvailable %v, want 4 kept", got)
	}
}

// While the controller is silent, what only it tells about the peers stays
// in the status (servers, reachable servers, the client key fingerprint).
func TestPeersStatusKeptWhileControllerSilent(t *testing.T) {
	e := dsEnv(t)
	st := e.step(dsFive)
	if st.Peers == nil || st.Peers.Servers != 1 || st.Peers.ServersReachable != 1 || st.Peers.ClientKeyFingerprint != "sha256:abc" {
		t.Fatalf("status.peers with a live controller: %+v", st.Peers)
	}
	check := func(when string, st *v1.EgressStatus) {
		t.Helper()
		if st.Peers == nil || st.Peers.Servers != 1 || st.Peers.ServersReachable != 1 || st.Peers.ClientKeyFingerprint != "sha256:abc" {
			t.Fatalf("%s: status.peers %+v", when, st.Peers)
		}
	}
	check("controller unreachable (hold)", e.step(""))
	check("controller just started (hold)", e.step(dsStarting))
	e.add(2 * controllerQuietHold)
	check("controller unreachable (after the hold)", e.step(""))
}

// A generated Secret deleted by hand is created again within secretRecheck,
// not only after an operator restart; while it exists, nothing is created
// and no event is written.
func TestGeneratedSecretRecreated(t *testing.T) {
	e := dsEnv(t)
	sec := path("", "secrets", "egress-peers-client")
	e.step(dsFive)
	if e.api.get(sec) == nil {
		t.Fatal("client key pair Secret not created")
	}
	keyEvents := func() int {
		e.api.mu.Lock()
		defer e.api.mu.Unlock()
		n := 0
		for _, ev := range e.api.events {
			if ev["reason"] == ReasonClientKeyGenerated {
				n++
			}
		}
		return n
	}
	e.add(2 * secretRecheck)
	e.step(dsFive)
	if n := keyEvents(); n != 1 {
		t.Fatalf("the existing Secret was announced again: %d events", n)
	}
	e.api.mu.Lock()
	delete(e.api.objs, sec)
	e.api.mu.Unlock()
	e.step(dsFive)
	if e.api.get(sec) != nil {
		t.Fatal("checked again before secretRecheck passed")
	}
	e.add(secretRecheck)
	e.step(dsFive)
	if e.api.get(sec) == nil {
		t.Fatal("deleted Secret not created again")
	}
	if n := keyEvents(); n != 2 {
		t.Fatalf("a new key pair must be announced: %d events", n)
	}
}

// A status write that fails with 409 is repeated on the next reconciliation;
// the events about the change are written once, with the write that went
// through.
func TestEventsAfterStatusWrite(t *testing.T) {
	e := dsEnv(t)
	e.step(dsFive)
	before := e.events()
	e.api.mu.Lock()
	e.api.fail["PUT "+egressPath("egress", "egress", "status")] = http.StatusConflict
	e.api.mu.Unlock()
	degraded := `{"verdict":"degraded","reason":"egress-1 is not ready","issues":[{"severity":"degraded","kind":"instance_not_ready","text":"egress-1 is not ready"}],
 "summary":{"instances_expected":5,"instances_visible":5,"instances_ready":4},"scaling":{"mode":"daemonset"}}`
	for range 3 {
		e.step(degraded)
	}
	if got := e.events(); !slices.Equal(got, before) {
		t.Fatalf("events written although the status was not: %v", got[len(before):])
	}
	e.api.mu.Lock()
	delete(e.api.fail, "PUT "+egressPath("egress", "egress", "status"))
	e.api.mu.Unlock()
	e.step(degraded)
	if got := e.events(); len(got) != len(before)+1 || got[len(got)-1] != "Warning/InstanceNotReady" {
		t.Fatalf("events after the status was written: %v", got[len(before):])
	}
}

// /readyz answers 503 until the Egress kind can be listed (the CRD is not
// installed: 404), and 200 after the first successful list.
func TestReadyAfterFirstList(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	coll := kube.Path(v1.Group, v1.Version, "", v1.Plural, "")
	api.mu.Lock()
	api.fail["GET "+coll] = http.StatusNotFound
	api.mu.Unlock()
	srv := httptest.NewServer(op.Handler())
	defer srv.Close()
	ready := func() int {
		resp, err := http.Get(srv.URL + "/readyz") //nolint:gosec,noctx // the test server's address
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	go op.probeReady(t.Context())
	time.Sleep(200 * time.Millisecond)
	if c := ready(); c != http.StatusServiceUnavailable {
		t.Fatalf("ready although Egress objects cannot be listed: %d", c)
	}
	api.mu.Lock()
	delete(api.fail, "GET "+coll)
	api.mu.Unlock()
	end := time.Now().Add(10 * time.Second)
	for ready() != http.StatusOK {
		if time.Now().After(end) {
			t.Fatal("not ready after the list succeeded")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
