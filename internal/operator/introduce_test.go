package operator

import (
	"slices"
	"testing"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
)

// adding: a 1.9.0 controller's report while vpn-2, just added, is being
// introduced: verdict ok, changing, a planned change.
const adding = `{"verdict":"ok","reason":"1 of 1 instances ready","changing":true,
 "issues":[{"severity":"note","kind":"planned_change","text":"vpn-2 is being added"}],
 "summary":{"instances_expected":1,"instances_visible":1,"instances_ready":1},
 "upstreams":[{"name":"vpn-1","state":"healthy","healthy_instances":1,"total_instances":1,"agent":{"reachable":true}},
              {"name":"vpn-2","state":"down","healthy_instances":0,"total_instances":1,"introducing":true,"agent":{"reachable":true}}],
 "planned":{"changes":[{"kind":"server_added","text":"vpn-2 is being added"}]},
 "accounts":{"enabled":true,"servers":2,"servers_reachable":2,"client_key_fingerprint":"sha256:abc"},
 "scaling":{"mode":"fixed","requested":1}}`

// added: vpn-2 is healthy on every instance.
const added = `{"verdict":"ok","reason":"1 of 1 instances ready","issues":[],
 "summary":{"instances_expected":1,"instances_visible":1,"instances_ready":1},
 "upstreams":[{"name":"vpn-1","state":"healthy","healthy_instances":1,"total_instances":1,"agent":{"reachable":true}},
              {"name":"vpn-2","state":"healthy","healthy_instances":1,"total_instances":1,"agent":{"reachable":true}}],
 "accounts":{"enabled":true,"servers":2,"servers_reachable":2,"client_key_fingerprint":"sha256:abc"},
 "scaling":{"mode":"fixed","requested":1}}`

// TestServerAddedEvents — a server added to a working object (#34): one
// Normal event when it is added, one when it is healthy everywhere, no
// Warning in between; Ready stays AllHealthy, Progressing tells the change,
// status.servers[].introducing tells the server.
func TestServerAddedEvents(t *testing.T) {
	e := newStartEnv(t)
	e.add(10 * time.Second)
	e.step(healthy)
	before := len(e.events())
	for range 3 {
		e.add(30 * time.Second)
		st := e.step(adding)
		if c := condition(st, v1.CondReady); c == nil || c.Reason != ReasonAllHealthy {
			t.Fatalf("Ready: %+v", c)
		}
		if c := condition(st, v1.CondProgressing); c == nil || c.Reason != ReasonChangeInProgress {
			t.Fatalf("Progressing: %+v", c)
		}
		if i := slices.IndexFunc(st.Servers, func(s v1.ServerStatus) bool { return s.Name == "vpn-2" }); i < 0 || !st.Servers[i].Introducing {
			t.Fatalf("servers: %+v", st.Servers)
		}
	}
	e.add(30 * time.Second)
	st := e.step(added)
	if i := slices.IndexFunc(st.Servers, func(s v1.ServerStatus) bool { return s.Name == "vpn-2" }); i < 0 || st.Servers[i].Introducing {
		t.Fatalf("servers: %+v", st.Servers)
	}
	if got, want := e.events()[before:], []string{"Normal/ServerAdded", "Normal/ServerIntroduced"}; !slices.Equal(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
}

// TestServerAddedEventsOldController — a 1.8.0 controller does not tell
// that a server is being introduced: the added event is still written (the
// operator sees the server appear), no introduced event.
func TestServerAddedEventsOldController(t *testing.T) {
	e := newStartEnv(t)
	e.add(10 * time.Second)
	e.step(healthy)
	before := len(e.events())
	e.add(30 * time.Second)
	e.step(added)
	if got, want := e.events()[before:], []string{"Normal/ServerAdded"}; !slices.Equal(got, want) {
		t.Fatalf("events %v, want %v", got, want)
	}
}
