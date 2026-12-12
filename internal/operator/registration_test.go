package operator

import (
	"slices"
	"strconv"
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

// limitLow is a healthy controller report that suggests a slot limit and
// warns that the agent's limit is lower.
func limitLow(slots int, warn bool) string {
	w := ""
	if warn {
		w = `,"limit_warnings":[{"kind":"agent_slot_limit_low","text":"vpn-1: the slot limit of this cluster's client at the bannin agent is 4, 3 in use, while this egress may need up to 8: raise it"}]`
	}
	return `{"verdict":"ok","reason":"all good","issues":[],
 "summary":{"instances_expected":3,"instances_visible":3,"instances_ready":3},
 "upstreams":[{"name":"vpn-1","state":"healthy","agent":{"reachable":true` + w + `}}],
 "accounts":{"enabled":true,"servers":1,"servers_reachable":1,"client_key_fingerprint":"sha256:abc","register_slots":` + strconv.Itoa(slots) + `},
 "scaling":{"mode":"fixed","requested":3}}`
}

// TestRegisterSlotsHeldAndLimitWarning — the -max-slots of registerCommand
// only goes up while the object lives (the status is the memory across
// controller restarts): a lower suggestion keeps the higher one, a
// suggestion a quarter of it or less (the spec shrank a lot) replaces it.
// A limit at the agent lower than that is in status.peers.limitWarnings
// with one Warning event, said once; the object stays ok.
func TestRegisterSlotsHeldAndLimitWarning(t *testing.T) {
	e := newStartEnv(t)
	slotsOf := func(st *v1.EgressStatus) string {
		f := strings.Fields(st.Peers.RegisterCommand)
		return f[slices.Index(f, "-max-slots")+1]
	}
	for _, c := range []struct {
		suggested int
		want      string
	}{{8, "8"}, {4, "8"}, {12, "12"}, {8, "12"}, {32, "32"}, {8, "8"}} {
		if st := e.step(limitLow(c.suggested, false)); slotsOf(st) != c.want {
			t.Fatalf("suggested %d: %q, want -max-slots %s", c.suggested, st.Peers.RegisterCommand, c.want)
		}
	}
	for range 2 {
		st := e.step(limitLow(8, true))
		if st.Reason != ReasonAllHealthy || len(st.Peers.LimitWarnings) != 1 || st.Peers.LimitWarnings[0].Server != "vpn-1" ||
			st.Peers.LimitWarnings[0].Reason != "AgentSlotLimitLow" || !strings.Contains(st.Peers.LimitWarnings[0].Message, "may need up to 8") {
			t.Fatalf("status: %s %+v", st.Reason, st.Peers.LimitWarnings)
		}
	}
	ev := e.events()
	if n := slices.Index(ev, "Warning/AgentSlotLimitLow"); n < 0 || slices.Contains(ev[n+1:], "Warning/AgentSlotLimitLow") {
		t.Fatalf("events: %v, want one Warning/AgentSlotLimitLow", ev)
	}
	if st := e.step(limitLow(8, false)); len(st.Peers.LimitWarnings) != 0 {
		t.Fatalf("raised: %+v", st.Peers.LimitWarnings)
	}
}
