package config

import (
	"bytes"
	"errors"
	"fmt"
	iofs "io/fs"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
)

// Registering a client as a file of its own in clients.d: the one code path
// behind `bannin client add` and behind POST /v1/join (a join token).

// ClientNameRe: the name of a client that gets a file of its own — the name
// is also the file name.
var ClientNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// ClientPath is the file of a client: <config dir>/clients.d/NAME.yaml.
func ClientPath(configPath, name string) string {
	dir := filepath.Dir(configPath)
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	return filepath.Join(dir, ClientsDir, name+".yaml")
}

// ClientExistsError — the client file is already there (and no replacement
// was asked for).
type ClientExistsError struct{ Path string }

func (e *ClientExistsError) Error() string { return e.Path + " already exists" }

// NotIncludedError — no include pattern of the main config matches the
// client file, so writing it would have no effect.
type NotIncludedError struct{ Path string }

func (e *NotIncludedError) Error() string {
	return fmt.Sprintf("the config does not read %s (add `include: [%s]`)", e.Path, DefaultInclude)
}

// InvalidError — the whole configuration with the new file in place does not
// pass validation (a taken cluster, a fingerprint already pinned, …).
type InvalidError struct{ Err error }

func (e *InvalidError) Error() string { return e.Err.Error() }
func (e *InvalidError) Unwrap() error { return e.Err }

// AddOptions tune AddClient.
type AddOptions struct {
	// Update replaces an existing file of the client.
	Update bool
	// DryRun runs every check and writes nothing.
	DryRun bool
}

// Added is the result of AddClient.
type Added struct {
	Path     string // the client file
	Body     []byte // its content
	Replaced bool   // the file existed
	// Unchanged: the file existed with exactly this content and was not
	// written.
	Unchanged bool
}

// AddClient registers a client: it renders clients.d/<name>.yaml, loads the
// whole configuration with that file in place and, only if it is valid and
// the main config reads the file, writes it atomically. Nothing else is
// touched; the running service picks the file up by its own reload. Errors:
// *ClientExistsError, *InvalidError, *NotIncludedError, or the write error.
func AddClient(configPath string, cl Client, sources []string, o AddOptions) (*Added, error) {
	file := ClientPath(configPath, cl.Name)
	_, statErr := os.Stat(file)
	exists := statErr == nil
	if exists && !o.Update {
		return nil, &ClientExistsError{Path: file}
	}
	body, err := ClientFile(cl, sources)
	if err != nil {
		return nil, err
	}
	cfg, err := LoadOverlay(configPath, Overlay{file: body})
	if err != nil {
		return nil, &InvalidError{Err: err}
	}
	if !cfg.Includes(file) {
		return nil, &NotIncludedError{Path: file}
	}
	res := &Added{Path: file, Body: body, Replaced: exists}
	if exists {
		// The same content again (-update with nothing changed): the file
		// is left alone, so the running service sees no change either.
		if old, err := os.ReadFile(file); err == nil && bytes.Equal(old, body) { // #nosec G304 -- clients.d/<validated name>.yaml
			res.Unchanged = true
			return res, nil
		}
	}
	if o.DryRun {
		return res, nil
	}
	if err := writeClientFile(file, body); err != nil {
		return nil, err
	}
	return res, nil
}

// writeClientFile writes the file atomically (temporary file, rename) with
// mode 0640 and the group of its directory, so that the service user reads a
// file created by root. The directory is created when missing (0750, the
// group of the config directory).
func writeClientFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := ensureClientsDir(dir); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	done := false
	defer func() {
		if !done {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o640); err != nil {
		_ = f.Close()
		return err
	}
	// Before the rename: the service must never see the file with a group
	// it cannot read. Not being able to change the group (not root, not a
	// member) is not an error: the file then keeps the caller's group.
	if gid, ok := groupOf(dir); ok {
		_ = f.Chown(-1, gid)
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
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	done = true
	return nil
}

func ensureClientsDir(dir string) error {
	if _, err := os.Stat(dir); errors.Is(err, iofs.ErrNotExist) {
		if err := os.Mkdir(dir, 0o750); err != nil {
			return err
		}
		if gid, ok := groupOf(filepath.Dir(dir)); ok {
			_ = os.Chown(dir, -1, gid)
		}
	}
	return nil
}

// ServiceWritable makes the clients directory writable for the service: a
// join token lets the service write a client file there by itself, and by
// default the directory belongs to root with read-only access for the
// service group. Run by root it creates the directory when missing and adds
// group write permission (the group is the one of the config directory, the
// service group); changed tells whether anything was changed. Run by anyone
// else it changes nothing.
func ServiceWritable(configPath string) (dir string, changed bool, err error) {
	dir = filepath.Dir(ClientPath(configPath, "x"))
	if os.Geteuid() != 0 {
		return dir, false, nil
	}
	if err := ensureClientsDir(dir); err != nil {
		return dir, false, err
	}
	st, err := os.Stat(dir)
	if err != nil {
		return dir, false, err
	}
	if st.Mode().Perm()&0o020 != 0 {
		return dir, false, nil
	}
	if err := os.Chmod(dir, st.Mode().Perm()|0o020); err != nil { // #nosec G302 -- group write for the service group is the point
		return dir, false, err
	}
	return dir, true, nil
}

func groupOf(path string) (int, bool) {
	st, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(sys.Gid), true
}
