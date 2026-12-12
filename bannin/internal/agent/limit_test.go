package agent_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/agent"
	"github.com/ifZenElse-team/watari/bannin/internal/host/fake"
	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
)

// The limit of a client (clients[].max_slots) counts the slots of its
// clusters only, applies to new slots only, and does not apply to the
// command line.
func TestClientSlotLimit(t *testing.T) {
	e := newEnv(t, "peers: {max_slots: 6}\n", "alice")
	before := e.foreign()
	ctx := context.Background()
	limited := agent.Actor{Identity: "one", Remote: "127.0.0.1", Clusters: []string{"demo", "demo2"}, MaxSlots: 2}
	other := agent.Actor{Identity: "two", Remote: "127.0.0.1", Clusters: []string{"other"}, MaxSlots: 3}
	cli := agent.Actor{Identity: "cli", Remote: "local"}
	put := func(a agent.Actor, s, pub string) (*agent.PutResult, error) {
		return e.ag.Put(ctx, a, slot(s), client.PutRequest{PublicKey: pub})
	}
	key := func() string { _, k := fake.GenKey(); return k }

	// slots of another client do not count
	for i := range 3 {
		if _, err := put(other, fmt.Sprintf("other/egress-%d", i), key()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := put(other, "other/egress-9", key()); agent.CodeOf(err) != client.CodeSlotLimit {
		t.Fatalf("the other client is at its limit: %v", err)
	}
	k0 := key()
	if _, err := put(limited, "demo/egress-0", k0); err != nil {
		t.Fatal(err)
	}
	if _, err := put(limited, "demo2/egress-0", key()); err != nil {
		t.Fatal(err)
	}
	// the limit covers all clusters of the client together
	_, err := put(limited, "demo/egress-1", key())
	if agent.CodeOf(err) != client.CodeSlotLimit {
		t.Fatalf("expected slot_limit: %v", err)
	}
	if msg := agent.MessageOf(err).In(i18n.EN); !strings.Contains(msg, "this client") || !strings.Contains(msg, "2") {
		t.Fatalf("message: %q", msg)
	}
	// the error says which limit it is, as a machine value
	if l := agent.LimitOf(err); l == nil || *l != (client.SlotLimit{Scope: client.LimitScopeClient, Max: 2, Used: 2}) {
		t.Fatalf("limit: %+v", l)
	}
	if l, err := e.ag.Limits(limited.Clusters, limited.MaxSlots); err != nil ||
		l.MaxSlots != 2 || l.Slots != 2 || l.ServerMaxSlots != 6 || l.ServerSlots != 5 {
		t.Fatalf("limits: %+v %v", l, err)
	}
	// an existing slot is not a new one: confirm, change the label, replace the key
	if r, err := put(limited, "demo/egress-0", k0); err != nil || r.Result != client.ResultUnchanged {
		t.Fatalf("unchanged at the limit: %v %+v", err, r)
	}
	if r, err := e.ag.Put(ctx, limited, slot("demo/egress-0"), client.PutRequest{PublicKey: k0, Label: "x"}); err != nil || r.Result != client.ResultUpdated {
		t.Fatalf("update at the limit: %v %+v", err, r)
	}
	if r, err := put(limited, "demo/egress-0", key()); err != nil || r.Result != client.ResultReplaced {
		t.Fatalf("key replacement at the limit: %v %+v", err, r)
	}
	// the command line has no limit of its own…
	if _, err := put(cli, "demo/egress-1", key()); err != nil {
		t.Fatalf("cli: %v", err)
	}
	// …but the limit of the agent applies to everyone (3 + 3 = 6)
	_, err = put(cli, "demo/egress-2", key())
	if agent.CodeOf(err) != client.CodeSlotLimit {
		t.Fatalf("expected the agent limit: %v", err)
	}
	if msg := agent.MessageOf(err).In(i18n.EN); strings.Contains(msg, "this client") {
		t.Fatalf("the agent limit has its own message: %q", msg)
	}
	if l := agent.LimitOf(err); l == nil || *l != (client.SlotLimit{Scope: client.LimitScopeServer, Max: 6, Used: 6}) {
		t.Fatalf("limit: %+v", l)
	}
	// a freed slot can be taken again
	for _, s := range []string{"demo/egress-1", "demo2/egress-0"} {
		if _, err := e.ag.Delete(ctx, limited, slot(s)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := put(limited, "demo/egress-3", key()); err != nil {
		t.Fatalf("after a deletion: %v", err)
	}
	e.assertForeign(before)
}

// A cluster that changes its name (the controller got another peers
// cluster) registers the same instance keys under new slot names: the agent
// refuses them while the slots of the previous cluster exist, and accepts
// them once those are deleted.
func TestClusterRenameNeedsOldSlotsGone(t *testing.T) {
	e := newEnv(t, "", "alice")
	before := e.foreign()
	ctx := context.Background()
	_, k := fake.GenKey()
	e.mustPut("old/egress-0", k, "")
	if _, err := e.put("new/egress-0", k, "", ""); agent.CodeOf(err) != client.CodePublicKeyInUse {
		t.Fatalf("the key is still in the slot of the previous cluster: %v", err)
	}
	if _, err := e.ag.Delete(ctx, agent.Actor{Identity: "cli", Remote: "local"}, slot("old/egress-0")); err != nil {
		t.Fatal(err)
	}
	if r := e.mustPut("new/egress-0", k, ""); r.Result != client.ResultCreated {
		t.Fatalf("after the previous slot is gone: %+v", r)
	}
	e.assertForeign(before)
}
