package controller

import (
	"encoding/json"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
)

// #82: a new controller pod whose DNS is not reachable in its first second
// went "" → critical ("no instance found (… i/o timeout)") with a WARN
// "instance discovery failed". A controller that has not found a single
// instance since its start does not know the state yet: unknown within the
// startup window (poll.stale_after), the failure logged at INFO.

// dnsTimeout is the error of a DNS server that cannot be reached.
func dnsTimeout() error {
	return &net.DNSError{Err: "i/o timeout", Name: "egress-headless.egress.svc.cluster.local.", Server: "192.0.2.53:53", IsTimeout: true}
}

// logLevels returns "level msg" of every log line so far.
func logLevels(t *testing.T, logs *syncBuf) []string {
	t.Helper()
	var out []string
	for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		lvl, _ := m["level"].(string)
		msg, _ := m["msg"].(string)
		out = append(out, lvl+" "+msg)
	}
	return out
}

func warnings(t *testing.T, logs *syncBuf) []string {
	t.Helper()
	var out []string
	for _, l := range logLevels(t, logs) {
		if strings.HasPrefix(l, "WARN ") || strings.HasPrefix(l, "ERROR ") {
			out = append(out, l)
		}
	}
	return out
}

func discLogLevels(t *testing.T, logs *syncBuf) (failed, again []string) {
	t.Helper()
	for _, l := range logLines(t, logs, "instance discovery failed") {
		failed = append(failed, l["level"].(string))
	}
	for _, l := range logLines(t, logs, "instance discovery answers again") {
		again = append(again, l["level"].(string))
	}
	return failed, again
}

// The DNS times out in the first cycles, then answers: unknown
// discovery_pending (not critical), no warning at all, then ok; one INFO
// line for the failure and one for the recovery.
func TestDiscoveryFailingAtStart(t *testing.T) {
	logs := &syncBuf{}
	res := &fakeResolver{}
	pn := &podNet{m: map[string]string{}}
	tc := newCtlOpts(t, dnsConfig(1), Options{Resolver: res, Client: pn.client(), LogOutput: logs})
	pn.set("10.42.0.1:9090", newFake(t, "egress-0", "v1", allUp))

	res.set(nil, dnsTimeout())
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictUnknown, "has not found any instance yet: instance discovery failed")
	if is := findIssue(r, IssueDiscoveryPending); is == nil || is.Severity != SeverityUnknown {
		t.Fatalf("issues: %v", issueKinds(r.Issues))
	}
	if findIssue(r, IssueNoInstances) != nil {
		t.Errorf("a false outage: %v", issueKinds(r.Issues))
	}
	// The details stay honest: the error is in the discovery block and a note.
	if r.Controller.Discovery.LastError == "" || findIssue(r, IssueDiscoveryError) == nil {
		t.Errorf("discovery: %+v, issues %v", r.Controller.Discovery, issueKinds(r.Issues))
	}
	tc.clk.Add(time.Second)
	wantVerdict(t, tc.cycleNow(t), VerdictUnknown, "instance discovery failed")
	// The alerter does not count it as an outage.
	tc.alert.mu.Lock()
	critSince, active := tc.alert.critSince, tc.alert.active
	tc.alert.mu.Unlock()
	if !critSince.IsZero() || active {
		t.Errorf("alerter: critical since %v, active %v", critSince, active)
	}

	// The DNS answers with no address yet: still pending, said as such.
	tc.clk.Add(time.Second)
	res.set(nil, nil)
	r = tc.cycleNow(t)
	wantVerdict(t, r, VerdictUnknown, "discovery returned no address")
	if findIssue(r, IssueDiscoveryPending) == nil {
		t.Fatalf("issues: %v", issueKinds(r.Issues))
	}

	tc.clk.Add(time.Second)
	res.set([]string{"10.42.0.1"}, nil)
	wantVerdict(t, tc.cycleNow(t), VerdictOK, "")

	if w := warnings(t, logs); len(w) != 0 {
		t.Errorf("warnings: %v", w)
	}
	if f, a := discLogLevels(t, logs); !eqLevels(f, "INFO") || !eqLevels(a, "INFO") {
		t.Errorf("discovery log: failed %v, again %v", f, a)
	}
	if got := verdictLog(t, logs); !slices.Equal(got, []string{VerdictUnknown, VerdictOK}) {
		t.Errorf("verdict changes in the log: %v", got)
	}
}

// The DNS keeps failing for longer than poll.stale_after: unknown until
// then, critical after it (the usual reason), and the failure is a warning
// once, at the same time.
func TestDiscoveryFailingLongerThanStaleAfter(t *testing.T) {
	logs := &syncBuf{}
	res := &fakeResolver{}
	tc := newCtlOpts(t, dnsConfig(1), Options{Resolver: res, LogOutput: logs})
	res.set(nil, dnsTimeout())
	for range 15 {
		wantVerdict(t, tc.cycleNow(t), VerdictUnknown, "instance discovery failed")
		tc.clk.Add(time.Second) // stale_after of dnsConfig is 15s
	}
	r := tc.cycleNow(t) // exactly stale_after: still within
	wantVerdict(t, r, VerdictUnknown, "")
	if w := warnings(t, logs); len(w) != 1 || w[0] != "WARN instance discovery failed" {
		t.Fatalf("warnings at stale_after: %v", w)
	}
	tc.clk.Add(time.Second)
	r = tc.cycleNow(t)
	wantVerdict(t, r, VerdictCritical, "no instance found (lookup egress-headless")
	if findIssue(r, IssueNoInstances) == nil || findIssue(r, IssueDiscoveryPending) != nil {
		t.Errorf("issues: %v", issueKinds(r.Issues))
	}
	tc.clk.Add(time.Second)
	tc.cycleNow(t)
	if f, _ := discLogLevels(t, logs); !eqLevels(f, "INFO", "WARN") {
		t.Errorf("discovery log: %v", f)
	}
	w := logLines(t, logs, "instance discovery failed")[1]
	if w["failing_for"] != "15s" || w["failed_cycles"] != float64(16) || w["keep_previous"] != true {
		t.Errorf("warning fields: %v", w)
	}
	if got := verdictLog(t, logs); !slices.Equal(got, []string{VerdictUnknown, VerdictCritical}) {
		t.Errorf("verdict changes in the log: %v", got)
	}
}

// A controller that has found its instances keeps the rules it had, also
// within its startup window: "no such name" is critical at once, a DNS
// error keeps the previous list. Only the log line changed: INFO first, a
// warning once it has lasted poll.stale_after.
func TestDiscoveryLostAfterFound(t *testing.T) {
	logs := &syncBuf{}
	res := &fakeResolver{}
	pn := &podNet{m: map[string]string{}}
	tc := newCtlOpts(t, dnsConfig(1), Options{Resolver: res, Client: pn.client(), LogOutput: logs})
	pn.set("10.42.0.1:9090", newFake(t, "egress-0", "v1", allUp))
	res.set([]string{"10.42.0.1"}, nil)
	wantVerdict(t, tc.cycleNow(t), VerdictOK, "")

	// A DNS error: the previous list is kept, still ok.
	tc.clk.Add(time.Second)
	res.set(nil, dnsTimeout())
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictOK, "")
	if r.Summary.InstancesVisible != 1 || r.Controller.Discovery.LastError == "" {
		t.Fatalf("the list must be kept: %+v / %+v", r.Summary, r.Controller.Discovery)
	}

	// No such name: critical at once, not "pending".
	tc.clk.Add(time.Second)
	res.set(nil, &net.DNSError{Err: "no such host", Name: "egress-headless", IsNotFound: true})
	r = tc.cycleNow(t)
	wantVerdict(t, r, VerdictCritical, "no instance found")
	if findIssue(r, IssueDiscoveryPending) != nil {
		t.Errorf("issues: %v", issueKinds(r.Issues))
	}
	// (The new text before the warning is DEBUG, not logged at the default level.)
	if f, _ := discLogLevels(t, logs); !eqLevels(f, "INFO") {
		t.Errorf("discovery log within stale_after: %v", f)
	}
	for range 14 {
		tc.clk.Add(time.Second)
		tc.cycleNow(t)
	}
	if f, _ := discLogLevels(t, logs); f[len(f)-1] != "WARN" {
		t.Errorf("discovery log after stale_after: %v", f)
	}
	tc.clk.Add(time.Second)
	res.set([]string{"10.42.0.1"}, nil)
	wantVerdict(t, tc.cycleNow(t), VerdictOK, "")
	if _, a := discLogLevels(t, logs); !eqLevels(a, "INFO") {
		t.Errorf("recovery: %v", a)
	}
}
