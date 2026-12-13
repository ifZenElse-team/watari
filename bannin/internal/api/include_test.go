package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/api"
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
	// Every write has another content: it is noticed whatever the
	// resolution of the file system clock (the stamp holds the content).
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(body), 0o640); err != nil {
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

// A change is noticed whatever the file system clock says: a file replaced by
// rename, or rewritten in place, with the same size and the same
// modification time. Files that did not change cause no reload.
func TestReloadNoticesSameSizeSameMtime(t *testing.T) {
	const clients = "include: [\"clients.d/*.yaml\"]\n" + clientsCA
	e := newModeEnv(t, tlsCA, clients)
	dir := filepath.Join(e.dir, "clients.d")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "other.yaml")
	other := func(cluster string) []byte {
		return []byte("clients:\n  - {uri: \"spiffe://x/other\", clusters: [" + cluster + "]}\n")
	}
	if err := os.WriteFile(file, other("aaaa"), 0o640); err != nil {
		t.Fatal(err)
	}
	e.reloader.Poll()
	reloads := func() string {
		var b strings.Builder
		_, _ = e.m.WriteTo(&b)
		var out []string
		for _, l := range strings.Split(b.String(), "\n") {
			if strings.HasPrefix(l, "bannin_config_reloads_total{") {
				out = append(out, l)
			}
		}
		return strings.Join(out, "; ")
	}
	// keepMtime runs change and puts the modification time of path back.
	keepMtime := func(path string, change func()) {
		t.Helper()
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		change()
		if err := os.Chtimes(path, st.ModTime(), st.ModTime()); err != nil {
			t.Fatal(err)
		}
	}
	// applied: the change is noticed and applied once; after it, polls of
	// the unchanged files reload nothing.
	applied := func(what string) {
		t.Helper()
		if !e.reloader.Changed() {
			t.Fatalf("%s: not noticed", what)
		}
		before := strings.Count(e.logs.String(), "config reloaded and applied")
		e.reloader.Poll()
		if strings.Count(e.logs.String(), "config reloaded and applied") != before+1 {
			t.Fatalf("%s: not applied:\n%s", what, e.logs.String())
		}
		r := reloads()
		for range 3 {
			if e.reloader.Changed() {
				t.Fatalf("%s: unchanged files reported as changed", what)
			}
			e.reloader.Poll()
		}
		if got := reloads(); got != r {
			t.Fatalf("%s: unchanged files reloaded: %s -> %s", what, r, got)
		}
	}

	keepMtime(file, func() {
		if err := os.WriteFile(file, other("bbbb"), 0o640); err != nil {
			t.Fatal(err)
		}
	})
	applied("an included file rewritten in place")

	keepMtime(file, func() {
		tmp := filepath.Join(dir, "other.tmp")
		if err := os.WriteFile(tmp, other("cccc"), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, file); err != nil {
			t.Fatal(err)
		}
	})
	applied("an included file replaced by rename")

	e.writeConfig(tlsCA, clients, "read_only: false\n")
	e.reloader.Poll()
	keepMtime(e.cfgPath, func() { e.writeConfig(tlsCA, clients, "read_only: true \n") })
	applied("the main file rewritten in place")
	if !e.ag.ReadOnly() {
		t.Fatal("read_only of the rewritten main file not applied")
	}
}

// `bannin client add` tells the running service through the local port
// (POST /reload -> Reloader.Notify): the new file is applied at once, long
// before the next poll (an hour here). Without a change the request
// reloads nothing.
func TestReloadNotifiedByLocalPort(t *testing.T) {
	e := newModeEnv(t, tlsCA, "include: [\"clients.d/*.yaml\"]\n"+clientsCA)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.reloader.Run(ctx, time.Hour, nil)
	local := httptest.NewServer(api.LocalHandler(e.ag, e.m, e.reloader.Notify))
	defer local.Close()
	post := func(url string) int {
		t.Helper()
		resp, err := http.Post(url+"/reload", "", nil) //nolint:noctx,gosec // the test server
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if code := post(local.URL); code != http.StatusAccepted {
		t.Fatalf("POST /reload: %d", code)
	}
	if err := os.Mkdir(filepath.Join(e.dir, "clients.d"), 0o750); err != nil {
		t.Fatal(err)
	}
	e.write("clients.d/other.yaml", []byte("clients:\n  - {uri: \"spiffe://x/other\", clusters: [other]}\n"))
	if code := post(local.URL); code != http.StatusAccepted {
		t.Fatalf("POST /reload: %d", code)
	}
	testwait.For(t, "the notified reload", func() bool { return strings.Contains(e.logs.String(), `"clients":2`) })
	if logs := e.logs.String(); !strings.Contains(logs, `"reason":"command"`) || strings.Count(logs, "config reloaded") != 1 {
		t.Fatalf("one reload for the command expected:\n%s", logs)
	}
	// Without the reloader the port does not take the request (404), as on
	// an older agent: the command then says the poll applies it.
	plain := httptest.NewServer(api.LocalHandler(e.ag, e.m, nil))
	defer plain.Close()
	if code := post(plain.URL); code != http.StatusNotFound {
		t.Fatalf("without a reloader: %d", code)
	}
}
