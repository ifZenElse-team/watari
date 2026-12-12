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
