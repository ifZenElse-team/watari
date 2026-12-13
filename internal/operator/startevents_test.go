package operator

import (
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/controller"
)

// refused is a controller report while the agent does not admit the
// cluster's address (upstreams[].agent.refused: source).
const refused = `{"verdict":"critical","reason":"vpn-1: the bannin agent does not admit the address",
 "issues":[{"severity":"critical","kind":"agent_source_not_admitted","text":"vpn-1: the bannin agent does not admit the address"},
           {"severity":"critical","kind":"no_healthy_tunnels","text":"no healthy tunnel on any instance"}],
 "summary":{"instances_expected":1,"instances_visible":1,"instances_ready":0},
 "upstreams":[{"name":"vpn-1","state":"down","agent":{"reachable":false,"refused":"source"}}],
 "accounts":{"enabled":true,"servers":1,"servers_reachable":0,"client_key_fingerprint":"sha256:abc"},
 "scaling":{"mode":"fixed","requested":1}}`

// registered: the agent admits the cluster, the tunnels are coming up.
const registered = `{"verdict":"critical","reason":"no healthy tunnel on any instance",
 "issues":[{"severity":"critical","kind":"no_healthy_tunnels","text":"no healthy tunnel on any instance"}],
 "summary":{"instances_expected":1,"instances_visible":1,"instances_ready":0},
 "upstreams":[{"name":"vpn-1","state":"down","agent":{"reachable":true}}],
 "accounts":{"enabled":true,"servers":1,"servers_reachable":1,"client_key_fingerprint":"sha256:abc"},
 "scaling":{"mode":"fixed","requested":1}}`

// healthy: everything is up.
const healthy = `{"verdict":"ok","reason":"1 of 1 instances ready","issues":[],
 "summary":{"instances_expected":1,"instances_visible":1,"instances_ready":1},
 "upstreams":[{"name":"vpn-1","state":"healthy","healthy_instances":1,"total_instances":1,"agent":{"reachable":true}}],
 "accounts":{"enabled":true,"servers":1,"servers_reachable":1,"client_key_fingerprint":"sha256:abc"},
 "scaling":{"mode":"fixed","requested":1}}`

// A first installation: the controller Service does not resolve yet, the
// controller starts, the agents are not asked yet, the cluster is not
// admitted, it is registered and the tunnels come up, all healthy. The
// events tell only the registration state and then AllHealthy; the status
// tells every step. status.peers.unregistered names the server while it
// refuses and is empty once nothing is missing; registerCommand stays for
// a server added later.
func TestFirstInstallEventsTellRegistrationThenHealthy(t *testing.T) {
	e := newStartEnv(t)
	steps := []struct{ report, reason string }{
		{"", ReasonControllerUnreachable},
		{startNoAnswer, "NoAnswerYet"},
		{notAskedYet, "AgentNotAskedYet"},
		{refused, "AgentSourceNotAdmitted"},
		{registered, "NoHealthyTunnels"},
		{healthy, ReasonAllHealthy},
	}
	var st *v1.EgressStatus
	for _, s := range steps {
		e.add(10 * time.Second)
		st = e.step(s.report)
		if c := condition(st, v1.CondReady); c == nil || c.Reason != s.reason {
			t.Fatalf("Ready: %+v, want reason %s", c, s.reason)
		}
		switch s.reason {
		case "AgentSourceNotAdmitted":
			if !slices.Equal(st.Peers.Unregistered, []string{"vpn-1"}) || st.FirstReadyTime != "" {
				t.Fatalf("refused: unregistered %v, firstReadyTime %q", st.Peers.Unregistered, st.FirstReadyTime)
			}
		case ReasonAllHealthy:
			if len(st.Peers.Unregistered) != 0 || !strings.HasPrefix(st.Peers.RegisterCommand, "bannin client add ") || st.FirstReadyTime == "" {
				t.Fatalf("healthy: unregistered %v, registerCommand %q, firstReadyTime %q",
					st.Peers.Unregistered, st.Peers.RegisterCommand, st.FirstReadyTime)
			}
		}
	}
	if got, want := e.events(), []string{"Warning/AgentSourceNotAdmitted", "Normal/AllHealthy"}; !slices.Equal(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
	// Once ready, the same states are news again.
	e.add(10 * time.Second)
	e.step(registered)
	if ev := e.events(); ev[len(ev)-1] != "Warning/NoHealthyTunnels" {
		t.Fatalf("after the first ready: %v", ev)
	}
	first := st.FirstReadyTime
	e.add(10 * time.Second)
	if st = e.step(healthy); st.FirstReadyTime != first {
		t.Fatalf("firstReadyTime moved: %q, was %q", st.FirstReadyTime, first)
	}
}

// A start that does not finish is not hidden: a start reason that lasts
// startQuietFor is written once, also when the status no longer changes;
// from then on the events are as usual.
func TestStartEventsHeldNotForever(t *testing.T) {
	e := newStartEnv(t)
	e.step("")
	e.add(10 * time.Second)
	e.step(registered)
	e.add(startQuietFor - 20*time.Second)
	e.step(registered)
	if ev := e.events(); len(ev) != 0 {
		t.Fatalf("events within the start: %v", ev)
	}
	e.add(20 * time.Second)
	e.step(registered)
	e.add(5 * time.Second)
	e.step(registered)
	if got, want := e.events(), []string{"Warning/NoHealthyTunnels"}; !slices.Equal(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
	e.add(5 * time.Second)
	e.step(startCritical) // another reason, still never ready: written as usual
	e.add(5 * time.Second)
	e.step(healthy)
	if got := e.events(); !slices.Equal(got, []string{"Warning/NoHealthyTunnels", "Warning/NoInstancesReachable", "Normal/AllHealthy"}) {
		t.Fatalf("after the start: %v", got)
	}
}

// awaiting is a 1.9.0 controller's report while an agent at which the
// cluster has never held a slot does not admit it: awaiting_registration,
// unknown while no tunnel is healthy (not critical).
const awaiting = `{"verdict":"unknown","reason":"vpn-1: waiting for this cluster to be registered at the bannin agent",
 "issues":[{"severity":"unknown","kind":"awaiting_registration","text":"vpn-1: waiting for this cluster to be registered at the bannin agent"},
           {"severity":"critical","kind":"no_healthy_tunnels","text":"no healthy tunnel on any instance"}],
 "summary":{"instances_expected":1,"instances_visible":1,"instances_ready":0},
 "upstreams":[{"name":"vpn-1","state":"down","agent":{"reachable":false,"refused":"source"}}],
 "accounts":{"enabled":true,"servers":1,"servers_reachable":0,"client_key_fingerprint":"sha256:abc"},
 "scaling":{"mode":"fixed","requested":1}}`

// status.reason, the REASON column of `kubectl get egress`, is the headline
// reason (the Ready condition's) in every state: the controller not
// reachable, awaiting the registration, the tunnels coming up, a refusal,
// all healthy, and a state kept through a controller restart from a status
// that had no reason (written before; the column was empty then).
func TestStatusReasonFollowsHeadline(t *testing.T) {
	e := newStartEnv(t)
	check := func(what string, st *v1.EgressStatus, want string) {
		t.Helper()
		r := condition(st, v1.CondReady)
		if r == nil || st.Reason == "" || st.Reason != r.Reason || (want != "" && st.Reason != want) {
			t.Fatalf("%s: status.reason %q, Ready %+v, want %q", what, st.Reason, r, want)
		}
	}
	check("controller not reachable", e.step(""), ReasonControllerUnreachable)
	e.add(10 * time.Second)
	check("awaiting the registration", e.step(awaiting), ReasonAwaitingRegistration)
	e.add(10 * time.Second)
	check("registered, tunnels coming up", e.step(registered), "")
	e.add(10 * time.Second)
	check("healthy", e.step(healthy), ReasonAllHealthy)
	e.add(10 * time.Second)
	check("refused", e.step(refused), "AgentSourceNotAdmitted")
	e.add(10 * time.Second)
	check("healthy again", e.step(healthy), ReasonAllHealthy)

	// The stored status lost its reason (an earlier writer); the controller
	// restarts: the kept state still shows the headline.
	eg := e.api.egress(t, "egress", "egress")
	eg.Status.Reason = ""
	e.api.setEgress(t, eg)
	e.add(5 * time.Second)
	check("controller restarting, state kept", e.step(""), ReasonAllHealthy)
}

// A new object waiting for its registration at the agent (#32): Ready
// False with the reason AwaitingRegistration, not Degraded, a Normal event
// that tells it (with the command), however long it lasts — no Warning;
// then AllHealthy. A refusal after the object has been ready comes from the
// controller as agent_source_not_admitted (the cluster held slots there):
// a Warning, as before.
func TestAwaitingRegistrationIsNotAFailure(t *testing.T) {
	if ReasonAwaitingRegistration != camel(controller.IssueAwaitingRegistration) {
		t.Fatalf("reason %q differs from the controller's kind %q", ReasonAwaitingRegistration, controller.IssueAwaitingRegistration)
	}
	e := newStartEnv(t)
	e.add(10 * time.Second)
	st := e.step(awaiting)
	r, d := condition(st, v1.CondReady), condition(st, v1.CondDegraded)
	if r == nil || r.Status != "False" || r.Reason != ReasonAwaitingRegistration || d == nil || d.Status != "False" || d.Reason != ReasonAwaitingRegistration ||
		st.Reason != ReasonAwaitingRegistration ||
		st.Verdict != "unknown" || !slices.Equal(st.Peers.Unregistered, []string{"vpn-1"}) || !strings.Contains(st.Message, "waiting for this cluster to be registered") {
		t.Fatalf("status: verdict %s, Ready %+v, Degraded %+v, unregistered %v", st.Verdict, r, d, st.Peers.Unregistered)
	}
	for range 3 { // an hour of waiting: nothing more
		e.add(20 * time.Minute)
		e.step(awaiting)
	}
	e.add(10 * time.Second)
	e.step(registered)
	e.add(10 * time.Second)
	e.step(healthy)
	if got, want := e.events(), []string{"Normal/AwaitingRegistration", "Normal/AllHealthy"}; !slices.Equal(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
	e.add(10 * time.Second)
	e.step(refused)
	if ev := e.events(); ev[len(ev)-1] != "Warning/AgentSourceNotAdmitted" {
		t.Fatalf("a lost registration: %v", ev)
	}
}

// starting is a controller's report between the admission at the agent and
// the first healthy tunnel (round 2 of 1.9.0-rc.3): tunnels_starting,
// unknown, not critical.
const starting = `{"verdict":"unknown","reason":"the tunnels are coming up",
 "issues":[{"severity":"unknown","kind":"tunnels_starting","text":"the tunnels are coming up"}],
 "summary":{"instances_expected":1,"instances_visible":1,"instances_ready":0},
 "upstreams":[{"name":"vpn-1","state":"down","agent":{"reachable":true}}],
 "accounts":{"enabled":true,"servers":1,"servers_reachable":1,"client_key_fingerprint":"sha256:abc"},
 "scaling":{"mode":"fixed","requested":1}}`

// A long wait for the registration, the admission, the tunnels coming up,
// all healthy: Ready False / Degraded False with TunnelsStarting while the
// tunnels come up, and no Warning event at any point.
func TestRegistrationThenStartingNoWarning(t *testing.T) {
	if ReasonTunnelsStarting != camel(controller.IssueTunnelsStarting) {
		t.Fatalf("reason %q differs from the controller's kind %q", ReasonTunnelsStarting, controller.IssueTunnelsStarting)
	}
	e := newStartEnv(t)
	e.add(10 * time.Second)
	e.step(awaiting)
	e.add(10 * time.Minute)
	e.step(awaiting)
	e.add(10 * time.Second)
	st := e.step(starting)
	r, d := condition(st, v1.CondReady), condition(st, v1.CondDegraded)
	if r == nil || r.Status != "False" || r.Reason != ReasonTunnelsStarting || d == nil || d.Status != "False" || st.Reason != ReasonTunnelsStarting {
		t.Fatalf("starting: Ready %+v, Degraded %+v, reason %q", r, d, st.Reason)
	}
	e.add(5 * time.Second)
	e.step(starting)
	e.add(5 * time.Second)
	e.step(healthy)
	if got, want := e.events(), []string{"Normal/AwaitingRegistration", "Normal/AllHealthy"}; !slices.Equal(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
}
