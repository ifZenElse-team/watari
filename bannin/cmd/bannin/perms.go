package main

import (
	"errors"
	iofs "io/fs"
	"os"
	"os/user"
	"strconv"
	"syscall"
)

// serviceAccount is the user and the group the service runs as (User= and
// Group= of deploy/bannin.service, created by deploy/install.sh).
const serviceAccount = "bannin"

// Replaced in tests.
var (
	geteuid = os.Geteuid
	// lookupService returns the uid and gid of the service account; ok is
	// false when there is no such user or group (not installed by install.sh).
	lookupService = func() (uid, gid int, ok bool) {
		u, err := user.Lookup(serviceAccount)
		if err != nil {
			return 0, 0, false
		}
		g, err := user.LookupGroup(serviceAccount)
		if err != nil {
			return 0, 0, false
		}
		uid, err1 := strconv.Atoi(u.Uid)
		gid, err2 := strconv.Atoi(g.Gid)
		return uid, gid, err1 == nil && err2 == nil
	}
	chown = os.Chown
)

// unreadablePath returns the file an error failed to read for lack of
// permission ("" when the error is something else).
func unreadablePath(err error) string {
	var pe *iofs.PathError
	if errors.As(err, &pe) && errors.Is(err, iofs.ErrPermission) {
		return pe.Path
	}
	return ""
}

// unreadableByService reports whether the service account (uid, gid) cannot
// read the file by its owner, group and mode bits (ACLs are not looked at),
// and the owner as "user:group" for the message. A file that cannot be
// examined is not reported: the caller's own read reports it.
func unreadableByService(path string, uid, gid int) (owner string, mode os.FileMode, bad bool) {
	st, err := os.Stat(path)
	if err != nil {
		return "", 0, false
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return "", 0, false
	}
	perm := st.Mode().Perm()
	fileUID, fileGID := int(sys.Uid), int(sys.Gid)
	var readable bool
	switch {
	case fileUID == uid:
		readable = perm&0o400 != 0
	case fileGID == gid:
		readable = perm&0o040 != 0
	default:
		readable = perm&0o004 != 0
	}
	return idName(fileUID, false) + ":" + idName(fileGID, true), perm, !readable
}

// idName is the name of a user or group id, or the number.
func idName(id int, group bool) string {
	s := strconv.Itoa(id)
	if group {
		if g, err := user.LookupGroupId(s); err == nil {
			return g.Name
		}
		return s
	}
	if u, err := user.LookupId(s); err == nil {
		return u.Username
	}
	return s
}
