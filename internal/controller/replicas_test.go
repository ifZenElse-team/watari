package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"

	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/peerstest"
)

// Two controller replicas answer consistently: the follower takes from the
// leader what only the leader does (errors of mutating calls, renewal,
// scaling actions and plan, sending the alert), marked with the source and
// age; the replicas' configuration versions are compared.

// pair — leader a (10.0.0.1) and follower b (10.0.0.2); both serve their
// endpoints and see each other at the addresses from replicas.dns.
type pair struct {
	a, b *testCtl
	aOld atomic.Bool // a answers 404 on /v1/replica (an older version)
	// aEdit, when set, rewrites a's /v1/replica answer (decoded as generic
	// JSON): what a leader of an older version would send.
	aEdit   atomic.Pointer[func(map[string]any)]
	aSrv    *httptest.Server
	bSrv    *httptest.Server
	resolve *fakeResolver
}

func newPair(t *testing.T, cfgA, cfgB string, base Options) *pair {
	t.Helper()
	p := &pair{resolve: &fakeResolver{}}
	p.resolve.set([]string{"10.0.0.1", "10.0.0.2"}, nil)
	var aAddr, bAddr atomic.Value
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		switch addr {
		case "10.0.0.1:9090":
			addr = aAddr.Load().(string)
		case "10.0.0.2:9090":
			addr = bAddr.Load().(string)
		}
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	mk := func(cfg, ip, host string) *testCtl {
		o := base
		o.Resolver, o.Hostname = p.resolve, host
		o.SelfIPs = func() []netip.Addr { return []netip.Addr{netip.MustParseAddr(ip)} }
		o.Client = &http.Client{Transport: &http.Transport{DialContext: dial, DisableKeepAlives: true}}
		return newCtlOpts(t, cfg, o).realTime()
	}
	p.a = mk(cfgA, "10.0.0.1", "egress-controller-a")
	p.b = mk(cfgB, "10.0.0.2", "egress-controller-b")
	ah := p.a.Handler()
	p.aSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p.aOld.Load() && r.URL.Path == replicaPath {
			http.NotFound(w, r)
			return
		}
		if edit := p.aEdit.Load(); edit != nil && r.URL.Path == replicaPath {
			rec := httptest.NewRecorder()
			ah.ServeHTTP(rec, r)
			var m map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			(*edit)(m)
			writeJSON(w, http.StatusOK, m)
			return
		}
		ah.ServeHTTP(w, r)
	}))
	t.Cleanup(p.aSrv.Close)
	p.bSrv = p.b.serve(t)
	aAddr.Store(p.aSrv.Listener.Addr().String())
	bAddr.Store(p.bSrv.Listener.Addr().String())
	return p
}

// sync — both poll the controller replicas.
func (p *pair) sync(t *testing.T) (Report, Report) {
	t.Helper()
	p.a.replicas.sync(t.Context())
	p.b.replicas.sync(t.Context())
	return p.a.Report(), p.b.Report()
}

const replicasYAML = "replicas: {dns: egress-controller-headless, port: 9090}\n"

// TestReplicasAccountsFromLeader — registration errors and renewal at the
// follower come from the leader, marked; connections and issues[] are the
// same at both replicas.
func TestReplicasAccountsFromLeader(t *testing.T) {
	agent := peerstest.New(t)
	agent.SetServer(func(s *client.ServerInfo) { s.Endpoint = "127.0.0.1" })
	probe := probePort(t)
	pin := agent.ServerInfo().PublicKey
	c0 := startCopy(t, "egress-0", probe, copyOpts{pin: pin})
	c1 := startCopy(t, "egress-1", probe, copyOpts{pin: pin})
	// Both replicas poll the instances on their own: the tunnels on key files
	// must be up before, or one replica may see them still starting.
	c0.waitHealthy(t, "vpn-2")
	c1.waitHealthy(t, "vpn-2")
	cfg := ctlConfigText(agent, 2, c0.admin(), c1.admin()) + replicasYAML
	p := newPair(t, cfg, cfg, Options{})
	agent.SetPutError(client.CodeSlotLimit)
	for _, c := range []*testCtl{p.a, p.b} {
		c.cycle(t.Context())
	}
	p.a.acc.step(t.Context())
	p.b.acc.step(t.Context())
	ra, rb := p.sync(t)
	if ra.Controller.Role != RoleLeader || rb.Controller.Role != RoleFollower || !ra.Controller.Leader || rb.Controller.Leader ||
		ra.Controller.Replica != "egress-controller-a" || rb.Controller.Replica != "egress-controller-b" ||
		!strings.Contains(rb.Controller.LeaderNote, "10.0.0.1") {
		t.Fatalf("roles: %+v / %+v", ra.Controller, rb.Controller)
	}
	tra, trb := findTunnel(ra, "egress-0/vpn-1"), findTunnel(rb, "egress-0/vpn-1")
	if tra == nil || trb == nil || tra.Account == nil || trb.Account == nil {
		t.Fatalf("egress-0/vpn-1 or its account missing: leader %+v, follower %+v", tra, trb)
	}
	ta, tb := tra.Account, trb.Account
	if ta.LastError == "" || ta.LastErrorSource != SourceSelf {
		t.Fatalf("the leader has no registration error: %+v", ta)
	}
	if tb.LastError != ta.LastError || tb.LastErrorSource != SourceLeader || tb.StatusText != ta.StatusText {
		t.Fatalf("follower: %q (%s) / leader %q", tb.LastError, tb.LastErrorSource, ta.LastError)
	}
	ls := rb.Controller.LeaderState
	if ls.Source != SourceLeader || ls.Replica != "egress-controller-a" || ls.FetchedAt == nil || ls.AgeSeconds == nil ||
		!slices.Contains(ls.Fields, "tunnels[].account.last_error") || ra.Controller.LeaderState.Source != SourceSelf {
		t.Fatalf("leader_state: %+v / %+v", ls, ra.Controller.LeaderState)
	}
	if fmt.Sprint(issuesView(ra)) != fmt.Sprint(issuesView(rb)) || hasIssue(rb, IssueAgentSlotLimit) == nil {
		t.Fatalf("issues[] differ:\n%v\n%v", issuesView(ra), issuesView(rb))
	}
	// Registration succeeded, the leader renewed the lease — the follower shows the same.
	agent.SetPutError("")
	p.a.clk.Add(10 * time.Minute) // backoff after the errors
	p.a.cycle(t.Context())
	p.a.acc.step(t.Context())
	waitUntil(t, "tunnels on managed keys", func() bool { return c0.tunnelKey() != "" && c1.tunnelKey() != "" })
	waitUntil(t, "tunnels healthy", func() bool {
		for _, c := range []*copyApp{c0, c1} {
			for _, u := range c.status(t)["upstreams"].([]any) {
				if u.(map[string]any)["state"] != "healthy" {
					return false
				}
			}
		}
		return true
	})
	p.a.cycle(t.Context())
	p.b.cycle(t.Context())
	p.a.acc.step(t.Context())
	p.b.acc.step(t.Context())
	ra, rb = p.sync(t)
	ga, gb := findUpstream(ra, "vpn-1").Agent, findUpstream(rb, "vpn-1").Agent
	if ga.LastRenewAt == nil || gb.LastRenewAt == nil || !ga.LastRenewAt.Equal(*gb.LastRenewAt) || gb.RenewSource != SourceLeader ||
		ga.RenewSource != SourceSelf {
		t.Fatalf("renewal: leader %+v, follower %+v (%s)", ga.LastRenewAt, gb.LastRenewAt, gb.RenewSource)
	}
	if fmt.Sprint(accountView(ra)) != fmt.Sprint(accountView(rb)) || fmt.Sprint(issuesView(ra)) != fmt.Sprint(issuesView(rb)) {
		t.Fatalf("connections differ:\n%v\n%v\n%v\n%v", accountView(ra), accountView(rb), issuesView(ra), issuesView(rb))
	}
	// A leader of an older version (no /v1/replica): the follower shows "unknown", not empty.
	p.aOld.Store(true)
	p.b.replicas.sync(t.Context())
	p.b.clk.Add(time.Minute) // the leader's previous response is stale (poll.stale_after)
	rb = p.b.Report()
	if rb.Controller.LeaderState.Source != SourceUnknown || !strings.Contains(rb.Controller.LeaderState.Error, "older version") {
		t.Fatalf("leader_state: %+v", rb.Controller.LeaderState)
	}
	if tb := findTunnel(rb, "egress-0/vpn-1").Account; tb.LastErrorSource != SourceUnknown {
		t.Fatalf("the leader's errors are unknown: %+v", tb)
	}
	if g := findUpstream(rb, "vpn-1").Agent; g.RenewSource != SourceUnknown {
		t.Fatalf("the leader's renewal is unknown: %+v", g)
	}
	if text := RenderText(rb); !strings.Contains(text, "the leader's information is unknown: ") || !strings.Contains(text, "older version") {
		t.Fatalf("text view: the leader error must be shown:\n%s", RenderText(rb))
	}
}

// TestReplicasConfigSplit — the replicas have different configurations (the
// ConfigMap reached one of them): both show their own hash, a warning and a
// note; once they converge it is cleared.
func TestReplicasConfigSplit(t *testing.T) {
	f := newFake(t, "egress-0", "v1", map[string]bool{"vpn-1": true, "vpn-2": true})
	cfg := staticConfig(1, f.addr()) + replicasYAML
	p := newPair(t, cfg, cfg, Options{})
	p.a.cycle(t.Context())
	p.b.cycle(t.Context())
	ra, rb := p.sync(t)
	if !ra.Controller.ConfigConsistent || !rb.Controller.ConfigConsistent || ra.Controller.ConfigHash != rb.Controller.ConfigHash ||
		!strings.HasPrefix(ra.Controller.ConfigHash, "sha256:") || len(ra.Controller.Replicas) != 2 {
		t.Fatalf("one configuration: %+v / %+v", ra.Controller, rb.Controller)
	}
	writeConfig(t, p.b.path, cfg+"# new version\n")
	p.b.reloadOnce()
	ra, rb = p.sync(t)
	for _, r := range []Report{ra, rb} {
		if r.Controller.ConfigConsistent || !strings.Contains(r.Controller.ConfigNote, "different configurations") ||
			hasIssue(r, IssueControllerConfigSplit) == nil {
			t.Fatalf("%s: different configuration not noticed: %+v", r.Controller.Replica, r.Controller)
		}
		if r.Verdict != VerdictOK {
			t.Fatalf("the note must not spoil the verdict: %s", r.Verdict)
		}
	}
	if ra.Controller.ConfigHash == rb.Controller.ConfigHash {
		t.Fatal("the configuration hash did not change")
	}
	var other *ReplicaInfo
	for i := range rb.Controller.Replicas {
		if !rb.Controller.Replicas[i].Self {
			other = &rb.Controller.Replicas[i]
		}
	}
	if other == nil || !other.Leader || other.Replica != "egress-controller-a" || other.ConfigHash != ra.Controller.ConfigHash || !other.OK {
		t.Fatalf("controller replicas at the follower: %+v", rb.Controller.Replicas)
	}
	writeConfig(t, p.a.path, cfg+"# new version\n")
	p.a.reloadOnce()
	ra, rb = p.sync(t)
	if !ra.Controller.ConfigConsistent || !rb.Controller.ConfigConsistent || hasIssue(rb, IssueControllerConfigSplit) != nil {
		t.Fatalf("configuration converged: %+v / %+v", ra.Controller, rb.Controller)
	}
}

// TestReplicasScalingFromLeader — the follower shows the leader's scaling
// actions and plan (marked); without an answer from the leader — "unknown".
func TestReplicasScalingFromLeader(t *testing.T) {
	extra := "  mode: fixed\n  count: 2\n  manage: true\n" + replicasYAML
	e := newScaleEnv(t, 3, extra, []string{"n1", "n2", "n3"})
	var addrs []string
	for _, f := range e.inst {
		addrs = append(addrs, f.addr())
	}
	cfg := scaleCtlConfig(e.kube, extra, addrs...)
	p := newPair(t, cfg, cfg, Options{})
	e.kube.reconcile()
	stepBoth := func() (Report, Report) {
		t.Helper()
		for _, c := range []*testCtl{p.a, p.b} {
			(&scaleEnv{kube: e.kube, inst: e.inst, tc: c}).waitSynced(t)
			// Under -race and load, polling the fake instances (timeout 500ms) may
			// not fit — then the verdict is critical and scaling down is blocked.
			waitUntil(t, "instances polled", func() bool { c.cycle(t.Context()); return c.Report().Verdict != VerdictCritical })
			c.replicas.sync(t.Context())
			c.scale.step(t.Context())
		}
		return p.sync(t)
	}
	ra, rb := stepBoth()
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{2}) {
		t.Fatalf("PUT scale: %v; leader plan %+v", got, ra.Scaling.Plan)
	}
	if ra.Scaling.LastAction == nil || ra.Scaling.ActionsSource != SourceSelf {
		t.Fatalf("leader: %+v", ra.Scaling)
	}
	if rb.Scaling.LastAction == nil || rb.Scaling.LastAction.By != "egress-controller-a" || rb.Scaling.ActionsSource != SourceLeader ||
		rb.Scaling.PlanSource != SourceLeader || len(rb.Scaling.Actions) != len(ra.Scaling.Actions) {
		t.Fatalf("follower: last_action %+v, source %s/%s", rb.Scaling.LastAction, rb.Scaling.ActionsSource, rb.Scaling.PlanSource)
	}
	if rb.Scaling.Plan.BlockedBy == BlockFollower {
		t.Fatalf("the follower shows the leader's plan, not \"follower\": %+v", rb.Scaling.Plan)
	}
	p.aOld.Store(true)
	p.b.replicas.sync(t.Context())
	p.b.clk.Add(time.Minute) // the leader's previous response is stale (poll.stale_after)
	rb = p.b.Report()
	if rb.Scaling.ActionsSource != SourceUnknown || rb.Scaling.LastAction != nil || rb.Scaling.PlanSource != SourceSelf {
		t.Fatalf("without the leader: %+v / %s", rb.Scaling.LastAction, rb.Scaling.ActionsSource)
	}
}

// TestReplicaEndpoint — the replica's own state: no substitutions, no secrets.
func TestReplicaEndpoint(t *testing.T) {
	f := newFake(t, "egress-0", "v1", map[string]bool{"vpn-1": true})
	tc := newCtlOpts(t, staticConfig(1, f.addr()), Options{Hostname: "egress-controller-x"})
	srv := tc.serve(t)
	tc.cycle(t.Context())
	tc.replicas.sync(t.Context())
	code, body := get(t, srv.URL+replicaPath)
	var st ReplicaState
	if err := json.Unmarshal([]byte(body), &st); code != 200 || err != nil {
		t.Fatalf("%d %v: %s", code, err, body)
	}
	if st.Replica != "egress-controller-x" || st.Role != RoleSingle || !st.Leader || !strings.HasPrefix(st.ConfigHash, "sha256:") ||
		st.Accounts.Slots == nil || st.Scaling.Actions == nil {
		t.Fatalf("state: %+v", st)
	}
	r := tc.Report()
	if r.Controller.Role != RoleSingle || !r.Controller.Leader || r.Controller.LeaderState.Source != SourceSelf || len(r.Controller.Replicas) != 1 {
		t.Fatalf("single replica: %+v", r.Controller)
	}
}

// TestReplicaTextsCarryCodes — the leader's relayed texts travel with their
// catalog code: the leader renders /v1/replica in its own language, the
// follower re-renders them in the language of its own response; a leader of
// an older version sends no codes — its texts are shown as received.
func TestReplicaTextsCarryCodes(t *testing.T) {
	f := newFake(t, "egress-0", "v1", map[string]bool{"vpn-1": true})
	leader := newCtlOpts(t, staticConfig(1, f.addr())+"language: ru\n", Options{})
	slotErr := peersErr(&client.Error{Status: 409, Code: client.CodeSlotLimit, Message: "agent's own text"})
	renewErr := peersErr(&client.Error{Status: 400, Code: "future_code", Message: "agent's own text for an unknown code"})
	leader.acc.mu.Lock()
	leader.acc.slots["vpn-1/egress-0"] = &slotState{lastErr: slotErr, lastOp: accOpRegister, lastErrAt: leader.clk.Now()}
	leader.acc.servers["vpn-1"] = &serverState{upstream: "vpn-1", renewErr: renewErr, lastRenew: leader.clk.Now()}
	leader.acc.mu.Unlock()
	leader.alert.mu.Lock()
	leader.alert.lastErr = i18n.Errorf("alert.no_paths")
	leader.alert.mu.Unlock()

	// The leader's /v1/replica: texts in the leader language (ru) plus codes.
	raw, err := json.Marshal(leader.ownReplicaState())
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"error_code":"peers.error"`, `"error_params":{`, `"renew_error_code":"peers.error"`,
		`"last_error_code":"alert.no_paths"`} {
		if !strings.Contains(string(raw), field) {
			t.Errorf("/v1/replica has no %s: %s", field, raw)
		}
	}
	var st ReplicaState
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	if st.Accounts.Slots[0].Error != i18n.Text(i18n.RU, slotErr) || !hasCyrillic(st.Accounts.Slots[0].Error) {
		t.Fatalf("leader text in its own language: %q", st.Accounts.Slots[0].Error)
	}

	// The follower renders in the language of its response.
	follower := newCtlOpts(t, staticConfig(1, f.addr()), Options{})
	view := func(st *ReplicaState) accountsView {
		v := accountsView{slots: map[string]slotState{}, servers: map[string]serverState{"vpn-1": {upstream: "vpn-1"}}}
		return mergeLeaderAccounts(v, leaderInput{source: SourceLeader, state: st})
	}
	v := view(&st)
	ss, sv := v.slots["vpn-1/egress-0"], v.servers["vpn-1"]
	if got := i18n.Text(i18n.EN, ss.lastErr); got != slotErr.Error() || !strings.Contains(got, "slot limit reached") {
		t.Fatalf("slot error in English: %q", got)
	}
	if got := i18n.Text(i18n.RU, ss.lastErr); got != i18n.Text(i18n.RU, slotErr) {
		t.Fatalf("slot error in Russian: %q", got)
	}
	// An unknown agent code keeps the agent's message in every language.
	if got := i18n.Text(i18n.EN, sv.renewErr); got != "bannin: HTTP 400 future_code: agent's own text for an unknown code" {
		t.Fatalf("renew error with an unknown code: %q", got)
	}
	li := leaderInput{source: SourceLeader, state: &st}
	if ai := follower.alertInfoIn(li, i18n.EN); ai.LastError != i18n.T(i18n.EN, "alert.no_paths") || ai.LastSentSource != SourceLeader {
		t.Fatalf("alert at the follower: %+v", ai)
	}

	// A leader of an older version: no codes — the texts as received.
	old := st
	old.Accounts.Slots = []ReplicaSlot{st.Accounts.Slots[0]}
	old.Accounts.Slots[0].ErrorCode, old.Accounts.Slots[0].ErrorParams = "", nil
	old.Accounts.Servers = []ReplicaServer{st.Accounts.Servers[0]}
	old.Accounts.Servers[0].RenewErrorCode, old.Accounts.Servers[0].RenewErrorParams = "", nil
	old.Alert.LastErrorCode, old.Alert.LastErrorParams = "", nil
	v = view(&old)
	if got := i18n.Text(i18n.EN, v.slots["vpn-1/egress-0"].lastErr); got != st.Accounts.Slots[0].Error {
		t.Fatalf("older leader: slot error %q, want the text as received %q", got, st.Accounts.Slots[0].Error)
	}
	if got := i18n.Text(i18n.EN, v.servers["vpn-1"].renewErr); got != st.Accounts.Servers[0].RenewError {
		t.Fatalf("older leader: renew error %q", got)
	}
	if ai := follower.alertInfoIn(leaderInput{source: SourceLeader, state: &old}, i18n.EN); ai.LastError != st.Alert.LastError {
		t.Fatalf("older leader: alert error %q", ai.LastError)
	}
	// The report renders the follower's leader texts in the request language.
	rep := Report{Tunnels: []TunnelReport{}}
	follower.applyReplicasIn(&rep, replicasView{}, leaderInput{source: SourceUnknown, lsErr: i18n.M("replicas.leader_not_polled", "address", "10.0.0.1:9090")},
		follower.cfg.Load(), follower.clk.Now(), i18n.RU)
	if rep.Controller.LeaderState.Error != i18n.T(i18n.RU, "replicas.leader_not_polled", "address", "10.0.0.1:9090") ||
		rep.Controller.LeaderNote != i18n.T(i18n.RU, "replicas.role_unknown") {
		t.Fatalf("leader_state in Russian: %+v", rep.Controller)
	}
}
