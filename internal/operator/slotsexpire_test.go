package operator

import (
	"testing"
	"time"
)

// unreachableExpiring is a controller's report while the agent cannot be
// reached and the slots there expire in 5 h (agent_unreachable degraded).
const unreachableExpiring = `{"verdict":"degraded","reason":"vpn-1: bannin agent unreachable",
 "issues":[{"severity":"degraded","kind":"agent_unreachable","text":"vpn-1: bannin agent unreachable … The slots of this cluster there expire in 5h"}],
 "summary":{"instances_expected":1,"instances_visible":1,"instances_ready":1},
 "upstreams":[{"name":"vpn-1","state":"healthy","healthy_instances":1,"total_instances":1,
   "agent":{"reachable":false,"slots":1,"slots_expire_at":"2026-12-14T09:53:40.703Z"}}],
 "accounts":{"enabled":true,"servers":1,"servers_reachable":0,"client_key_fingerprint":"sha256:abc"},
 "scaling":{"mode":"fixed","requested":1}}`

// status.servers[].slotsExpireAt carries the expiry of the slots at an
// agent that cannot be reached (round 2 of 1.9.0-rc.3), and is absent once
// it answers; the Ready reason is AgentUnreachable then (a Warning event).
func TestServersSlotsExpireAt(t *testing.T) {
	e := newStartEnv(t)
	e.add(10 * time.Second)
	e.step(healthy)
	e.add(10 * time.Second)
	st := e.step(unreachableExpiring)
	if len(st.Servers) != 1 || st.Servers[0].SlotsExpireAt != "2026-12-14T09:53:40Z" || st.Reason != "AgentUnreachable" {
		t.Fatalf("unreachable: servers %+v, reason %q", st.Servers, st.Reason)
	}
	if ev := e.events(); len(ev) == 0 || ev[len(ev)-1] != "Warning/AgentUnreachable" {
		t.Fatalf("events %v", ev)
	}
	e.add(10 * time.Second)
	if st = e.step(healthy); st.Servers[0].SlotsExpireAt != "" {
		t.Fatalf("reachable again: %+v", st.Servers)
	}
}
