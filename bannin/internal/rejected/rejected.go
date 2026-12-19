// Package rejected remembers the source addresses the agent refused
// recently, so that a person registering a cluster can see which address the
// cluster connects from (`bannin rejected`, `bannin client add` without
// -source). The controller cannot know that address: it is the public
// address of the nodes or of their NAT as this server sees it.
//
// It also remembers the client identities refused from an admitted address
// (Identities: a key fingerprint or certificate names the agent does not
// know — a cluster whose key is not registered yet, or that was recreated
// with a new key), at most MaxIdentities of them, kept the same way.
//
// The service keeps a bounded list in memory (MaxSources distinct addresses,
// the most recent ones) and writes it to <state dir>/rejected.json (0600) in
// the background after every change, at most once per minGap (a scan of the
// public port is at most a write a second), and once more when the service
// stops (Sync), so what `bannin rejected` reads is at most about a second
// old. The accept path never waits for the disk. An entry not seen for
// Retention is dropped. At its start the service takes back the entries of
// the file seen in the last RestoreMaxAge (RestoreFile), so that a restart
// or an update does not empty the list, and rewrites the file at once when
// it left anything out, so that the file holds what the service holds.
// `bannin rejected` reads the file through Current, which applies Retention
// the way the next write would (#118). Nothing here admits an address: a
// person reads the list and registers the client with -source.
package rejected

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ifZenElse-team/watari/bannin/internal/state"
)

const (
	// FileName is the list in the state directory.
	FileName = "rejected.json"
	// MaxSources bounds the list: the most recent distinct addresses.
	MaxSources = 32
	// MaxIdentities bounds the list of refused identities: the most recent
	// distinct (address, key) pairs.
	MaxIdentities = 32
	// Retention: older entries are dropped from the list.
	Retention = 7 * 24 * time.Hour
	// minGap is the shortest interval between two writes (a scan of the
	// public port must not become a write per connection); a change within
	// it is written when it has passed.
	minGap = time.Second

	formatVersion = 1
)

// Reasons of a refusal (Source.Reason).
const (
	// ReasonSource: the connection was closed before TLS — the address is
	// in no allowed_sources (a cluster not registered yet, or registered
	// with another address).
	ReasonSource = "source"
	// ReasonClientSource: a registered client connected from an address
	// that is not in its own allowed_sources (403 forbidden_source).
	ReasonClientSource = "client_source"
	// ReasonIdentity: the address is admitted, but the TLS handshake was
	// refused: the client's key (pinned) or certificate names (ca) are not
	// registered (Identity).
	ReasonIdentity = "identity"
)

// Source is one refused address.
type Source struct {
	Address     netip.Addr `json:"address"`
	Reason      string     `json:"reason"`
	FirstSeen   time.Time  `json:"first_seen"`
	LastSeen    time.Time  `json:"last_seen"`
	Connections int        `json:"connections"`
	// Client: for ReasonClientSource, the client whose key came from this
	// address (its name or identity).
	Client string `json:"client,omitempty"`
}

// Identity is one refused client identity: a key or certificate the agent
// does not know, presented from an admitted address.
type Identity struct {
	Address netip.Addr `json:"address"`
	// Reason is ReasonIdentity.
	Reason string `json:"reason"`
	// Mode is tls.mode of the agent at the refusal (pinned, ca, mixed).
	Mode string `json:"mode,omitempty"`
	// PublicKeySHA256 is the fingerprint of the presented key (sha256:…);
	// CN and URIs are the names of the presented certificate.
	// They come from a certificate the handshake did not accept: CN and
	// URIs are stored cleaned (Printable, at most MaxNameLen runes, MaxURIs
	// names), and are no proof of who connected.
	PublicKeySHA256 string   `json:"public_key_sha256"`
	CN              string   `json:"cn,omitempty"`
	URIs            []string `json:"uris,omitempty"`
	// ChainVerified: the certificate chains to the agent's client CA
	// (tls.client_ca_file), so CN and URIs were issued by that CA — only
	// then do they say who the client is (ca and mixed modes; a file
	// written before 1.10.0 does not have it: not verified). Added in
	// 1.10.0.
	ChainVerified bool      `json:"chain_verified,omitempty"`
	FirstSeen     time.Time `json:"first_seen"`
	LastSeen      time.Time `json:"last_seen"`
	Connections   int       `json:"connections"`
}

// identityKey is the key of an entry: the address and the key presented.
type identityKey struct {
	addr netip.Addr
	pin  string
}

// File is the content of rejected.json.
type File struct {
	Version   int       `json:"version"`
	UpdatedAt time.Time `json:"updated_at"`
	// Sources, the most recent first.
	Sources []Source `json:"sources"`
	// Identities, the most recent first (absent in the file of an agent
	// older than 1.9.0-rc.5).
	Identities []Identity `json:"identities,omitempty"`
}

// Path is the file in a state directory.
func Path(dir string) string { return filepath.Join(dir, FileName) }

// Read reads the list; a missing file is an empty list and ok false.
func Read(dir string) (f File, ok bool, err error) {
	b, err := os.ReadFile(Path(dir)) // #nosec G304 -- the state directory of the config
	if errors.Is(err, fs.ErrNotExist) {
		return File{Version: formatVersion}, false, nil
	}
	if err != nil {
		return File{}, false, err
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return File{}, false, err
	}
	return f, true, nil
}

// expired: an entry last seen at last is dropped at now (Retention).
func expired(now, last time.Time) bool { return now.Sub(last) > Retention }

// Current is f without the entries the service drops when it writes the
// list at now (not seen for Retention): what `bannin rejected` and `bannin
// client add` without -source read, so that a file the service has not
// rewritten for a while (a quiet server, a stopped agent, an older agent's
// file) lists only what the service itself would (#118).
func (f File) Current(now time.Time) File {
	out := f
	out.Sources = slices.DeleteFunc(slices.Clone(f.Sources), func(s Source) bool { return expired(now, s.LastSeen) })
	out.Identities = slices.DeleteFunc(slices.Clone(f.Identities), func(id Identity) bool { return expired(now, id.LastSeen) })
	return out
}

// Recorder is the in-memory list of the service and its background writer.
type Recorder struct {
	// Now is the clock; Write stores a snapshot; After runs f after d
	// (time.AfterFunc when nil). Replaced in tests.
	Now   func() time.Time
	Write func(File) error
	After func(d time.Duration, f func())

	mu        sync.Mutex
	list      map[netip.Addr]*Source
	ids       map[identityKey]*Identity
	dirty     bool
	lastWrite time.Time
	writing   bool
	again     bool
	timer     bool // a write is scheduled for the end of minGap
}

// NewRecorder writes to <dir>/rejected.json; errors go to onErr (may be nil).
func NewRecorder(dir string, onErr func(error)) *Recorder {
	return &Recorder{Now: time.Now, Write: func(f File) error {
		b, err := json.MarshalIndent(f, "", "  ")
		if err != nil {
			return err
		}
		if err := state.WriteFileAtomic(Path(dir), append(b, '\n'), 0o600); err != nil {
			if onErr != nil {
				onErr(err)
			}
			return err
		}
		return nil
	}}
}

// RestoreMaxAge: at the start of the service the entries of the file last
// seen within this time are taken back into the list (Restore), so that the
// refusals from before a restart or an update are still listed.
const RestoreMaxAge = 24 * time.Hour

// RestoreFile takes back the entries of f, the file written before the
// service started (Restore, RestoreIdentities), and, when it left any out
// (older than RestoreMaxAge, beyond the bounds, invalid), rewrites the file
// at once with what it took: until then `bannin rejected` would list
// entries the service no longer has (#118). It returns how many sources
// and identities were taken; a failed write is reported to onErr of
// NewRecorder and returned. Called before the listener serves.
func (r *Recorder) RestoreFile(f File) (sources, identities int, err error) {
	if r == nil {
		return 0, 0, nil
	}
	sources, identities = r.Restore(f), r.RestoreIdentities(f)
	if sources == len(f.Sources) && identities == len(f.Identities) {
		return sources, identities, nil
	}
	r.mu.Lock()
	r.dirty = true
	r.mu.Unlock()
	return sources, identities, r.Sync()
}

// Restore takes the entries of f (the file written before the service
// started) last seen within RestoreMaxAge into the list, the most recent
// MaxSources; the file is rewritten with them at the next write
// (RestoreFile: at once). It returns how many were taken (the identities:
// RestoreIdentities).
func (r *Recorder) Restore(f File) int {
	if r == nil {
		return 0
	}
	now := r.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.list == nil {
		r.list = map[netip.Addr]*Source{}
	}
	ss := slices.Clone(f.Sources)
	Sort(ss)
	n := 0
	for _, s := range ss {
		if !s.Address.IsValid() || now.Sub(s.LastSeen) > RestoreMaxAge || s.LastSeen.After(now.Add(time.Minute)) || len(r.list) >= MaxSources {
			continue
		}
		a := s.Address.Unmap()
		if _, ok := r.list[a]; ok {
			continue
		}
		s.Address = a
		r.list[a] = &s
		n++
	}
	return n
}

// RestoreIdentities is Restore for the refused identities of f, the most
// recent MaxIdentities; it returns how many were taken.
func (r *Recorder) RestoreIdentities(f File) int {
	if r == nil {
		return 0
	}
	now := r.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ids == nil {
		r.ids = map[identityKey]*Identity{}
	}
	n := 0
	is := slices.Clone(f.Identities)
	SortIdentities(is)
	for _, id := range is {
		if !id.Address.IsValid() || id.PublicKeySHA256 == "" || now.Sub(id.LastSeen) > RestoreMaxAge ||
			id.LastSeen.After(now.Add(time.Minute)) || len(r.ids) >= MaxIdentities {
			continue
		}
		id.Address = id.Address.Unmap()
		k := identityKey{id.Address, id.PublicKeySHA256}
		if _, ok := r.ids[k]; ok {
			continue
		}
		r.ids[k] = &id
		n++
	}
	return n
}

// Add records a refused connection from addr. It never blocks on the disk.
func (r *Recorder) Add(addr netip.Addr, reason, client string) {
	if r == nil || !addr.IsValid() {
		return
	}
	addr = addr.Unmap()
	now := r.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.list == nil {
		r.list = map[netip.Addr]*Source{}
	}
	s, known := r.list[addr]
	if !known {
		if len(r.list) >= MaxSources {
			r.evictLocked()
		}
		s = &Source{Address: addr, FirstSeen: now}
		r.list[addr] = s
	}
	s.LastSeen, s.Reason, s.Client = now, reason, client
	s.Connections++
	r.dirty = true
	r.scheduleLocked(now)
}

// AddIdentity records a handshake from addr refused for the client's
// identity: the fingerprint pin (sha256:…) of the presented key, the names
// of its certificate (cleaned: Printable), whether its chain verified to
// the client CA, and the agent's tls.mode. It never blocks on the disk.
func (r *Recorder) AddIdentity(addr netip.Addr, mode, pin, cn string, uris []string, chainVerified bool) {
	if r == nil || !addr.IsValid() || pin == "" {
		return
	}
	addr = addr.Unmap()
	now := r.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ids == nil {
		r.ids = map[identityKey]*Identity{}
	}
	k := identityKey{addr, pin}
	id, known := r.ids[k]
	if !known {
		if len(r.ids) >= MaxIdentities {
			r.evictIdentityLocked()
		}
		id = &Identity{Address: addr, Reason: ReasonIdentity, PublicKeySHA256: pin, FirstSeen: now}
		r.ids[k] = id
	}
	id.LastSeen, id.Mode, id.CN = now, mode, Printable(cn, MaxNameLen)
	id.URIs, id.ChainVerified = PrintableList(uris), chainVerified
	id.Connections++
	r.dirty = true
	r.scheduleLocked(now)
}

// Flush writes what is not written yet (the end of a period of the reject
// log), within minGap of the last write.
func (r *Recorder) Flush() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dirty {
		r.scheduleLocked(r.Now())
	}
}

// Sync writes what is not written yet now and waits for it (the service
// stops). A write in progress is waited for first.
func (r *Recorder) Sync() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	for r.writing {
		r.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
		r.mu.Lock()
	}
	if !r.dirty {
		r.mu.Unlock()
		return nil
	}
	f := r.snapshotLocked()
	r.dirty, r.lastWrite = false, r.Now()
	r.mu.Unlock()
	return r.Write(f)
}

// Snapshot is the list as it would be written now.
func (r *Recorder) Snapshot() File {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapshotLocked()
}

func (r *Recorder) snapshotLocked() File {
	now := r.Now()
	f := File{Version: formatVersion, UpdatedAt: now, Sources: []Source{}}
	for a, s := range r.list {
		if expired(now, s.LastSeen) {
			delete(r.list, a)
			continue
		}
		f.Sources = append(f.Sources, *s)
	}
	Sort(f.Sources)
	for k, id := range r.ids {
		if expired(now, id.LastSeen) {
			delete(r.ids, k)
			continue
		}
		c := *id
		c.URIs = slices.Clone(id.URIs)
		f.Identities = append(f.Identities, c)
	}
	SortIdentities(f.Identities)
	return f
}

// SortIdentities orders identities the most recent first.
func SortIdentities(is []Identity) {
	slices.SortFunc(is, func(a, b Identity) int {
		if c := b.LastSeen.Compare(a.LastSeen); c != 0 {
			return c
		}
		if c := a.Address.Compare(b.Address); c != 0 {
			return c
		}
		return strings.Compare(a.PublicKeySHA256, b.PublicKeySHA256)
	})
}

// evictIdentityLocked drops the identity seen longest ago.
func (r *Recorder) evictIdentityLocked() {
	var old identityKey
	var at time.Time
	first := true
	for k, id := range r.ids {
		if first || id.LastSeen.Before(at) {
			old, at, first = k, id.LastSeen, false
		}
	}
	delete(r.ids, old)
}

// Sort orders sources the most recent first.
func Sort(ss []Source) {
	slices.SortFunc(ss, func(a, b Source) int {
		if c := b.LastSeen.Compare(a.LastSeen); c != 0 {
			return c
		}
		return a.Address.Compare(b.Address)
	})
}

// evictLocked drops the entry seen longest ago.
func (r *Recorder) evictLocked() {
	var old netip.Addr
	var at time.Time
	for a, s := range r.list {
		if !old.IsValid() || s.LastSeen.Before(at) {
			old, at = a, s.LastSeen
		}
	}
	delete(r.list, old)
}

// scheduleLocked writes the list in the background now, or at the end of
// minGap after the last write (one scheduled write at a time); a write in
// progress is asked for one more round, which is scheduled the same way.
func (r *Recorder) scheduleLocked(now time.Time) {
	switch {
	case r.writing:
		r.again = true
	case r.timer:
	case now.Sub(r.lastWrite) >= minGap:
		r.writing = true
		go r.writeLoop()
	default:
		r.timer = true
		after := r.After
		if after == nil {
			after = func(d time.Duration, f func()) { time.AfterFunc(d, f) }
		}
		after(minGap-now.Sub(r.lastWrite), func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.timer = false
			if r.dirty {
				r.scheduleLocked(r.lastWrite.Add(minGap))
			}
		})
	}
}

func (r *Recorder) writeLoop() {
	r.mu.Lock()
	f := r.snapshotLocked()
	r.dirty, r.again, r.lastWrite = false, false, r.Now()
	r.mu.Unlock()
	_ = r.Write(f)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writing = false
	if r.again && r.dirty {
		r.scheduleLocked(r.Now())
	}
}
