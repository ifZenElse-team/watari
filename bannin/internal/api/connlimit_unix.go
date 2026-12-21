//go:build unix

package api

import "syscall"

// Bounds of the default number of concurrent connections to the API port.
const (
	minConnections = 16
	maxConnections = 256
)

// defaultMaxConnections returns the number of connections the API port accepts at
// a time: a quarter of the open-file limit of the process (LimitNOFILE of
// the unit, 1024: 256), within [minConnections, maxConnections]. The other
// descriptors stay for what the agent opens itself: the pipes of `docker
// exec`, the state and config files, the local port. A few controllers need
// a few connections each (HTTP keep-alive, HTTP/2), so the upper bound is
// far above what the agent is used with; it only keeps an allowed source
// from taking every descriptor of the process. A variable for the tests.
var defaultMaxConnections = func() int {
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil || rl.Cur == 0 {
		return maxConnections
	}
	return connectionsFor(rl.Cur)
}

func connectionsFor(nofile uint64) int {
	n := nofile / 4
	if n < minConnections {
		return minConnections
	}
	if n > maxConnections {
		return maxConnections
	}
	return int(n)
}
