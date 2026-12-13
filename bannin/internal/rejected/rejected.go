// Package rejected remembers the source addresses the agent refused
// recently, so that a person registering a cluster can see which address the
// cluster connects from (`bannin rejected`, `bannin client add` without
// -source). The controller cannot know that address: it is the public
// address of the nodes or of their NAT as this server sees it.
//
// The service keeps a bounded list in memory (MaxSources distinct addresses,
// the most recent ones) and writes it to <state dir>/rejected.json (0600) in
// the background: when an address is new and at most once per minGap, and
// when a period of the reject log ends. The accept path never waits for the
// disk. At its start the service takes back the entries of the file seen in
// the last RestoreMaxAge (Restore), so that a restart or an update does not
// empty the list. Nothing here admits an address: a person reads the list
// and registers the client with -source.
package rejected

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/ifZenElse-team/watari/bannin/internal/state"
)

const (
	// FileName is the list in the state directory.
	FileName = "rejected.json"
	// MaxSources bounds the list: the most recent distinct addresses.
	MaxSources = 32
	// Retention: older entries are dropped from the list.
	Retention = 7 * 24 * time.Hour
	// minGap is the shortest interval between two writes caused by new
	// addresses (a scan of the public port must not become a write per
	// connection); what it holds back is written at the end of the period
	// (Flush) or with the next write.
	minGap = 10 * time.Second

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

// File is the content of rejected.json.
type File struct {
	Version   int       `json:"version"`
	UpdatedAt time.Time `json:"updated_at"`
	// Sources, the most recent first.
	Sources []Source `json:"sources"`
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

// Recorder is the in-memory list of the service and its background writer.
type Recorder struct {
	// Now is the clock; Write stores a snapshot (replaced in tests).
	Now   func() time.Time
	Write func(File) error

	mu        sync.Mutex
	list      map[netip.Addr]*Source
	dirty     bool
	lastWrite time.Time
	writing   bool
	again     bool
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

// Restore takes the entries of f (the file written before the service
// started) last seen within RestoreMaxAge into the list, the most recent
// MaxSources; the file is rewritten with them at the next write. It returns
// how many were taken. Called before the listener serves.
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
	if !known && now.Sub(r.lastWrite) >= minGap {
		r.kickLocked()
	}
}

// Flush writes what is not written yet (the end of a period of the reject log).
func (r *Recorder) Flush() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dirty {
		r.kickLocked()
	}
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
		if now.Sub(s.LastSeen) > Retention {
			delete(r.list, a)
			continue
		}
		f.Sources = append(f.Sources, *s)
	}
	Sort(f.Sources)
	return f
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

// kickLocked starts the background writer, or asks it for one more round.
func (r *Recorder) kickLocked() {
	if r.writing {
		r.again = true
		return
	}
	r.writing = true
	go r.writeLoop()
}

func (r *Recorder) writeLoop() {
	for {
		r.mu.Lock()
		f := r.snapshotLocked()
		r.dirty, r.again, r.lastWrite = false, false, r.Now()
		r.mu.Unlock()
		_ = r.Write(f)
		r.mu.Lock()
		if !r.again {
			r.writing = false
			r.mu.Unlock()
			return
		}
		r.mu.Unlock()
	}
}
