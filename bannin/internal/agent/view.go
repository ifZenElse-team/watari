package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/amnezia"
	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
	"github.com/ifZenElse-team/watari/bannin/internal/state"
)

// setServer updates the server info for /v1/server (no secrets).
func (a *Agent) setServer(s *snapshot) {
	info := client.ServerInfo{
		Name:         a.conf().Server.Name,
		AgentVersion: a.version,
		PublicKey:    s.info.PublicKey,
		ListenPort:   s.info.ListenPort,
		Subnet:       s.info.Subnet.String(),
		Obfuscation:  map[string]string{},
		Client: client.ClientDefaults{
			DNS:                 append([]string{}, a.conf().Server.DNS...),
			AllowedIPs:          a.conf().Server.ClientAllowedIPs,
			MTU:                 a.conf().Server.MTU,
			PersistentKeepalive: a.conf().Server.PersistentKeepalive,
		},
	}
	if info.Client.MTU == 0 {
		info.Client.MTU = s.info.MTU
	}
	for k, v := range s.info.Params {
		info.Obfuscation[k] = v
	}
	var problems []i18n.Message
	if s.dump != nil && s.dump.PublicKey != s.info.PublicKey {
		// The live interface runs with another key: replicas need the one in use now.
		info.PublicKey = s.dump.PublicKey
		problems = append(problems, i18n.M("server.problem.key_mismatch"))
	}
	if s.dump == nil {
		problems = append(problems, i18n.M("server.problem.interface_down"))
	}
	if ep := a.conf().Server.Endpoint; ep != "" {
		if _, _, err := net.SplitHostPort(ep); err == nil {
			info.Endpoint = ep
		} else {
			// "[2001:db8::1]" without a port: JoinHostPort adds the brackets.
			info.Endpoint = net.JoinHostPort(strings.Trim(ep, "[]"), strconv.Itoa(s.info.ListenPort))
		}
	}
	info.Fingerprint = fingerprint(info)
	a.server.Store(&serverCache{info: info, problems: problems, at: a.Now()})
}

// fingerprint is a fingerprint of the parameters a replica needs: when it
// changes, replicas must rebuild their tunnel config.
func fingerprint(i client.ServerInfo) string {
	keys := make([]string, 0, len(i.Obfuscation))
	for k := range i.Obfuscation {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	obf := make([][2]string, 0, len(keys))
	for _, k := range keys {
		obf = append(obf, [2]string{k, i.Obfuscation[k]})
	}
	b, _ := json.Marshal([]any{i.PublicKey, i.ListenPort, i.Subnet, i.Endpoint, obf, i.Client})
	h := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(h[:12])
}

// Server returns the server info for replicas. It is served fresh (no older
// than the reconcile interval), otherwise read from the server. Problems are
// rendered in the language of ctx (i18n.WithLang).
func (a *Agent) Server(ctx context.Context) (client.ServerInfo, error) {
	if c := a.server.Load(); c != nil && !c.stale && a.Now().Sub(c.at) < a.conf().Peers.ReconcileInterval {
		return a.serverView(ctx, c), nil
	}
	s, err := a.read(ctx)
	if err != nil {
		if c := a.server.Load(); c != nil {
			stale := *c
			stale.problems = append(append([]i18n.Message{}, c.problems...),
				i18n.M("server.problem.stale", "at", c.at.UTC().Format(time.RFC3339)))
			return a.serverView(ctx, &stale), nil
		}
		return client.ServerInfo{}, err
	}
	a.setServer(s)
	return a.serverView(ctx, a.server.Load()), nil
}

// serverView renders cached server info for a response: problems in the
// language of ctx and the current lease (taken from the config on every
// response: a config reload changes it without rebuilding the cache).
func (a *Agent) serverView(ctx context.Context, c *serverCache) client.ServerInfo {
	info := c.info
	info.Problems = nil
	lang := i18n.FromContext(ctx)
	for _, p := range c.problems {
		info.Problems = append(info.Problems, p.In(lang))
	}
	info.LeaseTTLSeconds = int64(a.conf().Peers.LeaseTTL / time.Second)
	return info
}

func (a *Agent) peerView(name string, sl *state.Slot, d *amnezia.Dump) client.Peer {
	slot, _ := client.ParseSlot(name)
	p := client.Peer{
		Slot:         slot,
		PublicKey:    sl.PublicKey,
		PresharedKey: sl.PresharedKey != "",
		Address:      netip.PrefixFrom(sl.Address, 32).String(),
		Name:         a.clientName(name, sl),
		Label:        sl.Label,
		CreatedAt:    sl.CreatedAt,
		ConfirmedAt:  sl.ConfirmedAt,
		ExpiresAt:    a.expiresAt(sl),
		Drift:        []string{},
	}
	if dp := a.drift.Load(); dp != nil {
		p.Drift = append(p.Drift, (*dp)[name]...)
	}
	if d != nil {
		lv := &client.PeerLive{}
		if lp := d.Peers[sl.PublicKey]; lp != nil {
			lv.Present = true
			lv.ReceiveBytes, lv.TransmitBytes = lp.Rx, lp.Tx
			lv.Endpoint = lp.Endpoint
			if !lp.Handshake.IsZero() {
				hs := lp.Handshake
				lv.LatestHandshake = &hs
			}
		}
		p.Live = lv
	}
	return p
}

// Limits are the slot limits of a client with these clusters and limit
// (clients[].max_slots, 0: none) and their use now: the slots in its
// clusters and in total, against peers.max_slots. Client and Sources are
// left to the caller. Does not block mutating operations.
func (a *Agent) Limits(clusters []string, maxSlots int) (*client.ClientLimits, error) {
	st, err := a.load()
	if err != nil {
		return nil, err
	}
	return &client.ClientLimits{Clusters: slices.Clone(clusters), MaxSlots: maxSlots, Slots: slotsIn(st, clusters),
		ServerMaxSlots: a.conf().Peers.MaxSlots, ServerSlots: len(st.Slots)}, nil
}

// List returns own slots (filter — those allowed to the client; nil — all)
// with live interface data. Does not block mutating operations.
func (a *Agent) List(ctx context.Context, filter func(client.Slot) bool) (*client.PeerList, error) {
	return a.ListOpts(ctx, filter, true)
}

// ListOpts is like List; live=false — without the live interface (`awg show`
// is not called, Peer.Live is nil): agent state only. LiveError is rendered in
// the language of ctx.
func (a *Agent) ListOpts(ctx context.Context, filter func(client.Slot) bool, live bool) (*client.PeerList, error) {
	st, err := a.load()
	if err != nil {
		return nil, err
	}
	out := &client.PeerList{Server: a.conf().Server.Name, Peers: []client.Peer{}, ReadOnly: a.ReadOnly()}
	if t := a.lastReconcile.Load(); t != nil {
		tt := t.UTC()
		out.LastReconcileAt = &tt
	}
	if c := a.server.Load(); c != nil {
		out.ServerFingerprint = c.info.Fingerprint
	}
	var d *amnezia.Dump
	lang := i18n.FromContext(ctx)
	if !live {
		// without touching the Amnezia server
	} else if tgt, err := a.resolver.Resolve(ctx); err != nil {
		out.LiveError = i18n.T(lang, "agent.server_unavailable")
	} else if raw, err := tgt.Host.Dump(ctx); err != nil {
		out.LiveError = i18n.T(lang, "server.problem.interface_down")
	} else if d, err = amnezia.ParseDump(raw); err != nil {
		out.LiveError = i18n.T(lang, "agent.dump_invalid")
	}
	for _, name := range st.SortedSlots() {
		slot, _ := client.ParseSlot(name)
		if filter != nil && !filter(slot) {
			continue
		}
		out.Peers = append(out.Peers, a.peerView(name, st.Slots[name], d))
	}
	return out, nil
}

// Get returns one own slot (nil — none).
func (a *Agent) Get(ctx context.Context, slot client.Slot) (*client.Peer, error) {
	return a.GetOpts(ctx, slot, true)
}

// GetOpts is like Get; live=false — without the live interface.
func (a *Agent) GetOpts(ctx context.Context, slot client.Slot, live bool) (*client.Peer, error) {
	l, err := a.ListOpts(ctx, func(s client.Slot) bool { return s == slot }, live)
	if err != nil {
		return nil, err
	}
	if len(l.Peers) == 0 {
		return nil, nil
	}
	return &l.Peers[0], nil
}

// Health is for the local /healthz: reconciliation succeeded within the last
// three intervals (during the first three intervals after start — "starting",
// but healthy). The reason is machine-oriented English (like the log).
func (a *Agent) Health() (bool, string) {
	limit := 3 * a.conf().Peers.ReconcileInterval
	if t := a.lastSuccess.Load(); t != nil && a.Now().Sub(*t) <= limit {
		return true, ""
	}
	if a.Now().Sub(a.started) <= limit {
		return true, "starting"
	}
	if e := a.lastError.Load(); e != nil && *e != "" {
		return false, fmt.Sprintf("reconcile failing for more than %s", limit)
	}
	return false, fmt.Sprintf("no reconcile for more than %s", limit)
}

// Run runs the background loops: a lease check (which first grants the
// startup grace, see grantStartupGrace) and a reconcile at start, then
// reconcile every reconcile_interval and lease check every
// lease_check_interval. Stops with ctx.
func (a *Agent) Run(ctx context.Context) {
	rec := time.NewTicker(a.conf().Peers.ReconcileInterval)
	defer rec.Stop()
	lease := time.NewTicker(a.conf().Peers.LeaseCheckInterval)
	defer lease.Stop()
	op := func(f func(context.Context) error) {
		octx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		_ = f(octx)
	}
	reconcile := func(c context.Context) error { _, err := a.Reconcile(c, false); return err }
	expire := func(c context.Context) error {
		if err := a.Expire(c); err != nil {
			a.log.Error("lease check failed", "error", err.Error())
			return err
		}
		return nil
	}
	// The first lease check grants the startup grace and writes it, so
	// `bannin list` shows it at once.
	op(expire)
	op(reconcile)
	for {
		select {
		case <-ctx.Done():
			return
		case <-rec.C:
			op(reconcile)
		case <-lease.C:
			op(expire)
		}
	}
}
