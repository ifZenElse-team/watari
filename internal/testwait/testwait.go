// Package testwait is the one way tests wait for something that happens
// "eventually" in real time (a goroutine, a socket, a fake API server): the
// condition is polled until a generous deadline instead of a sleep or a
// narrow window, so a slow or loaded machine (CI runners, -race, -cpu 1)
// takes longer but does not fail.
//
// The budget is Default (or the duration given), multiplied by
// WATARI_TEST_TIMEOUT_SCALE when it is set (an integer or a decimal, for
// very slow machines), and never past the deadline of the test binary
// (go test -timeout), so a condition that never comes still fails with a
// message instead of a panic of the whole binary.
//
// What a test asserts does not change: a condition is polled, never retried
// after a failed assertion, and a wait for something that must NOT happen is
// not done with this package.
package testwait

import (
	"os"
	"strconv"
	"testing"
	"time"
)

// Default is the budget of a wait for a condition that normally comes within
// milliseconds.
const Default = 30 * time.Second

// poll is the polling step.
const poll = 5 * time.Millisecond

// Budget is d scaled by WATARI_TEST_TIMEOUT_SCALE.
func Budget(d time.Duration) time.Duration {
	if s := os.Getenv("WATARI_TEST_TIMEOUT_SCALE"); s != "" {
		if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
			return time.Duration(float64(d) * f)
		}
	}
	return d
}

// Deadline is the moment a wait of budget d (scaled) gives up: now + d, but
// no later than a little before the deadline of the test binary.
func Deadline(t testing.TB, d time.Duration) time.Time {
	end := time.Now().Add(Budget(d))
	if td, ok := deadlineOf(t); ok {
		if lim := td.Add(-2 * time.Second); lim.Before(end) {
			end = lim
		}
	}
	return end
}

func deadlineOf(t testing.TB) (time.Time, bool) {
	if d, ok := t.(interface{ Deadline() (time.Time, bool) }); ok {
		return d.Deadline()
	}
	return time.Time{}, false
}

// For polls cond until it holds or the Default budget runs out; then the
// test fails with "timed out waiting for: what".
func For(t testing.TB, what string, cond func() bool) {
	t.Helper()
	Within(t, Default, what, cond)
}

// Within is For with its own budget d.
func Within(t testing.TB, d time.Duration, what string, cond func() bool) {
	t.Helper()
	if !Poll(t, d, cond) {
		t.Fatalf("timed out waiting for: %s", what)
	}
}

// Poll polls cond for up to the budget d and reports whether it held; the
// caller decides how to fail (for example with its own diagnostics).
func Poll(t testing.TB, d time.Duration, cond func() bool) bool {
	t.Helper()
	end := Deadline(t, d)
	for {
		if cond() {
			return true
		}
		if !time.Now().Before(end) {
			return cond()
		}
		time.Sleep(poll)
	}
}
