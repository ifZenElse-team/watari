package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Registration at an agent with a join token (accounts.servers[].
// join_token_file).
//
// An agent that does not know the controller's key answers the slot list
// with unauthenticated or forbidden_source (the agent lets an unknown key in
// only while a join token for its address is active, and only to
// POST /v1/join). When that happens and a token is configured for the
// server, the leader presents it once: on success the agent has registered
// the key as a client and the reconciliation goes on at once; a refusal is
// kept (state, issue agent_join_failed) and the same token value is not
// presented again — a new value in the file (the Secret was updated) is. A
// token that has done its job may stay in the file: a registered controller
// never calls join.

// accOpJoin is the op label of a join call in the metrics.
const accOpJoin = "join"

// Join states in /status (upstreams[].agent.join.state).
const (
	JoinJoined = "joined"
	JoinFailed = "failed"
)

// joinState — what happened to the join token of one server.
type joinState struct {
	// tried — hash of the token value the agent has refused for good: it is
	// not presented again.
	tried string
	// err — the last refusal (nil — none, or the agent has answered a slot
	// list since); code — the agent's error code.
	err   error
	code  string
	errAt time.Time
	// joinedAt — when the agent registered this controller with a token.
	joinedAt time.Time
	// waiting — a token is configured and not refused, but the agent has
	// never let this controller in (the connection is cut or the handshake
	// rejected): the token could not be presented.
	waiting bool
}

// joinTokenMax is the size limit of a join token file.
const joinTokenMax = 4096

// CodeJoinTokenUnreadable is the join code (upstreams[].agent.join.code) of
// a token file that exists but cannot be used; the other codes are the
// agent's.
const CodeJoinTokenUnreadable = "join_token_unreadable"

// readJoinToken reads the token of a server; "" — none (no file configured,
// the Secret or its key is absent, the file is empty). A file that is there
// but cannot be read (permissions, an I/O error) or is not a token (too
// large) is an error, not "no token": otherwise the controller would
// silently never register.
func readJoinToken(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	b, err := os.ReadFile(path) // #nosec G304 -- the path comes from the controller's configuration
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "", nil
	case err != nil:
		return "", i18n.Errorf("accounts.join.token_unreadable", "file", path, "error", err)
	case len(b) > joinTokenMax:
		return "", i18n.Errorf("accounts.join.token_too_large", "file", path, "max", joinTokenMax)
	}
	return strings.TrimSpace(string(b)), nil
}

func tokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// unknownToAgent reports whether err is the agent's answer to a key it does
// not know. With an active join token an unknown key gets forbidden_source
// (its address is allowed only for the join endpoint) or unauthenticated
// (its address is in allowed_sources as well).
func unknownToAgent(err error) bool {
	return client.IsCode(err, client.CodeUnauthenticated) || client.IsCode(err, client.CodeForbiddenSource)
}

// joinFinal reports whether the agent's answer to a join is final for this
// token value: presenting the same token again cannot end differently.
// Everything else (a conflict the server administrator can resolve, an agent
// that cannot write its clients directory, read-only mode, the rate limit, a
// failure of the agent) is retried with the usual backoff of the server.
func joinFinal(err error) bool {
	var ce *client.Error
	if !errors.As(err, &ce) {
		return false
	}
	switch ce.Code {
	case client.CodeInvalidJoinToken, client.CodeForbiddenCluster, client.CodeAlreadyRegistered, client.CodeUnauthenticated,
		client.CodeForbiddenSource, client.CodeBadRequest, client.CodeNotFound, client.CodeMethodNotAllowed:
		return true
	}
	return false
}

// joinErr — a join refusal as kept in the state. 404 and 405 come from an
// agent that has no join endpoint; unauthenticated — from an agent that
// knows clients by CA certificates only (tls.mode ca, where nothing can be
// registered by key) or from an older one in that mode.
func joinErr(err error) error {
	var ce *client.Error
	if errors.As(err, &ce) && (ce.Status == http.StatusNotFound || ce.Status == http.StatusMethodNotAllowed ||
		ce.Code == client.CodeUnauthenticated) {
		return i18n.Errorf("accounts.join.unsupported", "status", ce.Status, "code", ce.Code)
	}
	return stateErr(err)
}

// tryJoin is called by the leader when the slot list failed with listErr. It
// returns true when the agent has just registered this controller: the
// caller repeats the list.
func (m *accountsManager) tryJoin(ctx context.Context, acc *Accounts, srv AgentServer, cl *client.Client,
	call func(func(context.Context) error) error, st *serverState, listErr error) bool {
	if srv.JoinTokenFile == "" || !unknownToAgent(listErr) {
		return false
	}
	token, terr := readJoinToken(srv.JoinTokenFile)
	if terr != nil {
		// Shown like a refusal (state failed, issue agent_join_failed): the
		// agent does not know this controller and the token cannot be presented.
		m.mu.Lock()
		first := st.join.code != CodeJoinTokenUnreadable
		st.join.err, st.join.code, st.join.errAt = terr, CodeJoinTokenUnreadable, m.c.now()
		m.mu.Unlock()
		if first {
			m.c.log.Warn("bannin agent: join token file unusable", "upstream", srv.Upstream, "agent", srv.Agent, "error", errEN(terr))
		}
		return false
	}
	if token == "" {
		return false
	}
	hash := tokenHash(token)
	m.mu.Lock()
	tried := st.join.tried == hash
	m.mu.Unlock()
	if tried {
		return false
	}
	var res *client.JoinResponse
	err := call(func(ctx context.Context) (e error) { res, e = cl.Join(ctx, token, acc.Cluster); return })
	m.op(srv.Upstream, accOpJoin, err)
	now := m.c.now()
	if err != nil {
		var ce *client.Error
		if !errors.As(err, &ce) {
			// No answer from the agent (the connection was refused or cut): the
			// token was not judged; the list error is reported as usual.
			m.c.log.Warn("bannin agent: join token not presented", "upstream", srv.Upstream, "agent", srv.Agent, "error", err)
			return false
		}
		final := joinFinal(err)
		m.mu.Lock()
		st.join.err, st.join.code, st.join.errAt = joinErr(err), ce.Code, now
		if final {
			st.join.tried = hash
		}
		m.mu.Unlock()
		// The token is a secret: only the agent's answer is logged.
		m.c.log.Warn("bannin agent: registration with the join token refused", "upstream", srv.Upstream, "agent", srv.Agent,
			"code", ce.Code, "status", ce.Status, "error", errEN(joinErr(err)), "retry", !final)
		return false
	}
	m.mu.Lock()
	st.join = joinState{joinedAt: now}
	m.mu.Unlock()
	m.c.log.Info("bannin agent: registered with the join token", "upstream", srv.Upstream, "agent", srv.Agent,
		"client", res.Name, "clusters", strings.Join(res.Clusters, ","), "max_slots", res.MaxSlots)
	return true
}

// joinWaiting notes, after a failed slot list, whether a configured join
// token is still waiting to be presented: the agent did not answer at all (a
// key it does not know is let in only while a token for its address is
// active) and has never answered this controller replica before.
func (m *accountsManager) joinWaiting(srv AgentServer, st *serverState, listErr error) {
	var ce *client.Error
	waiting := false
	if srv.JoinTokenFile != "" && !errors.As(listErr, &ce) {
		if token, _ := readJoinToken(srv.JoinTokenFile); token != "" {
			m.mu.Lock()
			waiting = st.lastOK.IsZero() && st.join.tried != tokenHash(token)
			m.mu.Unlock()
		}
	}
	m.mu.Lock()
	st.join.waiting = waiting
	m.mu.Unlock()
}

// AgentJoin — upstreams[].agent.join: registration at the agent with a join
// token (null — no token is configured for the server).
type AgentJoin struct {
	// State: "" — nothing happened (the agent knows the controller, or no
	// attempt was made yet), joined — the agent registered the controller
	// with the token, failed — the agent refused the token.
	State string     `json:"state"`
	At    *time.Time `json:"at"`
	// Code — the agent's error code of a refusal (invalid_join_token, …).
	Code  string `json:"code"`
	Error string `json:"error"`
	// Source — whose attempt this is (the leader presents the token): self |
	// leader | unknown.
	Source string `json:"source"`
}
