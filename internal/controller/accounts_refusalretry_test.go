package controller

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/peerstest"
)

// loopTurns runs the reconciliation loop of the connection manager (tick,
// as run does) on the test clock, with a poll cycle of the instances before
// every turn. At fixAt (between two turns, wherever it falls) fix is
// called: the person runs the command on the server. It stops at the first
// turn after fixAt where done holds and returns that turn's time (ok false:
// not within limit). turns counts the turns, fast the turns that ran only
// refusal retries (between two full reconciliations).
func loopTurns(t *testing.T, tc *testCtl, fixAt time.Time, fix func(), done func() bool, limit time.Duration) (at time.Time, turns, fast int, ok bool) {
	t.Helper()
	start := tc.clk.Now()
	fixed := false
	var fullAt time.Time
	for tc.clk.Now().Sub(start) <= limit {
		tc.cycle(t.Context())
		before := fullAt
		var wait time.Duration
		fullAt, wait, _ = tc.acc.tick(t.Context(), fullAt, false)
		turns++
		if fullAt.Equal(before) {
			fast++
		}
		if fixed && done() {
			return tc.clk.Now(), turns, fast, true
		}
		next := tc.clk.Now().Add(wait)
		if !fixed && fixAt.Before(next) {
			tc.clk.Add(fixAt.Sub(tc.clk.Now()))
			fix()
			fixed = true
		}
		tc.clk.Add(next.Sub(tc.clk.Now()))
	}
	return tc.clk.Now(), turns, fast, false
}

// The cluster awaits its registration at an agent that refuses it; the
// person registers it at some moment, however long the object has waited:
// the slot is taken within 12 s of the registration (the agent is asked
// every refusalRetry while it refuses, not with a growing backoff).
func TestRefusalRetryNoticesRegistration(t *testing.T) {
	for _, after := range []time.Duration{0, 7 * time.Second, 95 * time.Second, 3*time.Minute + 3*time.Second, 11*time.Minute + 13*time.Second} {
		t.Run(after.String(), func(t *testing.T) {
			tc, agent := newRefusalEnv(t, nil, false, false)
			agent.RefuseSource(true)
			regAt := tc.clk.Now().Add(after)
			at, turns, fast, ok := loopTurns(t, tc, regAt, func() { agent.RefuseSource(false) },
				func() bool { return len(agent.Places()) > 0 }, after+time.Minute)
			if d := at.Sub(regAt); !ok || d > 12*time.Second {
				t.Fatalf("the slot came %v after the registration (turns %d, fast %d)", d, turns, fast)
			}
			if after > time.Minute && fast == 0 {
				t.Fatalf("no refusal retry between full reconciliations (turns %d)", turns)
			}
		})
	}
}

// The same for a refusal of the slot itself that a person fixes on the
// server: a read-only agent, a server that is full.
func TestRefusalRetrySlot(t *testing.T) {
	t.Run("read_only", func(t *testing.T) {
		tc, agent := newRefusalEnv(t, nil, false, true)
		agent.SetReadOnly(true)
		fixAt := tc.clk.Now().Add(4*time.Minute + 17*time.Second)
		at, _, _, ok := loopTurns(t, tc, fixAt, func() { agent.SetReadOnly(false) }, func() bool { return len(agent.Places()) > 0 }, 6*time.Minute)
		if d := at.Sub(fixAt); !ok || d > 12*time.Second {
			t.Fatalf("the slot came %v after read_only was cleared", d)
		}
	})
	t.Run("server_full", func(t *testing.T) {
		tc, agent := newRefusalEnv(t, nil, false, true)
		_, pub := peerstest.GenKey(t)
		agent.AddPlace("cluster-b/egress-0", pub)
		agent.SetServerLimit(1) // full with another cluster's slot
		fixAt := tc.clk.Now().Add(2*time.Minute + 41*time.Second)
		at, _, _, ok := loopTurns(t, tc, fixAt, func() { agent.SetServerLimit(5) }, func() bool { return len(agent.Places()) > 1 }, 4*time.Minute)
		if d := at.Sub(fixAt); !ok || d > 12*time.Second {
			t.Fatalf("the slot came %v after the server limit was raised", d)
		}
	})
}

// Ten minutes of refusals asked every refusalRetry do not flood the
// controller's log: the agent's refusal is one WARN and then an INFO a
// minute; a refused slot is a WARN at most once a minute; the waiting
// instances are told once per interval, not on every attempt.
func TestRefusalRetryLogs(t *testing.T) {
	log := &syncBuf{}
	tc, agent, f := newRefusalEnvFake(t, nil, false, false, Options{LogOutput: log})
	var told atomic.Int32
	f.mu.Lock()
	f.other = func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/awaiting") {
			told.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}
	f.mu.Unlock()
	agent.RefuseSource(true)
	_, turns, fast, _ := loopTurns(t, tc, tc.clk.Now().Add(time.Hour), func() {}, func() bool { return false }, 10*time.Minute)
	down, still := logLines(t, log, logAgentDown), logLines(t, log, logAgentStill)
	ag := findUpstream(tc.Report(), "vpn-1").Agent
	if ag.Attempts < 55 || fast < 35 || len(down) != 1 || len(still) > 11 {
		t.Fatalf("%d attempts in %d turns (%d fast); %d WARN and %d INFO lines: %v", ag.Attempts, turns, fast, len(down), len(still), down)
	}
	if n := told.Load(); n < 15 || n > 22 {
		t.Fatalf("the instance was told %d times in 10 minutes, want about one per interval (20)", n)
	}

	// A refused slot (the agent is read-only now): its WARN at most once a
	// minute.
	log2 := &syncBuf{}
	tc2, agent2 := func() (*testCtl, *peerstest.Agent) {
		tc, a, _ := newRefusalEnvFake(t, nil, false, true, Options{LogOutput: log2})
		return tc, a
	}()
	agent2.SetReadOnly(true)
	loopTurns(t, tc2, tc2.clk.Now().Add(time.Hour), func() {}, func() bool { return false }, 10*time.Minute)
	if puts, lines := agent2.Calls("PUT"), len(logLines(t, log2, "connection manager: error")); puts < 55 || lines > 11 {
		t.Fatalf("%d refused registrations, %d log lines", puts, lines)
	}
}

// An agent that does not answer at all keeps the backoff: the loop wakes
// only for the full reconciliations, and the attempts are 30 s, 1 m, 2 m,
// 4 m, then 5 m apart, as before.
func TestRefusalRetryUnreachableBacksOff(t *testing.T) {
	e := newEnv(t, 1)
	e.tc.round(t)
	e.waitActive(t, e.copies[0])
	e.agent.SetDown(true)
	start := e.tc.clk.Now()
	_, turns, fast, _ := loopTurns(t, e.tc, start.Add(time.Hour), func() {}, func() bool { return false }, 20*time.Minute)
	ag := findUpstream(e.tc.Report(), "vpn-1").Agent
	// Attempts at 0s, 30s, 1m30s, 3m30s, 7m30s, 12m30s, 17m30s.
	if fast != 0 || turns != int(20*time.Minute/(30*time.Second))+1 || ag.Attempts != 7 || ag.Refused != "" {
		t.Fatalf("unreachable agent: %d turns (%d fast), %d attempts, refused %q; want 41 turns, none fast, 7 attempts",
			turns, fast, ag.Attempts, ag.Refused)
	}
}
