package controller

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// The ConfigMap the test controllers are told to watch (Options.ConfigMap)
// and the key of the configuration file in it (the file's base name).
const (
	testCM    = "egress-controller-config"
	testCMKey = "controller.yaml"
)

// cfgVersion is a controller configuration for the fake API whose version n
// shows in check.max_wait (n seconds).
func cfgVersion(k *fakeKube, n int) string {
	return strings.Replace(scaleCtlConfig(k, "  mode: fixed\n  count: 2\n", "127.0.0.1:1"), "max_wait: 5s", fmt.Sprintf("max_wait: %ds", n), 1)
}

func maxWaitOf(c *Controller) int { return int(c.cfg.Load().Check.MaxWait.D() / time.Second) }

func reloadsOf(c *Controller, result string) float64 {
	return testutil.ToFloat64(c.metrics.reloads.WithLabelValues(result))
}

// newSourceCtl is a controller started from the file with version 1 that
// watches testCM through the fake API (only the configuration source runs).
func newSourceCtl(t *testing.T, k *fakeKube) *testCtl {
	t.Helper()
	tc := newCtlOpts(t, cfgVersion(k, 1), Options{ConfigMap: "egress/" + testCM})
	if tc.cfgSrc == nil {
		t.Fatal("no configuration source for Options.ConfigMap")
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { tc.cfgSrc.run(ctx) })
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})
	return tc
}

// A change of the ConfigMap reaches both controller replicas through the
// watch, while the mounted file still has the old content (the kubelet has
// not refreshed it yet). When the file catches up — even passing through an
// intermediate content the API has already delivered — nothing is applied
// a second time and the configuration never steps back.
func TestConfigFromAPIBothReplicas(t *testing.T) {
	var clk func() time.Time
	k := newFakeKube(t, func() time.Time { return clk() })
	k.setConfigMap(testCM, map[string]string{testCMKey: cfgVersion(k, 1)})
	leader, follower := newSourceCtl(t, k), newSourceCtl(t, k)
	clk = leader.clk.Now
	both := []*testCtl{leader, follower}

	k.setConfigMap(testCM, map[string]string{testCMKey: cfgVersion(k, 2)})
	for i, tc := range both {
		waitUntil(t, fmt.Sprintf("replica %d applies version 2 from the API", i), func() bool { return maxWaitOf(tc.Controller) == 2 })
	}
	k.setConfigMap(testCM, map[string]string{testCMKey: cfgVersion(k, 3)})
	for i, tc := range both {
		waitUntil(t, fmt.Sprintf("replica %d applies version 3 from the API", i), func() bool { return maxWaitOf(tc.Controller) == 3 })
	}
	for i, tc := range both {
		applied := reloadsOf(tc.Controller, "success")
		// The file still has version 1: the periodic re-read changes nothing.
		tc.reloadOnce()
		// The kubelet refreshes the file late: first to version 2 (already
		// superseded through the API), then to version 3.
		for _, v := range []int{2, 3} {
			writeConfig(t, tc.path, cfgVersion(k, v))
			tc.reloadOnce()
			if got := maxWaitOf(tc.Controller); got != 3 {
				t.Fatalf("replica %d: the file at version %d stepped the configuration back to %d", i, v, got)
			}
		}
		if got := reloadsOf(tc.Controller, "success"); got != applied {
			t.Errorf("replica %d: %v more reloads from the file catching up, want none", i, got-applied)
		}
		if r := tc.Report(); r.Controller.ConfigError != "" {
			t.Errorf("replica %d: config error %q", i, r.Controller.ConfigError)
		}
	}
	// Both replicas report the same configuration hash (no split).
	if a, b := leader.cfgApplied.Load().hash, follower.cfgApplied.Load().hash; a != b {
		t.Fatalf("hashes differ: %s, %s", a, b)
	}
	// The API goes away (no confirmation for longer than stale_after): the
	// file is the source again, but a content the API has already delivered
	// does not step the configuration back; a new one applies.
	k.setDown(true)
	leader.clk.Add(2 * time.Minute)
	if leader.cfgSrc.serving() {
		t.Fatal("still serving with the API down for two minutes")
	}
	writeConfig(t, leader.path, cfgVersion(k, 2))
	leader.reloadOnce()
	if got := maxWaitOf(leader.Controller); got != 3 {
		t.Fatalf("the file stepped the configuration back to %d with the API down", got)
	}
	writeConfig(t, leader.path, cfgVersion(k, 6))
	leader.reloadOnce()
	if got := maxWaitOf(leader.Controller); got != 6 {
		t.Fatalf("a new file content with the API down: version %d, want 6", got)
	}
}

// The API cannot be reached or does not allow the ConfigMap: the mounted
// file is the fallback and applies as before. When the API answers again
// with the content already applied from the file, nothing is applied twice.
func TestConfigFromAPIUnreachableFallsBackToFile(t *testing.T) {
	for _, mode := range []string{"forbidden", "down"} {
		t.Run(mode, func(t *testing.T) {
			var clk func() time.Time
			k := newFakeKube(t, func() time.Time { return clk() })
			if mode == "forbidden" {
				k.setDeny("configmaps", true)
			} else {
				k.setDown(true)
			}
			tc := newSourceCtl(t, k)
			clk = tc.clk.Now
			waitUntil(t, "the source has tried the API", func() bool { return k.count("configmaps:get") > 0 || mode == "down" })
			writeConfig(t, tc.path, cfgVersion(k, 2))
			tc.reloadOnce()
			if got := maxWaitOf(tc.Controller); got != 2 {
				t.Fatalf("the file did not apply: version %d", got)
			}
			applied := reloadsOf(tc.Controller, "success")
			k.setConfigMap(testCM, map[string]string{testCMKey: cfgVersion(k, 2)})
			if mode == "forbidden" {
				k.setDeny("configmaps", false)
			} else {
				k.setDown(false)
			}
			waitUntil(t, "the API delivers the ConfigMap", func() bool {
				tc.cfgMu.Lock()
				defer tc.cfgMu.Unlock()
				return len(tc.apiSeen) > 0
			})
			if got := reloadsOf(tc.Controller, "success"); got != applied || maxWaitOf(tc.Controller) != 2 {
				t.Fatalf("the same content from the API: %v more reloads, version %d", got-applied, maxWaitOf(tc.Controller))
			}
			// From now on a change comes through the API.
			k.setConfigMap(testCM, map[string]string{testCMKey: cfgVersion(k, 4)})
			waitUntil(t, "version 4 from the API", func() bool { return maxWaitOf(tc.Controller) == 4 })
		})
	}
}

// An invalid configuration from the API is refused like one from the file:
// the previous one stays in effect and the error is reported once, also when
// the file later shows the same content. A valid one after it applies and
// clears the error.
func TestConfigFromAPIRefusedKeepsPrevious(t *testing.T) {
	var clk func() time.Time
	k := newFakeKube(t, func() time.Time { return clk() })
	tc := newSourceCtl(t, k)
	clk = tc.clk.Now
	bad := strings.Replace(cfgVersion(k, 2), "poll: {interval: 1s", "poll: {interval: -1s", 1)
	k.setConfigMap(testCM, map[string]string{testCMKey: bad})
	waitUntil(t, "the refusal", func() bool { return reloadsOf(tc.Controller, "error") == 1 })
	if got := maxWaitOf(tc.Controller); got != 1 {
		t.Fatalf("a refused configuration was applied: version %d", got)
	}
	if r := tc.Report(); r.Controller.ConfigError == "" || hasIssue(r, IssueControllerConfigError) == nil {
		t.Fatalf("the refusal is not reported: %q %+v", r.Controller.ConfigError, r.Issues)
	}
	writeConfig(t, tc.path, bad)
	tc.reloadOnce()
	if got := reloadsOf(tc.Controller, "error"); got != 1 {
		t.Fatalf("the same refused content from the file was parsed again: %v errors", got)
	}
	// A ConfigMap without the key changes nothing.
	k.setConfigMap(testCM, map[string]string{"other.yaml": cfgVersion(k, 5)})
	k.setConfigMap(testCM, map[string]string{testCMKey: cfgVersion(k, 3)})
	waitUntil(t, "version 3 from the API", func() bool { return maxWaitOf(tc.Controller) == 3 })
	if r := tc.Report(); r.Controller.ConfigError != "" {
		t.Fatalf("the error stays after a valid configuration: %q", r.Controller.ConfigError)
	}
}

func TestConfigSourceRef(t *testing.T) {
	k := newFakeKube(t, time.Now)
	cfg, err := ParseConfig([]byte(cfgVersion(k, 1)))
	if err != nil {
		t.Fatal(err)
	}
	for ref, want := range map[string]string{
		"egress/" + testCM: "egress/" + testCM,
		testCM:             "egress/" + testCM, // the namespace of scaling.kubernetes
		"Egress/x":         "",
		"a/b/c":            "",
		"/x":               "",
	} {
		s, err := newConfigSource(nil, ref, testCMKey, cfg)
		switch {
		case want == "" && err == nil:
			t.Errorf("%q accepted", ref)
		case want != "" && err != nil:
			t.Errorf("%q: %v", ref, err)
		case want != "" && s.ns+"/"+s.name != want:
			t.Errorf("%q: %s/%s, want %s", ref, s.ns, s.name, want)
		}
	}
}
