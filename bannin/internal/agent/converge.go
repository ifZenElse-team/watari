package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/netip"
	"slices"
	"sort"
	"strings"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/amnezia"
	"github.com/ifZenElse-team/watari/bannin/internal/host"
	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
	"github.com/ifZenElse-team/watari/bannin/internal/state"
)

// Drift codes (per slot or server-wide). Machine codes: stable, never translated.
const (
	DriftMissingInConfig    = "missing_in_config"    // own section is missing from the interface config
	DriftConfigMismatch     = "config_mismatch"      // own section differs (address, PSK, extra keys)
	DriftConfigDuplicate    = "config_duplicate"     // own section is repeated
	DriftMissingInInterface = "missing_in_interface" // own peer is missing from the live interface
	DriftInterfaceMismatch  = "interface_mismatch"   // peer present, but address or PSK differ
	DriftMissingInTable     = "missing_in_table"     // own entry is missing from the clients table
	DriftTableMismatch      = "table_mismatch"       // entry name differs / entry is repeated
	DriftAddressConflict    = "address_conflict"     // own address taken by a foreign entry or outside the subnet — a new one is assigned
	DriftRetiredPresent     = "retired_present"      // a retired own key is still on the server (cleanup)
	DriftInterfaceDown      = "interface_unavailable"
	DriftTableInvalid       = "table_invalid"
	DriftServerKeyMismatch  = "server_key_mismatch" // live interface key differs from the key in the config
)

// snapshot is the actual state of the server.
type snapshot struct {
	target   *host.Target
	confRaw  []byte
	confSHA  string
	conf     *amnezia.Conf
	info     *amnezia.InterfaceInfo
	tableRaw []byte
	tableSHA string
	table    *amnezia.Table
	tableErr error
	dump     *amnezia.Dump
	dumpErr  error
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// read reads the server: the interface config (required and must parse), the
// clients table (may be absent), the live interface (may be unavailable).
func (a *Agent) read(ctx context.Context) (*snapshot, error) {
	t, err := a.resolver.Resolve(ctx)
	if err != nil {
		return nil, &Error{Code: client.CodeServerUnavailable, Msg: i18n.M("agent.server_unavailable"), Err: err}
	}
	unavailable := func(err error) error {
		if errors.Is(err, host.ErrUnavailable) {
			a.resolver.Invalidate()
			return &Error{Code: client.CodeServerUnavailable, Msg: i18n.M("agent.server_unavailable"), Err: err}
		}
		return nil
	}
	if err := t.Host.Check(ctx); err != nil {
		if e := unavailable(err); e != nil {
			return nil, e
		}
		return nil, &Error{Code: client.CodeServerUnavailable, Msg: i18n.M("agent.server_unavailable"), Err: err}
	}
	s := &snapshot{target: t}
	s.confRaw, err = t.Host.ReadFile(ctx, t.ConfPath)
	if err != nil {
		if e := unavailable(err); e != nil {
			return nil, e
		}
		return nil, &Error{Code: client.CodeServerState, Msg: i18n.M("agent.conf_unreadable"), Err: err}
	}
	s.confSHA = sum(s.confRaw)
	s.conf = amnezia.ParseConf(s.confRaw)
	if s.info, err = s.conf.Info(); err != nil {
		return nil, &Error{Code: client.CodeServerState, Msg: i18n.M("agent.conf_invalid"), Err: err}
	}
	s.tableRaw, err = t.Host.ReadFile(ctx, t.TablePath)
	switch {
	case errors.Is(err, host.ErrNotExist):
		s.tableSHA, s.table = host.AbsentSHA, &amnezia.Table{}
	case err != nil:
		if e := unavailable(err); e != nil {
			return nil, e
		}
		s.tableErr = err
	default:
		s.tableSHA = sum(s.tableRaw)
		s.table, s.tableErr = amnezia.ParseTable(s.tableRaw)
	}
	out, err := t.Host.Dump(ctx)
	if err == nil {
		s.dump, err = amnezia.ParseDump(out)
	}
	if err != nil {
		if e := unavailable(err); e != nil {
			return nil, e
		}
		s.dumpErr = err
	}
	return s, nil
}

// liveOp is a targeted change of the live interface.
type liveOp struct {
	remove bool
	pub    string
	psk    string
	addr   netip.Addr
	slot   string
}

func (o liveOp) action() i18n.Message {
	if o.remove {
		return i18n.M("action.live_remove", "key", keyID(o.pub), "slot", o.slot)
	}
	return i18n.M("action.live_set", "key", keyID(o.pub), "address", o.addr, "slot", o.slot)
}

// plan is what must be done for the server to match the agent state.
type plan struct {
	conf        *amnezia.Conf  // new interface config; nil — unchanged
	table       *amnezia.Table // new clients table; nil — unchanged
	live        []liveOp
	realloc     map[string]netip.Addr // slots that need a new address
	retiredDone []string              // retired keys that will be gone everywhere after the plan
	drift       map[string][]string   // slot → codes; "" — server-wide
	actions     []i18n.Message        // for people (dry run, log)
	// confActions: the first actions of the list are those on the interface
	// config; one per live op follows, then those on the clients table.
	confActions int
	done        int // how many of actions apply has carried out
}

func (p *plan) addDrift(slot, code string) {
	if p.drift == nil {
		p.drift = map[string][]string{}
	}
	if !slices.Contains(p.drift[slot], code) {
		p.drift[slot] = append(p.drift[slot], code)
	}
}

func (p *plan) empty() bool {
	return p.conf == nil && p.table == nil && len(p.live) == 0 && len(p.realloc) == 0 && len(p.retiredDone) == 0
}

// makePlan compares the agent state with the server. Pure: changes nothing.
func (a *Agent) makePlan(st *state.State, s *snapshot) *plan {
	p := &plan{}
	own := st.Owns

	// 0. Addresses of own slots: taken by a foreign entry or outside the subnet — a new one is needed.
	foreign := foreignPrefixes(s, own)
	for _, name := range st.SortedSlots() {
		sl := st.Slots[name]
		bad := !s.info.Subnet.Contains(sl.Address) || sl.Address == s.info.Address.Addr() ||
			sl.Address == s.info.Subnet.Addr() || slices.Contains(a.conf().ExcludedAddrs(), sl.Address)
		for _, f := range foreign {
			if f.Contains(sl.Address) && f.Bits() >= s.info.Subnet.Bits() {
				bad = true
			}
		}
		if bad {
			p.addDrift(name, DriftAddressConflict)
			if p.realloc == nil {
				p.realloc = map[string]netip.Addr{}
			}
			p.realloc[name] = netip.Addr{}
		}
	}
	if len(p.realloc) > 0 {
		return p // new addresses first (into the state), then everything else
	}

	// 1. Interface config.
	edit := amnezia.Edit{Replace: map[int]amnezia.Section{}, Remove: map[int]bool{}}
	seen := map[string]bool{}
	retiredBySlot := map[string]string{} // slot → retired key whose section is replaced in place
	retiredIdx := map[string]int{}
	for _, i := range s.conf.Peers() {
		sec := &s.conf.Sections[i]
		pub := sec.PublicKey()
		if !own(pub) {
			continue
		}
		if name := st.SlotByKey(pub); name != "" {
			sl := st.Slots[name]
			if seen[pub] {
				edit.Remove[i] = true
				p.addDrift(name, DriftConfigDuplicate)
				p.actions = append(p.actions, i18n.M("action.conf_remove_duplicate", "slot", name))
				continue
			}
			seen[pub] = true
			if !amnezia.SamePeer(sec, sl.PublicKey, sl.PresharedKey, sl.Address) {
				edit.Replace[i] = amnezia.PeerSection(sl.PublicKey, sl.PresharedKey, sl.Address)
				p.addDrift(name, DriftConfigMismatch)
				p.actions = append(p.actions, i18n.M("action.conf_fix", "slot", name))
			}
			continue
		}
		// a retired key
		r := retiredOf(st, pub)
		if r.Reason == "replaced" && st.Slots[r.Slot] != nil {
			if _, dup := retiredIdx[r.Slot]; !dup {
				retiredBySlot[r.Slot] = pub
				retiredIdx[r.Slot] = i
			}
		}
		edit.Remove[i] = true
		p.addDrift(r.Slot, DriftRetiredPresent)
	}
	for _, name := range st.SortedSlots() {
		sl := st.Slots[name]
		if seen[sl.PublicKey] {
			continue
		}
		sec := amnezia.PeerSection(sl.PublicKey, sl.PresharedKey, sl.Address)
		if i, ok := retiredIdx[name]; ok {
			// key replacement: the new section takes the place of the old one — file order is kept
			delete(edit.Remove, i)
			edit.Replace[i] = sec
			p.actions = append(p.actions, i18n.M("action.conf_replace_key", "slot", name, "old", keyID(retiredBySlot[name]), "new", keyID(sl.PublicKey)))
			continue
		}
		edit.Append = append(edit.Append, sec)
		p.addDrift(name, DriftMissingInConfig)
		p.actions = append(p.actions, i18n.M("action.conf_add", "slot", name, "address", sl.Address))
	}
	for i := range edit.Remove {
		if _, isRepl := edit.Replace[i]; !isRepl && st.SlotByKey(s.conf.Sections[i].PublicKey()) == "" {
			p.actions = append(p.actions, i18n.M("action.conf_remove_retired", "key", keyID(s.conf.Sections[i].PublicKey())))
		}
	}
	if len(edit.Replace)+len(edit.Remove)+len(edit.Append) > 0 {
		p.conf = s.conf.Apply(edit)
	}
	newConf := s.conf
	if p.conf != nil {
		newConf = p.conf
	}

	p.confActions = len(p.actions)

	// 2. Live interface.
	liveGone := map[string]bool{}
	if s.dump == nil {
		p.addDrift("", DriftInterfaceDown)
	} else {
		if s.dump.PublicKey != s.info.PublicKey {
			p.addDrift("", DriftServerKeyMismatch)
		}
		for _, name := range st.SortedSlots() {
			sl := st.Slots[name]
			lp := s.dump.Peers[sl.PublicKey]
			want := []netip.Prefix{netip.PrefixFrom(sl.Address, 32)}
			switch {
			case lp == nil:
				p.addDrift(name, DriftMissingInInterface)
			case !slices.Equal(lp.AllowedIPs, want) || lp.PSKHash != amnezia.HashSecret(sl.PresharedKey):
				p.addDrift(name, DriftInterfaceMismatch)
			default:
				continue
			}
			p.live = append(p.live, liveOp{pub: sl.PublicKey, psk: sl.PresharedKey, addr: sl.Address, slot: name})
		}
		for _, r := range st.Retired {
			if s.dump.Peers[r.PublicKey] != nil {
				// the retired key is removed before the new one is added (they share the address)
				p.live = append([]liveOp{{remove: true, pub: r.PublicKey, slot: r.Slot}}, p.live...)
				p.addDrift(r.Slot, DriftRetiredPresent)
			}
			liveGone[r.PublicKey] = true
		}
	}
	for _, op := range p.live {
		p.actions = append(p.actions, op.action())
	}

	// 3. Clients table.
	tableGone := map[string]bool{}
	if s.tableErr != nil {
		p.addDrift("", DriftTableInvalid)
	} else {
		nt := &amnezia.Table{}
		changed := false
		seenT := map[string]bool{}
		replacedT := map[string]bool{}
		for _, e := range s.table.Entries {
			id, nameT, created := amnezia.EntryInfo(e)
			if !own(id) {
				nt.Entries = append(nt.Entries, e)
				continue
			}
			if slotName := st.SlotByKey(id); slotName != "" {
				sl := st.Slots[slotName]
				want := a.clientName(slotName, sl)
				if seenT[id] {
					changed = true
					p.addDrift(slotName, DriftTableMismatch)
					p.actions = append(p.actions, i18n.M("action.table_remove_duplicate", "slot", slotName))
					continue
				}
				seenT[id] = true
				if nameT != want {
					changed = true
					p.addDrift(slotName, DriftTableMismatch)
					p.actions = append(p.actions, i18n.M("action.table_fix_name", "slot", slotName))
					nt.Entries = append(nt.Entries, amnezia.NewEntry(id, want, firstNonEmpty(created, sl.TableDate)))
					continue
				}
				nt.Entries = append(nt.Entries, e)
				continue
			}
			// a retired key: on replacement — the entry stays in place with the new key, otherwise remove it
			r := retiredOf(st, id)
			changed = true
			if sl := st.Slots[r.Slot]; r.Reason == "replaced" && sl != nil && !replacedT[r.Slot] && !tableHas(s.table, sl.PublicKey) {
				replacedT[r.Slot] = true
				seenT[sl.PublicKey] = true
				nt.Entries = append(nt.Entries, amnezia.NewEntry(sl.PublicKey, a.clientName(r.Slot, sl), firstNonEmpty(created, sl.TableDate)))
				p.actions = append(p.actions, i18n.M("action.table_replace_key", "slot", r.Slot))
				continue
			}
			p.actions = append(p.actions, i18n.M("action.table_remove_retired", "key", keyID(id)))
		}
		for _, name := range st.SortedSlots() {
			sl := st.Slots[name]
			if seenT[sl.PublicKey] {
				continue
			}
			changed = true
			p.addDrift(name, DriftMissingInTable)
			p.actions = append(p.actions, i18n.M("action.table_add", "slot", name))
			nt.Entries = append(nt.Entries, amnezia.NewEntry(sl.PublicKey, a.clientName(name, sl), sl.TableDate))
		}
		if changed {
			p.table = nt
		}
		for _, r := range st.Retired {
			tableGone[r.PublicKey] = true
		}
	}

	// 4. Retired keys that will be gone everywhere after the plan.
	for _, r := range st.Retired {
		inConf := false
		for _, i := range newConf.Peers() {
			if newConf.Sections[i].PublicKey() == r.PublicKey {
				inConf = true
			}
		}
		if !inConf && liveGone[r.PublicKey] && tableGone[r.PublicKey] {
			p.retiredDone = append(p.retiredDone, r.PublicKey)
		}
	}
	return p
}

func tableHas(t *amnezia.Table, pub string) bool {
	for _, e := range t.Entries {
		if id, _, _ := amnezia.EntryInfo(e); id == pub {
			return true
		}
	}
	return false
}

func firstNonEmpty(v ...string) string {
	for _, x := range v {
		if x != "" {
			return x
		}
	}
	return ""
}

func retiredOf(st *state.State, pub string) state.Retired {
	for _, r := range st.Retired {
		if r.PublicKey == pub {
			return r
		}
	}
	return state.Retired{}
}

// foreignPrefixes returns the addresses of foreign entries (interface config and live interface).
func foreignPrefixes(s *snapshot, own func(string) bool) []netip.Prefix {
	var out []netip.Prefix
	for _, i := range s.conf.Peers() {
		sec := &s.conf.Sections[i]
		if own(sec.PublicKey()) {
			continue
		}
		pfx, _ := sec.AllowedIPs()
		out = append(out, pfx...)
	}
	if s.dump != nil {
		for pub, lp := range s.dump.Peers {
			if !own(pub) {
				out = append(out, lp.AllowedIPs...)
			}
		}
	}
	return out
}

// convergeResult is the outcome of converging the server to the state.
type convergeResult struct {
	found     map[string][]string // drift found at the start
	remaining map[string][]string // drift left afterwards (in a dry run — the same)
	actions   []i18n.Message
	// done: what was changed on the server, in every round: unlike actions,
	// it keeps the rounds that were cut short or repeated.
	done    []i18n.Message
	applied bool
}

// errConflictLoop — the files change faster than the agent can write them.
var errConflictLoop = errors.New("server files keep changing concurrently with the agent; retries exhausted")

// converge brings the server to state st. Called under a.mu and the state
// file lock. st may change (new addresses, retired keys cleaned up) and is
// then saved. dry — only compute.
func (a *Agent) converge(ctx context.Context, st *state.State, dry bool) (*convergeResult, error) {
	res := &convergeResult{}
	for attempt := 0; attempt < 5; attempt++ {
		s, err := a.read(ctx)
		if err != nil {
			return res, err
		}
		a.setServer(s)
		p := a.makePlan(st, s)
		if res.found == nil {
			res.found = p.drift
		}
		if len(p.realloc) > 0 {
			if dry {
				for name := range p.realloc {
					addr, err := a.allocate(st, s, name)
					if err != nil {
						res.actions = append(res.actions, i18n.M("action.realloc_failed", "slot", name, "error", MessageOf(err)))
						continue
					}
					res.actions = append(res.actions, i18n.M("action.realloc", "slot", name, "address", addr))
				}
				res.remaining = res.found
				return res, nil
			}
			for _, name := range sortedKeys(p.realloc) {
				addr, err := a.allocate(st, s, name)
				if err != nil {
					return res, err
				}
				old := st.Slots[name].Address
				st.Slots[name].Address = addr
				a.log.Warn("own address taken by a foreign entry or outside the subnet: assigned a new one",
					"slot", name, "old_address", old.String(), "address", addr.String())
			}
			if err := a.store.Save(st); err != nil {
				return res, &Error{Code: client.CodeInternal, Msg: i18n.M("agent.state_save_failed"), Err: err}
			}
			continue
		}
		res.actions = append(res.actions, p.actions...)
		if dry || p.empty() {
			res.remaining = p.drift
			if !dry {
				res.remaining = onlyUnfixable(p.drift)
				res.applied = true
			}
			return res, nil
		}
		err = a.apply(ctx, st, s, p)
		res.done = append(res.done, p.actions[:p.done]...)
		if errors.Is(err, host.ErrChanged) {
			a.log.Info("server file changed during write: re-reading and retrying", "attempt", attempt+1)
			res.actions = nil
			continue
		}
		if err != nil {
			res.remaining = p.drift
			return res, err
		}
		// verify: after applying, there must be no drift on own entries
		s2, err := a.read(ctx)
		if err != nil {
			res.remaining = p.drift
			return res, err
		}
		a.setServer(s2)
		p2 := a.makePlan(st, s2)
		res.remaining = p2.drift
		if p2.empty() {
			res.applied = true
			res.remaining = onlyUnfixable(p2.drift)
			return res, nil
		}
		res.actions = nil
		// someone changed the server between the write and the check — one more round
	}
	return res, &Error{Code: client.CodeBusy, Msg: i18n.M("agent.busy"), Err: errConflictLoop}
}

// onlyUnfixable returns the drift the agent cannot fix (interface unavailable,
// clients table does not parse); the rest has been fixed.
func onlyUnfixable(d map[string][]string) map[string][]string {
	out := map[string][]string{}
	for _, c := range d[""] {
		if c == DriftInterfaceDown || c == DriftTableInvalid || c == DriftServerKeyMismatch {
			out[""] = append(out[""], c)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// apply executes the plan: interface config → live interface → clients table →
// cleanup of retired keys in the state. Any failure midway leaves the server
// in a state that the next reconciliation completes (the agent state was
// written before the start).
func (a *Agent) apply(ctx context.Context, st *state.State, s *snapshot, p *plan) error {
	t := s.target
	if p.conf != nil {
		// Safeguard: foreign sections and [Interface] must stay as they were.
		if !amnezia.SameForeign(s.conf, p.conf, st.Owns) {
			return &Error{Code: client.CodeInternal, Msg: i18n.M("agent.plan_touches_foreign_conf")}
		}
		if _, err := p.conf.Info(); err != nil {
			return &Error{Code: client.CodeInternal, Msg: i18n.M("agent.plan_breaks_interface"), Err: err}
		}
		a.backup("conf", s.confRaw)
		if err := t.Host.WriteFile(ctx, t.ConfPath, p.conf.Bytes(), s.confSHA); err != nil {
			return a.hostErr(err, i18n.M("agent.op.write_conf"))
		}
		a.log.Info("interface config updated", "path", t.ConfPath)
	}
	p.done = p.confActions
	for _, op := range p.live {
		var err error
		if op.remove {
			err = t.Host.RemovePeer(ctx, op.pub)
		} else {
			err = t.Host.SetPeer(ctx, op.pub, op.psk, op.addr)
		}
		if err != nil {
			return a.hostErr(err, i18n.M("agent.op.live"))
		}
		p.done++
	}
	if p.table != nil {
		if s.table != nil && !amnezia.SameForeignEntries(s.table, p.table, st.Owns) {
			return &Error{Code: client.CodeInternal, Msg: i18n.M("agent.plan_touches_foreign_table")}
		}
		b, err := p.table.Bytes()
		if err != nil {
			return &Error{Code: client.CodeInternal, Msg: i18n.M("agent.table_encode"), Err: err}
		}
		if s.tableRaw != nil {
			a.backup("clientsTable", s.tableRaw)
		}
		if err := t.Host.WriteFile(ctx, t.TablePath, b, s.tableSHA); err != nil {
			return a.hostErr(err, i18n.M("agent.op.write_table"))
		}
	}
	p.done = len(p.actions)
	if len(p.retiredDone) > 0 {
		for _, pub := range p.retiredDone {
			r := retiredOf(st, pub)
			st.Unretire(pub)
			a.log.Info("retired key removed from the server", "slot", r.Slot, "key_id", keyID(pub), "reason", r.Reason)
		}
		if err := a.store.Save(st); err != nil {
			return &Error{Code: client.CodeInternal, Msg: i18n.M("agent.state_save_failed"), Err: err}
		}
	}
	return nil
}

func (a *Agent) hostErr(err error, what i18n.Message) error {
	if errors.Is(err, host.ErrChanged) {
		return err
	}
	if errors.Is(err, host.ErrUnavailable) {
		a.resolver.Invalidate()
		return &Error{Code: client.CodeServerUnavailable, Msg: i18n.M("agent.op_unavailable", "op", what), Err: err}
	}
	return &Error{Code: client.CodeServerUnavailable, Msg: i18n.M("agent.op_failed", "op", what), Err: err}
}

// clientName is the clients-table entry name.
func (a *Agent) clientName(slot string, sl *state.Slot) string {
	c, i, _ := strings.Cut(slot, "/")
	return a.conf().Peers.ClientName(c, i, sl.Label)
}

// keyID is a short key fingerprint for the log (the key itself is never logged).
func keyID(pub string) string {
	if pub == "" {
		return ""
	}
	h := sha256.Sum256([]byte(pub))
	return "k:" + hex.EncodeToString(h[:6])
}

// KeyID is the key fingerprint for the log and `bannin list`.
func KeyID(pub string) string { return keyID(pub) }
