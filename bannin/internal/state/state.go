// Package state is the agent state file: the single source of truth about
// which entries on the server are the agent's own. Writes are atomic
// (temporary file + fsync + rename + directory fsync); access between
// processes (the service and `bannin` commands) is serialized with flock on a
// lock file.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
)

// FormatVersion is the state file format version.
const FormatVersion = 1

// Slot is an agent-owned slot.
type Slot struct {
	PublicKey string `json:"public_key"`
	// PresharedKey is kept so that reconciliation can restore a lost entry. A
	// secret: the state file is 0600, the directory 0700; never logged or returned.
	PresharedKey string     `json:"preshared_key,omitempty"`
	Address      netip.Addr `json:"address"`
	Label        string     `json:"label,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	ConfirmedAt  time.Time  `json:"confirmed_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	// CreatedBy and UpdatedBy are the client identity from the certificate (or "cli").
	CreatedBy string `json:"created_by,omitempty"`
	UpdatedBy string `json:"updated_by,omitempty"`
	// TableDate is the creation date in the Amnezia clients table format.
	TableDate string `json:"table_date,omitempty"`
	// GraceUntil is the startup grace granted to this slot since its last
	// confirmation: when the service started and the lease would end within
	// peers.startup_grace of that start, the slot is kept until start +
	// startup_grace. Granted once per confirmation (a later restart does not
	// extend it) and cleared by the next confirmation (Confirm). Absent in
	// state files of agents before 1.9.0-rc.6 (they ignore it).
	GraceUntil *time.Time `json:"grace_until,omitempty"`
}

// Confirm records a confirmation by the slot's controller at now: the lease
// starts again and a startup grace granted before no longer applies.
func (s *Slot) Confirm(now time.Time) {
	s.ConfirmedAt = now
	s.GraceUntil = nil
}

// ExpiresAt is when the slot expires: its last confirmation plus the lease,
// or the end of a startup grace granted since then if that is later.
func (s *Slot) ExpiresAt(lease time.Duration) time.Time {
	exp := s.ConfirmedAt.Add(lease).UTC()
	if s.GraceUntil != nil && s.GraceUntil.After(exp) {
		exp = s.GraceUntil.UTC()
	}
	return exp
}

// Retired is a formerly own key that still has to be removed from the server
// (after key replacement or slot deletion). While it is listed, the key counts
// as own: reconciliation finishes a removal interrupted by a failure.
type Retired struct {
	PublicKey string     `json:"public_key"`
	Address   netip.Addr `json:"address"`
	Slot      string     `json:"slot"`
	Since     time.Time  `json:"since"`
	Reason    string     `json:"reason"` // replaced | deleted | expired
}

// State is the content of the state file.
type State struct {
	Version int              `json:"version"`
	Slots   map[string]*Slot `json:"slots"`
	Retired []Retired        `json:"retired"`
}

// New returns an empty state.
func New() *State { return &State{Version: FormatVersion, Slots: map[string]*Slot{}} }

// Clone returns a deep copy.
func (s *State) Clone() *State {
	out := &State{Version: s.Version, Slots: make(map[string]*Slot, len(s.Slots)), Retired: append([]Retired(nil), s.Retired...)}
	for k, v := range s.Slots {
		c := *v
		if v.GraceUntil != nil {
			g := *v.GraceUntil
			c.GraceUntil = &g
		}
		out.Slots[k] = &c
	}
	return out
}

// SortedSlots returns the slot names in order.
func (s *State) SortedSlots() []string {
	out := make([]string, 0, len(s.Slots))
	for k := range s.Slots {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Owns reports whether the key is own: a slot's current key or a retired key not yet removed.
func (s *State) Owns(pub string) bool {
	if pub == "" {
		return false
	}
	for _, v := range s.Slots {
		if v.PublicKey == pub {
			return true
		}
	}
	for _, r := range s.Retired {
		if r.PublicKey == pub {
			return true
		}
	}
	return false
}

// SlotByKey returns the slot whose current key is pub ("" if none).
func (s *State) SlotByKey(pub string) string {
	for k, v := range s.Slots {
		if v.PublicKey == pub {
			return k
		}
	}
	return ""
}

// Retire records a key for removal (no duplicates).
func (s *State) Retire(r Retired) {
	for _, x := range s.Retired {
		if x.PublicKey == r.PublicKey {
			return
		}
	}
	s.Retired = append(s.Retired, r)
}

// Unretire takes a key back into use (returned to the same slot).
func (s *State) Unretire(pub string) {
	out := s.Retired[:0]
	for _, x := range s.Retired {
		if x.PublicKey != pub {
			out = append(out, x)
		}
	}
	s.Retired = out
}

// Validate checks a loaded state (protection against manual corruption of the file).
func (s *State) Validate() error {
	if s.Version != FormatVersion {
		return fmt.Errorf("state: format version %d, expected %d", s.Version, FormatVersion)
	}
	seenKey := map[string]string{}
	seenAddr := map[netip.Addr]string{}
	for name, v := range s.Slots {
		if _, err := client.ParseSlot(name); err != nil {
			return fmt.Errorf("state: %w", err)
		}
		if k, err := client.ParseKey(v.PublicKey); err != nil || k != v.PublicKey {
			return fmt.Errorf("state: slot %s: invalid public key", name)
		}
		if v.PresharedKey != "" {
			if k, err := client.ParseKey(v.PresharedKey); err != nil || k != v.PresharedKey {
				return fmt.Errorf("state: slot %s: invalid preshared key", name)
			}
		}
		if !v.Address.Is4() {
			return fmt.Errorf("state: slot %s: invalid address", name)
		}
		if client.ValidLabel(v.Label) != nil {
			return fmt.Errorf("state: slot %s: invalid label", name)
		}
		if o, dup := seenKey[v.PublicKey]; dup {
			return fmt.Errorf("state: slots %s and %s share a key", o, name)
		}
		if o, dup := seenAddr[v.Address]; dup {
			return fmt.Errorf("state: slots %s and %s share an address", o, name)
		}
		seenKey[v.PublicKey], seenAddr[v.Address] = name, name
	}
	for _, r := range s.Retired {
		if k, err := client.ParseKey(r.PublicKey); err != nil || k != r.PublicKey {
			return errors.New("state: invalid key in the retired list")
		}
	}
	return nil
}

// Store is the state file in directory Dir.
type Store struct {
	Dir string
}

// Path returns the state file path.
func (st *Store) Path() string { return filepath.Join(st.Dir, "state.json") }

// Load reads the state. A missing file is an empty state.
func (st *Store) Load() (*State, error) {
	b, err := os.ReadFile(st.Path())
	if errors.Is(err, os.ErrNotExist) {
		return New(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("state: %w", err)
	}
	s := New()
	if err := json.Unmarshal(b, s); err != nil {
		return nil, fmt.Errorf("state %s: %w", st.Path(), err)
	}
	if s.Slots == nil {
		s.Slots = map[string]*Slot{}
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return s, nil
}

// Save writes the state atomically.
func (st *Store) Save(s *State) error {
	if err := s.Validate(); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(st.Path(), append(b, '\n'), 0o600)
}

// WriteFileAtomic writes via a temporary file in the same directory, fsync, rename, directory fsync.
func WriteFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	keepOwner(tmp, path, dir)
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	d, err := os.Open(dir) // #nosec G304 -- state directory from the config
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		_ = d.Close()
		return err
	}
	return d.Close()
}

// EnsureDir creates the state directory (0700) and checks that it is writable.
func (st *Store) EnsureDir() error {
	if err := os.MkdirAll(st.Dir, 0o700); err != nil {
		return err
	}
	return os.MkdirAll(filepath.Join(st.Dir, "backups"), 0o700)
}
