package agent_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/agent"
	"github.com/ifZenElse-team/watari/bannin/internal/host/fake"
)

// #98: a registration that changes nothing is answered from the known state
// — not a single docker exec — and is still a confirmation of the slot.
func TestUnchangedPutTouchesNoDocker(t *testing.T) {
	e := newEnv(t, "", "alice")
	_, k := fake.GenKey()
	psk := fake.GenPSK()
	first := e.mustPut("demo/egress-0", k, psk)
	calls := e.fk.CallCount()
	e.clock.Add(10 * time.Second)
	r := e.mustPut("demo/egress-0", k, psk)
	if n := e.fk.CallCount() - calls; n != 0 {
		t.Fatalf("an unchanged registration ran %d docker commands", n)
	}
	if r.Result != client.ResultUnchanged || !r.Applied || !r.Problem.IsZero() || r.Peer.Address != first.Peer.Address ||
		r.Server.Fingerprint == "" || r.Server.Fingerprint != first.Server.Fingerprint || r.Server.PublicKey != e.fk.PubOf() {
		t.Fatalf("%+v", r)
	}
	if !r.Peer.ConfirmedAt.Equal(e.clock.Now()) {
		t.Fatal("an unchanged registration is a renewal too")
	}
	if st, _ := e.store.Load(); !st.Slots["demo/egress-0"].ConfirmedAt.Equal(e.clock.Now()) {
		t.Fatal("the confirmation was not written to the state")
	}

	// Another label or PSK is a change: the full registration.
	if r, err := e.put("demo/egress-0", k, psk, "trial"); err != nil || r.Result != client.ResultUpdated {
		t.Fatalf("%+v %v", r, err)
	}
	if e.fk.CallCount() == calls {
		t.Fatal("a changed registration did not reach the server")
	}
}

// The known state is not used when it may be wrong: drift found on the slot,
// a failed convergence, server info older than the reconcile interval or a
// config reload since — the full registration then repairs the server at once.
func TestUnchangedPutFullWhenStateNotKnown(t *testing.T) {
	cases := []struct {
		name    string
		do      func(e *env, k string)
		applied bool
	}{
		{"drift on the slot not repaired (a failed write)", func(e *env, k string) {
			e.fk.HumanRemove(k)
			e.fk.Fail = func(argv []string) error {
				if slices.Contains(argv, "sh") {
					return errors.New("boom")
				}
				return nil
			}
			_, _ = e.ag.Reconcile(context.Background(), false)
			e.fk.Fail = nil
		}, true},
		{"live interface down", func(e *env, _ string) {
			e.fk.SetIfaceUp(false)
			e.reconcile()
		}, false},
		{"server info older than reconcile_interval", func(e *env, _ string) { e.clock.Add(2 * time.Minute) }, true},
		{"config reloaded", func(e *env, _ string) { e.ag.SetConfig(e.cfg) }, true},
		{"last convergence failed", func(e *env, _ string) {
			e.fk.SetRunning(false)
			_, _ = e.ag.Reconcile(context.Background(), false)
			e.fk.SetRunning(true)
		}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, "", "alice")
			_, k := fake.GenKey()
			e.mustPut("demo/egress-0", k, "")
			c.do(e, k)
			calls := e.fk.CallCount()
			r := e.mustPut("demo/egress-0", k, "")
			if e.fk.CallCount() == calls {
				t.Fatal("the registration was answered from a state that is not known to be applied")
			}
			if r.Result != client.ResultUnchanged || r.Applied != c.applied {
				t.Fatalf("%+v", r)
			}
			if c.applied {
				e.consistent()
			}
		})
	}
}

// blockDocker makes the next docker command wait until release is closed;
// started is closed when it waits. The agent lock is held meanwhile.
func blockDocker(e *env) (started, release chan struct{}) {
	started, release = make(chan struct{}), make(chan struct{})
	once := false
	e.fk.Fail = func([]string) error {
		if !once {
			once = true
			close(started)
			<-release
		}
		return nil
	}
	return started, release
}

// #98: while one operation holds the lock (a slow docker exec), a request
// waits for it at most the lock wait of its context, or until its client
// gives up, and is answered busy — it does not queue behind it until its
// own timeout.
func TestBusyWithinTheLockWait(t *testing.T) {
	e := newEnv(t, "", "alice")
	_, k0 := fake.GenKey()
	started, release := blockDocker(e)
	done := make(chan error, 1)
	go func() { _, err := e.put("demo/egress-0", k0, "", ""); done <- err }()
	<-started

	_, k1 := fake.GenKey()
	ctx := agent.WithLockWait(context.Background(), 200*time.Millisecond)
	t0 := time.Now()
	_, err := e.ag.Put(ctx, actor, slot("demo/egress-1"), client.PutRequest{PublicKey: k1})
	if agent.CodeOf(err) != client.CodeBusy || time.Since(t0) > 2*time.Second {
		t.Fatalf("PUT while the lock is held: %v after %s", err, time.Since(t0))
	}
	if _, err := e.ag.Renew(ctx, actor, []client.Slot{slot("demo/egress-0")}, func(client.Slot) bool { return true }); agent.CodeOf(err) != client.CodeBusy {
		t.Fatalf("renew while the lock is held: %v", err)
	}
	if _, err := e.ag.Delete(ctx, actor, slot("demo/egress-0")); agent.CodeOf(err) != client.CodeBusy {
		t.Fatalf("delete while the lock is held: %v", err)
	}

	// The client gives up (no lock wait set: the context alone).
	cctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	t0 = time.Now()
	if _, err := e.ag.Put(cctx, actor, slot("demo/egress-1"), client.PutRequest{PublicKey: k1}); agent.CodeOf(err) != client.CodeBusy || time.Since(t0) > 2*time.Second {
		t.Fatalf("PUT of a client that gave up: %v after %s", err, time.Since(t0))
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("the operation holding the lock: %v", err)
	}
	// The lock is free again: the refused request succeeds now.
	if _, err := e.ag.Put(ctx, actor, slot("demo/egress-1"), client.PutRequest{PublicKey: k1}); err != nil {
		t.Fatal(err)
	}
	e.consistent()
}
