package controller

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/peerstest"
)

// agentCodes are the error codes of package client (Code* constants), read
// from its source: a code added there without a text here fails
// TestSlotRefusalForEveryAgentCode.
func agentCodes(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile("../../bannin/client/types.go")
	if err != nil {
		t.Fatal(err)
	}
	var codes []string
	for _, m := range regexp.MustCompile(`(?m)^\s*(Code\w+)\s*=\s*"(\w+)"`).FindAllStringSubmatch(string(b), -1) {
		codes = append(codes, m[2])
	}
	if len(codes) < 24 || !slices.Contains(codes, client.CodeSlotLimit) || !slices.Contains(codes, client.CodeForbiddenCluster) {
		t.Fatalf("agent error codes found: %v", codes)
	}
	return codes
}

// TestSlotRefusalForEveryAgentCode — every error code the agent may answer
// to a slot request has a cause of its own (an issue kind, so a Ready
// reason), a short text and a full one in both languages; the codes it
// never answers to a slot request are exactly those of the join token.
func TestSlotRefusalForEveryAgentCode(t *testing.T) {
	codes := agentCodes(t)
	for _, c := range notSlotCodes {
		if !slices.Contains(codes, c) || !strings.Contains(c, "join") && c != client.CodeAlreadyRegistered {
			t.Errorf("not a slot code: %q", c)
		}
	}
	reasons := map[string]string{}
	lim := &client.ClientLimits{Client: "cluster-a", Clusters: []string{"other"}, Sources: []string{"198.51.100.7/32"},
		MaxSlots: 4, Slots: 4, ServerMaxSlots: 32, ServerSlots: 9}
	check := func(code string, limit *client.SlotLimit) {
		kind := slotRefusalKind(code, limit)
		if slices.Contains(notSlotCodes, code) {
			if kind != "" {
				t.Errorf("%s: a join code is no slot refusal: %q", code, kind)
			}
			return
		}
		if kind == "" {
			t.Errorf("%s: no cause", code)
			return
		}
		reason := ""
		for p := range strings.SplitSeq(kind, "_") {
			reason += strings.ToUpper(p[:1]) + p[1:] // the operator's Ready reason (operator.camel)
		}
		reasons[reason] = kind
		for _, l := range i18n.Supported {
			r := refusalIn{kind: kind, code: code, upstream: "vpn-1", agent: "https://vpn1.example.com:7443", insts: []string{"egress-1"},
				id: ClientIdentity{Kind: IdentityKey, Pin: "sha256:x"}, cluster: "cluster-a", need: 8, limit: limit, limits: lim,
				info: &client.ServerInfo{Subnet: "10.8.1.0/24"}, err: fmt.Errorf("bannin: HTTP 409 %s: refused", code)}
			text, short := slotRefusalText(l, r), refusalShort(kind, code, r.id).In(l)
			for what, s := range map[string]string{"text": text, "short": short} {
				if s == "" || strings.ContainsAny(s, "{}") || strings.HasPrefix(s, "accounts.") {
					t.Errorf("%s (%s) %s: %q", code, l, what, s)
				}
			}
			if !strings.Contains(text, "vpn-1") || kind != IssueNotRegisteredAtAgent && kind != IssueSourceNotAdmitted && !strings.Contains(text, "egress-1") {
				t.Errorf("%s (%s): the text names neither the server nor the instance: %q", code, l, text)
			}
		}
	}
	for _, code := range codes {
		check(code, nil)
	}
	check(client.CodeSlotLimit, &client.SlotLimit{Scope: client.LimitScopeServer, Max: 32, Used: 32})
	check("some_new_code", nil)
	for _, want := range []string{"AgentSlotLimit", "AgentServerFull", "AgentClusterNotAllowed", "AgentReadOnly", "AgentAddressExhausted",
		"AgentKeyInUse", "AgentRequestInvalid", "AgentServerError", "AgentBusy", "AgentRefused", "NotRegisteredAtAgent", "AgentSourceNotAdmitted"} {
		if _, ok := reasons[want]; !ok {
			t.Errorf("no cause gives the reason %s: %v", want, reasons)
		}
	}
	// The two that are fixed by changing the registration give the exact
	// command: -update with what the client's file holds.
	for code, want := range map[string]string{
		client.CodeSlotLimit:        "bannin client add -update -name cluster-a -key sha256:x -cluster other -cluster cluster-a -max-slots 8 -source 198.51.100.7/32",
		client.CodeForbiddenCluster: "bannin client add -update -name cluster-a -key sha256:x -cluster other -cluster cluster-a -max-slots 8 -source 198.51.100.7/32",
	} {
		r := refusalIn{kind: slotRefusalKind(code, nil), code: code, upstream: "vpn-1", agent: "a", insts: []string{"egress-1"},
			id: ClientIdentity{Kind: IdentityKey, Pin: "sha256:x"}, cluster: "cluster-a", need: 8, limits: lim}
		if text := slotRefusalText(i18n.EN, r); !strings.HasSuffix(text, want) {
			t.Errorf("%s: %q", code, text)
		}
	}
}

// TestUpdateCommand — the command repeats what the client's file holds
// (name, clusters, sources), adds this cluster once; without the agent's
// limits (an older agent) it is the register command with -update.
func TestUpdateCommand(t *testing.T) {
	for _, c := range []struct {
		lim  *client.ClientLimits
		want string
	}{
		{nil, "bannin client add -update -name c -key sha256:p -cluster c -max-slots 4 -source <address>"},
		{&client.ClientLimits{Client: "east", Clusters: []string{"c"}, Sources: []string{}}, "bannin client add -update -name east -key sha256:p -cluster c -max-slots 4"},
		{&client.ClientLimits{Client: "east", Clusters: []string{"c", "d"}, Sources: []string{"192.0.2.0/24", "198.51.100.7/32"}},
			"bannin client add -update -name east -key sha256:p -cluster d -cluster c -max-slots 4 -source 192.0.2.0/24 -source 198.51.100.7/32"},
		{&client.ClientLimits{Client: "spiffe://example/x", Clusters: []string{"old"}}, "bannin client add -update -name c -key sha256:p -cluster old -cluster c -max-slots 4"},
	} {
		if got := UpdateCommand("sha256:p", "c", 4, c.lim); got != c.want {
			t.Errorf("%+v:\n%q\nwant\n%q", c.lim, got, c.want)
		}
	}
}

// TestAgentSlotLimitAfterScaleUp — the live sequence: the client was
// registered with a limit equal to the instance count, the count went up.
// The new instance's slot is refused with slot_limit while the first one
// works: the report says so at once (degraded, its own cause, the command
// with -update and the limit this egress needs), not a note and not
// "pending" after a grace; the tunnel and the agent say it too. Raising
// the limit at the agent (-update) is noticed in the agent's list and the
// slot is asked for again at once, without the backoff.
func TestAgentSlotLimitAfterScaleUp(t *testing.T) {
	e := newEnv(t, 2)
	e.agent.SetClientLimit(1)
	e.tc.round(t)
	e.waitActive(t, e.copies[0])
	waitUntil(t, "egress-0/vpn-1 healthy", func() bool {
		return e.copies[0].status(t)["upstreams"].([]any)[0].(map[string]any)["state"] == "healthy"
	})
	rep := e.tc.round(t)
	need := rep.Accounts.RegisterSlots
	if rep.Verdict != VerdictDegraded || len(rep.Issues) == 0 || rep.Issues[0].Kind != IssueAgentSlotLimit || rep.Issues[0].Severity != SeverityDegraded {
		t.Fatalf("verdict %s, issues %v", rep.Verdict, issuesView(rep))
	}
	cmd := "bannin client add -update -name cluster-a -uri " + peerstest.ClientURI + " -cluster cluster-a -max-slots " + strconv.Itoa(need)
	text := rep.Issues[0].Text
	if !strings.Contains(text, "refuses a slot for egress-1") || !strings.Contains(text, "(1 of 1 in use)") || !strings.HasSuffix(text, cmd) ||
		!slices.Equal(rep.Issues[0].Instances, []string{"egress-1"}) || need < 2 {
		t.Fatalf("text %q, want the command %q", text, cmd)
	}
	if hasIssue(rep, IssueAccountError) != nil || hasIssue(rep, IssueAccountPending) != nil {
		t.Fatalf("the refusal is told once: %v", issuesView(rep))
	}
	ta := findTunnel(rep, "egress-1/vpn-1").Account
	if ta == nil || ta.Refused != IssueAgentSlotLimit || !strings.Contains(ta.StatusText, "the agent refuses the slot: the slot limit") {
		t.Fatalf("tunnel account: %+v", ta)
	}
	ag := findUpstream(rep, "vpn-1").Agent
	if len(ag.SlotRefusals) != 1 || ag.SlotRefusals[0].Kind != IssueAgentSlotLimit || ag.SlotRefusals[0].Code != client.CodeSlotLimit ||
		ag.SlotRefusals[0].Text != text || ag.Limits == nil || ag.Limits.MaxSlots != 1 || ag.Limits.Slots != 1 {
		t.Fatalf("agent: %+v %+v", ag.SlotRefusals, ag.Limits)
	}
	if ru := e.tc.ReportIn(i18n.RU); ru.Issues[0].Kind != IssueAgentSlotLimit || !strings.HasSuffix(ru.Issues[0].Text, cmd) {
		t.Fatalf("ru: %+v", ru.Issues[0])
	}

	// The limit is raised at the agent: the next reconciliation (no clock
	// advance: the backoff would still run) registers the slot.
	e.agent.SetClientLimit(need)
	e.tc.round(t)
	e.waitActive(t, e.copies[1])
	if p := e.agent.Places(); len(p) != 2 {
		t.Fatalf("slots: %v", p)
	}
	rep = e.tc.round(t)
	if hasIssue(rep, IssueAgentSlotLimit) != nil || len(findUpstream(rep, "vpn-1").Agent.SlotRefusals) != 0 {
		t.Fatalf("after -update: %v", issuesView(rep))
	}
}

// TestAgentClusterNotAllowed — the other live sequence: the controller's
// key is registered at the agent for another cluster name (a typo in
// -cluster, or the default name changed). The list works (it shows no slot
// of this cluster), every slot is refused with forbidden_cluster: its own
// cause, which clusters the key has and the -update command that adds this
// one; fixed at the agent, the slot comes at the next reconciliation.
func TestAgentClusterNotAllowed(t *testing.T) {
	e := newEnv(t, 1)
	e.agent.SetClusters("cluster-old")
	e.agent.SetClient("east", "198.51.100.7/32")
	rep := e.tc.round(t)
	is := hasIssue(rep, IssueAgentClusterNotAllowed)
	cmd := "bannin client add -update -name east -uri " + peerstest.ClientURI + " -cluster cluster-old -cluster cluster-a -max-slots " +
		strconv.Itoa(rep.Accounts.RegisterSlots) + " -source 198.51.100.7/32"
	if is == nil || rep.Issues[0].Kind != IssueAgentClusterNotAllowed || is.Severity != SeverityDegraded ||
		!strings.Contains(is.Text, "registered there for the client east with the clusters cluster-old, not for the cluster cluster-a") ||
		!strings.HasSuffix(is.Text, cmd) {
		t.Fatalf("issues %v; want the command %q", issuesView(rep), cmd)
	}
	if ag := findUpstream(rep, "vpn-1").Agent; !ag.Reachable || ag.Refused != "" || len(ag.SlotRefusals) != 1 {
		t.Fatalf("agent: %+v", ag)
	}
	e.agent.SetClusters("cluster-old", "cluster-a")
	e.tc.round(t)
	e.waitActive(t, e.copies[0])
	if rep := e.tc.round(t); hasIssue(rep, IssueAgentClusterNotAllowed) != nil {
		t.Fatalf("after -update: %v", issuesView(rep))
	}
}

// TestAgentRefusalOutage — when no tunnel is healthy and the instance waits
// for its slot, a refusal is the cause of the outage: critical, at the head
// of the report (before no_healthy_tunnels). Read-only and the agent's own
// limit for all clients, each with what to do on the server.
func TestAgentRefusalOutage(t *testing.T) {
	for _, c := range []struct {
		name string
		set  func(*peerstest.Agent)
		kind string
		text string
	}{
		{"read-only", func(a *peerstest.Agent) { a.SetReadOnly(true) }, IssueAgentReadOnly,
			"sed -i 's/^read_only: true/read_only: false/' /etc/bannin/config.yaml && systemctl reload bannin"},
		{"server full", func(a *peerstest.Agent) { a.SetServerLimit(0) }, IssueAgentServerFull, "raise peers.max_slots in /etc/bannin/config.yaml"},
		{"older agent, client limit", func(a *peerstest.Agent) {
			a.SetNoLimits(true)
			a.SetClientLimit(1)
			a.AddPlace("cluster-a/egress-9", "x")
		}, IssueAgentSlotLimit,
			"-source <address> (<address> is the address this cluster connects from"},
	} {
		t.Run(c.name, func(t *testing.T) {
			tc, agent := refusalEnv(t, nil, false)
			c.set(agent)
			rep := tc.round(t)
			if len(rep.Issues) == 0 || rep.Issues[0].Kind != c.kind || rep.Issues[0].Severity != SeverityCritical || rep.Verdict != VerdictCritical ||
				!strings.Contains(rep.Issues[0].Text, c.text) || hasIssue(rep, IssueNoHealthyTunnels) == nil {
				t.Fatalf("issues: %v", issuesView(rep))
			}
		})
	}
}

// TestPlannedScaleUpRefusedByAgent — a new instance of a scale-up whose
// slot the agent refuses is not "starting": the planned change says the
// agent refuses its slot and why, without the start grace, and the refusal
// counts in the verdict at once.
func TestPlannedScaleUpRefusedByAgent(t *testing.T) {
	const fixed = "  mode: fixed\n  count: %d\n  manage: true\n"
	e := newPlannedEnv(t, 1, fmt.Sprintf(fixed, 1), "node-a", "node-b", "node-c")
	agent := peerstest.New(t)
	agent.SetServerLimit(0)
	e.acc = fmt.Sprintf("accounts:\n  cluster: cluster-a\n  instance_prefix: egress\n  tls: {cert_file: %q, key_file: %q, ca_file: %q}\n  servers:\n    - {upstream: vpn-1, agent: %q}\n",
		agent.CertFile, agent.KeyFile, agent.CAFile, agent.URL())
	e.apply()
	_, pub := peerstest.GenKey(t)
	waiting := e.tc.clk.Now().Add(-10 * time.Second).UTC().Format(time.RFC3339Nano)
	e.inst["egress-1"].setPatch(func(m map[string]any) {
		for _, u := range m["upstreams"].([]any) {
			if u := u.(map[string]any); u["name"] == "vpn-1" {
				u["key_source"] = "managed"
				u["managed"] = map[string]any{"public_key": pub, "state": "waiting", "waiting_since": waiting}
			}
		}
	})
	e.inst["egress-1"].setUpstreams(map[string]bool{"vpn-1": false, "vpn-2": true})
	e.kube.slowStart = true
	e.step()
	e.scaling(fmt.Sprintf(fixed, 2))
	e.step()
	e.kube.reconcile()
	e.visible("egress-0", "egress-1")
	e.step()
	e.tc.acc.step(t.Context())
	r := e.step()
	ch := changeOf(r, PlanKindScaleUp)
	if ch == nil || !strings.Contains(ch.Text, "egress-1 the agent at vpn-1 refuses the slot: the agent's slot limit for all clients") ||
		strings.Contains(ch.Text, "of 3m") {
		t.Fatalf("change: %+v", ch)
	}
	if r.Verdict != VerdictDegraded || hasIssue(r, IssueAgentServerFull) == nil {
		t.Fatalf("verdict: %s", dump(r))
	}
	if ru := changeOf(e.tc.ReportIn(i18n.RU), PlanKindScaleUp); ru == nil ||
		!strings.Contains(ru.Text, i18n.T(i18n.RU, "planned.phase.refused", "upstream", "vpn-1", "why", i18n.M("accounts.refusal.short.server_full"))) {
		t.Fatalf("change in Russian: %+v", ru)
	}
}

// TestRegisterSlotsFixedModeNodes — why -max-slots was the count: fixed
// mode did not count the nodes at all. Now with the nodes known: count 2
// and five eligible nodes give max(4, 7) → 8; nodes leaving do not lower it
// (it only goes up while the controller runs). A client limit at the agent
// lower than that is said before it is hit: a note with the numbers and
// the -update command, in upstreams[].agent.limit_warnings; nothing is
// refused yet. The same for the room left under the agent's own limit.
func TestRegisterSlotsFixedModeNodes(t *testing.T) {
	const fixed = "  mode: fixed\n  count: %d\n  manage: true\n"
	e := newPlannedEnv(t, 2, fmt.Sprintf(fixed, 2), "node-a", "node-b", "node-c", "node-d", "node-e")
	agent := peerstest.New(t)
	agent.SetClientLimit(4)
	agent.SetClient("east")
	e.acc = fmt.Sprintf("accounts:\n  cluster: cluster-a\n  instance_prefix: egress\n  tls: {cert_file: %q, key_file: %q, ca_file: %q}\n  servers:\n    - {upstream: vpn-1, agent: %q}\n",
		agent.CertFile, agent.KeyFile, agent.CAFile, agent.URL())
	e.apply()
	e.step()
	e.tc.acc.step(t.Context())
	r := e.step()
	if r.Accounts.RegisterSlots != 8 || !strings.Contains(r.Accounts.RegisterCommand, " -max-slots 8 ") {
		t.Fatalf("register_slots %d, command %q", r.Accounts.RegisterSlots, r.Accounts.RegisterCommand)
	}
	is := hasIssue(r, IssueAgentSlotLimitLow)
	cmd := "bannin client add -update -name east -uri " + peerstest.ClientURI + " -cluster cluster-a -max-slots 8"
	if is == nil || is.Severity != SeverityNote || !strings.Contains(is.Text, "is 4, 0 in use, while this egress may need up to 8") ||
		!strings.HasSuffix(is.Text, cmd) || r.Verdict != VerdictOK {
		t.Fatalf("issues %v; want the command %q", issuesView(r), cmd)
	}
	if ag := findUpstream(r, "vpn-1").Agent; len(ag.LimitWarnings) != 1 || ag.LimitWarnings[0].Kind != IssueAgentSlotLimitLow {
		t.Fatalf("agent: %+v", ag.LimitWarnings)
	}
	// Three nodes go: max(4, 4) = 4, the suggestion stays 8.
	for _, n := range []string{"node-c", "node-d", "node-e"} {
		e.kube.deleteNode(n)
	}
	e.step()
	e.tc.clk.Add(time.Hour) // past node_grace
	e.step()
	if r = e.step(); r.Accounts.RegisterSlots != 8 {
		t.Fatalf("after the nodes left: %d", r.Accounts.RegisterSlots)
	}
	if p := e.tc.scale.view(e.tc.cfg.Load()).plan; !p.eligibleKnown || p.eligibleN != 2 {
		t.Fatalf("eligible nodes now: %d (known %v)", p.eligibleN, p.eligibleKnown)
	}
	// Raised at the agent: no warning.
	agent.SetClientLimit(8)
	e.tc.acc.step(t.Context())
	if r = e.step(); hasIssue(r, IssueAgentSlotLimitLow) != nil {
		t.Fatalf("after -update: %v", issuesView(r))
	}
	// The agent's limit for all clients leaves too little room: a note too.
	agent.SetServerLimit(5)
	agent.AddPlace("other/x-0", "a")
	agent.AddPlace("other/x-1", "b")
	e.tc.acc.step(t.Context())
	r = e.step()
	if is := hasIssue(r, IssueAgentServerSlotsLow); is == nil || is.Severity != SeverityNote ||
		!strings.Contains(is.Text, "allows 5 slots for all its clients together (peers.max_slots), 2 in use, 3 free, while this egress may need 8 more") {
		t.Fatalf("issues %v", issuesView(r))
	}
}

// TestRefusalShortNamesTheIdentity — the short text of a request-level
// "not registered" refusal follows how the agents recognise this
// controller: its key, or its certificate's URI SAN / Common Name.
func TestRefusalShortNamesTheIdentity(t *testing.T) {
	for _, l := range i18n.Supported {
		key := refusalShort(IssueNotRegisteredAtAgent, client.CodeUnauthenticated, ClientIdentity{Kind: IdentityKey, Pin: "sha256:x"}).In(l)
		for _, id := range []ClientIdentity{
			{Kind: IdentityURI, Value: "spiffe://example.com/ns/egress/sa/controller"},
			{Kind: IdentityCN, Value: "egress-controller.example.com"},
		} {
			s := refusalShort(IssueNotRegisteredAtAgent, client.CodeUnauthenticated, id).In(l)
			if s == key || !strings.Contains(s, id.Value) || strings.ContainsAny(s, "{}") {
				t.Errorf("%s %s: %q (key: %q)", l, id.Kind, s, key)
			}
		}
		if strings.ContainsAny(key, "{}") || key == "" {
			t.Errorf("%s key: %q", l, key)
		}
	}
	// refusedPhases takes the identity from the report.
	rep := &Report{Accounts: AccountsInfo{ClientIdentityKind: IdentityURI, ClientIdentity: "spiffe://example.com/c"},
		Tunnels: []TunnelReport{{Instance: "egress-1", Upstream: "vpn-1", Account: &TunnelAccount{Refused: IssueNotRegisteredAtAgent}}}}
	if s := refusedPhases(rep)["egress-1"].In(i18n.Default); !strings.Contains(s, "spiffe://example.com/c") {
		t.Errorf("refused phase: %q", s)
	}
}
