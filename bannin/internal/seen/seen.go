// Package seen remembers when each registered client last reached the
// agent, and from which address (`bannin client list`, `bannin check`). The
// agent logs changes and refusals, not successful reads: without this a
// person on the server cannot tell whether a cluster is connecting at all
// while it only reads (its leases do not need renewing yet).
//
// The service keeps the list in memory (at most MaxClients entries) and
// writes it to <state dir>/clients-seen.json (0600) in the background: a
// client seen for the first time or from another address within minGap, a
// later request of a known client at most once per refreshGap — a client
// polling every few seconds is not a write per request. It is written once
// more when the service stops (Sync), and taken back at its start
// (Restore). Nothing is logged per request.
package seen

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
	FileName = "clients-seen.json"
	// MaxClients bounds the list (only clients the agent authenticated are
	// recorded; a config has far fewer).
	MaxClients = 256
	// Retention: an entry not seen for longer is dropped (a client removed
	// from the config long ago).
	Retention = 30 * 24 * time.Hour
	// minGap is the shortest interval between two writes; a new client or a
	// new address is written within it.
	minGap = time.Second
	// RefreshGap: a later request of a known client from the same address
	// is written at most this long after the last write — the time in the
	// file is at most this old while the client keeps coming.
	RefreshGap = time.Minute

	formatVersion = 1
)

// Client is one registered client as last seen.
type Client struct {
	// Identity is the client's identity in the config (URI SAN, cn=…, or
	// name=… for a pinned client); Name its name.
	Identity string `json:"identity"`
	Name     string `json:"name,omitempty"`
	// LastSeen is the time of its last request the agent admitted
	// (authenticated, from an allowed address), Source the address it came
	// from; FirstSeen the first one since it is in the list.
	LastSeen  time.Time  `json:"last_seen"`
	Source    netip.Addr `json:"source"`
	FirstSeen time.Time  `json:"first_seen"`
}

// File is the content of clients-seen.json.
type File struct {
	Version   int       `json:"version"`
	UpdatedAt time.Time `json:"updated_at"`
	// Since is when the agent began to keep the list (the first start of an
	// agent that keeps it): a client not in it has not reached the agent
	// since then.
	Since time.Time `json:"since"`
	// Clients, the most recently seen first.
	Clients []Client `json:"clients"`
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

// Find returns the entry of a client by its identity.
func (f File) Find(identity string) (Client, bool) {
	for _, c := range f.Clients {
		if c.Identity == identity {
			return c, true
		}
	}
	return Client{}, false
}

// Recorder is the in-memory list of the service and its background writer.
type Recorder struct {
	// Now is the clock; Write stores a snapshot; After runs f after d
	// (time.AfterFunc when nil). Replaced in tests.
	Now   func() time.Time
	Write func(File) error
	After func(d time.Duration, f func())

	mu        sync.Mutex
	since     time.Time
	list      map[string]*Client
	dirty     bool
	urgent    bool // a new client or address: written within minGap
	lastWrite time.Time
	writing   bool
	again     bool
	timerAt   time.Time // a write is scheduled for then (zero: none)
}

// NewRecorder writes to <dir>/clients-seen.json; errors go to onErr (may be nil).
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

// Restore takes the entries of f (the file written before the service
// started) into the list and keeps its Since; it returns how many were
// taken. Called before the listener serves.
func (r *Recorder) Restore(f File) int {
	if r == nil {
		return 0
	}
	now := r.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.initLocked(now)
	if !f.Since.IsZero() && f.Since.Before(r.since) {
		r.since = f.Since
	}
	cs := slices.Clone(f.Clients)
	sortClients(cs)
	n := 0
	for _, c := range cs {
		if c.Identity == "" || now.Sub(c.LastSeen) > Retention || c.LastSeen.After(now.Add(time.Minute)) || len(r.list) >= MaxClients {
			continue
		}
		if _, ok := r.list[c.Identity]; ok {
			continue
		}
		c.Source = c.Source.Unmap()
		r.list[c.Identity] = &c
		n++
	}
	return n
}

func (r *Recorder) initLocked(now time.Time) {
	if r.list == nil {
		r.list = map[string]*Client{}
	}
	if r.since.IsZero() {
		r.since = now
		r.dirty = true // the file says from when the list is kept
	}
}

// Seen records a request of the client admitted from src. It never blocks
// on the disk and logs nothing.
func (r *Recorder) Seen(identity, name string, src netip.Addr) {
	if r == nil || identity == "" {
		return
	}
	src = src.Unmap()
	now := r.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.initLocked(now)
	c, known := r.list[identity]
	if !known {
		if len(r.list) >= MaxClients {
			r.evictLocked()
		}
		c = &Client{Identity: identity, FirstSeen: now}
		r.list[identity] = c
	}
	if !known || c.Source != src || c.Name != name {
		r.urgent = true
	}
	c.LastSeen, c.Source, c.Name = now, src, name
	r.dirty = true
	r.scheduleLocked(now)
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
	r.dirty, r.urgent, r.lastWrite = false, false, r.Now()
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
	f := File{Version: formatVersion, UpdatedAt: now, Since: r.since, Clients: []Client{}}
	for k, c := range r.list {
		if now.Sub(c.LastSeen) > Retention {
			delete(r.list, k)
			continue
		}
		f.Clients = append(f.Clients, *c)
	}
	sortClients(f.Clients)
	return f
}

func sortClients(cs []Client) {
	slices.SortFunc(cs, func(a, b Client) int {
		if c := b.LastSeen.Compare(a.LastSeen); c != 0 {
			return c
		}
		return strings.Compare(a.Identity, b.Identity)
	})
}

// evictLocked drops the entry seen longest ago.
func (r *Recorder) evictLocked() {
	old, first := "", true
	var at time.Time
	for k, c := range r.list {
		if first || c.LastSeen.Before(at) {
			old, at, first = k, c.LastSeen, false
		}
	}
	delete(r.list, old)
}

// scheduleLocked writes the list in the background when it is due (minGap
// after the last write for a new client or address, RefreshGap otherwise),
// or schedules the write for then; a write in progress is asked for one
// more round.
func (r *Recorder) scheduleLocked(now time.Time) {
	if r.writing {
		r.again = true
		return
	}
	gap := RefreshGap
	if r.urgent {
		gap = minGap
	}
	due := r.lastWrite.Add(gap)
	if !now.Before(due) {
		r.writing, r.timerAt = true, time.Time{}
		go r.writeLoop()
		return
	}
	if !r.timerAt.IsZero() && !due.Before(r.timerAt) {
		return // a write is scheduled already, not later than due
	}
	r.timerAt = due
	after := r.After
	if after == nil {
		after = func(d time.Duration, f func()) { time.AfterFunc(d, f) }
	}
	after(due.Sub(now), func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if !r.timerAt.Equal(due) {
			return // replaced by an earlier one, or written already
		}
		r.timerAt = time.Time{}
		if r.dirty {
			r.scheduleLocked(due)
		}
	})
}

func (r *Recorder) writeLoop() {
	r.mu.Lock()
	f := r.snapshotLocked()
	r.dirty, r.urgent, r.again, r.lastWrite = false, false, false, r.Now()
	r.mu.Unlock()
	_ = r.Write(f)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writing = false
	if r.again && r.dirty {
		r.scheduleLocked(r.Now())
	}
}
