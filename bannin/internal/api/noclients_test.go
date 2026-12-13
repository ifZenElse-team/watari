package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/api"
	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/host/fake"
)

// The order of the quick start: the agent is installed and started before
// any cluster can be registered (the cluster needs the agent fingerprint
// first), with no client and no common allowed_sources. It runs, answers
// /healthz, reconciles, and admits nobody; `bannin client add -source` then
// registers the cluster and the running service accepts it after its own
// reload, without a restart.
func TestNoClientsThenClientAdd(t *testing.T) {
	e := newModeEnvSources(t, "", tlsPinned, joinInclude)
	ctx := context.Background()
	if err := os.Mkdir(filepath.Join(e.dir, config.ClientsDir), 0o750); err != nil {
		t.Fatal(err)
	}

	// Up and reconciling, with nothing of its own.
	rep, err := e.ag.Reconcile(ctx, false)
	if err != nil || len(rep.Actions) != 0 {
		t.Fatalf("reconcile without clients: %+v %v", rep, err)
	}
	rec := httptest.NewRecorder()
	api.LocalHandler(e.ag, e.m, nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz without clients: %d %s", rec.Code, rec.Body)
	}
	// Nobody gets in: no address is admitted, the connection is closed
	// before TLS, whatever the key.
	c := e.pinnedClient(e.ctlPinned[0], e.ctlPinned[1], e.agentPin)
	if _, err := c.Server(ctx); err == nil {
		t.Fatal("an agent without clients must refuse every request")
	}

	// bannin client add -name demo -key <ctl> -cluster demo -source 127.0.0.1/32:
	// the client's own source is enough, no common allowed_sources needed.
	if _, err := config.AddClient(e.cfgPath, config.Client{Name: "demo", PublicKeySHA256: []string{e.ctlPin.String()}, Clusters: []string{"demo"}},
		[]string{"127.0.0.1/32"}, config.AddOptions{}); err != nil {
		t.Fatalf("client add: %v", err)
	}
	if !e.reloader.Changed() {
		t.Fatal("the new client file is not noticed by the poll")
	}
	e.reloader.Poll()
	if _, err := c.Server(ctx); err != nil {
		t.Fatalf("the registered client right after the reload: %v", err)
	}
	_, k := fake.GenKey()
	if _, err := c.Put(ctx, slot("demo/egress-0"), client.PutRequest{PublicKey: k}); err != nil {
		t.Fatalf("put: %v", err)
	}
	if !strings.Contains(e.logs.String(), `"clients":1`) {
		t.Fatalf("no reload record:\n%s", e.logs.String())
	}

	// Removing the last client is valid too: back to "nobody", with the warning.
	if err := os.Remove(config.ClientPath(e.cfgPath, "demo")); err != nil {
		t.Fatal(err)
	}
	e.reloader.Poll()
	if _, err := c.Server(ctx); err == nil {
		t.Fatal("the removed client still gets in")
	}
	if !strings.Contains(e.logs.String(), api.NoClientsLog) {
		t.Fatalf("no warning after the last client went away:\n%s", e.logs.String())
	}
}

// The join-token path from an agent without any client and without common
// sources: the token's source admits the connection, the cluster registers
// itself, and its requests are accepted at once.
func TestJoinWithoutClients(t *testing.T) {
	e := newJoinEnv(t, tlsPinned, joinInclude, api.JoinOptions{})
	e.baseYAML = strings.Replace(e.baseYAML, "allowed_sources: [192.0.2.0/24]\n", "", 1)
	if err := e.reload(tlsPinned, joinInclude, ""); err != nil {
		t.Fatal(err)
	}
	if cfg, err := config.Load(e.cfgPath); err != nil || !cfg.NoClients() || len(cfg.Sources) != 0 {
		t.Fatalf("the agent must start with no client and no source: %v", err)
	}
	ctx := context.Background()
	cert, key, pin := e.newKey("east")
	c := e.pinnedClient(cert, key, e.agentPin)
	if _, err := c.List(ctx); err == nil {
		t.Fatal("without a token nobody gets in")
	}
	text, _ := e.token("east", []string{"east"})
	if _, err := c.Join(ctx, text, "east"); err != nil {
		t.Fatalf("join: %v", err)
	}
	cfg, err := config.Load(e.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cl, ok := cfg.ClientByPin(pin); !ok || cl.Name != "east" {
		t.Fatalf("the joined client: %+v %v", cl, ok)
	}
	_, k := fake.GenKey()
	if _, err := c.Put(ctx, slot("east/egress-0"), client.PutRequest{PublicKey: k}); err != nil {
		t.Fatalf("put right after join: %v", err)
	}
}
