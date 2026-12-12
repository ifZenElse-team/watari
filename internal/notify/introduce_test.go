package notify

import (
	"testing"
	"time"
)

// TestAddedUpstreamIsIntroduced — a server added to the configuration of a
// running instance fails its first probes while it is being registered and
// its tunnel comes up (#34): no loss is reported within the start grace;
// once healthy, it is a server like any other (a later loss after hold).
func TestAddedUpstreamIsIntroduced(t *testing.T) {
	d := newDecider(t, true, "http://127.0.0.1:1")
	d.n.Instance(true, d.now)
	d.n.Added("vpn-3")
	d.pump()
	d.upstream("vpn-3", false)
	for range 5 { // 2.5 minutes, beyond hold (30 s), within DefaultIntroGrace
		if got := d.after(30 * time.Second); len(got) != 0 {
			t.Fatalf("while being introduced: %v", got)
		}
	}
	d.upstream("vpn-3", true)
	if got := d.after(time.Second); len(got) != 0 {
		t.Fatalf("healthy for the first time: %v", got)
	}
	d.upstream("vpn-3", false)
	if got := d.after(time.Minute); !same(got, KindUpstreamDown+" vpn-3") {
		t.Fatalf("a loss once it has been healthy: %v", got)
	}
}

// TestAddedUpstreamNeverHealthy — an added server that does not come up is
// reported once the start grace is over (one message), not forgotten.
func TestAddedUpstreamNeverHealthy(t *testing.T) {
	d := newDecider(t, true, "http://127.0.0.1:1")
	d.n.Instance(true, d.now)
	d.n.Added("vpn-3")
	d.pump()
	d.upstream("vpn-3", false)
	if got := d.after(DefaultIntroGrace - time.Second); len(got) != 0 {
		t.Fatalf("within the grace: %v", got)
	}
	if got := d.after(time.Second); !same(got, KindUpstreamDown+" vpn-3") {
		t.Fatalf("after the grace: %v", got)
	}
	if got := d.after(time.Hour); len(got) != 0 {
		t.Fatalf("repeated: %v", got)
	}
}

// TestStartUpstreamNotIntroduced — the upstreams a starting instance has are
// not being introduced: a server that is down at the start is reported
// after hold, as before.
func TestStartUpstreamNotIntroduced(t *testing.T) {
	d := newDecider(t, true, "http://127.0.0.1:1")
	d.n.Instance(true, d.now)
	d.upstream("vpn-1", false)
	if got := d.after(time.Minute); !same(got, KindUpstreamDown+" vpn-1") {
		t.Fatalf("down at the start: %v", got)
	}
}
