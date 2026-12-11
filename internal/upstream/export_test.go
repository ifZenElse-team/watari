package upstream

import "time"

// SetStartBackoff speeds up start retries in tests; it returns a restore function.
func SetStartBackoff(minD, maxD time.Duration) func() {
	a, b := startBackoffMin, startBackoffMax
	startBackoffMin, startBackoffMax = minD, maxD
	return func() { startBackoffMin, startBackoffMax = a, b }
}

// SetResolveRetry speeds up name resolution retries in tests.
func SetResolveRetry(d time.Duration) func() {
	a := resolveRetry
	resolveRetry = d
	return func() { resolveRetry = a }
}

// SetHandshakeStale speeds up handshakes going "stale" in tests.
func SetHandshakeStale(d time.Duration) func() {
	a := handshakeStaleAfter
	handshakeStaleAfter = d
	return func() { handshakeStaleAfter = a }
}

// SetDrain speeds up waiting for quiet before closing a tunnel in tests.
func SetDrain(quiet, maxWait time.Duration) func() {
	a, b := drainQuiet, drainMax
	drainQuiet, drainMax = quiet, maxWait
	return func() { drainQuiet, drainMax = a, b }
}

// SetExitKickGap shortens the minimum gap between extra exit detections in tests.
func SetExitKickGap(d time.Duration) func() {
	a := exitKickGap
	exitKickGap = d
	return func() { exitKickGap = a }
}
