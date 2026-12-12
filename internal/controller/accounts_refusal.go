package controller

import (
	"errors"
	"io"
	"net"
	"strconv"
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
// unique per cluster and tells the file in clients.d whose it is. maxSlots
// (> 0) is the client's slot limit (RegisterSlots), so that the agent does
// not warn about a client without one; 0 leaves it out. The source is a
// placeholder: the controller cannot know the public address its
// connections come from (the address of the nodes or of their NAT, as the
// VPN server sees it).
func RegisterCommand(pin, cluster string, maxSlots int) string {
	if pin == "" {
		pin = registerFingerprintMissing
	}
	limit := ""
	if maxSlots > 0 {
		limit = " -max-slots " + strconv.Itoa(maxSlots)
	}
	return "bannin client add -name " + cluster + " -key " + pin + " -cluster " + cluster + limit + " -source " + registerSourcePlaceholder
}

// maxClientSlots is the largest clients[].max_slots a bannin agent accepts.
const maxClientSlots = 250

// RegisterSlots is the slot limit of the registration: the most slots this
// controller's cluster can hold at one agent. Every instance holds one slot
// at every server it uses: count instances in fixed mode, one per eligible
// node in daemonset mode; a rollout re-creates instances under the same
// names (no extra slot), while a switch between the modes holds both sets
// for a while. So: count + the eligible nodes (count alone while the nodes
// are not known), at most what the agent accepts. Without a scaling block:
// the expected number of instances.
func RegisterSlots(cfg *Config, eligibleNodes int) int {
	n := cfg.ExpectedInstances
	if sc := cfg.Scaling; sc != nil {
		n = sc.Count + eligibleNodes
	}
	return min(n, maxClientSlots)
}

// refusalIssue — the issue kind and text for a refusing agent.
func refusalIssue(l i18n.Lang, refusal, upstream, agent, pin, cluster string, maxSlots int) (string, string) {
	cmd := RegisterCommand(pin, cluster, maxSlots)
	if refusal == refusalKey {
		return IssueNotRegisteredAtAgent, i18n.T(l, "accounts.issue.not_registered", "upstream", upstream, "agent", agent, "command", cmd)
	}
	return IssueSourceNotAdmitted, i18n.T(l, "accounts.issue.source_not_admitted", "upstream", upstream, "agent", agent, "command", cmd)
}
