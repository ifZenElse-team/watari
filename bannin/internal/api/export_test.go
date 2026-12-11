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
