// Package filestamp tells whether a file has changed since it was last
// looked at, without depending on the resolution of the file system clock.
//
// Size and modification time alone miss a file replaced within one tick of
// that clock (a few milliseconds on Linux) by one of the same size — a new
// key pair has the size of the old one. A stamp therefore also holds the
// identity of the file (device and inode on Unix: a rename into place always
// changes it) and, for a small file, a hash of its content (a file rewritten
// in place keeps its inode). The files watched this way — certificates,
// keys, pins, tokens, configuration — are small, and they are looked at
// once every few seconds at most, so reading them for the hash is cheap.
//
// A stamp is an opaque string: equal stamps mean an unchanged file. An
// unchanged file always gives the same stamp (no reload storms).
package filestamp

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
)

// MaxHashed is the size up to which the content of a file is hashed into its
// stamp; a larger file is stamped by identity, size and modification time
// only.
const MaxHashed = 1 << 20

// Missing is the stamp of a file that cannot be looked at (missing,
// permission denied).
const Missing = "-"

// Of returns the stamp of the file at path, or Missing.
func Of(path string) string {
	st, err := os.Stat(path)
	if err != nil {
		return Missing
	}
	s := fmt.Sprintf("%s:%d:%d", identity(st), st.Size(), st.ModTime().UnixNano())
	if !st.Mode().IsRegular() || st.Size() > MaxHashed {
		return s
	}
	return s + ":" + hashOf(path)
}

// hashOf is the SHA-256 of the content (at most MaxHashed+1 bytes read), or
// a marker when the file cannot be read: a file that becomes readable later
// changes its stamp.
func hashOf(path string) string {
	f, err := os.Open(path) // #nosec G304 -- the paths are set by the operator
	if err != nil {
		return "unreadable"
	}
	defer func() { _ = f.Close() }() // read only
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, MaxHashed+1)); err != nil {
		return "unreadable"
	}
	return hex.EncodeToString(h.Sum(nil))
}
