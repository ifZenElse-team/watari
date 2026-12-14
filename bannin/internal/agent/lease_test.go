package agent_test

import (
	"context"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/host/fake"
)

// listExpiry is the expiry of a slot as `bannin list` shows it: a command
// is a process of its own, so it builds its own agent (started now).
func (e *env) listExpiry(name string) time.Time {
	e.t.Helper()
	l, err := e.newAgent(false).ListOpts(context.Background(), nil, false)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, p := range l.Peers {
		if p.Slot.String() == name {
			return p.ExpiresAt.UTC()
		}
	}
	e.t.Fatalf("slot %s not listed", name)
	return time.Time{}
}

// expire runs a lease check of svc, as the service does.
func (e *env) expire(svc interface{ Expire(context.Context) error }) {
	e.t.Helper()
	if err := svc.Expire(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) hasSlot(name string) bool {
	e.t.Helper()
	st, err := e.store.Load()
	if err != nil {
		e.t.Fatal(err)
	}
	return st.Slots[name] != nil
}

// Round 4 of 1.9.0-rc.5: the controller could not reach the agent for a
// day; `bannin list` showed the expiry an hour after the command itself
// (13:46, then 13:47 after a restart) instead of the confirmation plus the
// lease, and every restart of the service granted another grace hour. The
// expiry is now the confirmation + lease, or the end of one startup grace
// granted at the first start after the confirmation; restarts do not
// extend it.
func TestLeaseStartupGraceGrantedOnce(t *testing.T) {
	e := newEnv(t, "peers: {lease_ttl: 24h, startup_grace: 1h}\n", "alice")
	_, k := fake.GenKey()
	const name = "demo/egress-0"
	e.mustPut(name, k, "") // confirmed now
	bound := e.clock.Now().UTC().Add(24 * time.Hour)
	e.expire(e.ag) // the service's first lease check

	// A command run shortly before the end shows the confirmation + lease,
	// not its own start + grace.
	e.clock.Add(23*time.Hour + 45*time.Minute)
	if got := e.listExpiry(name); !got.Equal(bound) {
		t.Fatalf("bannin list shows %s, want %s (confirmation + lease)", got, bound)
	}

	// The service restarts 15 min before the end: one grace hour from that
	// start, written to the state; a command shows it too.
	want := e.clock.Now().UTC().Add(time.Hour)
	svc := e.newAgent(false)
	e.expire(svc)
	if got := e.listExpiry(name); !got.Equal(want) {
		t.Fatalf("after a restart bannin list shows %s, want %s (start + grace)", got, want)
	}
	// Restarts after that do not extend it.
	for range 3 {
		e.clock.Add(15 * time.Minute)
		svc = e.newAgent(false)
		e.expire(svc)
		if got := e.listExpiry(name); !got.Equal(want) {
			t.Fatalf("a later restart moved the expiry to %s, want %s", got, want)
		}
	}
	e.clock.Add(want.Sub(e.clock.Now()))
	e.expire(svc)
	if !e.hasSlot(name) {
		t.Fatal("the slot was deleted at its expiry, not after it")
	}
	e.clock.Add(time.Second)
	e.expire(svc)
	if e.hasSlot(name) {
		t.Fatal("the slot outlived its expiry")
	}
	e.consistent()
}

// A restart long before the end of the lease grants nothing: the slot
// expires at the confirmation + lease even if the service restarts again.
func TestLeaseStartupGraceNotNeeded(t *testing.T) {
	e := newEnv(t, "peers: {lease_ttl: 2h, startup_grace: 30m}\n", "alice")
	_, k := fake.GenKey()
	const name = "demo/egress-0"
	e.mustPut(name, k, "")
	bound := e.clock.Now().UTC().Add(2 * time.Hour)
	e.clock.Add(10 * time.Minute)
	e.expire(e.newAgent(false))
	if st, _ := e.store.Load(); st.Slots[name].GraceUntil != nil {
		t.Fatal("a grace granted to a slot whose lease ends well after it")
	}
	if got := e.listExpiry(name); !got.Equal(bound) {
		t.Fatalf("expiry %s, want %s", got, bound)
	}
}

// A confirmation ends a grace granted before it.
func TestLeaseStartupGraceClearedByRenewal(t *testing.T) {
	e := newEnv(t, "peers: {lease_ttl: 1h, startup_grace: 30m}\n", "alice")
	_, k := fake.GenKey()
	const name = "demo/egress-0"
	e.mustPut(name, k, "")
	e.clock.Add(50 * time.Minute)
	svc := e.newAgent(false) // restart 10 min before the end: grace until +30 min
	e.expire(svc)
	st, _ := e.store.Load()
	if g := st.Slots[name].GraceUntil; g == nil || !g.Equal(e.clock.Now().Add(30*time.Minute).UTC()) {
		t.Fatalf("grace after a restart near the end: %v", g)
	}
	res, err := svc.Renew(context.Background(), actor, []client.Slot{slot(name)}, func(client.Slot) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	want := e.clock.Now().Add(time.Hour).UTC()
	if exp := res.Results[0].ExpiresAt; exp == nil || !exp.Equal(want) {
		t.Fatalf("renewal answered expiry %v, want %s", exp, want)
	}
	st, _ = e.store.Load()
	if st.Slots[name].GraceUntil != nil {
		t.Fatal("a renewal kept the earlier grace")
	}
	if got := e.listExpiry(name); !got.Equal(want) {
		t.Fatalf("bannin list after a renewal: %s, want %s", got, want)
	}
}

// After a downtime longer than the lease the service keeps the slots for
// one grace period from its start (the controller could not confirm while
// it was down), once: a restart during that grace does not extend it.
func TestLeaseStartupGraceAfterDowntime(t *testing.T) {
	e := newEnv(t, "peers: {lease_ttl: 1h, startup_grace: 30m}\n", "alice")
	_, k := fake.GenKey()
	const name = "demo/egress-0"
	e.mustPut(name, k, "")
	e.expire(e.ag)
	e.clock.Add(3 * time.Hour) // the agent was down
	start := e.clock.Now().UTC()
	e.expire(e.newAgent(false))
	if !e.hasSlot(name) {
		t.Fatal("the slots were deleted at the start after a downtime")
	}
	e.clock.Add(20 * time.Minute)
	svc := e.newAgent(false)
	e.expire(svc)
	if got, want := e.listExpiry(name), start.Add(30*time.Minute); !got.Equal(want) {
		t.Fatalf("expiry after a second restart: %s, want %s", got, want)
	}
	e.clock.Add(11 * time.Minute)
	e.expire(svc)
	if e.hasSlot(name) {
		t.Fatal("restarts kept the slot past one grace period")
	}
}
