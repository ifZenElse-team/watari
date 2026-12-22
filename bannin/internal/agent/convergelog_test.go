package agent_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/host/fake"
)

// convergeLines are the "reconcile: done" and "drift" records written since
// from: "<op> done <kind of action>", "<op> drift <slot> <code>".
func (e *env) convergeLines(from int) []string {
	e.t.Helper()
	var out []string
	for line := range strings.Lines(e.logs.String()[from:]) {
		var r struct{ Msg, Op, Action, Slot, Kind string }
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			e.t.Fatalf("%q: %v", line, err)
		}
		switch r.Msg {
		case "reconcile: done":
			w := strings.Fields(r.Action)
			out = append(out, r.Op+" done "+w[0]+" "+w[1])
		case "drift":
			out = append(out, r.Op+" drift "+r.Slot+" "+r.Kind)
		}
	}
	return out
}

// #128: what a registration, a deletion and a lease expiry change on the
// server is in the log as the periodic reconciliation logs it; the slot they
// change is no drift, and nothing is logged when nothing is changed.
func TestOperationsLogWhatTheyChange(t *testing.T) {
	e := newEnv(t, "peers: {lease_ttl: 1h, startup_grace: 30m}\n", "alice")
	_, k0 := fake.GenKey()
	_, k1 := fake.GenKey()
	expect := func(what string, from int, want ...string) {
		t.Helper()
		if got := e.convergeLines(from); !slices.Equal(got, want) {
			t.Fatalf("%s:\n got %q\nwant %q", what, got, want)
		}
	}

	at := len(e.logs.String())
	e.mustPut("demo/egress-0", k0, "")
	expect("a new slot", at, "put done config: add", "put done interface: peer", "put done table: add")

	at = len(e.logs.String())
	e.mustPut("demo/egress-0", k0, "")
	e.ag = e.newAgent(false) // the state of the server is not known: the full registration
	e.mustPut("demo/egress-0", k0, "")
	if _, err := e.ag.Renew(context.Background(), actor, []client.Slot{slot("demo/egress-0")}, func(client.Slot) bool { return true }); err != nil {
		t.Fatal(err)
	}
	expect("an unchanged registration, a renewal", at)

	// Another slot is repaired on the way: that one is drift.
	e.fk.HumanRemove(k0)
	at = len(e.logs.String())
	e.mustPut("demo/egress-1", k1, "")
	got := e.convergeLines(at)
	if !slices.Contains(got, "put drift demo/egress-0 missing_in_interface") || slices.ContainsFunc(got, func(s string) bool { return strings.HasPrefix(s, "put drift demo/egress-1") }) {
		t.Fatalf("a registration that repairs another slot: %q", got)
	}

	at = len(e.logs.String())
	if _, err := e.ag.Delete(context.Background(), actor, slot("demo/egress-1")); err != nil {
		t.Fatal(err)
	}
	expect("a deletion", at, "delete done config: remove", "delete done interface: remove", "delete done table: remove")

	e.clock.Add(3 * time.Hour)
	at = len(e.logs.String())
	e.expire(e.ag)
	expect("a lease expiry", at, "expire done config: remove", "expire done interface: remove", "expire done table: remove")
}

// A round cut short (the clients table changed during the write) has changed
// the interface already: that is in the log, each action once.
func TestInterruptedRoundIsLogged(t *testing.T) {
	e := newEnv(t, "", "alice")
	e.fk.BeforeWrite = func(c *fake.Container, path string) {
		if path == fake.TablePath {
			c.BeforeWrite = nil
			c.Edit(path, func(s string) string { return s + "\n" })
		}
	}
	_, k := fake.GenKey()
	e.mustPut("demo/egress-0", k, "")
	if got, want := e.convergeLines(0), []string{"put done config: add", "put done interface: peer", "put done table: add"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	e.consistent()
}
