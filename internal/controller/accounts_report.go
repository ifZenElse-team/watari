package controller

import (
	"slices"
	"strings"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/managed"
	"github.com/ifZenElse-team/watari/internal/oneline"
)

// issues[] codes of managed connections (docs/reference.md, table of codes).
const (
	IssueAccountPending       = "account_pending"        // degraded: an instance's managed upstream has been waiting for parameters longer than pending_grace
	IssueAccountRejected      = "account_rejected"       // degraded: the instance rejected the parameters (server key not equal to the pinned one, etc.)
	IssueAccountLeaseExpiring = "account_lease_expiring" // degraded: the lease of a slot in use expires soon (renewal fails)
	IssueAgentUnreachable     = "agent_unreachable"      // note: the bannin agent does not answer or answers with an error
	IssueAgentJoinFailed      = "agent_join_failed"      // degraded: the agent refused the join token of the server (accounts.servers[].join_token_file)
	IssueAccountError         = "account_error"          // note: the last registration or parameter delivery failed (retry with backoff)
	IssueAccountOrphan        = "account_orphan"         // note: a slot is not in use and will be deleted (or deletion is blocked)
)

// defaultPendingGrace — the account_pending threshold when there is no accounts block.
const defaultPendingGrace = 2 * time.Minute

// Connection states of a tunnel (tunnels[].account.state).
const (
	AccountFile                = "file"                 // key from a file (key_source: file)
	AccountActive              = "active"               // slot registered with the instance's key, parameters at the instance
	AccountPendingRegistration = "pending_registration" // the agent has no slot with the instance's current key
	AccountPendingDelivery     = "pending_delivery"     // the slot exists, the instance's parameters are not delivered or are stale
	AccountRejected            = "rejected"             // the instance rejected the parameters sent to it
	AccountUnknown             = "unknown"              // the agent was not polled (unreachable, not configured, manager disabled)
)

// TunnelAccount — tunnels[].account: the tunnel's connection on the server.
type TunnelAccount struct {
	KeySource  string `json:"key_source"` // file | managed
	State      string `json:"state"`
	StatusText string `json:"status_text"`
	Slot       string `json:"slot"`       // slot at the agent "cluster/instance" ("" for file)
	PublicKey  string `json:"public_key"` // the instance's public key (for managed)
	// Registered — the agent has a slot with the instance's current key; null —
	// unknown (the agent was not polled).
	Registered *bool `json:"registered"`
	// Delivered — the instance has this slot's parameters and the current server fingerprint.
	Delivered        bool       `json:"delivered"`
	Address          string     `json:"address"` // the instance's address in the server's network
	RegisteredAt     *time.Time `json:"registered_at"`
	ConfirmedAt      *time.Time `json:"confirmed_at"` // last confirmation at the agent (registration or renewal)
	LeaseExpiresAt   *time.Time `json:"lease_expires_at"`
	ParamsReceivedAt *time.Time `json:"params_received_at"` // when the instance received the parameters
	WaitingSince     *time.Time `json:"waiting_since"`      // the instance has been waiting for parameters since then
	LastError        string     `json:"last_error"`
	LastErrorAt      *time.Time `json:"last_error_at"`
	// LastErrorSource — where last_error comes from: self (this replica is the
	// leader), leader (at the follower — from the leader) or unknown (a
	// follower whose leader did not answer — errors of mutating calls are
	// unknown); "" for a key from a file.
	LastErrorSource string `json:"last_error_source"`
	// Refused — the agent knows this controller but refuses this slot: the
	// issue kind of the cause (agent_slot_limit, agent_cluster_not_allowed…,
	// see upstreams[].agent.slot_refusals); absent otherwise.
	Refused string `json:"refused,omitempty"`
}

// AgentSlotRefusal — upstreams[].agent.slot_refusals[]: the agent knows this
// controller but refuses slots of some instances, for one cause.
type AgentSlotRefusal struct {
	Kind      string   `json:"kind"`      // issue kind: agent_slot_limit, agent_server_full…
	Code      string   `json:"code"`      // the agent's error code (slot_limit, forbidden_cluster…)
	Instances []string `json:"instances"` // whose slots are refused
	Text      string   `json:"text"`      // what is wrong and the command for the server
}

// AgentLimitWarning — upstreams[].agent.limit_warnings[].
type AgentLimitWarning struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// AgentLimits — upstreams[].agent.limits: this controller's registration at
// the agent and the slot limits with their use, as the agent tells them in
// its list (null: an agent older than 1.8.0-rc.17).
type AgentLimits struct {
	Client         string   `json:"client"`
	Clusters       []string `json:"clusters"`
	MaxSlots       int      `json:"max_slots"` // clients[].max_slots; 0 — none of its own
	Slots          int      `json:"slots"`     // slots of the client's clusters
	ServerMaxSlots int      `json:"server_max_slots"`
	ServerSlots    int      `json:"server_slots"`
	ReadOnly       bool     `json:"read_only"`
}

// UpstreamAgent — upstreams[].agent: the server's bannin agent.
type UpstreamAgent struct {
	URL         string      `json:"url"`
	Reachable   bool        `json:"reachable"`
	Version     string      `json:"version"`
	ServerName  string      `json:"server_name"`
	Fingerprint string      `json:"fingerprint"`
	Slots       int         `json:"slots"`         // this cluster's slots at the agent
	ForeignSlot int         `json:"foreign_slots"` // slots of other clusters in the response (should be none)
	OrphanSlots []AgentSlot `json:"orphan_slots"`  // slots not in use
	// LeaseExpiresAt — the earliest lease expiry among slots in use.
	LeaseExpiresAt *time.Time `json:"lease_expires_at"`
	LastRenewAt    *time.Time `json:"last_renew_at"`
	RenewError     string     `json:"renew_error"`
	// RenewSource — where last_renew_at and renew_error come from (the leader
	// renews): self | leader | unknown.
	RenewSource string     `json:"renew_source"`
	LastOKAt    *time.Time `json:"last_ok_at"`
	LastError   string     `json:"last_error"`
	LastErrorAt *time.Time `json:"last_error_at"`
	// The current outage; all three are absent while the agent answers (and
	// before the first attempt). UnreachableSince — the first failed attempt;
	// Attempts — failed attempts since then; NextTryAt — the earliest time of
	// the next one (backoff interval … retry_max): it is made by the first
	// reconciliation at or after that time.
	UnreachableSince *time.Time `json:"unreachable_since,omitempty"`
	// Refused — the agent answers but does not let this controller in:
	// source (the address the controller connects from is not admitted: the
	// connection is closed before TLS, or 403 forbidden_source) or key (the
	// controller's key is not registered: the handshake is rejected, or 403
	// unauthenticated). Absent while it answers, when it cannot be reached at
	// all, and with a join token (the controller registers itself).
	Refused   string     `json:"refused,omitempty"`
	Attempts  int        `json:"attempts,omitempty"`
	NextTryAt *time.Time `json:"next_try_at,omitempty"`
	// SlotsExpireAt — while the agent cannot be reached (or refuses this
	// controller): when the slots this cluster holds there expire unless
	// it is reached — the earliest lease expiry by the agent's last word
	// (list or renewal), or the last confirmation plus the agent's lease
	// when it did not tell; absent otherwise, and when no slot is known
	// (since 1.9.0-rc.4).
	SlotsExpireAt *time.Time `json:"slots_expire_at,omitempty"`

	// Agent verification: what it is verified with according
	// to the configuration (ca | pin | ca+pin | none), the pinned
	// fingerprints, what it was verified by in the last handshake (ca | pin;
	// "" — no handshakes yet) and which key the agent presented.
	TrustMode      string     `json:"trust_mode"`
	Pins           []string   `json:"pins"`
	VerifiedBy     string     `json:"verified_by"`
	VerifiedAt     *time.Time `json:"verified_at"`
	KeyFingerprint string     `json:"key_fingerprint"`
	// RejectedKeyFingerprint — the agent's key in the last rejected handshake
	// (not pinned and not verified by the CA); empty — no refusals, or the
	// last handshake after a refusal succeeded.
	RejectedKeyFingerprint string     `json:"rejected_key_fingerprint"`
	RejectedAt             *time.Time `json:"rejected_at"`
	// ServerInfoAt — when the server information (version, lease term) was read.
	ServerInfoAt *time.Time `json:"server_info_at"`
	// LeaseTTLSeconds — the lease term of slots at the agent; null — not known
	// (the server information has not been read).
	LeaseTTLSeconds *float64 `json:"lease_ttl_seconds"`
	// RenewIntervalSeconds — the effective renewal interval for this agent.
	RenewIntervalSeconds *float64 `json:"renew_interval_seconds"`
	// LiveAt — when the slots' live data (handshakes) was last read.
	LiveAt *time.Time `json:"live_at"`
	// Join — registration with a join token (servers[].join_token_file);
	// null — no token is configured for the server.
	Join *AgentJoin `json:"join"`
	// SlotRefusals — the agent knows this controller but refuses slots, by
	// cause (empty: it refuses none).
	SlotRefusals []AgentSlotRefusal `json:"slot_refusals"`
	// Limits — the registration and the slot limits at the agent.
	Limits *AgentLimits `json:"limits"`
	// LimitWarnings — a limit at the agent is lower than what this egress
	// may need (accounts.register_slots), said before it is hit: kind
	// agent_slot_limit_low or agent_server_slots_low, and the text with
	// what to do. Empty: the limits are enough.
	LimitWarnings []AgentLimitWarning `json:"limit_warnings"`

	// For the summary (text view): the first error and "… and N more"; not in JSON.
	lastErrSummary, renewErrSummary string
}

// AgentSlot — a slot at the agent that is not in use.
type AgentSlot struct {
	Slot            string     `json:"slot"`
	Reason          string     `json:"reason"`
	Since           *time.Time `json:"since"`
	DeleteAt        *time.Time `json:"delete_at"` // when it will be deleted (unless blocked)
	Blocked         string     `json:"blocked"`   // why it is not deleted ("" — not blocked)
	LastHandshakeAt *time.Time `json:"last_handshake_at"`
	// Planned — the slot of an instance stopped as planned: released at once,
	// without orphan_after and without waiting for the handshake
	// (docs/reference.md, "Planned operations").
	Planned bool `json:"planned"`
}

// AccountsInfo — the accounts block: the connection manager.
type AccountsInfo struct {
	Enabled    bool       `json:"enabled"` // the accounts block is in the configuration
	Cluster    string     `json:"cluster"`
	Leader     bool       `json:"leader"` // this controller replica makes the changes
	LeaderNote string     `json:"leader_note"`
	LastSyncAt *time.Time `json:"last_sync_at"`
	Syncs      uint64     `json:"syncs"`
	// IntervalSeconds, RenewIntervalSeconds — null when disabled.
	IntervalSeconds      *float64 `json:"interval_seconds"`
	RenewIntervalSeconds *float64 `json:"renew_interval_seconds"`
	Servers              int      `json:"servers"`
	ServersReachable     int      `json:"servers_reachable"`
	TunnelsManaged       int      `json:"tunnels_managed"` // tunnels on a managed key at reachable instances
	TunnelsActive        int      `json:"tunnels_active"`

	// The controller's own key pair (tls.cert_file): the key fingerprint —
	// agents in pinned/mixed mode pin it; the certificate's expiry; whether it
	// is self-signed.
	ClientKeyFingerprint string     `json:"client_key_fingerprint"`
	ClientCertNotAfter   *time.Time `json:"client_cert_not_after"`
	ClientCertSelfSigned bool       `json:"client_cert_self_signed"`
	ClientCertError      string     `json:"client_cert_error"`
	// ClientIdentityKind — how the agents are to recognise this controller,
	// decided by its certificate (identityOf): key (by the fingerprint, a
	// self-signed certificate), uri or cn (by the URI SAN or the Common Name
	// of a certificate issued by a CA: its key changes with every reissue).
	// ClientIdentity — the URI SAN or the CN ("" for key). Empty while the
	// certificate is not read.
	ClientIdentityKind string `json:"client_identity_kind,omitempty"`
	ClientIdentity     string `json:"client_identity,omitempty"`
	// RegisterCommand — the command that registers this cluster at a bannin
	// agent (on the VPN server, as root); <address> stands for the address
	// the cluster connects from, which the controller cannot know.
	RegisterCommand string `json:"register_command,omitempty"`
	// RegisterSlots — the slot limit in register_command (RegisterSlots):
	// the most slots this cluster can hold at one agent.
	RegisterSlots int `json:"register_slots,omitempty"`
	// AgentsCA — whether the agents' CA is set (tls.ca_file).
	AgentsCA bool `json:"agents_ca"`
	// ServerPinsFile — the agents' fingerprint file; null — not set.
	ServerPinsFile *PinsFileInfo `json:"server_pins_file"`

	// Decommission (accounts.decommission, additions only): Decommission — the
	// mode is on; DecommissionRemaining — this cluster's slots at the agents
	// according to the last lists; Decommissioned — every agent answered after
	// the mode was switched on and has no slots of the cluster;
	// DecommissionText — in words.
	Decommission          bool   `json:"decommission"`
	DecommissionRemaining int    `json:"decommission_remaining"`
	Decommissioned        bool   `json:"decommissioned"`
	DecommissionText      string `json:"decommission_text"`
	// Leaving — servers taken out of the egress whose slots are being
	// released (accounts.leaving, leaving.go); [] when there are none, null
	// without the accounts block. Additions only.
	Leaving []LeavingInfo `json:"leaving"`
}

// PinsFileInfo — accounts.server_pins_file: the state of the fingerprint file.
type PinsFileInfo struct {
	Path      string     `json:"path"`
	OK        bool       `json:"ok"`        // the last read succeeded
	Loaded    bool       `json:"loaded"`    // there is effective content (read successfully at least once)
	LoadedAt  *time.Time `json:"loaded_at"` // when the effective content was read
	Upstreams []string   `json:"upstreams"` // upstreams with fingerprints in the file
	Error     string     `json:"error"`     // error of the last read (the previous content stays in effect)
	ErrorAt   *time.Time `json:"error_at"`
}

func boolp(b bool) *bool { return &b }

// errLine — err in language l on one line (all lines joined with "; "), for
// detailed fields such as last_error.
func errLine(l i18n.Lang, err error) string { return oneline.Join(i18n.Text(l, err)) }

// errSummary — err in language l for summaries: the first line and "… and N
// more".
func errSummary(l i18n.Lang, err error) string { return oneline.SummaryIn(l, i18n.Text(l, err)) }

// applyAccounts — the connection blocks of the report and its issues[]
// entries. Texts are rendered in the report language (in.lang).
func applyAccounts(rep *Report, in buildInput, rows []row) {
	acc := in.cfg.Accounts
	v := in.acc
	now := in.now
	l := in.lang
	info := &rep.Accounts
	info.Enabled = acc != nil
	id := identityOf(v.cliCert)
	if acc != nil && acc.Decommission {
		applyDecommission(info, acc, v, l)
	}
	if acc != nil {
		info.Cluster = acc.Cluster
		info.Leader = v.lead.leader
		if !v.leadAt.IsZero() {
			info.LeaderNote = leaderNote(v.lead).In(l)
		}
		info.LastSyncAt, info.Syncs = ptrTime(v.lastSync), v.syncs
		info.IntervalSeconds, info.RenewIntervalSeconds = ptrF(acc.Interval.D().Seconds()), ptrF(acc.RenewInterval.D().Seconds())
		info.Servers = len(acc.Servers)
		info.AgentsCA = acc.TLS.CAFile != ""
		info.ClientKeyFingerprint, info.ClientCertNotAfter = v.cliCert.pin, v.cliCert.notAfter
		info.ClientCertSelfSigned, info.ClientCertError = v.cliCert.selfSign, flatText(l, v.cliCert.err)
		if v.cliCert.pin != "" {
			info.ClientIdentityKind, info.ClientIdentity = id.Kind, id.Value
		}
		if v.cliCert.pin != "" && acc.Cluster != "" {
			info.RegisterSlots = in.registerSlotsOf()
			info.RegisterCommand = RegisterCommandFor(id, acc.Cluster, info.RegisterSlots)
		}
		if pf := v.pinsFile; acc.TLS.ServerPinsFile != "" {
			fi := &PinsFileInfo{Path: acc.TLS.ServerPinsFile, OK: pf.err == nil && pf.loaded, Loaded: pf.loaded,
				Upstreams: sortedKeysOf(pf.byUp), Error: flatText(l, pf.err)}
			if pf.loaded {
				fi.LoadedAt = ptrTime(pf.loadedAt)
			}
			if pf.err != nil {
				fi.ErrorAt = ptrTime(pf.errAt)
			}
			info.ServerPinsFile = fi
		}
	}
	grace := defaultPendingGrace
	if acc != nil {
		grace = acc.PendingGrace.D()
	}
	agentOf := func(up string) (AgentServer, bool) {
		if acc == nil {
			return AgentServer{}, false
		}
		i := slices.IndexFunc(acc.Servers, func(s AgentServer) bool { return s.Upstream == up })
		if i < 0 {
			return AgentServer{}, false
		}
		return acc.Servers[i], true
	}

	// Upstreams: the state of the agent.
	type orphanIssue struct{ up, text, inst string }
	var orphans, cleanups []orphanIssue
	// agentIssue — an agent that does not answer or refuses this controller;
	// added after the tunnels are known (escalation, see below).
	// sev "" — only during an outage; outageSev — the severity then.
	type agentIssue struct {
		up, sev, kind, text, outageSev, outageText string
		insts                                      []string
		// awaiting: the agent awaits the cluster's registration (raised to
		// unknown in an outage only at a first start, #101).
		awaiting bool
	}
	var agentIssues []agentIssue
	waiting := map[string]bool{} // upstreams whose usable instances wait for parameters
	agents := map[string]*UpstreamAgent{}
	need := 0 // the slot limit this egress may need at one agent
	if acc != nil {
		need = in.registerSlotsOf()
	}
	// Slots the agents refuse (they know this controller): by upstream and
	// cause, in the order of the tunnels.
	type refusalAgg struct {
		in    refusalIn
		insts []string
	}
	refusals := map[string]map[string]*refusalAgg{}
	for i := range rep.Upstreams {
		u := &rep.Upstreams[i]
		srv, ok := agentOf(u.Name)
		if !ok {
			continue
		}
		st := v.servers[u.Name]
		ag := &UpstreamAgent{URL: srv.Agent, Reachable: st.reachable, Fingerprint: st.fingerprint, ForeignSlot: st.foreign,
			OrphanSlots: []AgentSlot{}, SlotRefusals: []AgentSlotRefusal{}, LimitWarnings: []AgentLimitWarning{}, LastRenewAt: ptrTime(st.lastRenew), RenewError: errLine(l, st.renewErr),
			LastOKAt: ptrTime(st.lastOK), LastError: errLine(l, st.lastErr),
			lastErrSummary: errSummary(l, st.lastErr), renewErrSummary: errSummary(l, st.renewErr), RenewSource: in.leadSource()}
		if st.lastErr != nil {
			ag.LastErrorAt = ptrTime(st.lastErrAt)
		}
		if st.info != nil {
			ag.Version, ag.ServerName = st.info.AgentVersion, st.info.Name
			ag.ServerInfoAt = ptrTime(st.infoAt)
			if st.info.LeaseTTLSeconds > 0 {
				ag.LeaseTTLSeconds = ptrF(float64(st.info.LeaseTTLSeconds))
			}
		}
		spec := serverTrust(acc, srv, v.pinsFile.byUp)
		ag.TrustMode, ag.Pins = spec.mode(), spec.strings()
		ag.RenewIntervalSeconds = ptrF(renewEvery(acc, st.info).Seconds())
		ag.LiveAt = ptrTime(st.liveAt)
		if tv, ok := v.trust[u.Name]; ok {
			ag.VerifiedBy, ag.KeyFingerprint = tv.verifiedBy, tv.keyPin
			if !tv.okAt.IsZero() {
				ag.VerifiedAt = ptrTime(tv.okAt)
			}
			if tv.failedLast {
				ag.RejectedKeyFingerprint, ag.RejectedAt = tv.failPin, ptrTime(tv.failAt)
			}
		}
		if st.reachable {
			info.ServersReachable++
		}
		var minExp time.Time
		// The slots in use as leases that run out unless renewed: the
		// earliest expiry and the lease it belongs to (slotExpiry).
		var holdExp time.Time
		var holdLease time.Duration
		for _, p := range st.places {
			ag.Slots++
			if o, isOrphan := st.orphans[p.Slot.Instance]; isOrphan {
				reason := o.reason
				if o.fast {
					reason = i18n.M("accounts.orphan.planned")
				}
				blocked := o.blocked.In(l)
				as := AgentSlot{Slot: p.Slot.String(), Reason: reason.In(l), Since: ptrTime(o.since), Blocked: oneline.Join(blocked),
					LastHandshakeAt: ptrTimeP(o.hs), Planned: o.fast}
				if o.blocked.IsZero() {
					as.DeleteAt = ptrTime(o.deleteAt)
				}
				ag.OrphanSlots = append(ag.OrphanSlots, as)
				if o.fast {
					text := i18n.T(l, "accounts.issue.cleanup", "upstream", u.Name, "slot", as.Slot)
					if !o.blocked.IsZero() {
						text = i18n.T(l, "accounts.issue.cleanup_blocked", "upstream", u.Name, "slot", as.Slot,
							"blocked", oneline.SummaryIn(l, blocked))
					}
					cleanups = append(cleanups, orphanIssue{u.Name, text, p.Slot.Instance})
					continue
				}
				var text string
				if !o.blocked.IsZero() {
					text = i18n.T(l, "accounts.issue.orphan_blocked", "upstream", u.Name, "slot", as.Slot, "reason", reason,
						"blocked", oneline.SummaryIn(l, blocked))
				} else {
					text = i18n.T(l, "accounts.issue.orphan", "upstream", u.Name, "slot", as.Slot, "reason", reason,
						"after", i18n.Age(max(o.deleteAt.Sub(now), 0)))
				}
				orphans = append(orphans, orphanIssue{u.Name, text, ""})
				continue
			}
			if minExp.IsZero() || p.ExpiresAt.Before(minExp) {
				minExp = p.ExpiresAt
			}
			if exp, lease := slotExpiry(p, st); !exp.IsZero() && (holdExp.IsZero() || exp.Before(holdExp)) {
				holdExp, holdLease = exp, lease
			}
			if !st.reachable && st.checked {
				continue // said once for the agent, with the expiry (agent_unreachable)
			}
			if lease := p.ExpiresAt.Sub(p.ConfirmedAt); lease > 0 && p.ExpiresAt.Sub(now) < lease/4 {
				renewText := errSummary(l, st.renewErr)
				if renewText == "" {
					renewText = i18n.T(l, "accounts.renew.never")
				}
				rep.add(SeverityDegraded, IssueAccountLeaseExpiring,
					i18n.T(l, "accounts.issue.lease_expiring", "upstream", u.Name, "slot", p.Slot.String(),
						"left", i18n.Age(max(p.ExpiresAt.Sub(now), 0)), "renew", renewText),
					[]string{p.Slot.Instance}, []string{u.Name})
			}
		}
		ag.LeaseExpiresAt = ptrTime(minExp)
		if srv.JoinTokenFile != "" {
			j := &AgentJoin{Source: in.leadSource()}
			switch {
			case st.join.err != nil:
				j.State, j.At, j.Code, j.Error = JoinFailed, ptrTime(st.join.errAt), st.join.code, errLine(l, st.join.err)
			case !st.join.joinedAt.IsZero():
				j.State, j.At = JoinJoined, ptrTime(st.join.joinedAt)
			}
			ag.Join = j
		}
		if st.checked && !st.reachable {
			ag.UnreachableSince, ag.Attempts, ag.NextTryAt = ptrTime(st.downSince), st.attempts, ptrTime(st.nextTry)
			ag.SlotsExpireAt = ptrTime(holdExp)
		}
		if lm := st.limits; lm != nil && st.reachable {
			ag.Limits = &AgentLimits{Client: lm.Client, Clusters: nonNil(lm.Clusters), MaxSlots: lm.MaxSlots, Slots: lm.Slots,
				ServerMaxSlots: lm.ServerMaxSlots, ServerSlots: lm.ServerSlots, ReadOnly: st.readOnly}
		}
		agents[u.Name] = ag
		u.Agent = ag
		switch {
		case st.checked && !st.reachable && st.refusal != "" && srv.JoinTokenFile == "":
			// The agent answers but does not let this controller in: say
			// which of the two it is and what to run on the server. (With a
			// join token the controller registers itself; see below.)
			ag.Refused = st.refusal
			// The cluster has never held a slot there: the refusal is the
			// registration not made yet (a new object, a server just
			// added), not one that was lost — a waiting state, not a
			// failure (no Warning event, no alert).
			awaiting := !st.held && !srv.Held
			kind, text := refusalIssue(l, st.refusal, u.Name, srv.Agent, id, acc.Cluster, need, awaiting)
			sev, outageSev := SeverityDegraded, SeverityCritical
			if awaiting {
				sev, outageSev = SeverityNote, SeverityUnknown
			} else if !holdExp.IsZero() {
				// A refusing agent does not renew the slots either: say when
				// they expire, as for one that cannot be reached (round 4 of
				// 1.9.0-rc.5: a day of refusals by source said nothing).
				exp, _ := slotsExpiryText(l, holdExp, holdLease, now)
				text += " " + exp
			}
			agentIssues = append(agentIssues, agentIssue{up: u.Name, sev: sev, kind: kind, text: text,
				outageSev: outageSev, outageText: text, awaiting: awaiting})
		case st.checked && !st.reachable:
			retry := retryMsg(st.nextTry, now)
			text := i18n.T(l, "accounts.issue.agent_unreachable", "upstream", u.Name, "agent", srv.Agent,
				"error", errSummary(l, st.lastErr), "retry", retry)
			outage := i18n.T(l, "accounts.issue.agent_unreachable_waiting", "upstream", u.Name, "agent", srv.Agent,
				"error", errSummary(l, st.lastErr), "retry", retry)
			// The slots held there are not renewed meanwhile: when they
			// expire, and the severity as that comes near.
			sev := SeverityNote
			if !holdExp.IsZero() {
				exp, s := slotsExpiryText(l, holdExp, holdLease, now)
				text += " " + exp
				outage += " " + exp
				sev = s
			}
			if st.join.waiting {
				text += " " + i18n.T(l, "accounts.join.waiting")
				outage += " " + i18n.T(l, "accounts.join.waiting")
			}
			agentIssues = append(agentIssues, agentIssue{up: u.Name, sev: sev, kind: IssueAgentUnreachable, text: text,
				outageSev: SeverityCritical, outageText: outage})
		case !st.checked && !acc.Decommission:
			// Not asked yet (the controller has just started): which of the
			// above it is is not known for a moment. While the instances wait
			// for their slots, that is the state, not "no healthy tunnel".
			agentIssues = append(agentIssues, agentIssue{up: u.Name, kind: IssueAgentNotAskedYet, outageSev: SeverityUnknown,
				outageText: i18n.T(l, "accounts.issue.agent_not_asked_yet", "upstream", u.Name, "agent", srv.Agent)})
		}
		if st.join.err != nil && !st.reachable {
			rep.add(SeverityDegraded, IssueAgentJoinFailed, i18n.T(l, "accounts.issue.join_failed",
				"upstream", u.Name, "agent", srv.Agent, "error", errSummary(l, st.join.err)), nil, []string{u.Name})
		}
	}

	// Tunnels: the connection of each one.
	ups := map[string]map[string]*upstreamStatus{}
	usable := map[string]bool{}
	for _, r := range rows {
		if r.t.status == nil {
			continue
		}
		name := r.t.displayName()
		usable[name] = r.fresh && r.t.inDiscovery
		m := map[string]*upstreamStatus{}
		for i := range r.t.status.Upstreams {
			m[r.t.status.Upstreams[i].Name] = &r.t.status.Upstreams[i]
		}
		ups[name] = m
	}
	type pend struct {
		insts []string
		parts []string
	}
	pending := map[string]*pend{}
	for i := range rep.Tunnels {
		t := &rep.Tunnels[i]
		us := ups[t.Instance][t.Upstream]
		if us == nil || us.KeySource == "" {
			continue // no such upstream, or an instance of an older version
		}
		if us.KeySource == config.KeySourceFile || us.Managed == nil {
			t.Account = &TunnelAccount{KeySource: config.KeySourceFile, State: AccountFile, StatusText: i18n.T(l, "accounts.status.file")}
			continue
		}
		ms := us.Managed
		// The instance's refusal text, rebuilt from its code and rendered in
		// the report's language (an older instance: the text as received).
		rejected := i18n.Decode(ms.LastRejectedErrorCode, ms.LastRejectedErrorParams, ms.LastRejectedError).In(l)
		ta := &TunnelAccount{KeySource: config.KeySourceManaged, PublicKey: ms.PublicKey, Address: ms.Address,
			ParamsReceivedAt: ptrTimeP(ms.ParamsReceivedAt), WaitingSince: ptrTimeP(ms.WaitingSince), LastErrorSource: in.leadSource()}
		if acc != nil {
			ta.Slot = acc.Cluster + "/" + t.Instance
		}
		srv, hasAgent := agentOf(t.Upstream)
		st, synced := v.servers[t.Upstream]
		ss := v.slots[t.Upstream+"/"+t.Instance]
		lastErrShort := ""
		if ss.lastErr != nil {
			// The detailed field — the whole text on one line; summaries — the
			// first error. The operation is a machine value (register, deliver).
			ta.LastError, ta.LastErrorAt = ss.lastOp+": "+errLine(l, ss.lastErr), ptrTime(ss.lastErrAt)
			lastErrShort = ss.lastOp + ": " + errSummary(l, ss.lastErr)
		}
		var reason string
		switch {
		case acc == nil:
			reason = i18n.T(l, "accounts.reason.disabled")
		case !hasAgent:
			reason = i18n.T(l, "accounts.reason.no_agent", "upstream", t.Upstream)
		case !synced || !st.reachable:
			reason = i18n.T(l, "accounts.reason.not_polled", "agent", srv.Agent)
			switch {
			case synced && st.refusal == refusalKey && srv.JoinTokenFile == "" && id.Kind != IdentityKey:
				reason = i18n.T(l, "accounts.reason.refused_identity", "agent", srv.Agent, "identity", id.Value)
			case synced && st.refusal == refusalKey && srv.JoinTokenFile == "":
				reason = i18n.T(l, "accounts.reason.refused_key", "agent", srv.Agent)
			case synced && st.refusal == refusalSource && srv.JoinTokenFile == "":
				reason = i18n.T(l, "accounts.reason.refused_source", "agent", srv.Agent)
			case synced && st.lastErr != nil:
				reason = i18n.T(l, "accounts.reason.unreachable", "agent", srv.Agent, "error", errSummary(l, st.lastErr))
			}
		}
		if synced && st.reachable {
			var place *clientPeer
			for j := range st.places {
				if st.places[j].Slot.Instance == t.Instance {
					p := st.places[j]
					place = &p
				}
			}
			reg := place != nil && place.PublicKey == ms.PublicKey
			ta.Registered = boolp(reg)
			if place != nil {
				ta.RegisteredAt, ta.ConfirmedAt, ta.LeaseExpiresAt = ptrTime(place.CreatedAt), ptrTime(place.ConfirmedAt), ptrTime(place.ExpiresAt)
				if ta.Address == "" {
					ta.Address = place.Address
				}
			}
			fp := st.fingerprint
			if st.info != nil {
				fp = st.info.Fingerprint
			}
			ta.Delivered = accountActive(place, ms, fp, st.info)
		}
		refused := ""
		if ss.lastErr != nil && hasAgent && synced && st.reachable {
			refused = slotRefusalKind(ss.code, ss.limit)
		}
		switch {
		case refused != "":
			// The agent answers and knows this controller, but turns the
			// slot down: say why instead of "waiting for registration".
			ta.Refused = refused
			ta.State, ta.StatusText = AccountPendingRegistration, i18n.T(l, "accounts.status.refused", "why", refusalShort(refused, ss.code, id))
			byKind := refusals[t.Upstream]
			if byKind == nil {
				byKind = map[string]*refusalAgg{}
				refusals[t.Upstream] = byKind
			}
			a := byKind[refused]
			if a == nil {
				a = &refusalAgg{in: refusalIn{kind: refused, upstream: t.Upstream, agent: srv.Agent, id: id,
					cluster: acc.Cluster, need: need, limits: st.limits, info: st.info}}
				byKind[refused] = a
			}
			a.insts = append(a.insts, t.Instance)
			a.in.code, a.in.err = ss.code, ss.lastErr
			if ss.limit != nil {
				a.in.limit = ss.limit
			}
		case ms.State == managed.StateRejected:
			ta.State, ta.StatusText = AccountRejected, i18n.T(l, "accounts.status.rejected", "error", oneline.SummaryIn(l, rejected))
		case ta.Registered == nil:
			ta.State, ta.StatusText = AccountUnknown, reason
			if reason == "" {
				ta.StatusText = i18n.T(l, "accounts.status.not_polled")
			}
			if ms.State == managed.StateReady {
				ta.StatusText = i18n.T(l, "accounts.status.params_present", "status", ta.StatusText)
			}
		case !*ta.Registered:
			ta.State, ta.StatusText = AccountPendingRegistration, i18n.T(l, "accounts.status.pending_registration")
		case !ta.Delivered:
			ta.State, ta.StatusText = AccountPendingDelivery, i18n.T(l, "accounts.status.pending_delivery")
		default:
			ta.State, ta.StatusText = AccountActive, i18n.T(l, "accounts.status.active")
		}
		if lastErrShort != "" && ta.State != AccountActive && refused == "" {
			ta.StatusText = i18n.T(l, "accounts.status.with_error", "status", ta.StatusText, "error", lastErrShort)
		}
		t.Account = ta
		if !usable[t.Instance] {
			continue
		}
		info.TunnelsManaged++
		if ta.State == AccountActive {
			info.TunnelsActive++
		}
		if ms.State != managed.StateReady && ms.State != managed.StateRejected {
			waiting[t.Upstream] = true
		}
		if ms.State == managed.StateRejected {
			rep.add(SeverityDegraded, IssueAccountRejected, i18n.T(l, "accounts.issue.rejected", "upstream", t.Upstream,
				"instance", t.Instance, "error", oneline.SummaryIn(l, rejected)), []string{t.Instance}, []string{t.Upstream})
		} else if since := pendingSince(ms.WaitingSince, st, synced, ss); ms.State != managed.StateReady && !since.IsZero() &&
			now.Sub(since) >= grace && refused == "" {
			p := pending[t.Upstream]
			if p == nil {
				p = &pend{}
				pending[t.Upstream] = p
			}
			why := reason
			if why == "" {
				why = lastErrShort
			}
			part := i18n.T(l, "accounts.pending.part", "instance", t.Instance, "age", i18n.Age(now.Sub(since)))
			if why != "" {
				part = i18n.T(l, "accounts.pending.part_why", "instance", t.Instance, "age", i18n.Age(now.Sub(since)), "why", why)
			}
			p.insts = append(p.insts, t.Instance)
			p.parts = append(p.parts, part)
		}
		if ss.lastErr != nil && refused == "" {
			rep.add(SeverityNote, IssueAccountError, i18n.T(l, "accounts.issue.error", "upstream", t.Upstream, "instance", t.Instance,
				"op", accOpText(ss.lastOp), "error", errSummary(l, ss.lastErr)), []string{t.Instance}, []string{t.Upstream})
		}
	}
	// An agent that does not let the controller in is the cause of an outage
	// when no tunnel is healthy (the report's no_healthy_tunnels) and the
	// instances of its upstream wait for their slots: it is critical then,
	// and it comes before no_healthy_tunnels (added later, sorted stably),
	// so it is the verdict's reason, the object's Ready reason and event.
	for _, up := range sortedKeysOf(refusals) {
		for _, kind := range sortedKeysOf(refusals[up]) {
			a := refusals[up][kind]
			a.in.insts = a.insts
			text := slotRefusalText(l, a.in)
			if ag := agents[up]; ag != nil {
				ag.SlotRefusals = append(ag.SlotRefusals, AgentSlotRefusal{Kind: kind, Code: a.in.code, Instances: a.insts, Text: text})
			}
			agentIssues = append(agentIssues, agentIssue{up: up, sev: refusalSeverity(kind), kind: kind, text: text,
				outageSev: SeverityCritical, outageText: text, insts: a.insts})
		}
	}
	// A limit at the agent that is lower than what this egress may need is
	// said before it is hit (a note): nothing is refused yet.
	for _, u := range rep.Upstreams {
		srv, ok := agentOf(u.Name)
		st := v.servers[u.Name]
		ag := agents[u.Name]
		if !ok || ag == nil || !st.reachable || st.limits == nil || acc.Decommission {
			continue
		}
		lm := st.limits
		if lm.MaxSlots > 0 && need > lm.MaxSlots && refusals[u.Name][IssueAgentSlotLimit] == nil {
			text := i18n.T(l, "accounts.issue.slot_limit_low", "upstream", u.Name, "agent", srv.Agent, "max", lm.MaxSlots,
				"used", lm.Slots, "need", need, "command", UpdateCommandFor(id, acc.Cluster, need, lm))
			ag.LimitWarnings = append(ag.LimitWarnings, AgentLimitWarning{Kind: IssueAgentSlotLimitLow, Text: text})
			rep.add(SeverityNote, IssueAgentSlotLimitLow, text, nil, []string{u.Name})
		}
		more, free := need-lm.Slots, lm.ServerMaxSlots-lm.ServerSlots
		if lm.ServerMaxSlots > 0 && more > free && refusals[u.Name][IssueAgentServerFull] == nil {
			text := i18n.T(l, "accounts.issue.server_slots_low", "upstream", u.Name, "agent", srv.Agent, "max", lm.ServerMaxSlots,
				"used", lm.ServerSlots, "free", max(free, 0), "more", more, "need", need)
			ag.LimitWarnings = append(ag.LimitWarnings, AgentLimitWarning{Kind: IssueAgentServerSlotsLow, Text: text})
			rep.add(SeverityNote, IssueAgentServerSlotsLow, text, nil, []string{u.Name})
		}
	}
	sum := rep.Summary
	outage := in.cycles > 0 && sum.InstancesReachable > 0 && (sum.InstancesReady == 0 || sum.TunnelsHealthy == 0)
	// A registration awaited at an agent is the reason of an outage (unknown,
	// no alert) only at the first start, while no tunnel of the egress has
	// ever been healthy. Once the egress has worked (another server), losing
	// it is an outage whatever a server being added waits for: no healthy
	// tunnel decides the verdict, critical, and the alert fires (#101).
	awaitingUps := map[string]bool{}
	for _, a := range agentIssues {
		if a.awaiting {
			awaitingUps[a.up] = true
		}
	}
	worked := len(awaitingUps) > 0 && egressWorked(in, awaitingUps)
	for _, a := range agentIssues {
		switch {
		case outage && waiting[a.up] && a.awaiting && worked:
			rep.add(a.sev, a.kind, a.text, a.insts, []string{a.up})
		case outage && waiting[a.up]:
			rep.add(a.outageSev, a.kind, a.outageText, a.insts, []string{a.up})
		case a.sev != "":
			rep.add(a.sev, a.kind, a.text, a.insts, []string{a.up})
		}
	}
	for _, up := range sortedKeysOf(pending) {
		p := pending[up]
		rep.add(SeverityDegraded, IssueAccountPending, i18n.T(l, "accounts.issue.pending", "upstream", up,
			"parts", strings.Join(p.parts, "; ")), p.insts, []string{up})
	}
	for _, o := range orphans {
		rep.add(SeverityNote, IssueAccountOrphan, o.text, nil, []string{o.up})
	}
	for _, o := range cleanups {
		rep.add(SeverityNote, IssueAccountCleanup, o.text, []string{o.inst}, []string{o.up})
	}
}

// egressWorked reports whether some tunnel of the egress has been healthy:
// to this controller since it started (healthySeen) or by an instance's own
// answer (a healthy upstream, a successful probe). The upstreams in skip
// (servers whose agent awaits the cluster's registration: the cluster has
// never held a slot there, so they cannot have been healthy) do not count.
func egressWorked(in buildInput, skip map[string]bool) bool {
	if in.healthySeen {
		return true
	}
	for _, r := range in.rows {
		st := r.t.status
		if st == nil {
			continue
		}
		for _, u := range st.Upstreams {
			if !skip[u.Name] && (u.Healthy || u.LastProbeOKAt != nil) {
				return true
			}
		}
	}
	return false
}

// pendingSince is where the wait of an instance for the parameters of a
// managed upstream starts to count against pending_grace (account_pending):
// its own waiting_since, but not before the agent began to let this
// controller in (acceptedSince) nor before the agent last refused the slot
// for a cause of its own. While the agent refuses the cluster (awaiting
// its registration, a source not admitted, a slot limit…) the wait is that
// refusal's, a person's to resolve, and its own issue tells it; nor is a
// wait resolved in the reconciliation that registered the cluster a
// warning. An agent that cannot be reached does not stop the count (its
// own issue is a note while other tunnels work). Zero: not waiting, or the
// agent refuses the controller now.
func pendingSince(waiting *time.Time, st serverState, synced bool, ss slotState) time.Time {
	if waiting == nil || (synced && !st.reachable && st.refusal != "") {
		return time.Time{}
	}
	since := *waiting
	if synced && st.acceptedSince.After(since) {
		since = st.acceptedSince
	}
	if ss.refusedAt.After(since) {
		since = ss.refusedAt
	}
	return since
}

// defaultLeaseTTL is the agent's default slot lease (peers.lease_ttl), for
// an agent whose lease is not known.
const defaultLeaseTTL = 24 * time.Hour

// slotsExpireWarn is the most time left before the slots at an unreachable
// agent expire at which that is a problem (degraded, a Warning event) rather
// than a note: a quarter of the lease, at most 6 h (6 h with the default
// lease of a day).
const slotsExpireWarn = 6 * time.Hour

// slotExpiry is when a slot at an agent expires unless renewed, and its
// lease: the agent's expires_at (from its list or the last renewal) with
// the lease it implies; an agent that did not tell an expiry — the last
// confirmation (else the last renewal or answer) plus the agent's lease
// (else the default lease). Zero when nothing is known.
func slotExpiry(p client.Peer, st serverState) (time.Time, time.Duration) {
	lease := defaultLeaseTTL
	if st.info != nil && st.info.LeaseTTLSeconds > 0 {
		lease = time.Duration(st.info.LeaseTTLSeconds) * time.Second
	}
	if !p.ExpiresAt.IsZero() {
		if !p.ConfirmedAt.IsZero() && p.ExpiresAt.After(p.ConfirmedAt) {
			lease = p.ExpiresAt.Sub(p.ConfirmedAt)
		}
		return p.ExpiresAt, lease
	}
	base := p.ConfirmedAt
	for _, t := range []time.Time{st.lastRenew, st.lastOK} {
		if base.IsZero() {
			base = t
		}
	}
	if base.IsZero() {
		return time.Time{}, lease
	}
	return base.Add(lease), lease
}

// slotsExpiryText says when the slots at an agent that cannot be reached
// expire and what happens then, and the severity of that: a note while more
// than min(lease/4, slotsExpireWarn) is left, degraded after. The time left
// is coarse (whole hours above an hour, whole minutes below, seconds in the
// last minute), so the text changes at most once an hour, then once a
// minute; it is rounded down, never up: 23 h 56 min left is "23h", not
// "1d" (round 3 of 1.9.0-rc.4). The exact time is in the same text.
func slotsExpiryText(l i18n.Lang, exp time.Time, lease time.Duration, now time.Time) (string, string) {
	at := exp.UTC().Format("2006-01-02 15:04 UTC")
	left := exp.Sub(now)
	if left <= 0 {
		return i18n.T(l, "accounts.issue.slots_expired", "at", at), SeverityDegraded
	}
	unit := time.Minute
	switch {
	case left > time.Hour:
		unit = time.Hour
	case left < time.Minute:
		unit = time.Second
	}
	text := i18n.T(l, "accounts.issue.slots_expire", "left", i18n.Compact(left.Truncate(unit)), "at", at)
	if left <= min(lease/4, slotsExpireWarn) {
		return text, SeverityDegraded
	}
	return text, SeverityNote
}

// retryMsg — when the next attempt to reach an agent is, in words. The text
// is part of issues[] and is rendered on every report, so it is deliberately
// coarse — whole minutes, rounded up — and changes at most once a minute; the
// exact time is upstreams[].agent.next_try_at.
func retryMsg(next, now time.Time) i18n.Message {
	switch d := next.Sub(now); {
	case d <= 0:
		return i18n.M("accounts.retry.now")
	case d < time.Minute:
		return i18n.M("accounts.retry.soon")
	default:
		return i18n.M("accounts.retry.in", "in", i18n.Age((d + time.Minute - 1).Truncate(time.Minute)))
	}
}

// accOpText — the operation in words; an unknown one as is.
func accOpText(op string) i18n.Message {
	switch op {
	case accOpRegister:
		return i18n.M("accounts.op.register")
	case accOpDeliver:
		return i18n.M("accounts.op.deliver")
	}
	return i18n.Plain(op)
}

// applyDecommission — the state of decommission (accounts.decommission).
//
// An agent is done when, since decommission was switched on:
//   - it listed the slots and none of the cluster is left (released);
//   - it refused this controller's key (refusalKey): the key is not a client
//     there, so nothing there can be released by it — and it owns nothing;
//   - it did not answer or refused the source address, and the cluster has
//     never had a slot there (neither this replica saw one nor the operator
//     remembers one, servers[].held): there is nothing to release.
//
// An agent that may hold slots of the cluster and does not answer is waited
// for (the operator stops at spec.deletion.timeout); the text names the
// slots and the command that removes them on that server.
func applyDecommission(info *AccountsInfo, acc *Accounts, v accountsView, l i18n.Lang) {
	info.Decommission = true
	done, released, waiting, errs, skipped := true, 0, 0, []string{}, []i18n.Message{}
	all := acc.decomServers()
	for _, srv := range all {
		st, ok := v.servers[srv.Upstream]
		listed := ok && !v.decomSince.IsZero() && !st.decomAt.Before(v.decomSince)
		failed := ok && !listed && st.decomTried && st.lastErr != nil
		held := (ok && st.held) || srv.Held
		switch {
		case listed:
			info.DecommissionRemaining += len(st.places)
			if len(st.places) > 0 {
				done = false
			} else {
				released++
			}
			if st.decomErr != nil {
				errs = append(errs, srv.Upstream+": "+i18n.Text(l, st.decomErr))
			}
		case failed && st.refusal == refusalKey && held:
			skipped = append(skipped, i18n.M("accounts.decommission.not_client_held", "upstream", srv.Upstream,
				"cluster", acc.Cluster, "command", DeleteSlotsCommand(acc.Cluster)))
		case failed && st.refusal == refusalKey:
			skipped = append(skipped, i18n.M("accounts.decommission.not_client", "upstream", srv.Upstream))
		case failed && !held:
			skipped = append(skipped, i18n.M("accounts.decommission.never_held", "upstream", srv.Upstream, "error", st.lastErr))
		default:
			done = false
			waiting++
			switch {
			case failed:
				info.DecommissionRemaining += len(st.places)
				errs = append(errs, i18n.T(l, "accounts.decommission.left", "upstream", srv.Upstream, "error", st.lastErr,
					"slots", decomSlots(st.places), "command", DeleteSlotsCommand(acc.Cluster)))
			case ok && st.lastErr != nil:
				errs = append(errs, srv.Upstream+": "+i18n.Text(l, st.lastErr))
			}
		}
	}
	info.Decommissioned = done
	switch {
	case done && len(skipped) == 0:
		info.DecommissionText = i18n.T(l, "accounts.decommission.done", "cluster", acc.Cluster, "servers", len(all))
	case done:
		info.DecommissionText = i18n.T(l, "accounts.decommission.done_skipped", "cluster", acc.Cluster,
			"released", released, "servers", len(all), "skipped", i18n.Join(l, skipped, "; "))
	default:
		info.DecommissionText = i18n.T(l, "accounts.decommission.progress",
			"cluster", acc.Cluster, "remaining", info.DecommissionRemaining, "waiting", waiting, "errors", decomErrs(errs))
	}
}

// DeleteSlotsCommand is the command that removes every slot of a cluster at
// a bannin agent (on the VPN server, as root).
func DeleteSlotsCommand(cluster string) string {
	return "runuser -u bannin -- bannin delete -cluster " + cluster + " -yes"
}

// decomSlots — the slots of the cluster at an agent by its last list, for
// the text: their names, or a message that none was listed.
func decomSlots(places []client.Peer) i18n.Message {
	if len(places) == 0 {
		return i18n.M("accounts.decommission.slots_unknown")
	}
	names := make([]string, len(places))
	for i, p := range places {
		names[i] = p.Slot.String()
	}
	return i18n.Plain(strings.Join(names, ", "))
}

// decomErrs — "; …" with the errors for the text, or empty.
func decomErrs(errs []string) string {
	if len(errs) == 0 {
		return ""
	}
	return "; " + oneline.Join(strings.Join(errs, "; "))
}
