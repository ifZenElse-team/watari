package controller

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/oneline"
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

// agentRefusal classifies an error of a call to an agent ("" — not a
// refusal). handshook: during the call the client verified the agent's
// certificate, so the TLS handshake reached the agent (its source filter
// had let the address in).
//
// An agent that refuses closes the connection. Where the client is at that
// moment decides what it reads, so every form of "the peer closed the
// connection" counts (closedByPeer): EOF, a reset on read, a broken pipe or
// a reset on write (the ClientHello, the HTTP/2 preface or the request
// written into a connection the agent has closed), and the HTTP/2
// transport's "client conn could not be established", which carries no
// cause. Closed before the handshake reached the agent, it is the source
// filter; after it, the agent refused the client certificate (with TLS 1.3
// the client finishes its side of the handshake before the agent has
// judged the certificate, so the refusal arrives as a close, or as the
// certificate alert when it is read in time).
//
// A dial error is a connection never made, except a reset of connect()
// itself (resetInConnect): the agent accepted and closed at once, which on
// Linux the client can read before its connect() returns — the source
// filter.
//
// Unreachable (no refusal): the connection was never made (dial: refused
// — nothing listens —, timeout, no route), the name does not resolve, a
// timeout, the agent's own certificate rejected by the client (its own
// cause, the agent trust state), anything else.
func agentRefusal(err error, handshook bool) string {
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
	if resetInConnect(err) {
		return refusalSource // accepted and closed at once: no TLS reached the agent
	}
	if unreachableCause(err) {
		return ""
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "remote error" {
		if op.Err != nil && strings.Contains(op.Err.Error(), "certificate") {
			return refusalKey // the agent rejected the client certificate in the handshake
		}
		return ""
	}
	if closedByPeer(err) {
		if handshook {
			return refusalKey
		}
		return refusalSource
	}
	return ""
}

// connectResetTexts are the system's words for a connection reset or
// aborted while connect() completed, for a dial error that keeps no errno.
var connectResetTexts = []string{
	"connect: connection reset by peer",
	"connect: software caused connection abort",
}

// resetInConnect reports a dial error whose cause is a reset (ECONNRESET,
// ECONNABORTED) of connect() itself: the peer accepted the connection and
// closed it with a reset before the client's connect() returned. On Linux
// a listener that closes right after the accept (an agent's source filter)
// is read so when the reset arrives before the client has looked at the
// socket; it is the agent closing, not an agent that is not there.
// Nothing listening is ECONNREFUSED (a reset answering the SYN), which
// stays unreachable, as do timeouts and no route.
func resetInConnect(err error) bool {
	var op *net.OpError
	if !errors.As(err, &op) || op.Op != "dial" || op.Err == nil {
		return false
	}
	if errors.Is(op.Err, syscall.ECONNRESET) || errors.Is(op.Err, syscall.ECONNABORTED) {
		return true
	}
	s := op.Err.Error()
	for _, t := range connectResetTexts {
		if strings.Contains(s, t) {
			return true
		}
	}
	return false
}

// unreachableCause reports an error where no agent answered at all.
func unreachableCause(err error) bool {
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return true // no connection: refused (nothing listens), timeout, no route
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// closedTexts are the texts of "the peer closed the connection" for errors
// that keep no cause to unwrap: the HTTP/2 transport's sentinels (net/http's
// bundled copy and golang.org/x/net/http2 alike) and the system's words for
// a reset and a broken pipe.
var closedTexts = []string{
	"http2: client conn could not be established", // the first request on a connection closed meanwhile
	"http2: client conn is closed",
	"http2: client conn not usable",
	"http2: client connection lost",
	"connection reset by peer",
	"broken pipe",
	"use of closed network connection",
	"unexpected EOF",
}

// closedByPeer reports whether err says that the connection was closed by
// the other side (see agentRefusal), by its cause or by its text.
func closedByPeer(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, net.ErrClosed) {
		return true
	}
	s := err.Error()
	if s == "EOF" || strings.HasSuffix(s, ": EOF") {
		return true
	}
	for _, t := range closedTexts {
		if strings.Contains(s, t) {
			return true
		}
	}
	return false
}

// Issue kinds of an agent that refuses this controller (docs/reference.md,
// table of codes). Both are degraded on their own; while no tunnel is
// healthy and the upstream's instances wait for their slots, they are the
// cause, so they become critical and head the report (see applyAccounts).
const (
	IssueNotRegisteredAtAgent = "not_registered_at_agent"   // the agent does not know the controller's key
	IssueSourceNotAdmitted    = "agent_source_not_admitted" // the agent does not admit the address the controller connects from
	// note (unknown while the instances of the upstream wait for their
	// slots and no tunnel is healthy): an agent at which this cluster has
	// never held a slot refuses it (key or source) — the registration has
	// not been made yet. Not a failure: no Warning event, no alert. Once
	// the cluster has held a slot there (servers[].held, the operator's
	// status.peers.slotsHeldAt), a refusal is one of the two above.
	IssueAwaitingRegistration = "awaiting_registration"
	// unknown: the instances wait for their slots and the agent has not
	// been asked yet (the controller has just started).
	IssueAgentNotAskedYet      = "agent_not_asked_yet"
	registerSourcePlaceholder  = "<address>"
	registerFingerprintMissing = "sha256:…"
)

// How an agent is to recognise this controller (ClientIdentity.Kind,
// /status accounts.client_identity_kind, status.peers.clientIdentityKind):
//
//   - IdentityKey: by the fingerprint of its key (`-key sha256:…`; the agent
//     in pinned or mixed mode). The controller's certificate is self-signed:
//     the pair the operator creates, or a pinned pair of the user's;
//   - IdentityURI: by the URI SAN of a certificate issued by a CA the agent
//     trusts (`-uri`; the agent in ca or mixed mode). A CA-issued
//     certificate is usually short-lived and reissued with a new key, so its
//     fingerprint would stop working at the next reissue;
//   - IdentityCN: the same by the Common Name (`-cn`), for a CA-issued
//     certificate without a URI SAN.
const (
	IdentityKey = "key"
	IdentityURI = "uri"
	IdentityCN  = "cn"
)

// ClientIdentity is how this controller registers at an agent.
type ClientIdentity struct {
	Kind  string // IdentityKey | IdentityURI | IdentityCN
	Value string // the URI SAN or the CN; "" for IdentityKey
	Pin   string // the key fingerprint ("" — not known)
}

// identityOf decides how the agents are to recognise a controller with this
// certificate. The certificate decides, not a setting: a self-signed one
// (the operator's pair, a pinned pair from spec.peers.clientSecretName) can
// only be recognised by its key; a certificate issued by a CA is recognised
// by its identity, which survives a reissue — the URI SAN when it has one
// (the first; the form a CA for workloads issues), else the Common Name.
// A CA-issued certificate with neither falls back to the key.
func identityOf(ci clientCertInfo) ClientIdentity {
	id := ClientIdentity{Kind: IdentityKey, Pin: ci.pin}
	switch {
	case ci.pin == "" || ci.selfSign:
	case ci.uri != "":
		id.Kind, id.Value = IdentityURI, ci.uri
	case ci.cn != "":
		id.Kind, id.Value = IdentityCN, ci.cn
	}
	return id
}

// identityText is how the agents recognise this controller, in words.
func identityText(id ClientIdentity) i18n.Message {
	switch id.Kind {
	case IdentityURI:
		return i18n.M("accounts.identity.uri", "uri", id.Value)
	case IdentityCN:
		return i18n.M("accounts.identity.cn", "cn", id.Value)
	}
	return i18n.M("accounts.identity.key", "pin", cmp.Or(id.Pin, registerFingerprintMissing))
}

// flags is the identification part of a bannin client add command.
func (id ClientIdentity) flags() string {
	switch id.Kind {
	case IdentityURI:
		return "-uri " + shellWord(id.Value)
	case IdentityCN:
		return "-cn " + shellWord(id.Value)
	}
	pin := id.Pin
	if pin == "" {
		pin = registerFingerprintMissing
	}
	return "-key " + pin
}

// shellWord quotes s for a POSIX shell when it is not a plain word.
func shellWord(s string) string {
	if s != "" && plainWordRe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

var plainWordRe = regexp.MustCompile(`^[A-Za-z0-9._:/@%+=,-]+$`)

// RegisterCommand is the command that registers this cluster at a bannin
// agent by the fingerprint of its key (RegisterCommandFor with IdentityKey).
func RegisterCommand(pin, cluster string, maxSlots int) string {
	return RegisterCommandFor(ClientIdentity{Kind: IdentityKey, Pin: pin}, cluster, maxSlots)
}

// RegisterCommandFor is the command that registers this cluster at a bannin
// agent (on the VPN server, as root), identified as id says. The client
// name is the cluster: it is unique per cluster and tells the file in
// clients.d whose it is. maxSlots (> 0) is the client's slot limit
// (RegisterSlots), so that the agent does not warn about a client without
// one; 0 leaves it out. The source is a placeholder: the controller cannot
// know the public address its connections come from (the address of the
// nodes or of their NAT, as the VPN server sees it; `bannin rejected` on
// the server lists the addresses it has just refused).
func RegisterCommandFor(id ClientIdentity, cluster string, maxSlots int) string {
	limit := ""
	if maxSlots > 0 {
		limit = " -max-slots " + strconv.Itoa(maxSlots)
	}
	return "bannin client add -name " + cluster + " " + id.flags() + " -cluster " + shellWord(cluster) + limit + " -source " + registerSourcePlaceholder
}

// maxClientSlots is the largest clients[].max_slots a bannin agent accepts.
const maxClientSlots = 250

// Bounds of the suggested slot limit (RegisterSlots): never below
// minClientSlots, rounded up to a multiple of slotStep.
const (
	minClientSlots = 4
	slotStep       = 4
)

// RegisterSlots is the slot limit this egress suggests for its client at an
// agent (clients[].max_slots, `-max-slots` of the register command). Every
// instance holds one slot at every server it uses. The limit is there to
// stop one cluster from taking a shared server, not to be raised at every
// scale-up, so it leaves room for what happens without a trip to the
// server:
//
//   - a doubling of the instance count (2 × n);
//   - a switch between fixed and daemonset mode, when both sets exist for a
//     while: n + the eligible nodes, when the nodes are known (eligible:
//     the nodes that could take an instance now; known: the controller
//     reads them);
//   - a rollout re-creates instances under the same names: no extra slot.
//
// So max(2n, n + eligible) — 2n while the nodes are unknown — never below 4,
// rounded up to a multiple of 4 (a node joining does not change the
// command each time), at most what the agent accepts (250). n is the
// expected number of instances: count in fixed mode, the eligible nodes in
// daemonset mode; without a scaling block, the expected instances.
func RegisterSlots(cfg *Config, eligible int, nodesKnown bool) int {
	n := cfg.ExpectedInstances
	if sc := cfg.Scaling; sc != nil && sc.Mode == ScaleFixed {
		n = max(n, sc.Count)
	}
	want := 2 * n
	if nodesKnown {
		want = max(want, n+eligible)
	}
	want = max(want, minClientSlots)
	want = (want + slotStep - 1) / slotStep * slotStep
	return min(want, maxClientSlots)
}

// StableRegisterSlots is the suggested limit given the one suggested before
// (prev; 0: none): it only goes up while the object lives, so the command
// does not flap with nodes joining and leaving or a passing scale-down, and
// a limit once registered stays enough. It falls back only when the spec
// shrank a lot: the new value is a quarter of the previous one or less
// (count 10 → 2), not for the swings of the node count (at most a factor
// of about two around one count).
func StableRegisterSlots(prev, now int) int {
	if prev <= 0 || now >= prev || now*4 <= prev {
		return now
	}
	return min(prev, maxClientSlots)
}

// refusalIssue — the issue kind and text for a refusing agent. awaiting:
// the cluster has never held a slot at this agent (see
// IssueAwaitingRegistration), so the refusal is the registration that has
// not been made yet, not one that was lost.
func refusalIssue(l i18n.Lang, refusal, upstream, agent string, id ClientIdentity, cluster string, maxSlots int, awaiting bool) (string, string) {
	cmd := RegisterCommandFor(id, cluster, maxSlots)
	addr := i18n.M("accounts.register.address")
	switch {
	case awaiting:
		why := i18n.M("accounts.awaiting.why_source")
		if refusal == refusalKey {
			why = i18n.M("accounts.awaiting.why_key")
			if id.Kind != IdentityKey {
				why = i18n.M("accounts.awaiting.why_identity", "identity", id.Value)
			}
		}
		text := i18n.T(l, "accounts.issue.awaiting_registration", "upstream", upstream, "agent", agent, "why", why,
			"command", cmd, "address", addr)
		if id.Kind != IdentityKey {
			text += " " + i18n.T(l, "accounts.register.ca_note")
		}
		return IssueAwaitingRegistration, text
	case refusal == refusalKey && id.Kind != IdentityKey:
		return IssueNotRegisteredAtAgent, i18n.T(l, "accounts.issue.not_registered_identity", "upstream", upstream, "agent", agent,
			"identity", id.Value, "command", cmd, "address", addr) + " " + i18n.T(l, "accounts.register.ca_note")
	case refusal == refusalKey:
		return IssueNotRegisteredAtAgent, i18n.T(l, "accounts.issue.not_registered", "upstream", upstream, "agent", agent, "command", cmd,
			"address", addr)
	}
	return IssueSourceNotAdmitted, i18n.T(l, "accounts.issue.source_not_admitted", "upstream", upstream, "agent", agent, "command", cmd,
		"address", addr)
}

// Issue kinds of an agent that knows this controller but refuses a slot
// (docs/reference.md, table of codes): the request-level causes, next to
// the connection-level ones above. Every error code the agent may answer to
// a slot request has one (slotRefusalKind; a test enumerates the codes of
// package client). Each is degraded while other tunnels work (note for the
// passing ones: busy), critical while no tunnel is healthy and the
// upstream's instances wait for their slots — as the connection-level
// causes.
const (
	IssueAgentSlotLimit         = "agent_slot_limit"          // slot_limit of this cluster's client (clients[].max_slots)
	IssueAgentServerFull        = "agent_server_full"         // slot_limit of the whole agent (peers.max_slots)
	IssueAgentClusterNotAllowed = "agent_cluster_not_allowed" // forbidden_cluster: the key is registered for other clusters
	IssueAgentAddressExhausted  = "agent_address_exhausted"   // address_pool_exhausted: no free address in the subnet
	IssueAgentReadOnly          = "agent_read_only"           // read_only: the agent is in its first-check mode
	IssueAgentKeyInUse          = "agent_key_in_use"          // public_key_in_use: the instance's key is another entry's
	IssueAgentRequestInvalid    = "agent_request_invalid"     // the agent rejects the request itself (versions differ)
	IssueAgentServerError       = "agent_server_error"        // the agent cannot change the VPN server
	IssueAgentBusy              = "agent_busy"                // busy, rate_limited: try again later
	IssueAgentRefused           = "agent_refused"             // a code this controller does not know (a newer agent)
)

// Note kinds of a limit at the agent that is lower than what this egress
// may need (RegisterSlots), said before it is hit: the slot limit of this
// cluster's client (clients[].max_slots) and the room left under the
// agent's limit for all clients (peers.max_slots).
const (
	IssueAgentSlotLimitLow   = "agent_slot_limit_low"
	IssueAgentServerSlotsLow = "agent_server_slots_low"
)

// notSlotCodes are the error codes the agent never answers to a slot
// request: those of POST /v1/join (the join token), which the controller
// shows as agent_join_failed.
var notSlotCodes = []string{client.CodeInvalidJoinToken, client.CodeAlreadyRegistered, client.CodeJoinConflict, client.CodeJoinUnavailable}

// slotRefusalKind is the issue kind of an agent's answer to a slot request
// (code: client.Error.Code, limit: its slot_limit details); "" — no answer
// of the agent (a network error) or a code of another request.
func slotRefusalKind(code string, limit *client.SlotLimit) string {
	switch code {
	case "", client.CodeInvalidJoinToken, client.CodeAlreadyRegistered, client.CodeJoinConflict, client.CodeJoinUnavailable:
		return ""
	case client.CodeUnauthenticated:
		return IssueNotRegisteredAtAgent
	case client.CodeForbiddenSource:
		return IssueSourceNotAdmitted
	case client.CodeForbiddenCluster:
		return IssueAgentClusterNotAllowed
	case client.CodeSlotLimit:
		if limit != nil && limit.Scope == client.LimitScopeServer {
			return IssueAgentServerFull
		}
		return IssueAgentSlotLimit
	case client.CodeAddressExhausted:
		return IssueAgentAddressExhausted
	case client.CodeReadOnly:
		return IssueAgentReadOnly
	case client.CodePublicKeyInUse:
		return IssueAgentKeyInUse
	case client.CodeBadRequest, client.CodeInvalidSlot, client.CodeInvalidPublicKey, client.CodeInvalidPSK,
		client.CodeInvalidLabel, client.CodeBodyTooLarge, client.CodeNotFound, client.CodeMethodNotAllowed:
		return IssueAgentRequestInvalid
	case client.CodeServerUnavailable, client.CodeServerState, client.CodeInternal:
		return IssueAgentServerError
	case client.CodeBusy, client.CodeRateLimited:
		return IssueAgentBusy
	}
	return IssueAgentRefused
}

// refusalSeverity is the severity of a slot refusal while other tunnels
// work: a passing one (busy) is a note, the rest degrade the egress — the
// instance does not get its slot until something is done on the server.
func refusalSeverity(kind string) string {
	if kind == IssueAgentBusy {
		return SeverityNote
	}
	return SeverityDegraded
}

// refusalShort is a refusal in a few words (tunnel status, planned change).
// id is how the agents are to recognise this controller: one recognised by
// its certificate's URI SAN or Common Name is not "a key the agent does not
// know".
func refusalShort(kind, code string, id ClientIdentity) i18n.Message {
	switch kind {
	case IssueNotRegisteredAtAgent:
		if id.Kind == IdentityURI || id.Kind == IdentityCN {
			return i18n.M("accounts.refusal.short.not_registered_identity", "identity", id.Value)
		}
		return i18n.M("accounts.refusal.short.not_registered")
	case IssueSourceNotAdmitted:
		return i18n.M("accounts.refusal.short.source_not_admitted")
	case IssueAgentSlotLimit:
		return i18n.M("accounts.refusal.short.slot_limit")
	case IssueAgentServerFull:
		return i18n.M("accounts.refusal.short.server_full")
	case IssueAgentClusterNotAllowed:
		return i18n.M("accounts.refusal.short.cluster_not_allowed")
	case IssueAgentAddressExhausted:
		return i18n.M("accounts.refusal.short.address_exhausted")
	case IssueAgentReadOnly:
		return i18n.M("accounts.refusal.short.read_only")
	case IssueAgentKeyInUse:
		return i18n.M("accounts.refusal.short.key_in_use")
	case IssueAgentRequestInvalid:
		return i18n.M("accounts.refusal.short.request_invalid", "code", code)
	case IssueAgentServerError:
		return i18n.M("accounts.refusal.short.server_error", "code", code)
	case IssueAgentBusy:
		return i18n.M("accounts.refusal.short.busy", "code", code)
	}
	return i18n.M("accounts.refusal.short.other", "code", code)
}

// refusalIn is what the text of a slot refusal at one agent is made of.
type refusalIn struct {
	kind, code      string
	upstream, agent string
	insts           []string
	id              ClientIdentity
	cluster         string
	need            int                  // the slot limit this egress may need (RegisterSlots)
	limit           *client.SlotLimit    // of the last slot_limit answer
	limits          *client.ClientLimits // from the agent's list
	info            *client.ServerInfo
	err             error // the last error, for the codes whose cause is in the agent's message
}

// slotRefusalText is the issue text of a slot refusal: what is wrong and,
// where one exists, the exact command for the VPN server.
func slotRefusalText(l i18n.Lang, r refusalIn) string {
	insts := strings.Join(r.insts, ", ")
	errText := ""
	if r.err != nil {
		errText = oneline.SummaryIn(l, i18n.Text(l, r.err))
	}
	switch r.kind {
	case IssueNotRegisteredAtAgent, IssueSourceNotAdmitted:
		refusal := refusalSource
		if r.kind == IssueNotRegisteredAtAgent {
			refusal = refusalKey
		}
		_, text := refusalIssue(l, refusal, r.upstream, r.agent, r.id, r.cluster, r.need, false)
		return text
	case IssueAgentSlotLimit:
		want := max(r.need, usedOf(r.limit, r.limits)+len(r.insts))
		lim := i18n.M("accounts.refusal.limit_reached")
		if mx, used, ok := clientLimitOf(r.limit, r.limits); ok {
			lim = i18n.M("accounts.refusal.limit_known", "max", mx, "used", used)
		}
		return i18n.T(l, "accounts.refusal.slot_limit", "upstream", r.upstream, "agent", r.agent, "instances", insts,
			"limit", lim, "need", want, "command", UpdateCommandFor(r.id, r.cluster, want, r.limits)) + placeholderNote(l, r.limits)
	case IssueAgentServerFull:
		lim := i18n.M("accounts.refusal.limit_reached")
		if r.limit != nil {
			lim = i18n.M("accounts.refusal.limit_known", "max", r.limit.Max, "used", r.limit.Used)
		} else if r.limits != nil && r.limits.ServerMaxSlots > 0 {
			lim = i18n.M("accounts.refusal.limit_known", "max", r.limits.ServerMaxSlots, "used", r.limits.ServerSlots)
		}
		return i18n.T(l, "accounts.refusal.server_full", "upstream", r.upstream, "agent", r.agent, "instances", insts, "limit", lim)
	case IssueAgentClusterNotAllowed:
		allowed := i18n.M("accounts.refusal.allowed_unknown")
		if r.limits != nil && len(r.limits.Clusters) > 0 {
			allowed = i18n.M("accounts.refusal.allowed", "client", r.limits.Client, "clusters", strings.Join(r.limits.Clusters, ", "))
		}
		want := r.need
		if r.limits != nil {
			want = max(want, r.limits.MaxSlots)
		}
		return i18n.T(l, "accounts.refusal.cluster_not_allowed", "upstream", r.upstream, "agent", r.agent, "instances", insts,
			"allowed", allowed, "cluster", r.cluster, "command", UpdateCommandFor(r.id, r.cluster, want, r.limits)) + placeholderNote(l, r.limits)
	case IssueAgentAddressExhausted:
		subnet := "?"
		if r.info != nil && r.info.Subnet != "" {
			subnet = r.info.Subnet
		}
		return i18n.T(l, "accounts.refusal.address_exhausted", "upstream", r.upstream, "agent", r.agent, "instances", insts, "subnet", subnet)
	case IssueAgentReadOnly:
		return i18n.T(l, "accounts.refusal.read_only", "upstream", r.upstream, "agent", r.agent, "instances", insts)
	case IssueAgentKeyInUse:
		return i18n.T(l, "accounts.refusal.key_in_use", "upstream", r.upstream, "agent", r.agent, "instances", insts, "error", errText)
	case IssueAgentRequestInvalid:
		return i18n.T(l, "accounts.refusal.request_invalid", "upstream", r.upstream, "agent", r.agent, "instances", insts, "code", r.code, "error", errText)
	case IssueAgentServerError:
		return i18n.T(l, "accounts.refusal.server_error", "upstream", r.upstream, "agent", r.agent, "instances", insts, "code", r.code, "error", errText)
	case IssueAgentBusy:
		return i18n.T(l, "accounts.refusal.busy", "upstream", r.upstream, "agent", r.agent, "instances", insts, "code", r.code)
	}
	return i18n.T(l, "accounts.refusal.other", "upstream", r.upstream, "agent", r.agent, "instances", insts, "code", r.code, "error", errText)
}

// placeholderNote explains the <address> of a command when the agent did
// not tell the client's own sources (an agent older than 1.8.0-rc.17).
func placeholderNote(l i18n.Lang, lim *client.ClientLimits) string {
	if lim != nil {
		return ""
	}
	return " " + i18n.T(l, "accounts.refusal.address_note")
}

// clientLimitOf is the limit of this controller's client at the agent and
// its use: from the refusal itself, else from the list.
func clientLimitOf(limit *client.SlotLimit, lim *client.ClientLimits) (int, int, bool) {
	if limit != nil && limit.Scope == client.LimitScopeClient {
		return limit.Max, limit.Used, true
	}
	if lim != nil && lim.MaxSlots > 0 {
		return lim.MaxSlots, lim.Slots, true
	}
	return 0, 0, false
}

// usedOf is how many slots this controller's client holds at the agent (0
// when it does not say).
func usedOf(limit *client.SlotLimit, lim *client.ClientLimits) int {
	_, used, _ := clientLimitOf(limit, lim)
	return used
}

// UpdateCommand changes the registration of this cluster at a bannin agent
// (on the VPN server, as root): the same client, now with this cluster
// among its clusters and the slot limit maxSlots. -update replaces the
// client's file, so the command repeats everything the file holds: the
// client name, its other clusters and its own sources as the agent told
// them (lim: GET /v1/peers, limits); without them (an older agent) it is
// the register command with -update and the <address> placeholder.
func UpdateCommand(pin, cluster string, maxSlots int, lim *client.ClientLimits) string {
	return UpdateCommandFor(ClientIdentity{Kind: IdentityKey, Pin: pin}, cluster, maxSlots, lim)
}

// UpdateCommandFor is UpdateCommand for a controller identified as id. The
// identification repeats the client's file too: the agent tells it
// (limits uri, cn, public_key_sha256; an agent of 1.9.0 or later), so the
// form the administrator registered with stays; from an older agent it is
// id's own (the URI SAN or CN of a CA-issued certificate, else the key).
func UpdateCommandFor(id ClientIdentity, cluster string, maxSlots int, lim *client.ClientLimits) string {
	name, clusters, sources := cluster, []string{cluster}, []string{registerSourcePlaceholder}
	ident := id.flags()
	if lim != nil {
		if clientNameRe.MatchString(lim.Client) {
			name = lim.Client
		}
		clusters = append(slices.DeleteFunc(slices.Clone(lim.Clusters), func(c string) bool { return c == cluster }), cluster)
		sources = lim.Sources
		if lim.Identified() {
			var parts []string
			if lim.URI != "" {
				parts = append(parts, "-uri "+shellWord(lim.URI))
			}
			if lim.CN != "" {
				parts = append(parts, "-cn "+shellWord(lim.CN))
			}
			for _, k := range lim.Keys {
				parts = append(parts, "-key "+shellWord(k))
			}
			ident = strings.Join(parts, " ")
		}
	}
	var b strings.Builder
	b.WriteString("bannin client add -update -name " + name + " " + ident)
	// The clusters and sources come from the agent (a client file written by
	// hand may have anything): quoted for the shell when they are not a
	// plain word, so the hint is safe to paste (#121).
	for _, c := range clusters {
		b.WriteString(" -cluster " + shellWord(c))
	}
	if maxSlots > 0 {
		b.WriteString(" -max-slots " + strconv.Itoa(maxSlots))
	}
	for _, s := range sources {
		if s != registerSourcePlaceholder {
			s = shellWord(s)
		}
		b.WriteString(" -source " + s)
	}
	return b.String()
}

// clientNameRe is the format of a client name at the agent (bannin
// config.ClientNameRe).
var clientNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)
