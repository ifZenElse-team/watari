package app

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/managed"
)

func pubKey(t *testing.T) string {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(k.PublicKey().Bytes())
}

func managedConfig(base, pin string) string {
	return strings.Replace(base, "  - name: a\n", "  - name: a\n    key_source: managed\n    server_public_key: \""+pin+"\"\n", 1)
}

func (ta *testApp) put(t *testing.T, up string, body any) (int, string) {
	t.Helper()
	var b []byte
	switch v := body.(type) {
	case string:
		b = []byte(v)
	default:
		b, _ = json.Marshal(v)
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, "http://"+ta.Addr("admin")+"/v1/tunnels/"+up, bytes.NewReader(b))
	req.Header.Set(HeaderController, "egress-controller-0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

func managedOf(t *testing.T, ta *testApp, name string) managed.Status {
	t.Helper()
	_, body := ta.get(t, "/status")
	var r struct {
		Upstreams []struct {
			Name      string          `json:"name"`
			KeySource string          `json:"key_source"`
			Problem   string          `json:"problem"`
			Managed   *managed.Status `json:"managed"`
		} `json:"upstreams"`
	}
	_ = json.Unmarshal([]byte(body), &r)
	for _, u := range r.Upstreams {
		if u.Name == name && u.Managed != nil {
			return *u.Managed
		}
	}
	t.Fatalf("%s has no managed: %s", name, body)
	return managed.Status{}
}

func params(pub, pin, fp string) managed.Params {
	return managed.Params{PublicKey: pub, Slot: "cluster-a/egress-0", Address: "10.8.1.7/32", Server: managed.Server{
		Name: "vpn", Endpoint: "127.0.0.1", PublicKey: pin, ListenPort: 40001,
		Obfuscation: map[string]string{"Jc": "4", "Jmin": "10", "Jmax": "50"}, AllowedIPs: "0.0.0.0/0", Fingerprint: fp,
	}}
}

// Moving an upstream from a key file to a managed key on the fly: the previous
// tunnel works until the parameters arrive; then a restart on the new key.
// The neighbouring file upstream is not touched (mixed mode). Rollback: back
// to the file.
func TestManagedTransitionWithoutInterruption(t *testing.T) {
	ta := startApp(t)
	waitFor(t, "both tunnels healthy", func() bool { return ta.pool.HealthyCount() == 2 })
	fileTunnel := ta.b.Tunnel("a")
	bStarts := ta.b.Starts("b")
	pin := pubKey(t)
	base, _ := readFile(ta.cfg)
	writeFile(t, ta.cfg, managedConfig(base, pin))
	waitFor(t, "upstream a waits for registration, the previous key works", func() bool {
		u := upstreamState(ta.status(t), "a")
		return strings.Contains(u.Problem, i18n.T(i18n.EN, "managed.waiting")) && u.Healthy
	})
	if fileTunnel.Closed() || ta.pool.HealthyCount() != 2 {
		t.Fatal("moving to a managed key stopped the working tunnel before the parameters arrived")
	}
	ms := managedOf(t, ta, "a")
	if ms.State != managed.StateWaiting || ms.PublicKey == "" {
		t.Fatalf("managed: %+v", ms)
	}
	code, body := ta.put(t, "a", params(ms.PublicKey, pin, "fp1"))
	if code != 200 || !strings.Contains(body, `"applied"`) {
		t.Fatalf("delivery: %d %s", code, body)
	}
	waitFor(t, "tunnel a on the managed key", func() bool {
		tn := ta.b.Tunnel("a")
		return tn != fileTunnel && tn != nil && tn.PublicKey == ms.PublicKey && fileTunnel.Closed()
	})
	waitFor(t, "a healthy", func() bool { return ta.pool.HealthyCount() == 2 })
	if ta.b.Starts("b") != bStarts {
		t.Fatal("file upstream b restarted")
	}
	st := upstreamState(ta.status(t), "a")
	if st.KeySource != "managed" || st.ConfigFile != "" || st.Server == nil || st.Server.Source != "managed" {
		t.Fatalf("status a: key_source=%q config_file=%q server=%+v", st.KeySource, st.ConfigFile, st.Server)
	}
	if upstreamState(ta.status(t), "b").KeySource != "file" {
		t.Fatal("key_source of b")
	}
	ms2 := managedOf(t, ta, "a")
	if ms2.ParamsFrom == "" || !strings.HasPrefix(ms2.ParamsFrom, "egress-controller-0@") {
		t.Fatalf("params_from: %q", ms2.ParamsFrom)
	}
	// Rollback: back to the file means an immediate restart on the file.
	writeFile(t, ta.cfg, base)
	waitFor(t, "a back on the key file", func() bool {
		tn := ta.b.Tunnel("a")
		return tn != nil && tn.Key == "fake:a" && !tn.Closed()
	})
	if upstreamState(ta.status(t), "a").KeySource != "file" {
		t.Fatal("key_source is not file after the rollback")
	}
}

// The parameters endpoint: refusals and codes; a refusal does not change the working tunnel.
func TestManagedParamsHandler(t *testing.T) {
	ta := startApp(t)
	pin := pubKey(t)
	base, _ := readFile(ta.cfg)
	writeFile(t, ta.cfg, managedConfig(base, pin))
	waitFor(t, "a managed", func() bool { return upstreamState(ta.status(t), "a").KeySource == "managed" })
	pub := managedOf(t, ta, "a").PublicKey
	if code, _ := ta.put(t, "a", params(pub, pin, "fp1")); code != 200 {
		t.Fatal("good parameters not accepted")
	}
	waitFor(t, "tunnel a up", func() bool { tn := ta.b.Tunnel("a"); return tn != nil && tn.PublicKey == pub })
	starts := ta.b.Starts("a")

	wrongServer := params(pub, pubKey(t), "fp2")
	injected := params(pub, pin, "fp3")
	injected.Server.Obfuscation["Jc"] = "4\n[Peer]\nPublicKey = " + pubKey(t) + "\nEndpoint = 6.6.6.6:1"
	cases := []struct {
		name, up string
		body     any
		code     int
		errCode  string
	}{
		{"no such upstream", "zzz", params(pub, pin, "fp"), 404, managed.CodeUnknownUpstream},
		{"file upstream", "b", params(pub, pin, "fp"), 409, managed.CodeNotManaged},
		{"not JSON", "a", "{", 400, managed.CodeBadRequest},
		{"foreign instance key (stale)", "a", params(pubKey(t), pin, "fp"), 409, managed.CodeKeyMismatch},
		{"server key not the pinned one (substitution)", "a", wrongServer, 409, managed.CodeServerKeyMismatch},
		{"section injected into the config", "a", injected, 400, managed.CodeBadRequest},
	}
	for _, c := range cases {
		code, body := ta.put(t, c.up, c.body)
		if code != c.code || !strings.Contains(body, `"`+c.errCode+`"`) {
			t.Errorf("%s: %d %s", c.name, code, body)
		}
	}
	time.Sleep(200 * time.Millisecond)
	if ta.b.Starts("a") != starts || ta.b.Tunnel("a").Closed() {
		t.Fatal("rejected parameters restarted the tunnel")
	}
	_, metrics := ta.get(t, "/metrics")
	for _, want := range []string{`egress_managed_params_total{result="applied",upstream="a"} 1`,
		`egress_managed_params_total{result="rejected",upstream="a"} 2`, `egress_managed_params_total{result="stale",upstream="a"} 1`,
		`egress_managed_waiting{upstream="a"} 0`} {
		if !strings.Contains(metrics, want) {
			t.Errorf("no metric %s", want)
		}
	}
	// Another fingerprint with the same tunnel config: no restart.
	if code, body := ta.put(t, "a", params(pub, pin, "fp8")); code != 200 || !strings.Contains(body, `"applied"`) {
		t.Fatalf("new fingerprint: %d %s", code, body)
	}
	time.Sleep(300 * time.Millisecond)
	if ta.b.Starts("a") != starts {
		t.Fatal("the tunnel config is the same: no restart is needed")
	}
	// New parameters (other obfuscation): a restart with the key checked on the device.
	checks := ta.b.Checks()
	p9 := params(pub, pin, "fp9")
	p9.Server.Obfuscation["Jc"] = "6"
	if code, _ := ta.put(t, "a", p9); code != 200 {
		t.Fatal("new parameters not accepted")
	}
	waitFor(t, "restart with the new parameters", func() bool { return ta.b.Starts("a") == starts+1 })
	if ta.b.Checks() <= checks {
		t.Fatal("the new parameters were not checked on the device before stopping the working tunnel")
	}
}

func readFile(path string) (string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // a test file
	return string(b), err
}
