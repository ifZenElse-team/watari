package agent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/agent"
	"github.com/ifZenElse-team/watari/bannin/internal/amnezia"
	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/host"
	"github.com/ifZenElse-team/watari/bannin/internal/host/fake"
	"github.com/ifZenElse-team/watari/bannin/internal/state"
)

const baseConfig = `
server: {name: vpn-test, endpoint: vpn.example.net}
amnezia: {docker: docker, container: amnezia-awg2, interface: awg0}
tls: {mode: ca, cert_file: /x, key_file: /x, client_ca_file: /x}
clients: [{uri: "spiffe://example/demo/watari-controller", clusters: [demo]}]
allowed_sources: [127.0.0.0/8]
`

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.t = c.t.Add(d) }

type env struct {
	t      *testing.T
	fk     *fake.Container
	ag     *agent.Agent
	store  *state.Store
	cfg    *config.Config
	logs   *syncBuf
	clock  *clock
	humans map[string]bool
	hmu    sync.Mutex
	secret []string // secrets that must never appear in the log
}

func newEnv(t *testing.T, extraConfig string, humans ...string) *env {
	t.Helper()
	cfg, err := config.Parse([]byte(baseConfig + extraConfig))
	if err != nil {
		t.Fatal(err)
	}
	cfg.State.Dir = t.TempDir()
	e := &env{t: t, fk: fake.New(humans...), cfg: cfg, logs: &syncBuf{}, clock: &clock{t: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}, humans: map[string]bool{}}
	tb, _ := amnezia.ParseTable([]byte(e.fk.File(fake.TablePath)))
	for _, en := range tb.Entries {
		id, _, _ := amnezia.EntryInfo(en)
		e.humans[id] = true
	}
	e.secret = append(e.secret, e.fk.Priv, strings.TrimSpace(e.fk.File(fake.Dir+"/wireguard_psk.key")))
	e.store = &state.Store{Dir: cfg.State.Dir}
	if err := e.store.EnsureDir(); err != nil {
		t.Fatal(err)
	}
	e.ag = e.newAgent(false)
	t.Cleanup(func() {
		if u := e.fk.UnknownCalls(); len(u) > 0 {
			t.Errorf("commands outside the container interface: %q", u)
		}
		logs := e.logs.String()
		for _, s := range e.secret {
			if s != "" && strings.Contains(logs, s) {
				t.Errorf("a secret got into the log")
			}
		}
	})
	return e
}

func (e *env) newAgent(readOnly bool) *agent.Agent {
	d := &host.Docker{Exec: e.fk, DockerCmd: "docker", Container: fake.Name, Interface: fake.Iface, AWGCmd: "awg"}
	return agent.New(agent.Options{
		Config:   e.cfg,
		Resolver: host.Static{T: &host.Target{Host: d, ConfPath: fake.ConfPath, TablePath: fake.TablePath}},
		Store:    e.store,
		Log:      slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Version:  "test",
		ReadOnly: readOnly,
		Now:      e.clock.Now,
	})
}

func (e *env) humanAdd(name string) string {
	pub := e.fk.HumanAdd(name)
	e.hmu.Lock()
	e.humans[pub] = true
	e.hmu.Unlock()
	return pub
}

func (e *env) isHuman(pub string) bool { e.hmu.Lock(); defer e.hmu.Unlock(); return e.humans[pub] }
func (e *env) own(pub string) bool     { return !e.isHuman(pub) }
func (e *env) foreign() fake.Foreign   { return e.fk.Foreign(e.own) }

func (e *env) assertForeign(before fake.Foreign) {
	e.t.Helper()
	if after := e.foreign(); !reflect.DeepEqual(before, after) {
		e.t.Fatalf("foreign content changed:\nbefore: %+v\nafter:  %+v", before, after)
	}
}

var actor = agent.Actor{Identity: "spiffe://example/demo/watari-controller", Remote: "127.0.0.1"}

func slot(s string) client.Slot {
	v, err := client.ParseSlot(s)
	if err != nil {
		panic(err)
	}
	return v
}

func (e *env) put(s, pub, psk, label string) (*agent.PutResult, error) {
	if psk != "" {
		e.secret = append(e.secret, psk)
	}
	return e.ag.Put(context.Background(), actor, slot(s), client.PutRequest{PublicKey: pub, PresharedKey: psk, Label: label})
}

func (e *env) mustPut(s, pub, psk string) *agent.PutResult {
	e.t.Helper()
	r, err := e.put(s, pub, psk, "")
	if err != nil {
		e.t.Fatalf("PUT %s: %v", s, err)
	}
	return r
}

func (e *env) reconcile() *agent.Report {
	e.t.Helper()
	r, err := e.ag.Reconcile(context.Background(), false)
	if err != nil {
		e.t.Fatalf("reconcile: %v", err)
	}
	return r
}

// consistent checks that the server exactly matches the agent state: every
// slot has one section, a peer in the interface and an entry in the table; no
// retired keys anywhere; addresses are not repeated in config and interface.
func (e *env) consistent() {
	e.t.Helper()
	st, err := e.store.Load()
	if err != nil {
		e.t.Fatal(err)
	}
	if len(st.Retired) != 0 {
		e.t.Fatalf("retired keys not removed: %+v", st.Retired)
	}
	conf := amnezia.ParseConf([]byte(e.fk.File(fake.ConfPath)))
	tb, err := amnezia.ParseTable([]byte(e.fk.File(fake.TablePath)))
	if err != nil {
		e.t.Fatal(err)
	}
	cfgCount := map[string]int{}
	addrs := map[netip.Prefix]string{}
	for _, i := range conf.Peers() {
		sec := &conf.Sections[i]
		cfgCount[sec.PublicKey()]++
		pfx, _ := sec.AllowedIPs()
		for _, p := range pfx {
			if o, dup := addrs[p]; dup {
				e.t.Fatalf("address %s used by two config entries (%s and %s)", p, o, sec.PublicKey())
			}
			addrs[p] = sec.PublicKey()
		}
		if !e.isHuman(sec.PublicKey()) && st.SlotByKey(sec.PublicKey()) == "" {
			e.t.Fatalf("own config section without a slot: %s", sec.PublicKey())
		}
	}
	for name, sl := range st.Slots {
		if cfgCount[sl.PublicKey] != 1 {
			e.t.Fatalf("slot %s: config sections %d", name, cfgCount[sl.PublicKey])
		}
		for _, i := range conf.Peers() {
			if conf.Sections[i].PublicKey() == sl.PublicKey && !amnezia.SamePeer(&conf.Sections[i], sl.PublicKey, sl.PresharedKey, sl.Address) {
				e.t.Fatalf("slot %s: section does not match", name)
			}
		}
		lp := e.fk.LivePeer(sl.PublicKey)
		if lp == nil || !slices.Equal(lp.AllowedIPs, []string{sl.Address.String() + "/32"}) || lp.PSK != sl.PresharedKey {
			e.t.Fatalf("slot %s: in interface %+v", name, lp)
		}
		n := 0
		for _, en := range tb.Entries {
			id, nm, _ := amnezia.EntryInfo(en)
			if id == sl.PublicKey {
				n++
				c, i, _ := strings.Cut(name, "/")
				if want := e.cfg.Peers.ClientName(c, i, sl.Label); nm != want {
					e.t.Fatalf("slot %s: table name %q, want %q", name, nm, want)
				}
			}
		}
		if n != 1 {
			e.t.Fatalf("slot %s: table entries %d", name, n)
		}
	}
	for _, en := range tb.Entries {
		id, _, _ := amnezia.EntryInfo(en)
		if !e.isHuman(id) && st.SlotByKey(id) == "" {
			e.t.Fatalf("own table entry without a slot")
		}
	}
	liveAddr := map[string]string{}
	for _, pub := range e.fk.LiveOrder {
		if !e.isHuman(pub) && st.SlotByKey(pub) == "" {
			e.t.Fatalf("own interface peer without a slot")
		}
		for _, ip := range e.fk.Live[pub].AllowedIPs {
			if o, dup := liveAddr[ip]; dup {
				e.t.Fatalf("address %s used by two interface peers (%s, %s)", ip, o, pub)
			}
			liveAddr[ip] = pub
		}
	}
}

func writes(fk *fake.Container) int { return fk.CallCount("sh", host.WriteScript) }

// ---------------------------------------------------------------------------

func TestRegister(t *testing.T) {
	e := newEnv(t, "", "alice", "bob")
	before := e.foreign()
	_, pub := fake.GenKey()
	psk := fake.GenPSK()
	r := e.mustPut("demo/egress-1", pub, psk)
	if r.Result != client.ResultCreated || !r.Applied {
		t.Fatalf("%+v", r)
	}
	if r.Peer.Address != "10.8.1.4/32" {
		t.Fatalf("address %s, want 10.8.1.4/32 (after people at .2 and .3)", r.Peer.Address)
	}
	if r.Peer.Name != "watari · demo · egress-1" || !r.Peer.PresharedKey {
		t.Fatalf("%+v", r.Peer)
	}
	if r.Server.PublicKey != e.fk.PubOf() || r.Server.ListenPort != 33355 || r.Server.Obfuscation["Jc"] != "4" ||
		r.Server.Endpoint != "vpn.example.net:33355" || r.Server.Subnet != "10.8.1.0/24" || r.Server.Fingerprint == "" {
		t.Fatalf("server info: %+v", r.Server)
	}
	e.assertForeign(before)
	e.consistent()
	// Targeted interface change, no syncconf and no restart.
	if n := e.fk.CallCount("syncconf"); n != 0 {
		t.Fatalf("syncconf called %d times", n)
	}
	// Section in the app format
	if !strings.Contains(e.fk.File(fake.ConfPath), "[Peer]\nPublicKey = "+pub+"\nPresharedKey = "+psk+"\nAllowedIPs = 10.8.1.4/32\n\n") {
		t.Fatalf("section not in the app format:\n%s", e.fk.File(fake.ConfPath))
	}
	// Without PSK
	_, pub2 := fake.GenKey()
	r2 := e.mustPut("demo/egress-2", pub2, "")
	if r2.Peer.PresharedKey || e.fk.LivePeer(pub2).PSK != "" || strings.Contains(e.fk.File(fake.ConfPath), pub2+"\nPresharedKey") {
		t.Fatal("no PSK sent — entry without PSK")
	}
	e.assertForeign(before)
	e.consistent()
}

func TestReplaceKeepsAddressNameAndPosition(t *testing.T) {
	e := newEnv(t, "", "alice")
	_, k1 := fake.GenKey()
	r1 := e.mustPut("demo/egress-1", k1, fake.GenPSK())
	e.humanAdd("carol") // a person after us — our section is no longer last
	before := e.foreign()
	confBefore := amnezia.ParseConf([]byte(e.fk.File(fake.ConfPath)))
	posBefore := -1
	for n, i := range confBefore.Peers() {
		if confBefore.Sections[i].PublicKey() == k1 {
			posBefore = n
		}
	}
	_, k2 := fake.GenKey()
	r2, err := e.put("demo/egress-1", k2, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if r2.Result != client.ResultReplaced || !r2.Applied || r2.Peer.Address != r1.Peer.Address || r2.Peer.Name != r1.Peer.Name {
		t.Fatalf("replacement: %+v", r2)
	}
	if !r2.Peer.CreatedAt.Equal(r1.Peer.CreatedAt) {
		t.Fatal("slot creation time changed on key replacement")
	}
	conf := amnezia.ParseConf([]byte(e.fk.File(fake.ConfPath)))
	for n, i := range conf.Peers() {
		if conf.Sections[i].PublicKey() == k2 && n != posBefore {
			t.Fatalf("section moved: was %d, now %d", posBefore, n)
		}
	}
	if strings.Contains(e.fk.File(fake.ConfPath), k1) || strings.Contains(e.fk.File(fake.TablePath), k1) || e.fk.LivePeer(k1) != nil {
		t.Fatal("the retired key remains on the server")
	}
	// The table entry stays in place (first after alice).
	tb, _ := amnezia.ParseTable([]byte(e.fk.File(fake.TablePath)))
	if id, _, _ := amnezia.EntryInfo(tb.Entries[1]); id != k2 {
		t.Fatal("the table entry moved")
	}
	e.assertForeign(before)
	e.consistent()
	st, _ := e.store.Load()
	if len(st.Slots) != 1 {
		t.Fatalf("slots %d — the number of entries must equal the number of slots", len(st.Slots))
	}
}

func TestIdempotentPutAndUpdate(t *testing.T) {
	e := newEnv(t, "", "alice")
	before := e.foreign()
	_, k := fake.GenKey()
	psk := fake.GenPSK()
	e.mustPut("demo/egress-0", k, psk)
	w := writes(e.fk)
	e.clock.Add(time.Hour)
	r := e.mustPut("demo/egress-0", k, psk)
	if r.Result != client.ResultUnchanged || !r.Applied {
		t.Fatalf("%+v", r)
	}
	if writes(e.fk) != w {
		t.Fatal("a repeat without changes must not write server files")
	}
	if !r.Peer.ConfirmedAt.Equal(e.clock.Now()) {
		t.Fatal("a repeated registration is also a renewal")
	}
	// PSK and label change — updated
	psk2 := fake.GenPSK()
	r, err := e.put("demo/egress-0", k, psk2, "trial replica ✓")
	if err != nil || r.Result != client.ResultUpdated {
		t.Fatalf("%+v %v", r, err)
	}
	if e.fk.LivePeer(k).PSK != psk2 {
		t.Fatal("PSK in the interface did not change")
	}
	e.assertForeign(before)
	e.consistent()
}

func TestDeleteIdempotent(t *testing.T) {
	e := newEnv(t, "", "alice", "bob")
	before := e.foreign()
	_, k := fake.GenKey()
	e.mustPut("demo/egress-0", k, fake.GenPSK())
	r, err := e.ag.Delete(context.Background(), actor, slot("demo/egress-0"))
	if err != nil || r.Result != client.ResultDeleted || !r.Applied {
		t.Fatalf("%+v %v", r, err)
	}
	if strings.Contains(e.fk.File(fake.ConfPath), k) || strings.Contains(e.fk.File(fake.TablePath), k) || e.fk.LivePeer(k) != nil {
		t.Fatal("the entry remains on the server")
	}
	r, err = e.ag.Delete(context.Background(), actor, slot("demo/egress-0"))
	if err != nil || r.Result != client.ResultAbsent {
		t.Fatalf("repeated delete: %+v %v", r, err)
	}
	e.assertForeign(before)
	e.consistent()
}

func TestForeignKeyRejected(t *testing.T) {
	e := newEnv(t, "", "alice")
	alice := e.fk.LiveOrder[0]
	before := e.foreign()
	w := writes(e.fk)
	_, err := e.put("demo/egress-0", alice, "", "")
	if agent.CodeOf(err) != client.CodePublicKeyInUse {
		t.Fatalf("expected public_key_in_use, got %v", err)
	}
	e.assertForeign(before)
	// a key only in the clients table (no section) is foreign too
	_, k := fake.GenKey()
	e.fk.Edit(fake.TablePath, func(s string) string {
		return strings.Replace(s, "[\n", "[\n    {\"clientId\": \""+k+"\", \"userData\": {\"clientName\": \"ghost\"}},\n", 1)
	})
	e.hmu.Lock()
	e.humans[k] = true
	e.hmu.Unlock()
	before = e.foreign()
	if _, err := e.put("demo/egress-0", k, "", ""); agent.CodeOf(err) != client.CodePublicKeyInUse {
		t.Fatalf("key from the table: %v", err)
	}
	if writes(e.fk) != w {
		t.Fatal("a rejection must not write anything")
	}
	e.assertForeign(before)
	// own key on another slot
	_, k2 := fake.GenKey()
	e.mustPut("demo/egress-0", k2, "")
	if _, err := e.put("demo/egress-1", k2, "", ""); agent.CodeOf(err) != client.CodePublicKeyInUse {
		t.Fatalf("own key on another slot: %v", err)
	}
	e.assertForeign(before)
}

func TestSlotLimitAndAddressExhaustion(t *testing.T) {
	e := newEnv(t, "peers: {max_slots: 2}\n", "alice")
	before := e.foreign()
	for i := 0; i < 2; i++ {
		_, k := fake.GenKey()
		e.mustPut(fmt.Sprintf("demo/egress-%d", i), k, "")
	}
	_, k := fake.GenKey()
	if _, err := e.put("demo/egress-9", k, "", ""); agent.CodeOf(err) != client.CodeSlotLimit {
		t.Fatalf("expected slot_limit: %v", err)
	}
	e.assertForeign(before)

	// small /29 subnet: .0 server, .1 never assigned, .2–.6 clients, .7 broadcast
	e2 := newEnv(t, "")
	e2.fk.Edit(fake.ConfPath, func(s string) string { return strings.Replace(s, "10.8.1.0/24", "10.8.1.0/29", 1) })
	for i := 0; i < 4; i++ {
		e2.humanAdd(fmt.Sprintf("h%d", i)) // .2 .3 .4 .5
	}
	before2 := e2.foreign()
	_, k1 := fake.GenKey()
	if r := e2.mustPut("demo/egress-0", k1, ""); r.Peer.Address != "10.8.1.6/32" {
		t.Fatalf("last address: %s", r.Peer.Address)
	}
	_, k2 := fake.GenKey()
	if _, err := e2.put("demo/egress-1", k2, "", ""); agent.CodeOf(err) != client.CodeAddressExhausted {
		t.Fatalf("expected address_pool_exhausted: %v", err)
	}
	e2.assertForeign(before2)
	e2.consistent()
}

// after_last with the highest address of the subnet taken: the pool is not
// "exhausted" while it has holes — the lowest free address is given, and the
// section with the highest address stays last in the file.
func TestAllocationWrapsAround(t *testing.T) {
	e := newEnv(t, "")
	e.fk.Edit(fake.ConfPath, func(s string) string { return strings.Replace(s, "10.8.1.0/24", "10.8.1.0/29", 1) })
	var humans []string
	for i := 0; i < 5; i++ {
		humans = append(humans, e.humanAdd(fmt.Sprintf("h%d", i))) // .2 … .6
	}
	e.fk.HumanRemove(humans[1]) // hole at .3
	e.fk.HumanRemove(humans[2]) // hole at .4
	before := e.foreign()
	_, k1 := fake.GenKey()
	if r := e.mustPut("demo/egress-0", k1, ""); r.Peer.Address != "10.8.1.3/32" {
		t.Fatalf("wrapped allocation: want .3, got %s", r.Peer.Address)
	}
	_, k2 := fake.GenKey()
	if r := e.mustPut("demo/egress-1", k2, ""); r.Peer.Address != "10.8.1.4/32" {
		t.Fatalf("wrapped allocation: want .4, got %s", r.Peer.Address)
	}
	conf := amnezia.ParseConf([]byte(e.fk.File(fake.ConfPath)))
	peers := conf.Peers()
	if last := conf.Sections[peers[len(peers)-1]]; last.PublicKey() != humans[4] {
		t.Fatalf("the section with the highest address is not last:\n%s", conf.Bytes())
	}
	_, k3 := fake.GenKey()
	if _, err := e.put("demo/egress-2", k3, "", ""); agent.CodeOf(err) != client.CodeAddressExhausted {
		t.Fatalf("a full pool: %v", err)
	}
	e.assertForeign(before)
	e.consistent()
}

func TestAllocationCompatibleWithAmneziaApp(t *testing.T) {
	e := newEnv(t, "", "a", "b", "c") // .2 .3 .4
	b := e.fk.LiveOrder[1]
	e.fk.HumanRemove(b) // hole at .3
	_, k := fake.GenKey()
	r := e.mustPut("demo/egress-0", k, "")
	if r.Peer.Address != "10.8.1.5/32" {
		t.Fatalf("after_last: want .5 (holes are not reused), got %s", r.Peer.Address)
	}
	// A person adds a client with the app ("last in the file + 1") — addresses do not collide.
	e.humanAdd("d")
	e.consistent()
	// Our section is gone (a person deleted it with the app) and the person added another one:
	// the app assigns .7; reconciliation restores our section with the old address .5, NOT at the end.
	e.fk.HumanRemove(k)
	e.humanAdd("e")
	before := e.foreign()
	e.reconcile()
	e.assertForeign(before)
	e.consistent()
	e.humanAdd("f") // the app: last in the file (.7) + 1 = .8
	e.consistent()

	// lowest_free reuses holes
	e2 := newEnv(t, "peers: {allocation: lowest_free}\n", "a", "b", "c")
	e2.fk.HumanRemove(e2.fk.LiveOrder[1])
	_, k2 := fake.GenKey()
	if r := e2.mustPut("demo/egress-0", k2, ""); r.Peer.Address != "10.8.1.3/32" {
		t.Fatalf("lowest_free: %s", r.Peer.Address)
	}
	e2.consistent()
}

func TestLeaseExpiry(t *testing.T) {
	e := newEnv(t, "peers: {lease_ttl: 1h, startup_grace: 30m}\n", "alice")
	before := e.foreign()
	_, k1 := fake.GenKey()
	_, k2 := fake.GenKey()
	e.mustPut("demo/egress-0", k1, "")
	e.mustPut("demo/egress-1", k2, "")
	e.clock.Add(50 * time.Minute)
	res, err := e.ag.Renew(context.Background(), actor, []client.Slot{slot("demo/egress-1"), slot("demo/nope"), slot("other/egress-1")},
		func(s client.Slot) bool { return s.Cluster == "demo" })
	if err != nil {
		t.Fatal(err)
	}
	got := []string{res.Results[0].Result, res.Results[1].Result, res.Results[2].Result}
	if !slices.Equal(got, []string{client.ResultRenewed, client.ResultNotFound, client.ResultForbidden}) {
		t.Fatalf("renewal results: %v", got)
	}
	if res.ServerFingerprint == "" {
		t.Fatal("no server fingerprint in the renewal response")
	}
	e.clock.Add(20 * time.Minute) // egress-0: 70 min without renewal, egress-1: 20 min
	if err := e.ag.Expire(context.Background()); err != nil {
		t.Fatal(err)
	}
	st, _ := e.store.Load()
	if st.Slots["demo/egress-0"] != nil || st.Slots["demo/egress-1"] == nil {
		t.Fatalf("slots after the lease check: %v", st.SortedSlots())
	}
	if strings.Contains(e.fk.File(fake.ConfPath), k1) || e.fk.LivePeer(k1) != nil {
		t.Fatal("the expired slot remains on the server")
	}
	if !strings.Contains(e.logs.String(), "lease expired: deleting slot") {
		t.Fatal("no log record about the lease expiry")
	}
	e.assertForeign(before)
	e.consistent()
}

func TestLeaseStartupGraceAndReadOnly(t *testing.T) {
	e := newEnv(t, "peers: {lease_ttl: 1h, startup_grace: 2h}\n", "alice")
	_, k := fake.GenKey()
	e.mustPut("demo/egress-0", k, "")
	e.clock.Add(90 * time.Minute) // the lease expired, but the grace period after the agent start has not
	if err := e.ag.Expire(context.Background()); err != nil {
		t.Fatal(err)
	}
	st, _ := e.store.Load()
	if st.Slots["demo/egress-0"] == nil {
		t.Fatal("during the grace period after start the slot is not deleted")
	}
	// restart the agent in read-only mode: only a log record
	e.clock.Add(3 * time.Hour)
	ro := e.newAgent(true)
	e.clock.Add(3 * time.Hour)
	w := writes(e.fk)
	if err := ro.Expire(context.Background()); err != nil {
		t.Fatal(err)
	}
	st, _ = e.store.Load()
	if st.Slots["demo/egress-0"] == nil || writes(e.fk) != w {
		t.Fatal("in read-only mode leases are not enforced")
	}
	if !strings.Contains(e.logs.String(), "would delete slot") {
		t.Fatal(`no "would delete" record`)
	}
	if _, err := ro.Put(context.Background(), actor, slot("demo/x"), client.PutRequest{PublicKey: k}); agent.CodeOf(err) != client.CodeReadOnly {
		t.Fatalf("PUT in read-only mode: %v", err)
	}
	if _, err := ro.Delete(context.Background(), actor, slot("demo/egress-0")); agent.CodeOf(err) != client.CodeReadOnly {
		t.Fatalf("DELETE in read-only mode: %v", err)
	}
	// reconciliation in read-only mode writes nothing but sees drift
	e.fk.HumanRemove(k)
	rep, err := ro.Reconcile(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if writes(e.fk) != w || !rep.DryRun || len(rep.Drift["demo/egress-0"]) == 0 {
		t.Fatalf("read-only reconcile: %+v", rep)
	}
}

func TestReconcileDriftKinds(t *testing.T) {
	cases := []struct {
		name   string
		break_ func(e *env, k, psk string)
		want   string
	}{
		{"section deleted with the app (and syncconf)", func(e *env, k, _ string) { e.fk.HumanRemove(k) }, agent.DriftMissingInConfig},
		{"section edited by hand", func(e *env, k, _ string) {
			e.fk.Edit(fake.ConfPath, func(s string) string {
				return strings.Replace(s, k+"\nPresharedKey", k+"\nPersistentKeepalive = 25\nPresharedKey", 1)
			})
		}, agent.DriftConfigMismatch},
		{"section duplicated", func(e *env, k, psk string) {
			e.fk.Edit(fake.ConfPath, func(s string) string {
				return s + "[Peer]\nPublicKey = " + k + "\nPresharedKey = " + psk + "\nAllowedIPs = 10.8.1.3/32\n\n"
			})
		}, agent.DriftConfigDuplicate},
		{"peer removed from the interface", func(e *env, k, _ string) {
			_, _ = e.fk.Run(context.Background(), []string{"docker", "exec", fake.Name, "awg", "set", fake.Iface, "peer", k, "remove"}, nil)
		}, agent.DriftMissingInInterface},
		{"different PSK in the interface", func(e *env, k, _ string) {
			_, _ = e.fk.Run(context.Background(), []string{"docker", "exec", "-i", fake.Name, "awg", "set", fake.Iface, "peer", k, "preshared-key", "/dev/stdin"}, []byte(fake.GenPSK()))
		}, agent.DriftInterfaceMismatch},
		{"table entry deleted", func(e *env, k, _ string) {
			tb, _ := amnezia.ParseTable([]byte(e.fk.File(fake.TablePath)))
			tb.Entries = slices.DeleteFunc(tb.Entries, func(x json.RawMessage) bool { id, _, _ := amnezia.EntryInfo(x); return id == k })
			b, _ := tb.Bytes()
			e.fk.Edit(fake.TablePath, func(string) string { return string(b) })
		}, agent.DriftMissingInTable},
		{"table entry renamed", func(e *env, k, _ string) {
			e.fk.Edit(fake.TablePath, func(s string) string {
				return strings.Replace(s, "watari · demo · egress-0", "whose is this?", 1)
			})
		}, agent.DriftTableMismatch},
		{"a person took our address", func(e *env, k, _ string) {
			_, hk := fake.GenKey()
			e.hmu.Lock()
			e.humans[hk] = true
			e.hmu.Unlock()
			e.fk.Edit(fake.ConfPath, func(s string) string { return s + "[Peer]\nPublicKey = " + hk + "\nAllowedIPs = 10.8.1.4/32\n\n" })
			e.fk.SyncConf()
		}, agent.DriftAddressConflict},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, "", "alice", "bob")
			_, k := fake.GenKey()
			psk := fake.GenPSK()
			e.mustPut("demo/egress-0", k, psk)
			c.break_(e, k, psk)
			before := e.foreign()
			dry, err := e.ag.Reconcile(context.Background(), true)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(dry.Drift["demo/egress-0"], c.want) {
				t.Fatalf("dry-run: expected drift %s, found %v", c.want, dry.Drift)
			}
			rep := e.reconcile()
			if !slices.Contains(rep.Drift["demo/egress-0"], c.want) || !rep.Applied {
				t.Fatalf("reconcile: %+v", rep)
			}
			e.assertForeign(before)
			e.consistent()
			if again := e.reconcile(); len(again.Actions) != 0 {
				t.Fatalf("a repeated reconcile does something: %v", again.Actions)
			}
		})
	}
}

func TestReconcileServerEvents(t *testing.T) {
	t.Run("server reboot", func(t *testing.T) {
		e := newEnv(t, "", "alice")
		_, k := fake.GenKey()
		e.mustPut("demo/egress-0", k, fake.GenPSK())
		e.fk.Reboot()
		if rep := e.reconcile(); len(rep.Actions) != 0 {
			t.Fatalf("after a reboot reconcile has nothing to do (interface brought up from the file): %v", rep.Actions)
		}
		e.consistent()
	})
	t.Run("Amnezia container recreated", func(t *testing.T) {
		e := newEnv(t, "", "alice")
		_, k1 := fake.GenKey()
		_, k2 := fake.GenKey()
		e.mustPut("demo/egress-0", k1, "")
		r := e.mustPut("demo/egress-1", k2, fake.GenPSK())
		fp := r.Server.Fingerprint
		e.fk.Recreate()
		e.secret = append(e.secret, e.fk.Priv)
		e.humans = map[string]bool{}
		e.reconcile()
		e.consistent()
		si, err := e.ag.Server(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if si.Fingerprint == fp || si.PublicKey != e.fk.PubOf() {
			t.Fatal("after recreation the server key is new — the fingerprint must change")
		}
	})
	t.Run("container stopped", func(t *testing.T) {
		e := newEnv(t, "", "alice")
		_, k := fake.GenKey()
		e.fk.SetRunning(false)
		if _, err := e.put("demo/egress-0", k, "", ""); agent.CodeOf(err) != client.CodeServerUnavailable {
			t.Fatalf("expected server_unavailable: %v", err)
		}
		if _, err := e.ag.Reconcile(context.Background(), false); agent.CodeOf(err) != client.CodeServerUnavailable {
			t.Fatalf("reconcile: %v", err)
		}
		if ok, _ := e.ag.Health(); !ok {
			t.Fatal("right after start it is still healthy (starting)")
		}
		e.fk.SetRunning(true)
		e.mustPut("demo/egress-0", k, "")
		e.consistent()
	})
	t.Run("interface down", func(t *testing.T) {
		e := newEnv(t, "", "alice")
		e.fk.SetIfaceUp(false)
		_, k := fake.GenKey()
		r := e.mustPut("demo/egress-0", k, "")
		if r.Applied || r.Problem.Key != "agent.problem.interface_down" {
			t.Fatalf("with the interface down — applied=false: %+v", r)
		}
		if !strings.Contains(e.fk.File(fake.ConfPath), k) {
			t.Fatal("it must be written to the config")
		}
		e.fk.Reboot() // the interface comes up from the file
		e.reconcile()
		e.consistent()
	})
	t.Run("clients table corrupted", func(t *testing.T) {
		e := newEnv(t, "", "alice")
		e.fk.Edit(fake.TablePath, func(string) string { return "{corrupted" })
		_, k := fake.GenKey()
		r := e.mustPut("demo/egress-0", k, "")
		if !strings.Contains(e.fk.File(fake.ConfPath), k) || e.fk.File(fake.TablePath) != "{corrupted" {
			t.Fatal("a corrupted table is left alone, config and interface are changed")
		}
		_ = r
		rep := e.reconcile()
		if !slices.Contains(rep.Remain[""], agent.DriftTableInvalid) {
			t.Fatalf("no table_invalid drift: %+v", rep)
		}
	})
	t.Run("interface config corrupted", func(t *testing.T) {
		e := newEnv(t, "", "alice")
		e.fk.Edit(fake.ConfPath, func(s string) string { return strings.Replace(s, "[Interface]", "[Interfac]", 1) })
		w := writes(e.fk)
		_, k := fake.GenKey()
		if _, err := e.put("demo/egress-0", k, "", ""); agent.CodeOf(err) != client.CodeServerState {
			t.Fatalf("expected server_state_invalid: %v", err)
		}
		if writes(e.fk) != w {
			t.Fatal("never write into an unparsable config")
		}
	})
}

func TestRetiredCleanupAfterCrash(t *testing.T) {
	e := newEnv(t, "", "alice")
	_, k1 := fake.GenKey()
	e.mustPut("demo/egress-0", k1, "")
	before := e.foreign()
	// "The agent crashed" right after writing the state with the new key: the server still has the old one.
	st, _ := e.store.Load()
	_, k2 := fake.GenKey()
	sl := st.Slots["demo/egress-0"]
	st.Retire(state.Retired{PublicKey: k1, Address: sl.Address, Slot: "demo/egress-0", Since: e.clock.Now(), Reason: "replaced"})
	sl.PublicKey = k2
	if err := e.store.Save(st); err != nil {
		t.Fatal(err)
	}
	ag2 := e.newAgent(false) // restart
	rep, err := ag2.Reconcile(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Applied {
		t.Fatalf("%+v", rep)
	}
	e.assertForeign(before)
	e.consistent()
}

// TestFailureAtEveryStep injects a failure at every command of a mutating
// operation; reconciliation then brings the server exactly in line with the
// state, and foreign content is untouched.
func TestFailureAtEveryStep(t *testing.T) {
	type op struct {
		name  string
		setup func(e *env) // before the operation, without failures
		run   func(e *env) error
	}
	var k1, k2 string
	ops := []op{
		{"register", func(e *env) {}, func(e *env) error { _, err := e.put("demo/egress-0", k1, fake.GenPSK(), ""); return err }},
		{"replace key", func(e *env) { e.mustPut("demo/egress-0", k1, "") }, func(e *env) error { _, err := e.put("demo/egress-0", k2, fake.GenPSK(), ""); return err }},
		{"delete", func(e *env) { e.mustPut("demo/egress-0", k1, "") }, func(e *env) error {
			_, err := e.ag.Delete(context.Background(), actor, slot("demo/egress-0"))
			return err
		}},
	}
	for _, o := range ops {
		_, k1 = fake.GenKey()
		_, k2 = fake.GenKey()
		// how many commands the operation runs
		probe := newEnv(t, "", "alice", "bob")
		o.setup(probe)
		n0 := len(probe.fk.Calls)
		if err := o.run(probe); err != nil {
			t.Fatalf("%s without failures: %v", o.name, err)
		}
		total := len(probe.fk.Calls) - n0
		for k := 1; k <= total; k++ {
			for _, after := range []bool{false, true} {
				when := "before execution"
				if after {
					when = "after execution"
				}
				t.Run(fmt.Sprintf("%s/failure at command %d of %d %s", o.name, k, total, when), func(t *testing.T) {
					e := newEnv(t, "", "alice", "bob")
					o.setup(e)
					before := e.foreign()
					var mu sync.Mutex
					count := 0
					fail := func([]string) error {
						mu.Lock()
						defer mu.Unlock()
						count++
						if count == k {
							return &host.ExitError{Code: 1, Stderr: "failure (test)"}
						}
						return nil
					}
					if after {
						e.fk.FailAfter = fail
					} else {
						e.fk.Fail = fail
					}
					_ = o.run(e) // any outcome: error, applied=false or success
					e.fk.Fail, e.fk.FailAfter = nil, nil
					e.assertForeign(before)
					e.reconcile()
					e.assertForeign(before)
					e.consistent()
				})
			}
		}
	}
}

// TestHumanEditsDuringWrite: a person (the Amnezia app) changes the files
// between the agent's read and write: the agent's write is cancelled, it
// re-reads and retries; the person's edit is preserved.
func TestHumanEditsDuringWrite(t *testing.T) {
	e := newEnv(t, "", "alice")
	var once sync.Once
	var human string
	e.fk.BeforeWrite = func(c *fake.Container, path string) {
		if path == fake.ConfPath {
			once.Do(func() {
				c.BeforeWrite = nil
				human = e.humanAdd("dave") // writes both the config and the table
			})
		}
	}
	_, k := fake.GenKey()
	r := e.mustPut("demo/egress-0", k, "")
	if !r.Applied {
		t.Fatalf("%+v", r)
	}
	if human == "" || !strings.Contains(e.fk.File(fake.ConfPath), human) || !strings.Contains(e.fk.File(fake.TablePath), "dave") || e.fk.LivePeer(human) == nil {
		t.Fatal("the person's edit was lost")
	}
	e.consistent()
	if !strings.Contains(e.logs.String(), "server file changed during write: re-reading and retrying") {
		t.Fatal("no log record about a retry after a foreign edit")
	}
}

// TestHumanChurnContinuously: a person keeps editing the files: the agent
// retries a bounded number of times and honestly answers "busy" without
// breaking anything.
func TestHumanChurnContinuously(t *testing.T) {
	e := newEnv(t, "", "alice")
	e.fk.BeforeWrite = func(c *fake.Container, path string) {
		c.Edit(path, func(s string) string { return s + "\n" })
	}
	_, k := fake.GenKey()
	r, err := e.put("demo/egress-0", k, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if r.Applied {
		t.Fatal("with continuous edits it cannot be applied")
	}
	e.fk.BeforeWrite = nil
	e.reconcile()
	e.consistent()
}

func TestConcurrentOperations(t *testing.T) {
	e := newEnv(t, "", "alice", "bob")
	before := e.foreign()
	var wg sync.WaitGroup
	keys := make([]string, 12)
	for i := range keys {
		_, keys[i] = fake.GenKey()
	}
	for i := range keys {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s := fmt.Sprintf("demo/egress-%d", i%6) // two requests per slot: registration and replacement interleaved
			if _, err := e.put(s, keys[i], "", ""); err != nil {
				t.Errorf("PUT: %v", err)
			}
		}(i)
	}
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = e.ag.Renew(context.Background(), actor, []client.Slot{slot("demo/egress-1")}, func(client.Slot) bool { return true })
		}()
		go func() {
			defer wg.Done()
			_, _ = e.ag.List(context.Background(), nil)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = e.ag.Reconcile(context.Background(), false)
	}()
	wg.Wait()
	e.assertForeign(before)
	e.consistent()
	st, _ := e.store.Load()
	if len(st.Slots) != 6 {
		t.Fatalf("slots %d, want 6", len(st.Slots))
	}
	// concurrent deletion
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := e.ag.Delete(context.Background(), actor, slot(fmt.Sprintf("demo/egress-%d", i))); err != nil {
				t.Errorf("DELETE: %v", err)
			}
		}(i)
	}
	wg.Wait()
	e.assertForeign(before)
	e.consistent()
}

func TestSecretsNotInViewsOrLogs(t *testing.T) {
	e := newEnv(t, "", "alice")
	_, k := fake.GenKey()
	psk := fake.GenPSK()
	r := e.mustPut("demo/egress-0", k, psk)
	l, err := e.ag.List(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	si, _ := e.ag.Server(context.Background())
	dump := fmt.Sprintf("%+v %+v %+v", r, l, si)
	for _, s := range []string{psk, e.fk.Priv, strings.TrimSpace(e.fk.File(fake.Dir + "/wireguard_psk.key"))} {
		if strings.Contains(dump, s) {
			t.Fatal("a secret in the response")
		}
	}
	if strings.Contains(e.logs.String(), k) {
		t.Fatal("the full public key in the log (only the fingerprint is allowed)")
	}
	if !strings.Contains(e.logs.String(), agent.KeyID(k)) {
		t.Fatal("no key fingerprint in the log")
	}
	if l.Peers[0].Live == nil || !l.Peers[0].Live.Present {
		t.Fatalf("no interface data: %+v", l.Peers[0])
	}
}

func TestInputValidation(t *testing.T) {
	e := newEnv(t, "", "alice")
	before := e.foreign()
	good := func() string { _, k := fake.GenKey(); return k }()
	bad := []struct {
		pub, psk, label string
		code            string
	}{
		{"", "", "", client.CodeInvalidPublicKey},
		{"$(reboot)", "", "", client.CodeInvalidPublicKey},
		{good[:43] + "\n", "", "", client.CodeInvalidPublicKey},
		{good + " ", "", "", client.CodeInvalidPublicKey},
		{"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=", "", "", client.CodeInvalidPublicKey}, // all-zero key
		{strings.Repeat("A", 43) + "B", "", "", client.CodeInvalidPublicKey},                  // no padding
		{good, "x; rm -rf /", "", client.CodeInvalidPSK},
		{good, "", "line\nsecond", client.CodeInvalidLabel},
		{good, "", "\x1b[31mred", client.CodeInvalidLabel},
		{good, "", strings.Repeat("é", 65), client.CodeInvalidLabel},
	}
	for _, b := range bad {
		_, err := e.ag.Put(context.Background(), actor, slot("demo/egress-0"), client.PutRequest{PublicKey: b.pub, PresharedKey: b.psk, Label: b.label})
		if agent.CodeOf(err) != b.code {
			t.Errorf("%q/%q/%q: want %s, got %v", b.pub, b.psk, b.label, b.code, err)
		}
	}
	if _, err := e.ag.Put(context.Background(), actor, client.Slot{Cluster: "a/b", Instance: "c"}, client.PutRequest{PublicKey: good}); agent.CodeOf(err) != client.CodeInvalidSlot {
		t.Errorf("slot: %v", err)
	}
	if n := writes(e.fk); n != 0 {
		t.Fatalf("invalid requests must not write anything (%d)", n)
	}
	// a label with quotes and angle brackets lands safely in the table JSON
	r, err := e.put("demo/egress-0", good, "", `"}, {"clientId": "x"} <script>`)
	if err != nil {
		t.Fatal(err)
	}
	_ = r
	tb, err := amnezia.ParseTable([]byte(e.fk.File(fake.TablePath)))
	if err != nil || len(tb.Entries) != 2 {
		t.Fatalf("table after a label with quotes: %v, entries %d", err, len(tb.Entries))
	}
	e.assertForeign(before)
}

func TestStateFileProtected(t *testing.T) {
	e := newEnv(t, "", "alice")
	_, k := fake.GenKey()
	e.mustPut("demo/egress-0", k, fake.GenPSK())
	st, err := e.store.Load()
	if err != nil || len(st.Slots) != 1 {
		t.Fatal(err)
	}
	// a corrupted state file means refusal, not "empty state" (otherwise own entries would become foreign)
	if err := state.WriteFileAtomic(e.store.Path(), []byte(`{"version":1,"slots":{"bad slot":{}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ag.Reconcile(context.Background(), false); err == nil {
		t.Fatal("reconcile with a corrupted state must refuse")
	}
}

// A controller asks a read-only agent for its slot every 10 s while a
// person fixes it: the refused PUT is an audit WARN once a minute, the next
// one saying how many were left out; the metric counts every one.
func TestAuditRepeatedRefusalRateLimited(t *testing.T) {
	e := newEnv(t, "")
	ro := e.newAgent(true)
	_, k := fake.GenKey()
	refused := func() int {
		n := 0
		for line := range strings.SplitSeq(e.logs.String(), "\n") {
			if strings.Contains(line, `"msg":"audit"`) && strings.Contains(line, `"code":"read_only"`) && strings.Contains(line, `"op":"put"`) {
				n++
			}
		}
		return n
	}
	for range 7 { // 0 s … 60 s
		if _, err := ro.Put(context.Background(), actor, slot("demo/egress-5"), client.PutRequest{PublicKey: k}); agent.CodeOf(err) != client.CodeReadOnly {
			t.Fatalf("PUT in read-only mode: %v", err)
		}
		e.clock.Add(10 * time.Second)
	}
	if n := refused(); n != 2 || !strings.Contains(e.logs.String(), `"repeated":5`) {
		t.Fatalf("%d audit records for 7 refusals in a minute:\n%s", n, e.logs.String())
	}
}
