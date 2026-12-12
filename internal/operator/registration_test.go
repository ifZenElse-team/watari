package operator

import (
	"slices"
	"strings"
	"testing"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
)

// notRegistered is a controller report before the cluster is registered at
// the agent: the refusal heads the issues, no_healthy_tunnels follows.
func notRegistered(kind, attempt string) string {
	text := `vpn-1: not registered at the bannin agent https://vpn-1.example.com:7443: it does not know this cluster's key. ` +
		`On the VPN server, as root, run: bannin client add -name demo -key sha256:abc -cluster demo -source <address> (` + attempt + `)`
	return `{"verdict":"critical","reason":"` + text + `",
 "issues":[{"severity":"critical","kind":"` + kind + `","text":"` + text + `"},
           {"severity":"critical","kind":"no_healthy_tunnels","text":"no healthy tunnel on any instance"}],
 "summary":{"instances_expected":1,"instances_visible":1,"instances_ready":0},
 "upstreams":[{"name":"vpn-1","state":"down","agent":{"reachable":false}}],
 "accounts":{"enabled":true,"servers":1,"servers_reachable":0,"client_key_fingerprint":"sha256:abc"},
 "scaling":{"mode":"fixed","requested":1}}`
}

const notAskedYet = `{"verdict":"unknown","reason":"vpn-1: the instances wait for their slots on this server; the controller has not asked the bannin agent https://vpn-1.example.com:7443 yet",
 "issues":[{"severity":"unknown","kind":"agent_not_asked_yet","text":"vpn-1: the instances wait for their slots on this server; the controller has not asked the bannin agent https://vpn-1.example.com:7443 yet"},
           {"severity":"critical","kind":"no_healthy_tunnels","text":"no healthy tunnel on any instance"}],
 "summary":{"instances_expected":1,"instances_visible":1,"instances_ready":0},
 "accounts":{"enabled":true,"servers":1,"servers_reachable":0,"client_key_fingerprint":"sha256:abc"},
 "scaling":{"mode":"fixed","requested":1}}`

// TestNotRegisteredAtAgentStatus — before the cluster is registered at the
// agent, the object says so in status.message, the Ready condition and one
// Warning event (not repeated while the text changes), gives the command in
// status.peers.registerCommand, and never headlines NoHealthyTunnels.
func TestNotRegisteredAtAgentStatus(t *testing.T) {
	e := newStartEnv(t)
	e.step(dsStarting)
	st := e.step(notAskedYet)
	if c := condition(st, v1.CondReady); c == nil || c.Status != "Unknown" || c.Reason != "AgentNotAskedYet" {
		t.Fatalf("Ready before the agent is asked: %+v", c)
	}
	for _, attempt := range []string{"attempt 1", "attempt 2", "attempt 3"} {
		st = e.step(notRegistered("not_registered_at_agent", attempt))
		if st.Reason != "NotRegisteredAtAgent" || !strings.HasPrefix(st.Message, "vpn-1: not registered at the bannin agent") {
			t.Fatalf("status: %s %q", st.Reason, st.Message)
		}
		if c := condition(st, v1.CondReady); c == nil || c.Status != "False" || c.Reason != "NotRegisteredAtAgent" || c.Message != st.Message {
			t.Fatalf("Ready: %+v", c)
		}
	}
	if st.Peers == nil || st.Peers.Cluster == "" {
		t.Fatalf("status.peers: %+v", st.Peers)
	}
	want := "bannin client add -name " + st.Peers.Cluster + " -key sha256:abc -cluster " + st.Peers.Cluster + " -source <address>"
	if st.Peers.RegisterCommand != want {
		t.Fatalf("status.peers.registerCommand %q, want %q", st.Peers.RegisterCommand, want)
	}
	ev := e.events()
	if n := slices.Index(ev, "Warning/NotRegisteredAtAgent"); n < 0 || slices.Contains(ev[n+1:], "Warning/NotRegisteredAtAgent") {
		t.Fatalf("events: %v, want one Warning/NotRegisteredAtAgent", ev)
	}
	if slices.Contains(ev, "Warning/NoHealthyTunnels") {
		t.Fatalf("NoHealthyTunnels headlined: %v", ev)
	}
	// The other refusal is another reason: one more event.
	e.step(notRegistered("agent_source_not_admitted", "attempt 4"))
	if ev := e.events(); ev[len(ev)-1] != "Warning/AgentSourceNotAdmitted" {
		t.Fatalf("events: %v", ev)
	}
}

// slotRefused is a controller report where the agent knows the cluster but
// refuses the slot of the second instance (the first one works).
func slotRefused(kind, code, attempt string) string {
	text := `vpn-1: the bannin agent https://vpn-1.example.com:7443 refuses a slot for watari-1: ` + attempt +
		`. On the VPN server, as root, raise it: bannin client add -update -name demo -key sha256:abc -cluster demo -max-slots 4`
	return `{"verdict":"degraded","reason":"` + text + `",
 "issues":[{"severity":"degraded","kind":"` + kind + `","text":"` + text + `"}],
 "summary":{"instances_expected":2,"instances_visible":2,"instances_ready":1},
 "upstreams":[{"name":"vpn-1","state":"partial","agent":{"reachable":true,"slots":1,
   "slot_refusals":[{"kind":"` + kind + `","code":"` + code + `","instances":["watari-1"],"text":"` + text + `"}]}}],
 "accounts":{"enabled":true,"servers":1,"servers_reachable":1,"client_key_fingerprint":"sha256:abc","register_slots":4},
 "scaling":{"mode":"fixed","requested":2}}`
}

// TestAgentSlotRefusedStatus — an agent that knows the cluster but refuses
// a slot is not "ok": the Ready reason is the cause (AgentSlotLimit…),
// status.message is the controller's text with the command, one Warning
// event per reason (not per text), and status.peers.refused lists the
// server, the reason, the code and the instances; status.peers.unregistered
// stays empty (the cluster is registered). Gone — the list empties.
func TestAgentSlotRefusedStatus(t *testing.T) {
	e := newStartEnv(t)
	e.step(engineOK)
	var st *v1.EgressStatus
	for _, attempt := range []string{"attempt 1", "attempt 2"} {
		st = e.step(slotRefused("agent_slot_limit", "slot_limit", attempt))
		if st.Reason != "AgentSlotLimit" || !strings.Contains(st.Message, "-update") {
			t.Fatalf("status: %s %q", st.Reason, st.Message)
		}
	}
	if c := condition(st, v1.CondReady); c == nil || c.Status != "False" || c.Reason != "AgentSlotLimit" || c.Message != st.Message {
		t.Fatalf("Ready: %+v", c)
	}
	want := []v1.PeersRefusal{{Server: "vpn-1", Reason: "AgentSlotLimit", Code: "slot_limit", Instances: []string{"watari-1"}, Message: st.Message}}
	if st.Peers == nil || len(st.Peers.Unregistered) != 0 || len(st.Peers.Refused) != 1 || st.Peers.Refused[0].Server != want[0].Server ||
		st.Peers.Refused[0].Reason != want[0].Reason || st.Peers.Refused[0].Code != want[0].Code ||
		!slices.Equal(st.Peers.Refused[0].Instances, want[0].Instances) || st.Peers.Refused[0].Message != want[0].Message {
		t.Fatalf("status.peers: %+v", st.Peers)
	}
	ev := e.events()
	if n := slices.Index(ev, "Warning/AgentSlotLimit"); n < 0 || slices.Contains(ev[n+1:], "Warning/AgentSlotLimit") {
		t.Fatalf("events: %v, want one Warning/AgentSlotLimit", ev)
	}
	st = e.step(slotRefused("agent_cluster_not_allowed", "forbidden_cluster", "attempt 3"))
	if ev := e.events(); ev[len(ev)-1] != "Warning/AgentClusterNotAllowed" || st.Peers.Refused[0].Reason != "AgentClusterNotAllowed" {
		t.Fatalf("events: %v, refused %+v", ev, st.Peers.Refused)
	}
	st = e.step(engineOK)
	if st.Reason != ReasonAllHealthy || len(st.Peers.Refused) != 0 {
		t.Fatalf("after the fix: %s %+v", st.Reason, st.Peers)
	}
}
