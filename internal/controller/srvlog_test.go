package controller

import (
	"net"
	"testing"
	"time"
)

// srvLogLevels — the levels of the SRV log lines so far, in order.
func srvLogLevels(t *testing.T, logs *syncBuf) (failed, again []string) {
	t.Helper()
	for _, l := range logLines(t, logs, "no instance names from SRV, discovering by addresses") {
		failed = append(failed, l["level"].(string))
	}
	for _, l := range logLines(t, logs, "instance names from SRV again") {
		again = append(again, l["level"].(string))
	}
	return failed, again
}

func eqLevels(a []string, b ...string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// #77: one SRV lookup that fails while an instance is replaced is INFO (the
// record lags behind the endpoints); a warning only when SRV keeps failing
// for poll.stale_after, and one INFO line when it answers again after it.
// /status reports the error from the first failed cycle, as before.
func TestDiscoverySRVFailureLogLevel(t *testing.T) {
	logs := &syncBuf{}
	res := &srvResolver{}
	pn := &podNet{m: map[string]string{}}
	tc := newCtlOpts(t, dnsConfig(1), Options{Resolver: res, Client: pn.client(), LogOutput: logs})
	ok := func() {
		res.set([]*net.SRV{pod("egress-0")}, nil, map[string][]string{
			"egress-0." + svc + ".": {"10.42.0.1"}, svc: {"10.42.0.1"},
		})
	}
	fail := func(target string) {
		res.set(nil, &net.DNSError{Err: "no such host", Name: target, IsNotFound: true}, map[string][]string{svc: {"10.42.0.1"}})
	}
	step := func() Report {
		r := tc.cycleNow(t)
		tc.clk.Add(time.Second) // poll.interval of dnsConfig; stale_after is 15s
		return r
	}

	ok()
	step()
	// A replacement: one failed lookup, then SRV answers again.
	fail("10-42-0-1")
	if r := step(); r.Controller.Discovery.SRVError == "" || findIssue(r, IssueDiscoveryNoNames) == nil {
		t.Errorf("the error is not reported on the first failure: %+v", r.Controller.Discovery)
	}
	ok()
	if r := step(); r.Controller.Discovery.SRVError != "" {
		t.Errorf("the error stays after SRV answered: %+v", r.Controller.Discovery)
	}
	if f, a := srvLogLevels(t, logs); !eqLevels(f, "INFO") || len(a) != 0 {
		t.Fatalf("a transient failure: failed %v, again %v", f, a)
	}

	// SRV keeps failing (with changing texts): INFO first, WARN once
	// stale_after has passed, nothing more while the text stays, and WARN
	// again only for a new text.
	fail("10-42-0-2")
	for range 15 {
		step()
	}
	if f, _ := srvLogLevels(t, logs); !eqLevels(f, "INFO", "INFO") {
		t.Fatalf("within stale_after: %v", f)
	}
	step()
	if f, _ := srvLogLevels(t, logs); !eqLevels(f, "INFO", "INFO", "WARN") {
		t.Fatalf("after stale_after: %v", f)
	}
	step()
	fail("10-42-0-3")
	step()
	if f, _ := srvLogLevels(t, logs); !eqLevels(f, "INFO", "INFO", "WARN", "WARN") {
		t.Fatalf("a new error text after the warning: %v", f)
	}
	w := logLines(t, logs, "no instance names from SRV, discovering by addresses")[2]
	if w["failing_for"] != "15s" || w["failed_cycles"] != float64(16) {
		t.Errorf("warning fields: %v", w)
	}

	// SRV answers again: one INFO line.
	ok()
	step()
	step()
	if _, a := srvLogLevels(t, logs); !eqLevels(a, "INFO") {
		t.Fatalf("recovery: %v", a)
	}
	if l := logLines(t, logs, "instance names from SRV again")[0]; l["failed_cycles"] != float64(18) {
		t.Errorf("recovery fields: %v", l)
	}
}
