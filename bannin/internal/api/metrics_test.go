package api_test

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/host/fake"
	"github.com/ifZenElse-team/watari/bannin/internal/metrics"
)

func key() string { _, k := fake.GenKey(); return k }

// GET /v1/metrics: a client reads the agent's health and its own figures,
// nothing of another client.
func TestClientMetrics(t *testing.T) {
	e := newAPIEnv(t, "")
	ctx := context.Background()
	c := e.ctl()
	l := e.clientCA.issue(t, "legacy-controller", nil, false, time.Now().Add(time.Hour))
	lc := l.tls(t)
	other := e.client(&lc)
	if _, err := c.Put(ctx, slot("demo/egress-1"), client.PutRequest{PublicKey: key()}); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Put(ctx, slot("other/x-1"), client.PutRequest{PublicKey: key()}); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Put(ctx, slot("other/x-2"), client.PutRequest{PublicKey: key()}); err != nil {
		t.Fatal(err)
	}
	// A slot of a cluster the client may not use: refused, counted for it.
	if _, err := c.Put(ctx, slot("other/x-9"), client.PutRequest{PublicKey: key()}); !client.IsCode(err, client.CodeForbiddenCluster) {
		t.Fatalf("other cluster: %v", err)
	}
	raw, err := c.Metrics(ctx)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{
		"bannin_build_info{version=\"test\"} 1\n",
		"bannin_slots 3\n",
		"bannin_client_slots 1\n",
		"bannin_client_slots_limit 0\n",
		"bannin_client_operations_total{op=\"put\",result=\"ok\"} 1\n",
		"bannin_client_rejected_total{reason=\"cluster\"} 1\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in\n%s", want, text)
		}
	}
	if strings.Contains(text, "legacy") || strings.Contains(text, ctlURI) {
		t.Errorf("a client name in the metrics:\n%s", text)
	}
	// The names are exactly metrics.ClientNames (the controller re-exposes these).
	var names []string
	for _, m := range regexp.MustCompile(`(?m)^# TYPE (\S+) `).FindAllStringSubmatch(text, -1) {
		names = append(names, m[1])
	}
	want := slices.Clone(metrics.ClientNames)
	slices.Sort(names)
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Errorf("names %v, want %v", names, want)
	}
	// The other client sees its own figures.
	raw, err = other.Metrics(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "bannin_client_slots 2\n") || strings.Contains(string(raw), "bannin_client_rejected_total{") {
		t.Errorf("the other client's view:\n%s", raw)
	}
	// Only GET; without a client certificate nothing answers.
	resp, _ := e.raw("POST", "/v1/metrics", "")
	if resp.StatusCode != 405 {
		t.Errorf("POST /v1/metrics: %d", resp.StatusCode)
	}
	if _, err := e.client(nil).Metrics(ctx); err == nil {
		t.Error("no client certificate: metrics served")
	}
}
