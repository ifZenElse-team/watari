package proxy

import "time"

// SetIdleTimers replaces the keep-alive idle timers of s; call it before s
// serves.
func SetIdleTimers(s *Server, after func(d time.Duration, f func()) interface{ Stop() bool }) {
	s.afterFunc = func(d time.Duration, f func()) idleTimer { return after(d, f) }
}
