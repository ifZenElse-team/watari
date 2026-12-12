package controller

import (
	"errors"
	"io"
	"net"
	"strings"
	"syscall"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Why an agent that answers does not let this controller in. A bannin agent
// refuses in two ways that a client can tell apart from an agent that is
// not there at all:
//
//   - refusalSource: the address the connection comes from is not admitted.
//     The agent closes such a connection right after accepting it, before
//     TLS (the client reads EOF or a reset during the handshake), or answers
//     403 forbidden_source to a registered key from an address that is not
//     in that client's own sources.
//   - refusalKey: the address is admitted, but the controller's key is not
//     registered. The agent rejects the handshake (a TLS alert about the
//     client certificate) or answers 403 unauthenticated.
//
// An agent that cannot be connected to (refused, timeout, no route, DNS) is
// "unreachable" and has no refusal.
const (
	refusalSource = "source"
	refusalKey    = "key"
)

// agentRefusal classifies an error of a call to an agent ("" — not a refusal).
func agentRefusal(err error) string {
	if err == nil {
		return ""
	}
	var ce *client.Error
	if errors.As(err, &ce) {
		switch ce.Code {
		case client.CodeUnauthenticated:
			return refusalKey
		case client.CodeForbiddenSource:
			return refusalSource
		}
		return ""
	}
	var op *net.OpError
	if errors.As(err, &op) {
		if op.Op == "dial" {
			return "" // no connection at all: unreachable
		}
		if op.Op == "remote error" && op.Err != nil && strings.Contains(op.Err.Error(), "certificate") {
			return refusalKey // the agent rejected the client certificate in the handshake
		}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) {
		return refusalSource // accepted, then closed before TLS
	}
	return ""
}

// Issue kinds of an agent that refuses this controller (docs/reference.md,
// table of codes). Both are degraded on their own; while no tunnel is
// healthy and the upstream's instances wait for their slots, they are the
// cause, so they become critical and head the report (see applyAccounts).
const (
	IssueNotRegisteredAtAgent = "not_registered_at_agent"   // the agent does not know the controller's key
	IssueSourceNotAdmitted    = "agent_source_not_admitted" // the agent does not admit the address the controller connects from
	// unknown: the instances wait for their slots and the agent has not
	// been asked yet (the controller has just started).
	IssueAgentNotAskedYet      = "agent_not_asked_yet"
	registerSourcePlaceholder  = "<address>"
	registerFingerprintMissing = "sha256:…"
)

// RegisterCommand is the command that registers this cluster at a bannin
// agent (on the VPN server, as root). The client name is the cluster: it is
// unique per cluster and tells the file in clients.d whose it is. The source
// is a placeholder: the controller cannot know the public address its
// connections come from (the address of the nodes or of their NAT, as the
// VPN server sees it).
func RegisterCommand(pin, cluster string) string {
	if pin == "" {
		pin = registerFingerprintMissing
	}
	return "bannin client add -name " + cluster + " -key " + pin + " -cluster " + cluster + " -source " + registerSourcePlaceholder
}

// refusalIssue — the issue kind and text for a refusing agent.
func refusalIssue(l i18n.Lang, refusal, upstream, agent, pin, cluster string) (string, string) {
	cmd := RegisterCommand(pin, cluster)
	if refusal == refusalKey {
		return IssueNotRegisteredAtAgent, i18n.T(l, "accounts.issue.not_registered", "upstream", upstream, "agent", agent, "command", cmd)
	}
	return IssueSourceNotAdmitted, i18n.T(l, "accounts.issue.source_not_admitted", "upstream", upstream, "agent", agent, "command", cmd)
}
