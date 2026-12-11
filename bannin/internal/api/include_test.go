package api_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/host/fake"
	"github.com/ifZenElse-team/watari/internal/testwait"
)

// Included files (include: [clients.d/*.yaml]) and the live reload: a file
// that is added, changed, broken or removed is noticed by polling; a broken
// one keeps the previous config, like a broken main file.
func TestReloadIncludedFiles(t *testing.T) {
	const mainClients = "include: [\"clients.d/*.yaml\"]\nclients:\n  - {uri: \"spiffe://x/main\", clusters: [main]}\n"
	e := newModeEnv(t, tlsCA, mainClients)
	ctx := context.Background()
	file := filepath.Join(e.dir, "clients.d", "demo.yaml")
	if err := os.Mkdir(filepath.Dir(file), 0o750); err != nil {
		t.Fatal(err)
	}
	// Every write gets a later mtime of its own: the test does not depend on
	// the resolution of the file system clock.
	tick := time.Now()
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
		tick = tick.Add(time.Second)
		if err := os.Chtimes(file, tick, tick); err != nil {
			t.Fatal(err)
		}
	}
	// poll is one tick of Reloader.Run.
	poll := func(what string, wantErr bool) {
		t.Helper()
		if !e.reloader.Changed() {
			t.Fatalf("%s: the change was not noticed", what)
		}
		if err := e.reloader.Reload("file"); (err != nil) != wantErr {
			t.Fatalf("%s: reload: %v", what, err)
		}
		if e.reloader.Changed() {
			t.Fatalf("%s: the same files are reported as changed again", what)
		}
	}
	if e.reloader.Changed() {
		t.Fatal("changed right after the start")
	}
	if _, err := e.caClient().List(ctx); err == nil {
		t.Fatal("the controller is not a client yet")
	}

	// added
	write("clients:\n  - {uri: \"" + ctlURI + "\", clusters: [demo]}\n")
	poll("a file added", false)
	c := e.caClient()
	_, k := fake.GenKey()
	if _, err := c.Put(ctx, slot("demo/egress-1"), client.PutRequest{PublicKey: k}); err != nil {
		t.Fatalf("the client of the added file: %v", err)
	}

	// broken: a key that is not allowed there, then a cluster of another client
	for what, body := range map[string]string{
		"a foreign key":   "clients:\n  - {uri: \"" + ctlURI + "\", clusters: [demo]}\nread_only: true\n",
		"a taken cluster": "clients:\n  - {uri: \"" + ctlURI + "\", clusters: [demo, main]}\n",
	} {
		write(body)
		poll(what, true)
		if _, err := c.Renew(ctx, slot("demo/egress-1")); err != nil {
			t.Fatalf("%s: the previous config must keep working: %v", what, err)
		}
		if e.ag.ReadOnly() {
			t.Fatalf("%s: applied", what)
		}
	}
	if logs := e.logs.String(); !strings.Contains(logs, "new config not applied") || !strings.Contains(logs, "clients.d/demo.yaml") {
		t.Fatal("the log does not name the broken file")
	}

	// changed
	write("clients:\n  - {uri: \"" + ctlURI + "\", clusters: [demo2]}\n")
	poll("a file changed", false)
	if _, err := c.Get(ctx, slot("demo/egress-1")); !client.IsCode(err, client.CodeForbiddenCluster) {
		t.Fatalf("the cluster was taken away: %v", err)
	}

	// removed
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	poll("a file removed", false)
	if _, err := c.List(ctx); !client.IsCode(err, client.CodeUnauthenticated) {
		t.Fatalf("the client of the removed file: %v", err)
	}
}

// The service notices a new included file by itself.
func TestReloadIncludedFilePolling(t *testing.T) {
	e := newModeEnv(t, tlsCA, "include: [\"clients.d/*.yaml\"]\n"+clientsCA)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.reloader.Run(ctx, 50*time.Millisecond, nil)
	time.Sleep(20 * time.Millisecond)
	if err := os.Mkdir(filepath.Join(e.dir, "clients.d"), 0o750); err != nil {
		t.Fatal(err)
	}
	e.write("clients.d/other.yaml", []byte("clients:\n  - {uri: \"spiffe://x/other\", clusters: [other]}\n"))
	deadline := testwait.Deadline(t, testwait.Default)
	for !strings.Contains(e.logs.String(), `"clients":2`) {
		if time.Now().After(deadline) {
			t.Fatalf("the new file was not picked up by polling:\n%s", e.logs.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}
