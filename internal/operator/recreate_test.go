package operator

import (
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/controller"
)

// withUID puts controller.object_uid into a controller report.
func withUID(report, uid string) string {
	return strings.Replace(report, `{"verdict"`, `{"controller":{"object_uid":"`+uid+`"},"verdict"`, 1)
}

// oldHealthy is the report of the controller of a deleted object of the same
// name: all healthy, with its own client key.
var oldHealthy = withUID(strings.ReplaceAll(healthy, "sha256:abc", "sha256:old"), "uid-old")

// TestRecreatedObjectNotFilledFromOldController — round 3 of 1.9.0-rc.4: an
// object deleted and created again under the same name. For a few seconds
// the controller Service still reaches the old controller (terminating):
// its answer (ok 2/2, the deleted object's key in registerCommand) is not
// this object's state. Until this object's controller answers, the object
// shows the initial state (the controller starting), no firstReadyTime, no
// fingerprint, no event; then the new controller's states, with no Warning
// on the way to AllHealthy.
func TestRecreatedObjectNotFilledFromOldController(t *testing.T) {
	e := newStartEnv(t)
	uid := e.api.egress(t, "egress", "egress").Metadata.UID
	if uid == "" || uid == "uid-old" {
		t.Fatalf("sample uid %q", uid)
	}
	st := e.step(oldHealthy)
	r := condition(st, v1.CondReady)
	if st.Verdict != "unknown" || r == nil || r.Reason != ReasonControllerStarting || st.FirstReadyTime != "" {
		t.Fatalf("old controller answering: verdict %s, Ready %+v, firstReadyTime %q", st.Verdict, r, st.FirstReadyTime)
	}
	if st.Peers != nil && (st.Peers.ClientKeyFingerprint != "" || strings.Contains(st.Peers.RegisterCommand, "sha256:old")) {
		t.Fatalf("old key shown: %+v", st.Peers)
	}
	e.add(3 * time.Second)
	st = e.step(oldHealthy)
	if st.Verdict != "unknown" || st.Copies.Ready != 0 {
		t.Fatalf("still the old controller: %s %+v", st.Verdict, st.Copies)
	}

	e.add(5 * time.Second)
	st = e.step(withUID(starting, uid))
	if c := condition(st, v1.CondReady); c == nil || c.Reason != ReasonTunnelsStarting {
		t.Fatalf("new controller: %+v", c)
	}
	e.add(5 * time.Second)
	st = e.step(withUID(healthy, uid))
	if st.Verdict != "ok" || st.Peers.ClientKeyFingerprint != "sha256:abc" || st.FirstReadyTime == "" {
		t.Fatalf("healthy: %s %+v %q", st.Verdict, st.Peers, st.FirstReadyTime)
	}
	for _, ev := range e.events() {
		if strings.HasPrefix(ev, "Warning/") {
			t.Fatalf("events %v", e.events())
		}
	}
}

// TestControllerConfigHasObjectUID — the controller is told whose it is,
// and since when the object exists (object_created, #54).
func TestControllerConfigHasObjectUID(t *testing.T) {
	eg := sampleEgress()
	v1.Default(&eg.Spec)
	eg.Metadata.CreationTimestamp = "2026-12-09T10:00:00Z"
	text, err := controllerConfig(sampleInput(eg))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := controller.ParseConfig([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ObjectUID == "" || cfg.ObjectUID != eg.Metadata.UID {
		t.Fatalf("object_uid %q, want %q", cfg.ObjectUID, eg.Metadata.UID)
	}
	if want := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC); !cfg.ObjectCreated.Equal(want) {
		t.Fatalf("object_created %v, want %v", cfg.ObjectCreated, want)
	}
}

// TestControllerWithoutUIDTakenAtItsWord — a controller older than
// 1.9.0-rc.5 does not tell the object UID: its answer is the state, as
// before (an in-place upgrade, mixed versions).
func TestControllerWithoutUIDTakenAtItsWord(t *testing.T) {
	e := newStartEnv(t)
	if st := e.step(healthy); st.Verdict != "ok" {
		t.Fatalf("verdict %s", st.Verdict)
	}
}

// TestStateBoundToUID — the operator's memory of an object (held start
// events, flags, the last report) belongs to that object: a new object of
// the same name starts afresh; the same object keeps it.
func TestStateBoundToUID(t *testing.T) {
	o := New(nil, Options{})
	n := names{ns: "egress", egress: "egress"}
	s := o.st(n)
	s.startLoud = true
	s.flags["releasing"] = true
	o.bindUID(n, "uid-a") // the first binding of a state made before
	if s2 := o.st(n); s2 != s || !s2.startLoud {
		t.Fatal("the state of the same object was dropped")
	}
	o.bindUID(n, "uid-a")
	if o.st(n) != s {
		t.Fatal("the state of the same object was dropped")
	}
	o.bindUID(n, "uid-b")
	if s2 := o.st(n); s2 == s || s2.startLoud || s2.flags["releasing"] || s2.uid != "uid-b" {
		t.Fatalf("the state of another object was kept: %+v", s2)
	}
}

// startingOneOfTwo is a controller's report after the first of two
// instances came up and while the second comes up (round 3): unknown
// tunnels_starting, the missing instance a note.
const startingOneOfTwo = `{"verdict":"unknown","reason":"the egress is starting: 1 of 2 instances are ready",
 "issues":[{"severity":"unknown","kind":"tunnels_starting","text":"the egress is starting: 1 of 2 instances are ready"},
           {"severity":"note","kind":"instances_missing","text":"instances missing: 1 of 2 visible"}],
 "summary":{"instances_expected":2,"instances_visible":1,"instances_ready":1},
 "upstreams":[{"name":"vpn-1","state":"healthy","healthy_instances":1,"total_instances":1,"agent":{"reachable":true}}],
 "accounts":{"enabled":true,"servers":1,"servers_reachable":1,"client_key_fingerprint":"sha256:abc"},
 "scaling":{"mode":"fixed","requested":2}}`

// TestRound3StartNoWarning — the path of round 3 as the operator sees it:
// awaiting the registration, the tunnels coming up, one of two instances
// ready, all healthy. Ready False / Degraded False with TunnelsStarting while
// starting, and the events are the registration state and AllHealthy only.
func TestRound3StartNoWarning(t *testing.T) {
	e := newStartEnv(t)
	e.add(10 * time.Second)
	e.step(awaiting)
	e.add(5 * time.Minute)
	e.step(awaiting)
	e.add(10 * time.Second)
	e.step(starting)
	e.add(3 * time.Second)
	st := e.step(startingOneOfTwo)
	r, d := condition(st, v1.CondReady), condition(st, v1.CondDegraded)
	if r == nil || r.Status != "False" || r.Reason != ReasonTunnelsStarting || d == nil || d.Status != "False" || st.Ready != "1/2" {
		t.Fatalf("one of two: Ready %+v, Degraded %+v, ready %s", r, d, st.Ready)
	}
	e.add(30 * time.Second)
	e.step(strings.ReplaceAll(strings.ReplaceAll(healthy, `"instances_expected":1,"instances_visible":1,"instances_ready":1`,
		`"instances_expected":2,"instances_visible":2,"instances_ready":2`), `"requested":1`, `"requested":2`))
	if got, want := e.events(), []string{"Normal/AwaitingRegistration", "Normal/AllHealthy"}; !slices.Equal(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
}
