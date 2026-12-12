package operator

import (
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
)

// A server removed from spec.servers (#43): status.peers.leaving,
// accounts.leaving in the controller configuration, the events.

const vpn3URL = "https://vpn-3.example.com:7443"

// twoAgents is the sample object with a second managed server, vpn-3.
func twoAgents() *v1.Egress {
	eg := sampleEgress()
	eg.Spec.Servers = append(eg.Spec.Servers, v1.ServerSpec{Name: "vpn-3", Endpoint: "vpn-3.example.com",
		ServerPublicKey: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbA=", Country: "NL",
		Agent: &v1.AgentSpec{URL: vpn3URL, ServerName: "vpn-3.example.com", Pins: []string{"sha256:BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBA="}}})
	v1.Default(&eg.Spec)
	return eg
}

// engineTwo is the controller's report for twoAgents: slots at both agents.
const engineTwo = `{"verdict":"ok","reason":"all good","changing":false,"issues":[],
 "summary":{"instances_expected":3,"instances_visible":3,"instances_ready":3},
 "upstreams":[{"name":"vpn-1","state":"healthy","healthy_instances":3,"total_instances":3,"agent":{"reachable":true,"slots":3}},
  {"name":"vpn-3","state":"healthy","healthy_instances":3,"total_instances":3,"agent":{"reachable":true,"slots":3}}],
 "accounts":{"enabled":true,"servers":2,"servers_reachable":2,"client_key_fingerprint":"sha256:abc","leaving":[]},
 "scaling":{"mode":"fixed"},"rollout":{"phase":"idle"}}`

// engineLeaving is the report while vpn-3 is leaving: a planned change,
// verdict ok; released: the controller reports the release.
func engineLeaving(released bool) string {
	r := `{"verdict":"ok","reason":"all good (changing)","changing":true,"issues":[],
 "summary":{"instances_expected":3,"instances_visible":3,"instances_ready":3},
 "upstreams":[{"name":"vpn-1","state":"healthy","healthy_instances":3,"total_instances":3,"agent":{"reachable":true,"slots":3}}],
 "accounts":{"enabled":true,"servers":1,"servers_reachable":1,"client_key_fingerprint":"sha256:abc",
  "leaving":[{"upstream":"vpn-3","slots":3,"released":false,"text":"vpn-3: 3 slots to release once the instances stop using the server"}]},
 "planned":{"changes":[{"kind":"server_removed","text":"vpn-3 is being removed (10s): waiting"}]},
 "scaling":{"mode":"fixed"},"rollout":{"phase":"idle"}}`
	if released {
		r = strings.Replace(r, `"slots":3,"released":false,"text":"vpn-3: 3 slots to release once the instances stop using the server"`,
			`"slots":0,"released":true,"outcome":"released","text":"vpn-3: no slots of demo are left at its agent"`, 1)
		r = strings.Replace(r, `"changing":true`, `"changing":false`, 1)
	}
	return r
}

type leavingFixture struct {
	t   *testing.T
	api *fakeAPI
	eng *fakeEngine
	op  *Operator
	now time.Time
}

// newLeavingFixture: a working object with vpn-1 and vpn-3, slots held at both.
func newLeavingFixture(t *testing.T) *leavingFixture {
	f := &leavingFixture{t: t, api: newFakeAPI(t), eng: newFakeEngine(t), now: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
	f.op = f.operator()
	f.api.setEgress(t, twoAgents())
	f.eng.set(engineTwo)
	f.reconcile()
	f.reconcile()
	if got := f.egress().Status.Peers.SlotsHeldAt; !slices.Equal(got, []string{"vpn-1", "vpn-3"}) {
		t.Fatalf("slotsHeldAt: %v", got)
	}
	return f
}

func (f *leavingFixture) operator() *Operator {
	op := newTestOperator(f.t, f.api, f.eng)
	op.now = func() time.Time { return f.now }
	return op
}

func (f *leavingFixture) reconcile() {
	f.t.Helper()
	if _, err := f.op.reconcile(f.t.Context(), "egress", "egress"); err != nil {
		f.t.Fatal(err)
	}
}

func (f *leavingFixture) egress() *v1.Egress { return f.api.egress(f.t, "egress", "egress") }

// edit changes the spec of the stored object (its status stays).
func (f *leavingFixture) edit(fn func(eg *v1.Egress)) {
	eg := f.egress()
	fn(eg)
	eg.Metadata.Generation++
	f.api.setEgress(f.t, eg)
}

func removeVPN3(eg *v1.Egress) {
	eg.Spec.Servers = slices.DeleteFunc(eg.Spec.Servers, func(s v1.ServerSpec) bool { return s.Name == "vpn-3" })
}

func (f *leavingFixture) controllerConfig() string {
	return f.api.get(path("", "configmaps", cmName("egress-controller-config")))["data"].(map[string]any)["controller.yaml"].(string)
}

func (f *leavingFixture) copiesConfig() string {
	return f.api.get(path("", "configmaps", cmName("egress-config")))["data"].(map[string]any)["config.yaml"].(string)
}

// events of a reason: their messages.
func (f *leavingFixture) events(reason string) []string {
	f.api.mu.Lock()
	defer f.api.mu.Unlock()
	var out []string
	for _, e := range f.api.events {
		if e["reason"] == reason {
			m, _ := e["message"].(string)
			out = append(out, m)
		}
	}
	return out
}

func (f *leavingFixture) warnings() []string {
	f.api.mu.Lock()
	defer f.api.mu.Unlock()
	var out []string
	for _, e := range f.api.events {
		if e["type"] == "Warning" {
			out = append(out, e["reason"].(string))
		}
	}
	return out
}

// Removed: remembered in the status with its agent, rendered as leaving in
// the controller configuration (not in the instances'), one SlotsReleasing;
// the controller reports the release: dropped, one SlotsReleased, no
// Warning; the verdict stays ok throughout.
func TestServerRemovedReleased(t *testing.T) {
	f := newLeavingFixture(t)
	f.edit(removeVPN3)
	f.reconcile()
	st := f.egress().Status
	if len(st.Peers.Leaving) != 1 {
		t.Fatalf("status.peers.leaving: %+v", st.Peers.Leaving)
	}
	l := st.Peers.Leaving[0]
	if l.Server != "vpn-3" || l.AgentURL != vpn3URL || l.ServerName != "vpn-3.example.com" || len(l.Pins) != 1 || l.Since != "2026-12-10T12:00:00Z" {
		t.Fatalf("leaving entry: %+v", l)
	}
	cfg := f.controllerConfig()
	if !strings.Contains(cfg, "leaving:") || !strings.Contains(cfg, vpn3URL) || !strings.Contains(cfg, "held: true") ||
		!strings.Contains(cfg, "since: \"2026-12-10T12:00:00Z\"") {
		t.Fatalf("controller config:\n%s", cfg)
	}
	if strings.Contains(f.copiesConfig(), "vpn-3") {
		t.Fatalf("vpn-3 still in the instances' configuration:\n%s", f.copiesConfig())
	}
	if ev := f.events(ReasonSlotsReleasing); len(ev) != 1 || !strings.Contains(ev[0], "vpn-3") {
		t.Fatalf("SlotsReleasing: %v", ev)
	}

	f.eng.set(engineLeaving(false))
	f.now = f.now.Add(30 * time.Second)
	f.reconcile()
	st = f.egress().Status
	if st.Verdict != "ok" || !slices.Contains(st.Peers.SlotsHeldAt, "vpn-3") || len(st.Peers.Leaving) != 1 {
		t.Fatalf("while releasing: verdict %s, held %v, leaving %+v", st.Verdict, st.Peers.SlotsHeldAt, st.Peers.Leaving)
	}
	if c := condition(st, v1.CondProgressing); c == nil || c.Reason != ReasonChangeInProgress || !strings.Contains(c.Message, "vpn-3") {
		t.Fatalf("Progressing: %+v", c)
	}
	if atTarget(st) {
		t.Fatal("at target while a server is leaving: the status would not follow the release")
	}
	if n := len(f.events(ReasonSlotsReleasing)); n != 1 {
		t.Fatalf("SlotsReleasing written %d times", n)
	}

	f.eng.set(engineLeaving(true))
	f.reconcile()
	st = f.egress().Status
	if len(st.Peers.Leaving) != 0 || slices.Contains(st.Peers.SlotsHeldAt, "vpn-3") || st.Verdict != "ok" {
		t.Fatalf("after the release: leaving %+v, held %v, verdict %s", st.Peers.Leaving, st.Peers.SlotsHeldAt, st.Verdict)
	}
	if ev := f.events(ReasonSlotsReleased); len(ev) != 1 || !strings.Contains(ev[0], "vpn-3") || !strings.Contains(ev[0], "no slots of demo") {
		t.Fatalf("SlotsReleased: %v", ev)
	}
	if cfg := f.controllerConfig(); strings.Contains(cfg, "leaving:") {
		t.Fatalf("still leaving in the controller config:\n%s", cfg)
	}
	f.reconcile()
	if w := f.warnings(); len(w) != 0 {
		t.Fatalf("Warning events: %v", w)
	}
	if n := len(f.events(ReasonSlotsReleased)); n != 1 {
		t.Fatalf("SlotsReleased written %d times", n)
	}
}

// A controller older than 1.9.0 ignores accounts.leaving and reports
// nothing about it: the release is waited for up to spec.deletion.timeout,
// then the Warning names the server, the slots that may be left and the
// command.
func TestServerRemovedOldControllerTimeout(t *testing.T) {
	f := newLeavingFixture(t)
	old := strings.Replace(engineTwo, `,"leaving":[]`, "", 1)
	f.eng.set(old)
	f.edit(removeVPN3)
	f.reconcile()
	f.now = f.now.Add(4 * time.Minute)
	f.reconcile()
	if len(f.egress().Status.Peers.Leaving) != 1 || len(f.warnings()) != 0 {
		t.Fatalf("within the timeout: %+v, warnings %v", f.egress().Status.Peers.Leaving, f.warnings())
	}
	f.now = f.now.Add(2 * time.Minute)
	f.reconcile()
	st := f.egress().Status
	if len(st.Peers.Leaving) != 0 {
		t.Fatalf("still leaving after the timeout: %+v", st.Peers.Leaving)
	}
	ev := f.events(ReasonSlotsReleaseTimeout)
	if len(ev) != 1 {
		t.Fatalf("SlotsReleaseTimeout: %v", ev)
	}
	for _, want := range []string{"vpn-3", "older than 1.9.0", "runuser -u bannin -- bannin delete -cluster demo -yes"} {
		if !strings.Contains(ev[0], want) {
			t.Fatalf("timeout event without %q: %q", want, ev[0])
		}
	}
	// Not released: where the slots were stays known.
	if !slices.Contains(st.Peers.SlotsHeldAt, "vpn-3") {
		t.Fatalf("slotsHeldAt: %v", st.Peers.SlotsHeldAt)
	}
	f.reconcile()
	if n := len(f.events(ReasonSlotsReleaseTimeout)); n != 1 {
		t.Fatalf("SlotsReleaseTimeout written %d times", n)
	}
}

// An operator restarted in the middle (a new leader) takes the leaving
// server from the status: the controller configuration keeps it, the wait
// counts from the removal, no second SlotsReleasing. Deleting the object
// meanwhile releases its slots with the rest.
func TestServerRemovedOperatorRestart(t *testing.T) {
	f := newLeavingFixture(t)
	f.edit(removeVPN3)
	f.reconcile()
	f.eng.set(engineLeaving(false))
	f.now = f.now.Add(time.Minute)
	f.op = f.operator()
	f.reconcile()
	st := f.egress().Status
	if len(st.Peers.Leaving) != 1 || st.Peers.Leaving[0].Since != "2026-12-10T12:00:00Z" {
		t.Fatalf("after the restart: %+v", st.Peers.Leaving)
	}
	if cfg := f.controllerConfig(); !strings.Contains(cfg, "leaving:") || !strings.Contains(cfg, vpn3URL) {
		t.Fatalf("controller config after the restart:\n%s", cfg)
	}
	if n := len(f.events(ReasonSlotsReleasing)); n != 1 {
		t.Fatalf("SlotsReleasing written %d times", n)
	}

	eg := f.egress()
	ts := f.now.Format(time.RFC3339)
	eg.Metadata.DeletionTimestamp = &ts
	f.api.setEgress(t, eg)
	f.reconcile()
	cfg := f.controllerConfig()
	if !strings.Contains(cfg, "decommission: true") || !strings.Contains(cfg, vpn3URL) {
		t.Fatalf("controller config on deletion:\n%s", cfg)
	}
}

// Added back before the release: no longer leaving, the slots stay, no
// release event.
func TestServerRemovedAddedBack(t *testing.T) {
	f := newLeavingFixture(t)
	f.edit(removeVPN3)
	f.reconcile()
	f.edit(func(eg *v1.Egress) { eg.Spec.Servers = twoAgents().Spec.Servers })
	f.reconcile()
	st := f.egress().Status
	if len(st.Peers.Leaving) != 0 || !slices.Contains(st.Peers.SlotsHeldAt, "vpn-3") {
		t.Fatalf("added back: leaving %+v, held %v", st.Peers.Leaving, st.Peers.SlotsHeldAt)
	}
	cfg := f.controllerConfig()
	if strings.Contains(cfg, "leaving:") || !strings.Contains(cfg, "upstream: vpn-3") {
		t.Fatalf("controller config:\n%s", cfg)
	}
	f.now = f.now.Add(10 * time.Minute)
	f.reconcile()
	if len(f.events(ReasonSlotsReleased)) != 0 || len(f.warnings()) != 0 {
		t.Fatalf("events after adding back: released %v, warnings %v", f.events(ReasonSlotsReleased), f.warnings())
	}
}

// spec.deletion.releaseSlots: false: nothing is released, one
// SlotsReleaseSkipped with the command.
func TestServerRemovedReleaseSlotsFalse(t *testing.T) {
	f := newLeavingFixture(t)
	no := false
	f.edit(func(eg *v1.Egress) {
		removeVPN3(eg)
		eg.Spec.Deletion.ReleaseSlots = &no
	})
	f.reconcile()
	f.reconcile()
	if l := f.egress().Status.Peers.Leaving; len(l) != 0 {
		t.Fatalf("leaving: %+v", l)
	}
	if strings.Contains(f.controllerConfig(), "leaving:") {
		t.Fatalf("controller config:\n%s", f.controllerConfig())
	}
	ev := f.events(ReasonSlotsReleaseSkipped)
	if len(ev) != 1 || !strings.Contains(ev[0], "vpn-3") || !strings.Contains(ev[0], "bannin delete -cluster demo") {
		t.Fatalf("SlotsReleaseSkipped: %v", ev)
	}
}

// Renamed (the same agent under another name): nothing is released, where
// the slots are held moves to the new name.
func TestServerRenamed(t *testing.T) {
	f := newLeavingFixture(t)
	f.edit(func(eg *v1.Egress) {
		for i := range eg.Spec.Servers {
			if eg.Spec.Servers[i].Name == "vpn-3" {
				eg.Spec.Servers[i].Name = "vpn-9"
			}
		}
	})
	f.eng.set(strings.ReplaceAll(engineTwo, `"vpn-3"`, `"vpn-9"`))
	f.reconcile()
	st := f.egress().Status
	if len(st.Peers.Leaving) != 0 || !slices.Equal(st.Peers.SlotsHeldAt, []string{"vpn-1", "vpn-9"}) {
		t.Fatalf("renamed: leaving %+v, held %v", st.Peers.Leaving, st.Peers.SlotsHeldAt)
	}
	if cfg := f.controllerConfig(); strings.Contains(cfg, "leaving:") {
		t.Fatalf("controller config:\n%s", cfg)
	}
	if len(f.events(ReasonSlotsReleasing)) != 0 {
		t.Fatal("SlotsReleasing for a rename")
	}
}

// engineLast is the report of the sample object (vpn-1 managed) once vpn-1
// is taken out: no accounts servers, vpn-1 leaving; released: done.
// leavingField false: a 1.8.0-style controller that says nothing of it.
func engineLast(released, leavingField bool) string {
	leaving := `,"leaving":[{"upstream":"vpn-1","slots":3,"released":false,"text":"vpn-1: releasing 3 slots at its agent"}]`
	if released {
		leaving = `,"leaving":[{"upstream":"vpn-1","slots":0,"released":true,"outcome":"released","text":"vpn-1: no slots of demo are left at its agent"}]`
	}
	if !leavingField {
		leaving = ""
	}
	return `{"verdict":"ok","reason":"all good","changing":false,"issues":[],
 "summary":{"instances_expected":3,"instances_visible":3,"instances_ready":3},
 "upstreams":[{"name":"vpn-2","state":"healthy","healthy_instances":3,"total_instances":3}],
 "accounts":{"enabled":true,"servers":0,"servers_reachable":0,"client_key_fingerprint":"sha256:abc"` + leaving + `},
 "scaling":{"mode":"fixed"},"rollout":{"phase":"idle"}}`
}

// deploymentMountsPeers reports whether the controller Deployment mounts
// the client key pair.
func (f *leavingFixture) deploymentMountsPeers() bool {
	d := f.api.get(path("apps", "deployments", "egress-controller"))
	vols, _ := d["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["volumes"].([]any)
	for _, v := range vols {
		if v.(map[string]any)["name"] == "peers-tls" {
			return true
		}
	}
	return false
}

// newLastFixture: the sample object (vpn-1 managed, vpn-2 on a key file)
// working, slots held at vpn-1.
func newLastFixture(t *testing.T) *leavingFixture {
	f := &leavingFixture{t: t, api: newFakeAPI(t), eng: newFakeEngine(t), now: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
	f.op = f.operator()
	f.api.setEgress(t, sampleEgress())
	f.eng.set(strings.Replace(engineOK, `"agent":{"reachable":true}`, `"agent":{"reachable":true,"slots":3}`, 1))
	f.reconcile()
	f.reconcile()
	if got := f.egress().Status.Peers.SlotsHeldAt; !slices.Equal(got, []string{"vpn-1"}) || !f.deploymentMountsPeers() {
		t.Fatalf("slotsHeldAt %v, peers mounted %v", got, f.deploymentMountsPeers())
	}
	return f
}

func removeVPN1(eg *v1.Egress) {
	eg.Spec.Servers = slices.DeleteFunc(eg.Spec.Servers, func(s v1.ServerSpec) bool { return s.Name == "vpn-1" })
	eg.Spec.Peers = nil // as an object written without the peers block (the cluster was the default)
}

// The last managed server removed: the controller keeps the accounts block
// (no servers, vpn-1 leaving) and the client key pair mounted until it
// reports the release; then both go away and the object has no peers
// status any more.
func TestLastServerRemovedReleased(t *testing.T) {
	f := newLastFixture(t)
	f.edit(removeVPN1)
	f.reconcile()
	st := f.egress().Status
	if st.Peers == nil || len(st.Peers.Leaving) != 1 || st.Peers.Leaving[0].Server != "vpn-1" || st.Peers.Cluster != "demo" {
		t.Fatalf("status.peers: %+v", st.Peers)
	}
	cfg := f.controllerConfig()
	if !strings.Contains(cfg, "accounts:") || !strings.Contains(cfg, "servers: []") || !strings.Contains(cfg, "leaving:") ||
		!strings.Contains(cfg, "cluster: demo") {
		t.Fatalf("controller config:\n%s", cfg)
	}
	if !f.deploymentMountsPeers() {
		t.Fatal("the client key pair is no longer mounted while the release goes on")
	}
	if ev := f.events(ReasonSlotsReleasing); len(ev) != 1 || !strings.Contains(ev[0], "vpn-1") {
		t.Fatalf("SlotsReleasing: %v", ev)
	}
	f.eng.set(engineLast(false, true))
	f.now = f.now.Add(time.Minute)
	f.reconcile()
	if !f.deploymentMountsPeers() || len(f.egress().Status.Peers.Leaving) != 1 {
		t.Fatal("the release was dropped before it was reported")
	}
	f.eng.set(engineLast(true, true))
	f.reconcile()
	f.reconcile()
	if st := f.egress().Status; st.Peers != nil {
		t.Fatalf("status.peers after the release: %+v", st.Peers)
	}
	if cfg := f.controllerConfig(); strings.Contains(cfg, "accounts:") {
		t.Fatalf("accounts block after the release:\n%s", cfg)
	}
	if f.deploymentMountsPeers() {
		t.Fatal("the client key pair is still mounted after the release")
	}
	if ev := f.events(ReasonSlotsReleased); len(ev) != 1 || !strings.Contains(ev[0], "vpn-1") {
		t.Fatalf("SlotsReleased: %v", ev)
	}
	if w := f.warnings(); len(w) != 0 {
		t.Fatalf("Warning events: %v", w)
	}
}

// The last managed server removed with a 1.8.0-style controller (no
// accounts.leaving in its report): the wait ends with the timeout and the
// Warning with the command; then the block and the mounts go away.
func TestLastServerRemovedOldControllerTimeout(t *testing.T) {
	f := newLastFixture(t)
	f.eng.set(engineLast(false, false))
	f.edit(removeVPN1)
	f.reconcile()
	f.now = f.now.Add(4 * time.Minute)
	f.reconcile()
	if len(f.warnings()) != 0 || !f.deploymentMountsPeers() {
		t.Fatalf("within the timeout: warnings %v, mounted %v", f.warnings(), f.deploymentMountsPeers())
	}
	f.now = f.now.Add(2 * time.Minute)
	f.reconcile()
	f.reconcile()
	ev := f.events(ReasonSlotsReleaseTimeout)
	if len(ev) != 1 || !strings.Contains(ev[0], "vpn-1") || !strings.Contains(ev[0], "runuser -u bannin -- bannin delete -cluster demo -yes") {
		t.Fatalf("SlotsReleaseTimeout: %v", ev)
	}
	if f.deploymentMountsPeers() || strings.Contains(f.controllerConfig(), "accounts:") {
		t.Fatal("the peers connection stays after the timeout")
	}
}
