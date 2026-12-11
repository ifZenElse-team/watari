package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// A short configuration read error, then the same file: the error does not
// stick — the state and the metric return to "ok".
func TestReloadReadErrorClearsOnSameFile(t *testing.T) {
	ta := startApp(t)
	if err := os.Rename(ta.cfg, ta.cfg+".away"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "read error visible", func() bool {
		r := ta.status(t)
		return !r.Reload.OK && !r.Reload.Sources[reloadConfig].OK && r.Reload.Sources[reloadTunnel].OK
	})
	if v := testutil.ToFloat64(ta.mReloadOK); v != 0 {
		t.Errorf("metric on a read error: %v", v)
	}
	if err := os.Rename(ta.cfg+".away", ta.cfg); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "ok after the same file is back", func() bool {
		r := ta.status(t)
		return r.Reload.OK && r.Reload.LastError == "" && r.Reload.Sources[reloadConfig].OK
	})
	if v := testutil.ToFloat64(ta.mReloadOK); v != 1 {
		t.Errorf("egress_config_last_reload_success = %v after the file is back", v)
	}
}

// A broken configuration, then a successful key change: the overall state
// stays "error", the split shows where exactly.
func TestReloadBrokenConfigNotMaskedByKeys(t *testing.T) {
	ta := startApp(t)
	good, err := os.ReadFile(ta.cfg)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ta.cfg, "selection: {policy: nonsense}\n")
	waitFor(t, "configuration error", func() bool { return !ta.status(t).Reload.OK })
	writeFile(t, filepath.Join(ta.dir, "egress-0.a.conf"), "fake:a-v2")
	waitFor(t, "new key applied", func() bool {
		tun := ta.b.Tunnel("a")
		return tun != nil && tun.Key == "fake:a-v2"
	})
	time.Sleep(150 * time.Millisecond)
	r := ta.status(t)
	if r.Reload.OK || !strings.Contains(r.Reload.LastError, "config:") {
		t.Fatalf("a successful key change masked a broken configuration: %+v", r.Reload)
	}
	if src := r.Reload.Sources; src[reloadConfig].OK || !src[reloadTunnel].OK || src[reloadTunnel].LastAt == nil {
		t.Errorf("split by source: %+v", src)
	}
	if v := testutil.ToFloat64(ta.mReloadOK); v != 0 {
		t.Errorf("egress_config_last_reload_success = %v with a broken configuration", v)
	}
	if v := testutil.ToFloat64(ta.mReloadSrc.WithLabelValues(reloadTunnel)); v != 1 {
		t.Errorf("tunnel source metric = %v", v)
	}
	writeFile(t, ta.cfg, string(good))
	waitFor(t, "configuration fixed", func() bool { return ta.status(t).Reload.OK })
}

// A broken configuration, a read failure, the same broken file back: the
// error is not "forgiven".
func TestReloadReadErrorThenSameBrokenFile(t *testing.T) {
	ta := startApp(t)
	writeFile(t, ta.cfg, "selection: {policy: nonsense}\n")
	waitFor(t, "configuration error", func() bool { return !ta.status(t).Reload.OK })
	_ = os.Rename(ta.cfg, ta.cfg+".away")
	waitFor(t, "read error", func() bool {
		return strings.Contains(ta.status(t).Reload.Sources[reloadConfig].LastError, "reading")
	})
	_ = os.Rename(ta.cfg+".away", ta.cfg)
	waitFor(t, "parse error again", func() bool {
		e := ta.status(t).Reload.Sources[reloadConfig].LastError
		return e != "" && !strings.Contains(e, "reading")
	})
	if ta.status(t).Reload.OK {
		t.Fatal("the same broken file coming back was counted as a success")
	}
}
