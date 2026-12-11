package controller

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Registration at an agent with a join token: the agent does not know the
// controller's key until the controller presents the token of the server.

const goodToken = "bnj_0123456789abcdef.GOODGOODGOODGOODGOODGOODGOODGOODGOODGOODGOO"

// joinEnv is newEnv with a join token file configured for vpn-1 ("" — the
// file is absent, as with a Secret that does not exist).
func joinEnv(t *testing.T, token string) (*env, string) {
	t.Helper()
	e := newEnv(t, 1)
	file := filepath.Join(t.TempDir(), "vpn-1")
	if token != "" {
		writeConfig(t, file, token+"\n")
	}
	e.tc.tune(func(c *Config) {
		c.Accounts.Servers = slices.Clone(c.Accounts.Servers)
		c.Accounts.Servers[0].JoinTokenFile = file
	})
	return e, file
}

// retryNow drops the backoff of the server: the next reconciliation calls
// the agent again.
func (e *env) retryNow() {
	m := e.tc.acc
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, st := range m.servers {
		st.nextTry = time.Time{}
	}
}

func (e *env) noSecretInOutput(t *testing.T, rep Report, tokens ...string) {
	t.Helper()
	for _, tok := range tokens {
		secret := tok[strings.Index(tok, ".")+1:]
		if strings.Contains(e.ctlLog.String(), secret) {
			t.Fatal("the join token is in the controller log")
		}
		for _, is := range rep.Issues {
			if strings.Contains(is.Text, secret) {
				t.Fatalf("the join token is in an issue: %s", is.Text)
			}
		}
		for _, u := range rep.Upstreams {
			if u.Agent != nil && (strings.Contains(u.Agent.LastError, secret) || u.Agent.Join != nil && strings.Contains(u.Agent.Join.Error, secret)) {
				t.Fatal("the join token is in the report")
			}
		}
	}
}

func TestJoinTokenRegisters(t *testing.T) {
	for _, code := range []string{client.CodeForbiddenSource, client.CodeUnauthenticated} {
		t.Run(code, func(t *testing.T) {
			e, _ := joinEnv(t, goodToken)
			e.agent.RequireJoin(goodToken, code)
			rep := e.tc.round(t)
			if n := e.agent.Calls("JOIN"); n != 1 {
				t.Fatalf("join calls: %d", n)
			}
			// The same reconciliation goes on: the slot is registered at once.
			e.waitActive(t, e.copies[0])
			if len(e.agent.Places()) != 1 {
				t.Fatalf("slots: %v", e.agent.Places())
			}
			u := findUpstream(rep, "vpn-1")
			if !u.Agent.Reachable || u.Agent.Join == nil || u.Agent.Join.State != JoinJoined || u.Agent.Join.At == nil || u.Agent.Join.Code != "" {
				t.Fatalf("agent: %+v join: %+v", u.Agent, u.Agent.Join)
			}
			if hasIssue(rep, IssueAgentJoinFailed) != nil || hasIssue(rep, IssueAgentUnreachable) != nil {
				t.Fatalf("issues: %+v", rep.Issues)
			}
			if !strings.Contains(e.ctlLog.String(), "registered with the join token") {
				t.Fatal("no log line about the registration")
			}
			// A spent token left in the file does nothing: the controller is known.
			for range 3 {
				rep = e.tc.round(t)
			}
			if n := e.agent.Calls("JOIN"); n != 1 {
				t.Fatalf("join called again: %d", n)
			}
			e.noSecretInOutput(t, rep, goodToken)
		})
	}
}

func TestJoinTokenRejected(t *testing.T) {
	const bad = "bnj_0123456789abcdef.BADBADBADBADBADBADBADBADBADBADBADBADBADBADB"
	e, file := joinEnv(t, bad)
	e.agent.RequireJoin(goodToken, client.CodeForbiddenSource)
	rep := e.tc.round(t)
	if n := e.agent.Calls("JOIN"); n != 1 {
		t.Fatalf("join calls: %d", n)
	}
	is := hasIssue(rep, IssueAgentJoinFailed)
	if is == nil || is.Severity != SeverityDegraded || !strings.Contains(is.Text, client.CodeInvalidJoinToken) ||
		!strings.Contains(is.Text, "vpn-1") || !strings.Contains(is.Text, "bannin token create") {
		t.Fatalf("issue: %+v", rep.Issues)
	}
	u := findUpstream(rep, "vpn-1")
	if u.Agent.Reachable || u.Agent.Join == nil || u.Agent.Join.State != JoinFailed || u.Agent.Join.Code != client.CodeInvalidJoinToken ||
		!strings.Contains(u.Agent.Join.Error, i18n.T(i18n.EN, "peers.code.invalid_join_token")) {
		t.Fatalf("join: %+v", u.Agent.Join)
	}
	if ru := findUpstream(e.tc.ReportIn(i18n.RU), "vpn-1").Agent.Join.Error; !strings.Contains(ru, i18n.T(i18n.RU, "peers.code.invalid_join_token")) {
		t.Fatalf("in Russian: %q", ru)
	}
	// The same value is not presented again, however many reconciliations pass.
	for range 4 {
		e.retryNow()
		rep = e.tc.round(t)
	}
	if n := e.agent.Calls("JOIN"); n != 1 {
		t.Fatalf("a refused token was presented again: %d calls", n)
	}
	if hasIssue(rep, IssueAgentJoinFailed) == nil {
		t.Fatal("the issue is gone while nothing changed")
	}
	// The leader's outcome travels to a follower with its code.
	var st ReplicaState
	raw, _ := json.Marshal(e.tc.ownReplicaStateIn(i18n.EN))
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "BADBAD") {
		t.Fatal("the join token is in the replica state")
	}
	if len(st.Accounts.Servers) != 1 || st.Accounts.Servers[0].JoinCode != client.CodeInvalidJoinToken ||
		st.Accounts.Servers[0].JoinError == "" || st.Accounts.Servers[0].JoinErrorAt == nil {
		t.Fatalf("replica state: %+v", st.Accounts.Servers)
	}
	merged := mergeLeaderAccounts(accountsView{servers: map[string]serverState{"vpn-1": {}}, slots: map[string]slotState{}},
		leaderInput{source: SourceLeader, state: &st})
	if j := merged.servers["vpn-1"].join; j.err == nil || j.code != client.CodeInvalidJoinToken || !strings.Contains(i18n.Text(i18n.RU, j.err), i18n.T(i18n.RU, "peers.code.invalid_join_token")) {
		t.Fatalf("merged: %+v", j)
	}

	// A new value in the Secret is tried.
	if err := os.WriteFile(file, []byte(goodToken), 0o600); err != nil {
		t.Fatal(err)
	}
	e.retryNow()
	rep = e.tc.round(t)
	if n := e.agent.Calls("JOIN"); n != 2 {
		t.Fatalf("the new token was not presented: %d calls", n)
	}
	e.waitActive(t, e.copies[0])
	if hasIssue(rep, IssueAgentJoinFailed) != nil || findUpstream(rep, "vpn-1").Agent.Join.State != JoinJoined {
		t.Fatalf("after the new token: %+v", rep.Issues)
	}
	e.noSecretInOutput(t, rep, bad, goodToken)
}

// An agent without the endpoint: said once, in words, and not asked again.
func TestJoinTokenOldAgent(t *testing.T) {
	e, _ := joinEnv(t, goodToken)
	e.agent.RequireJoin("", client.CodeUnauthenticated)
	e.agent.SetNoJoin(true)
	var rep Report
	for range 3 {
		e.retryNow()
		rep = e.tc.round(t)
	}
	if n := e.agent.Calls("JOIN"); n != 1 {
		t.Fatalf("join calls: %d", n)
	}
	is := hasIssue(rep, IssueAgentJoinFailed)
	if is == nil || !strings.Contains(is.Text, "does not support join tokens (HTTP 404 not_found)") {
		t.Fatalf("issues: %+v", rep.Issues)
	}
	if j := findUpstream(rep, "vpn-1").Agent.Join; j.State != JoinFailed || j.Code != client.CodeNotFound {
		t.Fatalf("join: %+v", j)
	}
}

// A refusal that the server administrator can lift is retried (with the
// backoff of the server), a cluster outside the token is final.
func TestJoinTokenRetriable(t *testing.T) {
	e, _ := joinEnv(t, goodToken)
	e.agent.RequireJoin(goodToken, client.CodeForbiddenSource)
	e.agent.SetJoinError(client.CodeJoinConflict)
	rep := e.tc.round(t)
	if is := hasIssue(rep, IssueAgentJoinFailed); is == nil || !strings.Contains(is.Text, client.CodeJoinConflict) {
		t.Fatalf("issues: %+v", rep.Issues)
	}
	// with the backoff in effect nothing is called
	e.tc.round(t)
	if n := e.agent.Calls("JOIN"); n != 1 {
		t.Fatalf("join without backoff: %d", n)
	}
	e.retryNow()
	e.tc.round(t)
	if n := e.agent.Calls("JOIN"); n != 2 {
		t.Fatalf("a conflict was not retried: %d", n)
	}
	e.agent.SetJoinError("")
	e.retryNow()
	rep = e.tc.round(t)
	e.waitActive(t, e.copies[0])
	if hasIssue(rep, IssueAgentJoinFailed) != nil {
		t.Fatalf("issues: %+v", rep.Issues)
	}
}

func TestJoinTokenNotUsed(t *testing.T) {
	t.Run("the agent knows the controller", func(t *testing.T) {
		e, _ := joinEnv(t, goodToken)
		rep := e.tc.round(t)
		e.waitActive(t, e.copies[0])
		if n := e.agent.Calls("JOIN"); n != 0 {
			t.Fatalf("join calls: %d", n)
		}
		if j := findUpstream(rep, "vpn-1").Agent.Join; j == nil || j.State != "" {
			t.Fatalf("join: %+v", j)
		}
	})
	t.Run("no file", func(t *testing.T) {
		e, _ := joinEnv(t, "")
		e.agent.RequireJoin(goodToken, client.CodeForbiddenSource)
		rep := e.tc.round(t)
		if n := e.agent.Calls("JOIN"); n != 0 {
			t.Fatalf("join calls: %d", n)
		}
		if hasIssue(rep, IssueAgentUnreachable) == nil || hasIssue(rep, IssueAgentJoinFailed) != nil {
			t.Fatalf("issues: %+v", rep.Issues)
		}
	})
	t.Run("no token configured", func(t *testing.T) {
		e := newEnv(t, 1)
		e.agent.RequireJoin(goodToken, client.CodeForbiddenSource)
		rep := e.tc.round(t)
		if n := e.agent.Calls("JOIN"); n != 0 {
			t.Fatalf("join calls: %d", n)
		}
		if findUpstream(rep, "vpn-1").Agent.Join != nil {
			t.Fatal("join in the report without a token")
		}
	})
	t.Run("another agent error", func(t *testing.T) {
		e, _ := joinEnv(t, goodToken)
		e.agent.SetDown(true)
		e.tc.round(t)
		if n := e.agent.Calls("JOIN"); n != 0 {
			t.Fatalf("join calls: %d", n)
		}
	})
}

// The agent does not answer at all (its door is shut for an unknown key
// without an active token): the note says what to look at.
func TestJoinTokenWaiting(t *testing.T) {
	e, _ := joinEnv(t, goodToken)
	e.tc.tune(func(c *Config) { c.Accounts.Servers[0].Agent = "https://127.0.0.1:1" })
	rep := e.tc.round(t)
	is := hasIssue(rep, IssueAgentUnreachable)
	if is == nil || !strings.Contains(is.Text, "bannin token list") {
		t.Fatalf("issues: %+v", rep.Issues)
	}
	if hasIssue(rep, IssueAgentJoinFailed) != nil {
		t.Fatal("a token that was not presented is not a refusal")
	}
}

func TestJoinTokenFileConfig(t *testing.T) {
	cfg := "accounts:\n  cluster: a\n  tls: {cert_file: /c, key_file: /k, ca_file: /ca}\n  servers:\n    - {upstream: vpn-1, agent: \"https://vpn1.example.com:7443\", join_token_file: %s}\n"
	if _, err := ParseConfig([]byte(staticConfig(1, "127.0.0.1:1") + strings.Replace(cfg, "%s", "/etc/egress-controller/peers-join/vpn-1", 1))); err != nil {
		t.Fatal(err)
	}
	_, err := ParseConfig([]byte(staticConfig(1, "127.0.0.1:1") + strings.Replace(cfg, "%s", "relative/path", 1)))
	if err == nil || !strings.Contains(err.Error(), "join_token_file") {
		t.Fatalf("a relative path: %v", err)
	}
}

// A join token file that is there but cannot be read is not "no token": the
// state is failed with its own code and the issue names the file; once the
// file is readable the token is presented.
func TestJoinTokenFileUnreadable(t *testing.T) {
	e, file := joinEnv(t, "")
	if err := os.Mkdir(file, 0o700); err != nil { // reading a directory fails on every platform
		t.Fatal(err)
	}
	e.agent.RequireJoin(goodToken, client.CodeForbiddenSource)
	rep := e.tc.round(t)
	if n := e.agent.Calls("JOIN"); n != 0 {
		t.Fatalf("join calls without a token: %d", n)
	}
	is := hasIssue(rep, IssueAgentJoinFailed)
	if is == nil || is.Severity != SeverityDegraded || !strings.Contains(is.Text, "cannot be read") || !strings.Contains(is.Text, file) {
		t.Fatalf("issue: %+v", rep.Issues)
	}
	u := findUpstream(rep, "vpn-1")
	if u.Agent.Join == nil || u.Agent.Join.State != JoinFailed || u.Agent.Join.Code != CodeJoinTokenUnreadable {
		t.Fatalf("join: %+v", u.Agent.Join)
	}
	if ru := findUpstream(e.tc.ReportIn(i18n.RU), "vpn-1").Agent.Join.Error; !strings.Contains(ru, i18n.T(i18n.RU, "accounts.join.token_unreadable", "file", file, "error", "")[:20]) {
		t.Fatalf("in Russian: %q", ru)
	}
	for range 3 {
		e.retryNow()
		e.tc.round(t)
	}
	if n := strings.Count(e.ctlLog.String(), "join token file unusable"); n != 1 {
		t.Fatalf("the log line about the token file: %d times", n)
	}

	// A file that is too large is not a token either.
	if tok, err := readJoinToken(filepath.Join(file, "absent")); tok != "" || err != nil {
		t.Fatalf("an absent file is no token, not an error: %q %v", tok, err)
	}
	big := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(big, bytes.Repeat([]byte("x"), joinTokenMax+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readJoinToken(big); err == nil {
		t.Fatal("an oversized token file accepted")
	}

	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, file, goodToken+"\n")
	e.retryNow()
	rep = e.tc.round(t)
	if n := e.agent.Calls("JOIN"); n != 1 {
		t.Fatalf("join calls after the file became readable: %d", n)
	}
	if hasIssue(rep, IssueAgentJoinFailed) != nil {
		t.Fatalf("issues: %+v", rep.Issues)
	}
}
