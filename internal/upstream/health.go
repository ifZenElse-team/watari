package upstream

// healthState is tunnel health with hysteresis. Pure logic without time or
// network: the input is the outcome of the next probe, the output is whether
// the state changed.
//
// Before the first probe the state is unknown and the tunnel is not eligible
// for selection. The first probe sets the state at once (otherwise readiness
// at startup would take rise intervals). After that: fall consecutive
// failures mean "unhealthy", rise consecutive successes mean "healthy".
type healthState struct {
	known      bool
	healthy    bool
	okStreak   int
	failStreak int
}

// observe accounts for a probe outcome and returns true if health changed.
func (h *healthState) observe(ok bool, rise, fall int) bool {
	if ok {
		h.okStreak++
		h.failStreak = 0
	} else {
		h.failStreak++
		h.okStreak = 0
	}
	if !h.known {
		h.known = true
		h.healthy = ok
		return true
	}
	switch {
	case h.healthy && h.failStreak >= fall:
		h.healthy = false
		return true
	case !h.healthy && h.okStreak >= rise:
		h.healthy = true
		return true
	}
	return false
}
