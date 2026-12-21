package api

import "time"

// SetCertCheckEvery shortens the period of looking at the certificate files
// for a test (for the servers created after the call) and returns the
// function that restores it.
func SetCertCheckEvery(d time.Duration) (restore func()) {
	prev := certCheckEvery
	certCheckEvery = d
	return func() { certCheckEvery = prev }
}

// SetMaxConnections sets the connection limit of the servers created after
// the call and returns the function that restores the default.
func SetMaxConnections(n int) (restore func()) {
	prev := defaultMaxConnections
	defaultMaxConnections = func() int { return n }
	return func() { defaultMaxConnections = prev }
}

// SetCertCloseMargin sets how long before the expiry of a client certificate
// its connection is closed after each response, and returns the function
// that restores it.
func SetCertCloseMargin(d time.Duration) (restore func()) {
	prev := certCloseMargin
	certCloseMargin = d
	return func() { certCloseMargin = prev }
}

// ConnectionsFor is the default connection limit for an open-file limit.
func ConnectionsFor(nofile uint64) int { return connectionsFor(nofile) }
