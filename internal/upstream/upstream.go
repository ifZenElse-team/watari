package upstream

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ifZenElse-team/watari/internal/connstats"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Upstream states in /status and metrics.
const (
	StateUnavailable = "unavailable" // no tunnel: the key file is missing or invalid, or the start failed
	StateUnknown     = "unknown"     // the tunnel is up, the first probe has not finished yet
	StateHealthy     = "healthy"
	StateUnhealthy   = "unhealthy"
)

// Kind of the last upstream error (last_error_kind).
const (
	ErrKindProbe   = "probe"   // a health probe failed
	ErrKindConnect = "connect" // a client connection through the tunnel failed
	ErrKindResolve = "resolve" // the server name did not resolve
	ErrKindConfig  = "config"  // the key file is unreadable or invalid, the server address was not applied
	ErrKindStart   = "start"   // the tunnel did not start
)

const (
	minKickGap  = time.Second // at most one extra probe per second
	latencyEWMA = 0.3         // weight of a new latency in the moving average
	dnsCacheMax = 4096        // DNS cache entries per upstream
)

// exitKickGap: at most one extra exit detection per 5 s (a variable for tests).
var exitKickGap = 5 * time.Second

// Tunnel start retry after a failure (variables for tests).
var (
	startBackoffMin = 5 * time.Second
	startBackoffMax = 60 * time.Second
)

// Upstream is one upstream: the key file, the running tunnel, its probes and counters.
type Upstream struct {
	name string
	pool *Pool
	log  *slog.Logger

	mu        sync.Mutex
	path      string
	specHash  [32]byte // fingerprint of the desired state (file + DNS + MTU)
	data      []byte   // validated key file contents, waiting to start or running
	tunnel    Tunnel
	gen       uint64 // tunnel generation: probe results of an older one are dropped
	health    healthState
	since     time.Time    // when the state changed
	problem   i18n.Message // why there is no tunnel
	note      i18n.Message // why a new file was not accepted and the previous one is in use (shown when problem is empty)
	missing   int          // consecutive reloads without the key file
	lastErr   i18n.Message // last error (probe, connection, name resolution…)
	lastErrAt time.Time
	errKind   string // kind of the last error (ErrKind…)
	latency   time.Duration
	lastLat   time.Duration // latency of the last successful probe (not smoothed)
	lastProbe time.Time
	probeOKAt time.Time // last successful probe
	probeBad  time.Time // last failed probe
	nextStart time.Time
	backoff   time.Duration
	probeStop context.CancelFunc
	probeDone chan struct{}
	dns       map[string]dnsEntry

	meta        Meta
	managed     bool         // the data was assembled by the instance (key_source: managed)
	override    string       // upstreams[].endpoint
	keyEndpoint string       // Endpoint from the accepted key file
	ep          endpointSpec // effective server address (name or address, port)
	epAddrs     []netip.Addr // last successful resolution
	epCur       netip.AddrPort
	epCurSpec   endpointSpec // the ep epCur was chosen for
	epPrev      netip.AddrPort
	epChangedAt time.Time
	epChanges   uint64
	epResolvedAt,
	epAttemptAt time.Time
	epErr   error // last resolution error (nil: it succeeded)
	epErrAt time.Time
	exit    exitState
	traffic traffic // readings of the device counters for the health log lines

	kick        chan struct{}
	kickResolve chan struct{}
	kickExit    chan struct{}

	healthy atomic.Bool
	active  atomic.Int64
	total   atomic.Uint64
	failed  atomic.Uint64 // tunnel failures: a connection failed not because of the destination
	// Destination failures: the tunnel is alive, the answer came from the far side.
	destRefused  atomic.Uint64 // the destination answered with RST
	destNotFound atomic.Uint64 // the destination name does not exist
	bytesIn      atomic.Uint64 // from the destination to the client
	bytesOut     atomic.Uint64 // from the client to the destination
	probesOK     atomic.Uint64
	probesFail   atomic.Uint64

	resolvesOK   atomic.Uint64
	resolvesFail atomic.Uint64
	exitOK       atomic.Uint64
	exitFail     atomic.Uint64

	connMu sync.Mutex
	conns  map[*trackedConn]struct{} // open client connections through the upstream's tunnels

	startsOK       atomic.Uint64 // tunnel starts by outcome
	startsErr      atomic.Uint64
	startsCheckErr atomic.Uint64 // a new key rejected by the device check without start
	stalledClosed  atomic.Uint64 // connections of an unhealthy tunnel closed for lack of incoming data

	// cstats: connections established, their abnormal ends and timings
	// (conn_stats in /status).
	cstats connstats.Recorder
}

type dnsEntry struct {
	addrs []netip.Addr
	exp   time.Time
}

func newUpstream(p *Pool, name string) *Upstream {
	return &Upstream{
		name:        name,
		pool:        p,
		log:         p.log.With("upstream", name),
		since:       time.Now(),
		kick:        make(chan struct{}, 1),
		kickResolve: make(chan struct{}, 1),
		kickExit:    make(chan struct{}, 1),
	}
}

// setErrLocked records the last error and its kind (under u.mu).
func (u *Upstream) setErrLocked(kind string, m i18n.Message, at time.Time) {
	u.lastErr, u.lastErrAt, u.errKind = m, at, kind
}

// problemLocked is the text shown as "problem": why there is no tunnel, or
// else why a new file was not accepted (under u.mu).
func (u *Upstream) problemLocked() i18n.Message {
	if !u.problem.IsZero() {
		return u.problem
	}
	return u.note
}

// Name is the upstream name.
func (u *Upstream) Name() string { return u.name }

func specHash(d Desired, s Settings) [32]byte {
	h := sha256.New()
	h.Write(d.Data)
	_, _ = fmt.Fprintf(h, "\x00dns=%v mtu=%d", s.TunnelDNS, s.MTU)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// update brings the upstream to the desired state. It returns an error if a
// new key file was rejected or did not start (for reload error accounting).
// It is called only from the reload goroutine (under the pool's applyMu).
func (u *Upstream) update(ctx context.Context, d Desired, s Settings) error {
	u.mu.Lock()
	u.meta, u.override = d.Meta, d.Endpoint
	u.mu.Unlock()
	if d.Err != nil {
		return u.keyUnreadable(d, s)
	}
	if w := d.waitingMsg(); !w.IsZero() {
		u.waiting(d, w)
		return nil
	}

	hash := specHash(d, s)
	u.mu.Lock()
	u.path = d.Path
	if u.missing > 0 {
		u.missing = 0
		u.note = i18n.Message{}
		u.log.Info("key file is readable again", "file", d.Path)
	}
	if hash == u.specHash {
		u.mu.Unlock()
		// The same file, but the server address override may have changed.
		u.applyEndpointSpec()
		return nil
	}
	running := u.tunnel != nil
	u.mu.Unlock()

	info, err := u.pool.backend.Inspect(d.Data)
	if err == nil && d.Endpoint != "" && info.Peers > 1 {
		err = i18n.Errorf("upstream.key.endpoint_ambiguous", "n", info.Peers)
	}
	if err == nil {
		_, err = effectiveEndpoint(d.Endpoint, info.Endpoint)
	}
	if err != nil {
		u.mu.Lock()
		u.specHash = hash // the same invalid file is not parsed or logged again
		var why i18n.Message
		if running {
			u.note = i18n.M("upstream.note.key_rejected", "error", err)
			why = u.note
		} else {
			u.problem = i18n.M("upstream.problem.key_invalid", "error", err)
			u.data = nil
			why = u.problem
		}
		u.setErrLocked(ErrKindConfig, i18n.M("upstream.last_error.config", "error", why), time.Now())
		u.mu.Unlock()
		u.log.Error("key file rejected", "file", d.Path, "error", err, "kept_previous", running)
		return i18n.Wrap(err, "upstream.err.upstream", "name", u.name)
	}

	// A running tunnel: first check the new key on a separate device without
	// bringing it up: a file the device rejects must not stop a working
	// tunnel.
	if ck, ok := u.pool.backend.(KeyChecker); ok && running {
		u.mu.Lock()
		ep := u.epCur
		u.mu.Unlock()
		if cerr := ck.Check(ctx, d.Data, StartOptions{Name: u.name, DNS: s.TunnelDNS, MTU: s.MTU, Logger: u.log, Endpoint: ep}); cerr != nil {
			u.startsCheckErr.Add(1)
			u.mu.Lock()
			u.specHash = hash
			u.note = i18n.M("upstream.note.key_rejected_by_device", "error", cerr)
			u.setErrLocked(ErrKindConfig, i18n.M("upstream.last_error.config", "error", u.note), time.Now())
			u.mu.Unlock()
			u.log.Error("new key file rejected by the device, previous tunnel kept", "file", d.Path, "error", cerr)
			return i18n.Wrap(cerr, "upstream.err.key_rejected_by_device", "name", u.name)
		}
	}

	// The same key cannot live in two running devices at once: close the old
	// one first (remember the previous contents for a rollback).
	u.mu.Lock()
	oldData, oldKeyEP, oldManaged := u.data, u.keyEndpoint, u.managed
	u.mu.Unlock()
	u.stopTunnel(i18n.M("upstream.event.key_changed"))
	u.mu.Lock()
	u.specHash = hash
	u.data = d.Data
	u.managed = d.Managed
	u.keyEndpoint = info.Endpoint
	u.problem, u.note = i18n.Message{}, i18n.Message{}
	u.nextStart = time.Time{}
	u.backoff = 0
	u.mu.Unlock()
	u.applyEndpointSpec()
	if running {
		u.log.Info("key file changed, restarting the tunnel", "file", d.Path)
	}
	serr := u.tryStart(ctx, s)
	if serr == nil || !running || oldData == nil {
		return nil // a start error without a previous tunnel: the usual retry with backoff
	}

	// The new key did not start: bring the previous one back. The fingerprint
	// stays the new one: the same rejected file is not retried on every reload
	// (until it or DNS/MTU changes), and retries use the previous key.
	u.mu.Lock()
	u.data, u.keyEndpoint, u.managed = oldData, oldKeyEP, oldManaged
	u.nextStart, u.backoff = time.Time{}, 0
	u.mu.Unlock()
	u.applyEndpointSpec()
	rerr := u.tryStart(ctx, s)
	u.mu.Lock()
	if rerr == nil {
		u.note = i18n.M("upstream.note.new_key_failed", "error", serr)
	} else {
		u.note = i18n.M("upstream.note.new_key_failed_both", "error", rerr)
	}
	u.setErrLocked(ErrKindStart, i18n.M("upstream.last_error.start", "error", u.note), time.Now())
	u.mu.Unlock()
	u.log.Error("new key did not start, previous key restored", "file", d.Path, "error", serr, "previous_error", rerr)
	return i18n.Wrap(serr, "upstream.err.new_key_failed", "name", u.name)
}

// keyUnreadable: the key file is missing or unreadable. A running tunnel
// survives this for MissingKeyReloads consecutive reloads (in Kubernetes the
// file may briefly vanish while a secret or a mount is updated) and then
// stops; without a tunnel the upstream is "unavailable" at once.
func (u *Upstream) keyUnreadable(d Desired, s Settings) error {
	reason := i18n.M("upstream.problem.key_unreadable", "error", describeReadErr(d.Err))
	u.mu.Lock()
	u.path = d.Path
	u.missing++
	grace := max(s.MissingKeyReloads, 1)
	if u.tunnel != nil && u.missing < grace {
		first := u.missing == 1
		u.note = i18n.M("upstream.note.key_unreadable_grace", "reason", reason, "n", grace-u.missing)
		u.mu.Unlock()
		if first {
			u.log.Warn("key file unreadable, tunnel keeps the previous key", "file", d.Path, "reason", reason.String(), "stop_after_reloads", grace)
		}
		return nil
	}
	changed := u.problem.String() != reason.String() || u.tunnel != nil || u.data != nil
	u.problem, u.note = reason, i18n.Message{}
	u.data = nil
	u.specHash = [32]byte{}
	if changed {
		u.setErrLocked(ErrKindConfig, i18n.M("upstream.last_error.config", "error", reason), time.Now())
	}
	u.mu.Unlock()
	if changed {
		u.log.Warn("upstream unavailable", "file", d.Path, "reason", reason.String())
	}
	u.stopTunnel(reason)
	return nil
}

// waiting: there is no tunnel data yet (a managed upstream is waiting for
// parameters from the controller). A running tunnel is not stopped: it keeps
// working on the previous data (moving an upstream from a key file to a
// managed key without interruption) until new data arrives; without a tunnel
// the upstream is "unavailable" with the waiting reason. Waiting is not an
// error: last_error does not change.
func (u *Upstream) waiting(d Desired, why i18n.Message) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.path = d.Path
	u.missing = 0
	if u.tunnel != nil {
		note := i18n.M("upstream.note.waiting_previous_key", "reason", why)
		if u.note.String() != note.String() {
			u.note = note
			u.log.Info("upstream waiting for data for a new key, previous tunnel kept", "reason", why.String())
		}
		return
	}
	if u.problem.String() != why.String() {
		u.log.Info("upstream unavailable: waiting for data", "reason", why.String())
	}
	u.problem, u.note = why, i18n.Message{}
	u.data = nil
	u.specHash = [32]byte{}
}

// needsRestart reports whether the change restarts a running tunnel (another
// key file, DNS or MTU). An invalid file (Inspect) leaves the tunnel alone,
// but that only turns out in update; a rough estimate is enough here for the
// ordering.
func (u *Upstream) needsRestart(d Desired, s Settings) bool {
	if d.Err != nil || !d.waitingMsg().IsZero() {
		return false
	}
	h := specHash(d, s)
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.tunnel != nil && h != u.specHash
}

// describeReadErr is the reason a key file cannot be read: a short text for a
// missing file, the error itself otherwise (it may be localizable).
func describeReadErr(err error) any {
	if errors.Is(err, fs.ErrNotExist) {
		return i18n.M("upstream.key.no_file")
	}
	return err
}

// tryStart starts the tunnel if there is a validated file and the retry time
// has come. It returns an error only if a start was attempted and failed.
func (u *Upstream) tryStart(ctx context.Context, s Settings) error {
	u.mu.Lock()
	if u.tunnel != nil || u.data == nil || time.Now().Before(u.nextStart) {
		u.mu.Unlock()
		return nil
	}
	data, hash := u.data, u.specHash
	u.mu.Unlock()

	t0 := time.Now()
	ep, err := u.startEndpoint(ctx)
	if err != nil {
		u.mu.Lock()
		if u.specHash != hash || u.data == nil || u.tunnel != nil {
			u.mu.Unlock()
			return nil
		}
		u.backoff = min(max(u.backoff*2, startBackoffMin), startBackoffMax)
		u.nextStart = time.Now().Add(u.backoff)
		u.problem = i18n.M("upstream.problem.no_server_address", "error", err)
		u.mu.Unlock()
		u.log.Error("tunnel not started: server address unknown", "error", err, "retry_in", u.backoff.String())
		return i18n.Wrap(err, "upstream.err.no_server_address")
	}
	t, err := u.pool.backend.Start(ctx, data, StartOptions{Name: u.name, DNS: s.TunnelDNS, MTU: s.MTU, Logger: u.log, Endpoint: ep})
	if err != nil {
		u.startsErr.Add(1)
	} else {
		u.startsOK.Add(1)
	}

	u.mu.Lock()
	if u.specHash != hash || u.data == nil {
		u.mu.Unlock()
		if t != nil {
			_ = t.Close()
		}
		return nil
	}
	if err != nil {
		u.backoff = min(max(u.backoff*2, startBackoffMin), startBackoffMax)
		u.nextStart = time.Now().Add(u.backoff)
		u.problem = i18n.M("upstream.problem.start_failed", "error", err)
		u.setErrLocked(ErrKindStart, i18n.M("upstream.last_error.start", "error", err), time.Now())
		u.mu.Unlock()
		u.log.Error("tunnel did not start", "error", err, "retry_in", u.backoff.String())
		return err
	}
	u.tunnel = t
	u.gen++
	u.health = healthState{}
	u.traffic = traffic{base: trafficMark{at: time.Now()}} // a new device counts from zero
	u.since = time.Now()
	u.problem = i18n.Message{}
	u.backoff = 0
	u.dns = nil
	probeCtx, cancel := context.WithCancel(context.Background())
	u.probeStop = cancel
	done := make(chan struct{})
	u.probeDone = done
	gen := u.gen
	u.mu.Unlock()

	u.log.Info("tunnel started", "took", time.Since(t0).String(), "server", ep.String())
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		wg.Go(func() { u.probeLoop(probeCtx, t, gen) })
		wg.Go(func() { u.maintLoop(probeCtx, t, gen) })
		wg.Wait()
	}()
	return nil
}

// stopTunnel removes the upstream from selection, stops probing, closes the
// client connections through the tunnel, waits for quiet and closes the
// tunnel. reason is the reason for the "unhealthy" event (zero: no event, the
// upstream was removed or the service is shutting down).
func (u *Upstream) stopTunnel(reason i18n.Message) {
	u.mu.Lock()
	t, stop, done := u.tunnel, u.probeStop, u.probeDone
	u.tunnel, u.probeStop, u.probeDone = nil, nil, nil
	u.gen++
	wasHealthy := u.healthy.Swap(false)
	if t != nil {
		u.health = healthState{}
		u.since = time.Now()
	}
	u.mu.Unlock()
	if wasHealthy {
		u.pool.rebuild()
		if !reason.IsZero() {
			u.pool.emit(Event{Upstream: u.name, Healthy: false, At: time.Now(), Error: reason.String(), ErrorMsg: reason})
		}
	}
	if stop != nil {
		stop()
		<-done
	}
	if t != nil {
		u.drainAndClose(t)
		u.log.Info("tunnel closed")
	}
}

// stopProbes stops probing and maintenance of the tunnel without closing it
// (process shutdown: the process exit closes the tunnels).
func (u *Upstream) stopProbes() {
	u.mu.Lock()
	stop, done := u.probeStop, u.probeDone
	u.probeStop, u.probeDone = nil, nil
	u.gen++ // results of running probes are dropped
	u.mu.Unlock()
	if stop != nil {
		stop()
		<-done
	}
}

// waitHealthy waits until the upstream is healthy, until the deadline or ctx cancellation.
func (u *Upstream) waitHealthy(ctx context.Context, d time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		if u.healthy.Load() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-tick.C:
		}
	}
}

// requestProbe asks for an extra probe (after a failed connection).
func (u *Upstream) requestProbe() {
	select {
	case u.kick <- struct{}{}:
	default:
	}
}

func (u *Upstream) probeLoop(ctx context.Context, t Tunnel, gen uint64) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	var last time.Time
	awaitHandshake(ctx, t, u.pool.Settings().Timeout)
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-u.kick:
			if gap := time.Since(last); gap < minKickGap {
				timer.Reset(minKickGap - gap)
				continue
			}
		}
		s := u.pool.Settings()
		last = time.Now()
		from := markTraffic(t)
		lat, err := u.probe(ctx, t, s)
		if ctx.Err() != nil {
			return
		}
		next := s.Interval
		// A healthy tunnel failed a probe: the next one runs in a second, not
		// after the full interval, so a failure is confirmed within seconds.
		if suspect := u.recordProbe(t, gen, from, lat, err, s); suspect {
			next = min(next, minKickGap)
		}
		timer.Reset(next)
	}
}

// maintLoop maintains a running tunnel separately from probes (DNS and exit
// detection do not delay a probe): re-resolving the server name and detecting
// the actual exit.
func (u *Upstream) maintLoop(ctx context.Context, t Tunnel, gen uint64) {
	resolveT := time.NewTimer(time.Hour)
	resolveT.Stop()
	if d := u.resolveDelay(true); d > 0 {
		resolveT.Reset(d) // just resolved at start
	}
	exitT := time.NewTimer(time.Hour)
	exitT.Stop() // the first detection follows the first successful probe
	defer resolveT.Stop()
	defer exitT.Stop()
	var lastExit time.Time
	resolve := func() {
		ok := u.refreshEndpoint(ctx, t, gen)
		if d := u.resolveDelay(ok); d > 0 {
			resolveT.Reset(d)
		}
	}
	detect := func(kicked bool) {
		if !u.pool.Settings().Exit.Enabled || !u.healthy.Load() {
			// Disabled, or the tunnel is unhealthy: nothing to detect; the
			// "at most once per 5 s" window is not taken (right after recovery
			// it runs at once).
			return
		}
		// Extra requests at most once per 5 s (health flapping).
		if gap := time.Since(lastExit); kicked && gap < exitKickGap {
			exitT.Reset(exitKickGap - gap)
			return
		}
		lastExit = time.Now()
		u.detectExit(ctx, t, gen)
		if s := u.pool.Settings(); s.Exit.Enabled {
			exitT.Reset(s.Exit.Interval)
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-resolveT.C:
			resolve()
		case <-u.kickResolve:
			resolve()
		case <-exitT.C:
			detect(false)
		case <-u.kickExit:
			detect(true)
		}
	}
}

// recordProbe accounts for a probe outcome. It returns true if the tunnel is
// still considered healthy but the last probe failed. from is the reading of
// the tunnel's counters at the start of the probe.
func (u *Upstream) recordProbe(t Tunnel, gen uint64, from trafficMark, lat time.Duration, err error, s Settings) bool {
	now := markTraffic(t) // before stalled connections are closed: that sends packets too
	u.mu.Lock()
	if gen != u.gen {
		u.mu.Unlock()
		return false
	}
	u.lastProbe = time.Now()
	if err == nil {
		u.probesOK.Add(1)
		u.probeOKAt, u.lastLat = u.lastProbe, lat
		if u.latency == 0 {
			u.latency = lat
		} else {
			u.latency = time.Duration(latencyEWMA*float64(lat) + (1-latencyEWMA)*float64(u.latency))
		}
	} else {
		u.probesFail.Add(1)
		u.probeBad = u.lastProbe
		u.setErrLocked(ErrKindProbe, i18n.M("upstream.last_error.probe", "error", err), u.lastProbe)
	}
	wasKnown := u.health.known
	changed := u.health.observe(err == nil, s.Rise, s.Fall)
	healthy := u.health.healthy
	if changed {
		u.since = time.Now()
		u.healthy.Store(healthy)
	}
	link := u.traffic.observe(from, now, u.health.okStreak, healthy)
	u.mu.Unlock()
	suspect := healthy && err != nil
	if !healthy && err != nil && s.CloseStalled {
		// Unhealthy (just now or still): connections without incoming data for
		// longer than timeout are closed, so clients reconnect through a healthy
		// tunnel instead of hanging until idle_timeout.
		u.closeStalled(t, s.Timeout, link)
	}

	if !changed {
		if err != nil {
			u.log.Debug("probe failed", "error", err)
		}
		return suspect
	}
	u.pool.rebuild()
	if healthy {
		kickChan(u.kickExit) // the exit is detected on a healthy tunnel: right after recovery
	} else {
		kickChan(u.kickResolve) // has the server address changed?
	}
	ev := Event{Upstream: u.name, Healthy: healthy, At: time.Now()}
	if err != nil {
		ev.Error, ev.ErrorMsg = err.Error(), i18n.ErrMessage(err)
	}
	u.pool.emit(ev)
	switch {
	case healthy && wasKnown: // a recovery: the traffic of the outage
		u.log.Info("tunnel healthy", append([]any{"probe_latency_ms", lat.Milliseconds()}, link...)...)
	case healthy:
		u.log.Info("tunnel healthy", "probe_latency_ms", lat.Milliseconds())
	case wasKnown:
		u.log.Warn("tunnel unhealthy, removed from selection", append([]any{"error", err}, link...)...)
	default:
		u.log.Warn("tunnel failed its first probe", append([]any{"error", err}, link...)...)
	}
	return suspect
}

// dial connects to host:port through this tunnel. The name is resolved by the
// far-side DNS; addresses in forbidden networks are dropped.
func (u *Upstream) dial(ctx context.Context, host string, port uint16, s Settings) (net.Conn, error) {
	u.mu.Lock()
	t := u.tunnel
	u.mu.Unlock()
	if t == nil {
		return nil, errUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, s.ConnectTimeout)
	defer cancel()
	start := u.pool.now()

	addrs, err := u.resolve(ctx, t, host, s.DNSCacheTTL)
	if err != nil {
		if IsNotFound(err) {
			u.destNotFound.Add(1) // the far-side DNS answered: the tunnel is alive
		} else {
			u.noteFailure(err)
		}
		return nil, fmt.Errorf("resolving %s: %w", host, err)
	}
	allowed := addrs[:0:0]
	for _, a := range addrs {
		if s.Destinations.Allowed(a) {
			allowed = append(allowed, a)
		}
	}
	if len(allowed) == 0 {
		return nil, fmt.Errorf("%w: %s resolves only to internal networks", ErrForbidden, host)
	}
	c, allRefused, lastErr := dialEach(ctx, allowed, port, t.DialContext)
	if c != nil {
		u.total.Add(1)
		u.active.Add(1)
		now := u.pool.now()
		u.cstats.Established(now.Sub(start))
		return newTrackedConn(c, u, t, now), nil
	}
	if allRefused {
		// Every address answered with RST: the answer came through the tunnel, a destination failure.
		u.destRefused.Add(1)
		return nil, lastErr
	}
	u.noteFailure(lastErr)
	return nil, lastErr
}

// minDialShare is the least time one address gets when the connect timeout
// is split between several (if that much is left at all).
const minDialShare = time.Second

// dialEach tries the addresses in order until one connects. The deadline of
// ctx (the connect timeout) is split: every address but the last gets an
// equal share of the time that is left, at least minDialShare, so that one
// address that does not answer cannot use up the whole timeout and leave the
// others untried; what an address does not use goes to the next ones. It
// returns the connection, or the last error and whether every address that
// was tried refused the connection.
func dialEach(ctx context.Context, addrs []netip.Addr, port uint16,
	dial func(context.Context, netip.AddrPort) (net.Conn, error)) (net.Conn, bool, error) {
	var lastErr error
	allRefused := true
	deadline, limited := ctx.Deadline()
	for i, a := range addrs {
		actx, cancel := ctx, context.CancelFunc(func() {})
		if left := len(addrs) - i; limited && left > 1 {
			remaining := time.Until(deadline)
			share := max(remaining/time.Duration(left), min(minDialShare, remaining))
			actx, cancel = context.WithTimeout(ctx, share)
		}
		c, err := dial(actx, netip.AddrPortFrom(a, port))
		cancel()
		if err == nil {
			return c, false, nil
		}
		lastErr = err
		allRefused = allRefused && IsRefused(err)
		// The deadline is compared too: a share that ends together with the
		// whole timeout may be noticed before ctx itself is.
		if ctx.Err() != nil || (limited && !time.Now().Before(deadline)) {
			break
		}
	}
	return nil, allRefused, lastErr
}

func (u *Upstream) noteFailure(err error) {
	u.failed.Add(1)
	u.mu.Lock()
	u.setErrLocked(ErrKindConnect, i18n.M("upstream.last_error.connect", "error", err), time.Now())
	u.mu.Unlock()
}

func (u *Upstream) resolve(ctx context.Context, t Tunnel, host string, ttl time.Duration) ([]netip.Addr, error) {
	if a, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{a.Unmap()}, nil
	}
	// A fully qualified name ("example.com."): the tunnel's resolver adds the
	// root dot itself, and "example.com.." is a malformed query that failed
	// as an error of the tunnel (#100). One cache entry for both spellings.
	host = strings.TrimSuffix(host, ".")
	now := time.Now()
	if ttl > 0 {
		u.mu.Lock()
		e, ok := u.dns[host]
		u.mu.Unlock()
		if ok && now.Before(e.exp) {
			return e.addrs, nil
		}
	}
	addrs, err := lookup(ctx, t, host)
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, &net.DNSError{Err: "no addresses", Name: host, IsNotFound: true}
	}
	if ttl > 0 {
		u.mu.Lock()
		if u.tunnel == t {
			if u.dns == nil || len(u.dns) >= dnsCacheMax {
				u.dns = make(map[string]dnsEntry)
			}
			u.dns[host] = dnsEntry{addrs: addrs, exp: now.Add(ttl)}
		}
		u.mu.Unlock()
	}
	return addrs, nil
}

// Status is the state of an upstream for /status and metrics. No secrets.
//
// Human-readable texts (problem, last_error and, in Server and Exit,
// resolve_error and error) are rendered in the language asked for (StatusIn);
// next to each, X_code and X_params carry the catalog key and parameters so
// that a reader (the controller) can render the text in its own language.
// Plain low-level errors (net, os) have no code.
type Status struct {
	Name                string         `json:"name"`
	ConfigFile          string         `json:"config_file"`
	State               string         `json:"state"`
	Healthy             bool           `json:"healthy"`
	Since               time.Time      `json:"since"`
	Problem             string         `json:"problem,omitempty"`
	ProblemCode         string         `json:"problem_code,omitempty"`
	ProblemParams       map[string]any `json:"problem_params,omitempty"`
	LastError           string         `json:"last_error,omitempty"`
	LastErrorCode       string         `json:"last_error_code,omitempty"`
	LastErrorParams     map[string]any `json:"last_error_params,omitempty"`
	LastErrorAt         *time.Time     `json:"last_error_at,omitempty"`
	ProbeLatencyMs      *float64       `json:"probe_latency_ms,omitempty"`
	LastProbeAt         *time.Time     `json:"last_probe_at,omitempty"`
	LastHandshakeAt     *time.Time     `json:"last_handshake_at,omitempty"`
	HandshakeAgeSeconds *float64       `json:"handshake_age_seconds,omitempty"`
	TunnelRxBytes       uint64         `json:"tunnel_rx_bytes"`
	TunnelTxBytes       uint64         `json:"tunnel_tx_bytes"`
	BytesIn             uint64         `json:"bytes_in"`
	BytesOut            uint64         `json:"bytes_out"`
	ConnectionsActive   int64          `json:"connections_active"`
	ConnectionsTotal    uint64         `json:"connections_total"`
	ConnectionsFailed   uint64         `json:"connections_failed"`
	ProbesOK            uint64         `json:"probes_ok"`
	ProbesFailed        uint64         `json:"probes_failed"`

	// The fields below were added in the second version of /status (additions only).

	// LastErrorKind is the kind of last_error: probe, connect, resolve, config, start.
	LastErrorKind string `json:"last_error_kind,omitempty"`
	// ProbeLastLatencyMs is the latency of the last successful probe (probe_latency_ms is smoothed).
	ProbeLastLatencyMs *float64   `json:"probe_last_latency_ms,omitempty"`
	LastProbeOKAt      *time.Time `json:"last_probe_ok_at,omitempty"`
	LastProbeFailAt    *time.Time `json:"last_probe_fail_at,omitempty"`
	// Server description from the configuration (upstreams[].title/hosting/city/country).
	Title           string `json:"title"`
	Hosting         string `json:"hosting"`
	City            string `json:"city"`
	ExpectedCountry string `json:"expected_country"`
	// Server is the tunnel server address and its resolution; null: no key file accepted.
	Server *ServerStatus `json:"server"`
	// Exit is the actual exit to the internet (exit_detection).
	Exit ExitStatus `json:"exit"`

	// Destination failures (the tunnel is alive): not counted in
	// connections_failed and last_error, not retried through another tunnel.
	DestinationRefused  uint64 `json:"destination_refused"`   // the destination answered with RST
	DestinationNotFound uint64 `json:"destination_not_found"` // the name does not exist (far-side DNS)

	// Tunnel starts: successful, failed, and rejected by the device check of a
	// new key without start (the previous tunnel keeps working meanwhile).
	TunnelStartsOK     uint64 `json:"tunnel_starts_ok"`
	TunnelStartsFailed uint64 `json:"tunnel_starts_failed"`
	KeyChecksFailed    uint64 `json:"key_checks_failed"`
	// StalledClosed counts connections of an unhealthy tunnel closed because
	// they received no bytes for longer than health.timeout
	// (health.close_stalled).
	StalledClosed uint64 `json:"stalled_connections_closed"`

	// KeySource is where the tunnel key comes from: file or managed (filled in by the service).
	KeySource string `json:"key_source,omitempty"`
	// Managed is the state of the managed key (only with key_source: managed):
	// the public key, the parameters from the controller. No private key here.
	Managed any `json:"managed,omitempty"`

	// ConnStats: connections established through the tunnel since the
	// instance started, those that ended abnormally after being
	// established (by cause) and the timings of connecting, of the first
	// byte from the destination and of plain HTTP response headers (added
	// in 1.9.0; an older instance does not send it).
	ConnStats *connstats.Stats `json:"conn_stats,omitempty"`
}

// Status is StatusIn in English.
func (u *Upstream) Status() Status { return u.StatusIn(i18n.Default) }

// StatusIn takes a snapshot of the current state with texts in language l.
// Times are UTC.
func (u *Upstream) StatusIn(l i18n.Lang) Status {
	now := time.Now()
	s := u.pool.Settings()
	u.mu.Lock()
	problem := u.problemLocked()
	st := Status{
		Name:            u.name,
		ConfigFile:      u.path,
		Since:           u.since.UTC(),
		Problem:         problem.In(l),
		LastError:       u.lastErr.In(l),
		LastErrorKind:   u.errKind,
		Title:           u.meta.Title,
		Hosting:         u.meta.Hosting,
		City:            u.meta.City,
		ExpectedCountry: u.meta.Country,
		LastProbeOKAt:   ptrTime(u.probeOKAt),
		LastProbeFailAt: ptrTime(u.probeBad),
		Server:          u.serverStatusLocked(l),
		Exit:            u.exitStatusLocked(now, s, l),
	}
	st.ProblemCode, st.ProblemParams = i18n.Encode(problem)
	st.LastErrorCode, st.LastErrorParams = i18n.Encode(u.lastErr)
	t := u.tunnel
	switch {
	case t == nil:
		st.State = StateUnavailable
	case !u.health.known:
		st.State = StateUnknown
	case u.health.healthy:
		st.State = StateHealthy
		st.Healthy = true
	default:
		st.State = StateUnhealthy
	}
	st.LastErrorAt = ptrTime(u.lastErrAt)
	if u.latency > 0 && t != nil {
		ms := float64(u.latency.Microseconds()) / 1000
		st.ProbeLatencyMs = &ms
	}
	if u.lastLat > 0 && t != nil {
		ms := float64(u.lastLat.Microseconds()) / 1000
		st.ProbeLastLatencyMs = &ms
	}
	if !u.lastProbe.IsZero() && t != nil {
		st.LastProbeAt = ptrTime(u.lastProbe)
	}
	u.mu.Unlock()

	if t != nil {
		ts := t.Stats()
		st.TunnelRxBytes, st.TunnelTxBytes = ts.RxBytes, ts.TxBytes
		if !ts.LastHandshake.IsZero() {
			age := time.Since(ts.LastHandshake).Seconds()
			st.LastHandshakeAt, st.HandshakeAgeSeconds = ptrTime(ts.LastHandshake), &age
		}
	}
	st.BytesIn, st.BytesOut = u.bytesIn.Load(), u.bytesOut.Load()
	st.ConnectionsActive = u.active.Load()
	st.ConnectionsTotal, st.ConnectionsFailed = u.total.Load(), u.failed.Load()
	st.ProbesOK, st.ProbesFailed = u.probesOK.Load(), u.probesFail.Load()
	st.DestinationRefused, st.DestinationNotFound = u.destRefused.Load(), u.destNotFound.Load()
	st.TunnelStartsOK, st.TunnelStartsFailed = u.startsOK.Load(), u.startsErr.Load()
	st.KeyChecksFailed, st.StalledClosed = u.startsCheckErr.Load(), u.stalledClosed.Load()
	cs := u.cstats.Stats()
	st.ConnStats = &cs
	return st
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

// latencyValue is the smoothed probe latency (for least_latency).
func (u *Upstream) latencyValue() time.Duration {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.latency
}
