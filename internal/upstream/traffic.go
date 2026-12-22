package upstream

import "time"

// The tunnel's traffic in the log lines about its health.
//
// The point is to tell from the log alone "the instance sent, nothing came
// back" (loss on the path, or the server does not answer) from "the instance
// sent nothing". What the device counts:
//
//   - tx: UDP payload of every datagram the socket accepted — data,
//     keepalives and handshake initiations with their AmneziaWG junk —
//     counted after the send; a failed send is not in it, it is in
//     SendErrors. Accepted by the socket does not mean it left the node.
//   - rx: only packets that passed authentication (handshake answers, data,
//     keepalives). Anything else that arrives is not counted.
//
// A new device starts from zero.

// trafficMark is a reading of the device counters at a moment.
type trafficMark struct {
	at time.Time
	TunnelStats
}

func markTraffic(t Tunnel) trafficMark { return trafficMark{at: time.Now(), TunnelStats: t.Stats()} }

// traffic is what the health log lines need (under u.mu): readings of the
// running tunnel's counters. Reset when a tunnel starts.
type traffic struct {
	// base: where the counting starts — the end of the last probe that found
	// the tunnel healthy, or the start of the tunnel (hadHealthy false).
	base       trafficMark
	hadHealthy bool
	// failing: the start of the first failed probe since base (zero: none).
	failing trafficMark
	// okFrom: the start of the first probe of the current run of successes:
	// the end of an outage, so that the traffic of the probes that prove the
	// recovery is not counted as traffic of the outage.
	okFrom trafficMark
}

// observe accounts for a probe: from is the reading at its start, now at its
// end, okStreak the successes in a row with it (0: it failed), healthy the
// state after it. It returns the log attributes of the outage as of this
// probe: up to its end when it failed; when it succeeded, up to the start of
// the first probe of the run of successes. Nil: no outage.
func (tr *traffic) observe(from, now trafficMark, okStreak int, healthy bool) []any {
	if okStreak == 0 {
		if tr.failing.at.IsZero() {
			tr.failing = from
		}
		return tr.attrs(now, now)
	}
	if okStreak == 1 {
		tr.okFrom = from
	}
	var out []any
	if !tr.failing.at.IsZero() {
		out = tr.attrs(tr.okFrom, now)
	}
	if healthy {
		*tr = traffic{base: now, hadHealthy: true}
	}
	return out
}

// attrs are the log attributes: the traffic up to end, the age of the last
// handshake at now.
func (tr *traffic) attrs(end, now trafficMark) []any {
	lastOK := "never"
	if tr.hadHealthy {
		lastOK = ageText(now.at.Sub(tr.base.at))
	}
	hs := "never"
	if !now.LastHandshake.IsZero() {
		hs = ageText(now.at.Sub(now.LastHandshake))
	}
	return []any{
		"last_healthy_probe_age", lastOK,
		"tx_bytes", grown(tr.base.TxBytes, end.TxBytes), "rx_bytes", grown(tr.base.RxBytes, end.RxBytes),
		"failing_for", ageText(end.at.Sub(tr.failing.at)),
		"failing_tx_bytes", grown(tr.failing.TxBytes, end.TxBytes), "failing_rx_bytes", grown(tr.failing.RxBytes, end.RxBytes),
		"send_errors", grown(tr.base.SendErrors, end.SendErrors),
		"handshake_age", hs,
	}
}

// grown is how much a counter grew; one that went back started from zero.
func grown(from, to uint64) uint64 {
	if to < from {
		return to
	}
	return to - from
}

func ageText(d time.Duration) string { return max(d, 0).Round(100 * time.Millisecond).String() }
