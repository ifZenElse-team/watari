package api_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/host/fake"
)

// clients[].max_slots over the API: the client is refused a new slot with
// slot_limit, existing slots keep working, and a reload changes the limit.
func TestClientSlotLimitHTTP(t *testing.T) {
	clients := func(limit string) string {
		return "clients:\n  - {uri: \"" + ctlURI + "\", clusters: [demo, demo2]" + limit + "}\n"
	}
	e := newModeEnv(t, tlsCA, clients(", max_slots: 2"))
	c := e.caClient()
	ctx := context.Background()
	key := func() string { _, k := fake.GenKey(); return k }
	k0 := key()
	for s, k := range map[string]string{"demo/egress-0": k0, "demo2/egress-0": key()} {
		if _, err := c.Put(ctx, slot(s), client.PutRequest{PublicKey: k}); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	_, err := c.Put(ctx, slot("demo/egress-1"), client.PutRequest{PublicKey: key()})
	if !client.IsCode(err, client.CodeSlotLimit) || !strings.Contains(err.Error(), "this client") {
		t.Fatalf("expected slot_limit of the client: %v", err)
	}
	// error.limit names the limit; the list tells the client its own
	// registration and how much of the limits is in use
	var ce *client.Error
	if !errors.As(err, &ce) || ce.Limit == nil || *ce.Limit != (client.SlotLimit{Scope: client.LimitScopeClient, Max: 2, Used: 2}) {
		t.Fatalf("error.limit: %+v", ce)
	}
	list, err := c.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if l := list.Limits; l == nil || l.Client != ctlURI || strings.Join(l.Clusters, ",") != "demo,demo2" || len(l.Sources) != 0 ||
		l.MaxSlots != 2 || l.Slots != 2 || l.ServerMaxSlots < 2 || l.ServerSlots != 2 {
		t.Fatalf("limits: %+v", list.Limits)
	}
	// how the client is identified, as registered (since 1.9.0)
	if l := list.Limits; l.URI != ctlURI || l.CN != "" || len(l.Keys) != 0 || !l.Identified() {
		t.Fatalf("limits identification: %+v", list.Limits)
	}
	if r, err := c.Put(ctx, slot("demo/egress-0"), client.PutRequest{PublicKey: k0}); err != nil || r.Result != client.ResultUnchanged {
		t.Fatalf("an existing slot at the limit: %v", err)
	}
	if err := e.reload(tlsCA, clients(", max_slots: 3"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Put(ctx, slot("demo/egress-1"), client.PutRequest{PublicKey: key()}); err != nil {
		t.Fatalf("after raising the limit: %v", err)
	}
	if err := e.reload(tlsCA, clients(""), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Put(ctx, slot("demo/egress-2"), client.PutRequest{PublicKey: key()}); err != nil {
		t.Fatalf("without a limit: %v", err)
	}
	// a config that gives a cluster to two clients is not applied
	shared := clients("") + "  - {cn: second, clusters: [demo2]}\n"
	if err := e.reload(tlsCA, shared, ""); err == nil || !strings.Contains(err.Error(), "demo2") {
		t.Fatalf("a shared cluster must be rejected on reload: %v", err)
	}
	if _, err := c.Put(ctx, slot("demo2/egress-1"), client.PutRequest{PublicKey: key()}); err != nil {
		t.Fatalf("the previous config stays in effect: %v", err)
	}
}
