package controller

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// logLines — the controller's log lines with the given msg, in order.
func logLines(t *testing.T, log *syncBuf, msg string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(log.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %q", line)
		}
		if m["msg"] == msg {
			out = append(out, m)
		}
	}
	return out
}

// agentJSON — upstreams[].agent of the upstream as it is in the /status JSON.
func agentJSON(t *testing.T, rep Report, upstream string) map[string]any {
	t.Helper()
	b, err := json.Marshal(findUpstream(rep, upstream).Agent)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

const (
	logAgentDown  = "bannin agent unreachable"
	logAgentStill = "bannin agent still unreachable"
	logAgentBack  = "bannin agent reachable again"
)

// TestAccountsAgentRetryVisible — an outage of the agent that lasts through
// the whole backoff: the log, /status and issues[] say all the time that the
// retries go on and when the next one is, and all of it is gone after the
// recovery.
func TestAccountsAgentRetryVisible(t *testing.T) {
	e := newEnv(t, 1)
	e.tc.round(t)
	e.waitActive(t, e.copies[0])
	acc := e.tc.cfg.Load().Accounts
	step, retryMax := acc.Interval.D(), acc.RetryMax.D()
	if step != 30*time.Second || retryMax != time.Minute {
		t.Fatalf("defaults changed: interval %v, retry_max %v", step, retryMax)
	}
	// The growth is seen with a retry_max of 5m (the default before
	// 1.9.0-rc.4; TestAccountsAgentRetryDefaultCap covers the default).
	e.tc.tune(func(c *Config) { c.Accounts.RetryMax = Duration(5 * time.Minute) })
	if a := agentJSON(t, e.tc.Report(), "vpn-1"); a["unreachable_since"] != nil || a["attempts"] != nil || a["next_try_at"] != nil {
		t.Fatalf("a reachable agent has outage fields: %v", a)
	}

	e.agent.SetDown(true)
	t0 := e.tc.clk.Now()
	// Reconciliation every interval for 20 minutes. Attempts are made at
	// 0s, 30s, 1m30s, 3m30s, 7m30s, 12m30s, 17m30s: the backoff is 30s, 1m,
	// 2m, 4m, then retry_max (5m).
	type seen struct {
		at       time.Duration
		attempts int
		next     time.Duration // next_try_at relative to the start of the outage
		text     string
	}
	var got []seen
	for at := time.Duration(0); at <= 20*time.Minute; at += step {
		rep := e.tc.round(t)
		ag := findUpstream(rep, "vpn-1").Agent
		is := hasIssue(rep, IssueAgentUnreachable)
		if ag.Reachable || ag.UnreachableSince == nil || ag.NextTryAt == nil || is == nil {
			t.Fatalf("%v: agent %+v, issues %+v", at, ag, rep.Issues)
		}
		if !ag.UnreachableSince.Equal(t0) {
			t.Fatalf("%v: unreachable_since %v, want the first failure %v", at, ag.UnreachableSince, t0)
		}
		if len(got) == 0 || got[len(got)-1].attempts != ag.Attempts {
			got = append(got, seen{at, ag.Attempts, ag.NextTryAt.Sub(t0), is.Text})
		}
		e.tc.clk.Add(step)
	}
	want := []seen{
		{0, 1, 30 * time.Second, "next attempt in less than a minute"},
		{30 * time.Second, 2, 90 * time.Second, "next attempt in 1m"},
		{90 * time.Second, 3, 210 * time.Second, "next attempt in 2m"},
		{210 * time.Second, 4, 450 * time.Second, "next attempt in 4m"},
		{450 * time.Second, 5, 750 * time.Second, "next attempt in 5m"},
		{750 * time.Second, 6, 1050 * time.Second, "next attempt in 5m"},
		{1050 * time.Second, 7, 1350 * time.Second, "next attempt in 5m"},
	}
	if len(got) != len(want) {
		t.Fatalf("attempts seen in /status: %+v", got)
	}
	for i, w := range want {
		g := got[i]
		if g.at != w.at || g.attempts != w.attempts || g.next != w.next || !strings.Contains(g.text, w.text) {
			t.Errorf("attempt %d: at %v attempts %d next_try_at +%v text %q; want at %v attempts %d next +%v text with %q",
				i+1, g.at, g.attempts, g.next, g.text, w.at, w.attempts, w.next, w.text)
		}
	}

	// The log: one WARN for the outage, then an INFO for every further failed
	// attempt (they are at least interval apart, at the cap — retry_max).
	down, still := logLines(t, e.ctlLog, logAgentDown), logLines(t, e.ctlLog, logAgentStill)
	if len(down) != 1 || down[0]["level"] != "WARN" || down[0]["attempt"] != 1.0 || down[0]["retry_in"] != float64(30*time.Second) ||
		down[0]["upstream"] != "vpn-1" || down[0]["op"] != accOpList {
		t.Fatalf("first failure: %v", down)
	}
	if len(still) != len(want)-1 {
		t.Fatalf("%d lines %q, want one per further attempt (%d): %v", len(still), logAgentStill, len(want)-1, still)
	}
	for i, l := range still {
		w := want[i+1]
		since, _ := time.Parse(time.RFC3339Nano, l["since"].(string))
		if l["level"] != "INFO" || l["attempt"] != float64(w.attempts) || l["retry_in"] != float64(w.next-w.at) ||
			l["unreachable_for"] != float64(w.at) || !since.Equal(t0) || l["error"] == "" || l["upstream"] != "vpn-1" {
			t.Errorf("repeat %d: %v", i+1, l)
		}
	}
	if back := logLines(t, e.ctlLog, logAgentBack); len(back) != 0 {
		t.Fatalf("recovery logged during the outage: %v", back)
	}

	// The clock is now 2 minutes before the next attempt. The same in Russian; the countdown in the text is coarse (whole minutes).
	ru := hasIssue(e.tc.ReportIn(i18n.RU), IssueAgentUnreachable)
	if ru == nil || !strings.Contains(ru.Text, i18n.T(i18n.RU, "accounts.retry.in", "in", i18n.Age(2*time.Minute))) {
		t.Fatalf("issue text in Russian: %+v", ru)
	}
	if txt := RenderText(e.tc.Report()); !strings.Contains(txt, "next attempt in 2m") {
		t.Errorf("text view without the next attempt:\n%s", txt)
	}

	// Recovery: the line with the length of the outage and the number of
	// failed attempts; the outage fields are gone from /status.
	e.agent.SetDown(false)
	e.tc.clk.Add(4 * time.Minute)
	rep := e.tc.round(t)
	back := logLines(t, e.ctlLog, logAgentBack)
	if len(back) != 1 || back[0]["level"] != "INFO" || back[0]["failed_attempts"] != 7.0 ||
		back[0]["unreachable_for"] != float64(e.tc.clk.Now().Sub(t0)) || back[0]["upstream"] != "vpn-1" {
		t.Fatalf("recovery: %v", back)
	}
	a := agentJSON(t, rep, "vpn-1")
	if a["reachable"] != true || hasIssue(rep, IssueAgentUnreachable) != nil {
		t.Fatalf("after the recovery: %v, %+v", a, rep.Issues)
	}
	for _, f := range []string{"unreachable_since", "attempts", "next_try_at"} {
		if _, ok := a[f]; ok {
			t.Errorf("%s is still in /status after the recovery: %v", f, a[f])
		}
	}

	// The next outage starts from the beginning: a new WARN, attempt 1.
	e.agent.SetDown(true)
	e.tc.clk.Add(step)
	rep = e.tc.round(t)
	down = logLines(t, e.ctlLog, logAgentDown)
	if ag := findUpstream(rep, "vpn-1").Agent; len(down) != 2 || down[1]["attempt"] != 1.0 || ag.Attempts != 1 ||
		!ag.UnreachableSince.Equal(e.tc.clk.Now()) {
		t.Fatalf("second outage: %v, agent %+v", down, ag)
	}
}

// TestAccountsAgentRetryDefaultCap — round 2 of 1.9.0-rc.3: an agent that
// does not answer at all (a firewall) was retried up to 5 minutes apart, so
// after the fix nothing happened for minutes. With the default retry_max
// (1m) the attempts are 30 s, then a minute apart, and the controller
// reconnects within retry_max plus one interval of the fix, whenever it
// comes.
func TestAccountsAgentRetryDefaultCap(t *testing.T) {
	e := newEnv(t, 1)
	e.tc.round(t)
	e.waitActive(t, e.copies[0])
	step := e.tc.cfg.Load().Accounts.Interval.D()
	e.agent.SetDown(true)
	t0 := e.tc.clk.Now()
	var attempts []time.Duration
	for at := time.Duration(0); at <= 10*time.Minute; at += step {
		ag := findUpstream(e.tc.round(t), "vpn-1").Agent
		if len(attempts) < ag.Attempts {
			attempts = append(attempts, at)
		}
		if ag.NextTryAt != nil && ag.NextTryAt.Sub(e.tc.clk.Now()) > time.Minute {
			t.Fatalf("%v: next attempt in %v, more than retry_max", at, ag.NextTryAt.Sub(e.tc.clk.Now()))
		}
		e.tc.clk.Add(step)
	}
	for i := 2; i < len(attempts); i++ {
		if gap := attempts[i] - attempts[i-1]; gap != time.Minute {
			t.Fatalf("attempts %v: gap %v, want 1m", attempts, gap)
		}
	}
	if len(attempts) < 10 || attempts[1] != 30*time.Second {
		t.Fatalf("attempts %v", attempts)
	}
	// The firewall is fixed between two attempts: back within a minute
	// and a half.
	e.agent.SetDown(false)
	fixed := e.tc.clk.Now()
	for !findUpstream(e.tc.round(t), "vpn-1").Agent.Reachable {
		if e.tc.clk.Now().Sub(fixed) > time.Minute+step {
			t.Fatalf("not reconnected %v after the fix (outage since %v)", e.tc.clk.Now().Sub(fixed), t0)
		}
		e.tc.clk.Add(step)
	}
}

// TestAccountsAgentRetryLogLimit — retry_max equal to interval: attempts are
// made on every reconciliation, and the log does not follow them — the
// repeats are limited to one per retryLogEvery; the attempt number in the
// line shows how many were made in between.
func TestAccountsAgentRetryLogLimit(t *testing.T) {
	e := newEnv(t, 1)
	e.tc.round(t)
	e.waitActive(t, e.copies[0])
	const step = 10 * time.Second
	e.tc.tune(func(c *Config) { c.Accounts.Interval, c.Accounts.RetryMax = Duration(step), Duration(step) })
	e.agent.SetDown(true)
	const total = 5 * time.Minute
	for at := time.Duration(0); at <= total; at += step {
		e.tc.round(t)
		e.tc.clk.Add(step)
	}
	if ag := findUpstream(e.tc.Report(), "vpn-1").Agent; ag.Attempts != int(total/step)+1 {
		t.Fatalf("attempts %d, want one per reconciliation (%d)", ag.Attempts, int(total/step)+1)
	}
	down, still := logLines(t, e.ctlLog, logAgentDown), logLines(t, e.ctlLog, logAgentStill)
	if len(down) != 1 || len(still) != int(total/retryLogEvery) {
		t.Fatalf("%d WARN and %d INFO lines for %d attempts, want 1 and %d", len(down), len(still), int(total/step)+1, int(total/retryLogEvery))
	}
	for i, l := range still {
		if want := float64(1 + (i+1)*int(retryLogEvery/step)); l["attempt"] != want {
			t.Errorf("repeat %d: attempt %v, want %v", i+1, l["attempt"], want)
		}
	}
}

// TestAccountsAgentRetryErrorChanged — the error changes during an outage:
// that is news (WARN), but the outage is the same — its start and the attempt
// count go on.
func TestAccountsAgentRetryErrorChanged(t *testing.T) {
	e := newEnv(t, 1)
	e.tc.round(t)
	e.waitActive(t, e.copies[0])
	e.agent.SetDown(true)
	t0 := e.tc.clk.Now()
	e.tc.round(t)
	// Another address: nobody listens there, and the situation changed — the
	// attempt is made at once, without the accumulated backoff.
	e.tc.clk.Add(time.Second)
	e.tc.tune(func(c *Config) {
		srv := append([]AgentServer(nil), c.Accounts.Servers...)
		srv[0].Agent = "https://127.0.0.1:1"
		c.Accounts.Servers = srv
	})
	rep := e.tc.round(t)
	down := logLines(t, e.ctlLog, logAgentDown)
	if len(down) != 2 || down[1]["level"] != "WARN" || down[1]["attempt"] != 2.0 {
		t.Fatalf("a changed error is a new WARN of the same outage: %v", down)
	}
	if ag := findUpstream(rep, "vpn-1").Agent; ag.Attempts != 2 || !ag.UnreachableSince.Equal(t0) {
		t.Fatalf("agent: %+v", ag)
	}
	if still := logLines(t, e.ctlLog, logAgentStill); len(still) != 0 {
		t.Fatalf("repeat lines: %v", still)
	}
}

// TestAccountsAgentRetryNoAlertChurn — the countdown in the agent_unreachable
// text changes as time goes, and nothing that notifications or consumers
// compare changes with it: the issue is a note, so it is neither the verdict
// nor the reason (the alert text and the operator's conditions are made of
// those), and the alerter has nothing to send.
func TestAccountsAgentRetryNoAlertChurn(t *testing.T) {
	e := newEnv(t, 1)
	e.tc.round(t)
	e.waitActive(t, e.copies[0])
	// The steady state the outage is compared with: the new tunnel probed
	// healthy too (its first probe may still be running on a loaded machine).
	e.copies[0].waitHealthy(t, "vpn-1")
	base := e.tc.round(t)
	e.agent.SetDown(true)
	// Two failed attempts: the backoff is a minute, so the text has a countdown.
	e.tc.round(t)
	e.tc.clk.Add(30 * time.Second)
	e.tc.round(t)
	texts := map[string]bool{}
	for range 12 {
		rep := e.tc.round(t)
		is := hasIssue(rep, IssueAgentUnreachable)
		if is == nil || is.Severity != SeverityNote {
			t.Fatalf("issues: %+v", rep.Issues)
		}
		texts[is.Text] = true
		if rep.Verdict != base.Verdict || rep.Reason != base.Reason || len(rep.Problems) != 0 {
			t.Fatalf("verdict %q reason %q problems %v; before the outage: %q %q", rep.Verdict, rep.Reason, rep.Problems, base.Verdict, base.Reason)
		}
		if a := rep.Alert; a.Active || a.Pending != "" || a.CriticalSince != nil || a.LastSentAt != nil {
			t.Fatalf("alert state: %+v", a)
		}
		e.tc.alert.step(t.Context())
		e.tc.clk.Add(5 * time.Second)
	}
	// A minute passed in 5 s steps: "in 1m", "in less than a minute", then
	// attempts with a longer backoff — the text did change, at most once a
	// minute per backoff step and never every report.
	if len(texts) < 2 || len(texts) > 4 {
		t.Fatalf("issue texts over a minute: %v", texts)
	}
	if e.tc.Report().Alert.LastSentAt != nil {
		t.Fatal("an alert was sent")
	}
}

// TestRetryMsg — the next attempt in words: whole minutes rounded up, so the
// text of the issue changes at most once a minute.
func TestRetryMsg(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		in   time.Duration
		want string
	}{
		{-time.Second, "retrying now"}, {0, "retrying now"},
		{time.Second, "next attempt in less than a minute"}, {59 * time.Second, "next attempt in less than a minute"},
		{time.Minute, "next attempt in 1m"}, {61 * time.Second, "next attempt in 2m"}, {2 * time.Minute, "next attempt in 2m"},
		{4*time.Minute + time.Second, "next attempt in 5m"}, {5 * time.Minute, "next attempt in 5m"},
	} {
		if got := retryMsg(now.Add(c.in), now).In(i18n.EN); got != c.want {
			t.Errorf("%v: %q, want %q", c.in, got, c.want)
		}
	}
	// Every second of a minute gives the same text.
	first := retryMsg(now.Add(3*time.Minute), now).In(i18n.RU)
	for s := range 60 {
		if got := retryMsg(now.Add(3*time.Minute), now.Add(time.Duration(s)*time.Second)).In(i18n.RU); got != first {
			t.Fatalf("second %d: %q, want %q", s, got, first)
		}
	}
}
