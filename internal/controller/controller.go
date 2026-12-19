package controller

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ifZenElse-team/watari/internal/admin"
	"github.com/ifZenElse-team/watari/internal/connstats"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/managed"
)

// Resolver resolves the name of the headless Service into instance
// addresses (net.Resolver fits; tests use a fake).
type Resolver interface {
	LookupHost(ctx context.Context, host string) ([]string, error)
}

// SRVResolver is an optional resolver capability: SRV records of the
// headless Service, which give the pod names (net.Resolver has it).
type SRVResolver interface {
	LookupSRV(ctx context.Context, service, proto, name string) (string, []*net.SRV, error)
}

// maxStatusBytes limits an instance's /status answer.
const maxStatusBytes = 1 << 20

// instanceStatus holds the fields of an instance's /status the controller
// needs. Key file paths and unknown fields are not read and not passed on.
// An instance of an older version does not send the newer fields: they stay
// zero (null or empty strings in the report).
//
// Human-readable texts come with X_code and X_params (catalog key and
// parameters, see i18n.Encode) from instances that have them: the report
// re-renders such a text in its own language (localized in report.go); an
// instance of an older version sends only the text, which is shown as is.
type instanceStatus struct {
	Instance          string           `json:"instance"`
	Version           string           `json:"version"`
	Ready             bool             `json:"ready"`
	Stopping          bool             `json:"stopping"`
	Policy            string           `json:"policy"`
	ActiveConnections int64            `json:"active_connections"`
	StartedAt         time.Time        `json:"started_at"`
	Upstreams         []upstreamStatus `json:"upstreams"`
	Reload            struct {
		LastAt          *time.Time     `json:"last_at"`
		OK              bool           `json:"ok"`
		LastError       string         `json:"last_error"`
		LastErrorCode   string         `json:"last_error_code"`
		LastErrorParams map[string]any `json:"last_error_params"`
		// Added later: keys of its configuration the instance does not know.
		UnknownConfigKeys []string `json:"unknown_config_keys"`
	} `json:"reload"`
	Notify struct {
		Enabled     bool   `json:"enabled"`
		Store       string `json:"store"`
		ActiveStore string `json:"active_store"`
		Queued      int    `json:"queued_in_memory"`
		// Added later: notify.queue changed, applied only by a restart.
		RestartNeeded bool `json:"restart_needed"`
	} `json:"notify"`
	// The second version of the instance's /status.
	Node          string     `json:"node"`
	GeneratedAt   *time.Time `json:"generated_at"`
	ExitDetection struct {
		Enabled         bool    `json:"enabled"`
		IntervalSeconds float64 `json:"interval_seconds"`
	} `json:"exit_detection"`
}

type upstreamStatus struct {
	Name                string         `json:"name"`
	State               string         `json:"state"`
	Healthy             bool           `json:"healthy"`
	Since               time.Time      `json:"since"`
	Problem             string         `json:"problem"`
	ProblemCode         string         `json:"problem_code"`
	ProblemParams       map[string]any `json:"problem_params"`
	LastError           string         `json:"last_error"`
	LastErrorCode       string         `json:"last_error_code"`
	LastErrorParams     map[string]any `json:"last_error_params"`
	LastErrorAt         *time.Time     `json:"last_error_at"`
	ProbeLatencyMs      *float64       `json:"probe_latency_ms"`
	LastProbeAt         *time.Time     `json:"last_probe_at"`
	LastHandshakeAt     *time.Time     `json:"last_handshake_at"`
	HandshakeAgeSeconds *float64       `json:"handshake_age_seconds"`
	TunnelRxBytes       uint64         `json:"tunnel_rx_bytes"`
	TunnelTxBytes       uint64         `json:"tunnel_tx_bytes"`
	BytesIn             uint64         `json:"bytes_in"`
	BytesOut            uint64         `json:"bytes_out"`
	ConnectionsActive   int64          `json:"connections_active"`
	ConnectionsTotal    uint64         `json:"connections_total"`
	ConnectionsFailed   uint64         `json:"connections_failed"`
	ProbesOK            uint64         `json:"probes_ok"`
	ProbesFailed        uint64         `json:"probes_failed"`
	// The second version of the instance's /status.
	LastErrorKind      string     `json:"last_error_kind"`
	ProbeLastLatencyMs *float64   `json:"probe_last_latency_ms"`
	LastProbeOKAt      *time.Time `json:"last_probe_ok_at"`
	LastProbeFailAt    *time.Time `json:"last_probe_fail_at"`
	Title              string     `json:"title"`
	Hosting            string     `json:"hosting"`
	City               string     `json:"city"`
	ExpectedCountry    string     `json:"expected_country"`
	Server             *struct {
		Host               string         `json:"host"`
		Port               int            `json:"port"`
		Source             string         `json:"source"`
		IsName             bool           `json:"is_name"`
		Address            string         `json:"address"`
		Addresses          []string       `json:"addresses"`
		ResolvedAt         *time.Time     `json:"resolved_at"`
		ResolveError       string         `json:"resolve_error"`
		ResolveErrorCode   string         `json:"resolve_error_code"`
		ResolveErrorParams map[string]any `json:"resolve_error_params"`
		ResolveErrorAt     *time.Time     `json:"resolve_error_at"`
		PreviousAddress    string         `json:"previous_address"`
		ChangedAt          *time.Time     `json:"changed_at"`
		Changes            uint64         `json:"changes"`
	} `json:"server"`
	Exit *struct {
		IP              string         `json:"ip"`
		Country         string         `json:"country"`
		Colo            string         `json:"colo"`
		DetectedAt      *time.Time     `json:"detected_at"`
		AgeSeconds      *float64       `json:"age_seconds"`
		Stale           bool           `json:"stale"`
		Error           string         `json:"error"`
		ErrorCode       string         `json:"error_code"`
		ErrorParams     map[string]any `json:"error_params"`
		ErrorAt         *time.Time     `json:"error_at"`
		PreviousIP      string         `json:"previous_ip"`
		ChangedAt       *time.Time     `json:"changed_at"`
		CountryMismatch bool           `json:"country_mismatch"`
	} `json:"exit"`
	// Managed connections (additions only): the key source and the state of
	// the managed key. Empty and nil from an older instance. managed.Status
	// is the instance's own type, read as is (its text fields and their
	// _code/_params siblings are defined in internal/managed).
	KeySource string          `json:"key_source"`
	Managed   *managed.Status `json:"managed"`
	// Connection statistics (added in 1.9.0): nil from an older instance,
	// which is "no data", not zeros (connstats.go).
	ConnStats *connstats.Stats `json:"conn_stats"`
}

// target is one instance address and everything known about it.
type target struct {
	addr        string
	name        string // from the last successful answer
	dnsName     string // pod name from the SRV record (before an answer and for comparison)
	inDiscovery bool
	goneSince   time.Time // when it dropped out of discovery
	firstSeen   time.Time

	lastAttempt time.Time
	lastOK      time.Time
	status      *instanceStatus // the last successful answer
	pollErr     error           // the error of the last attempt; nil — it succeeded
	pollErrAt   time.Time
}

// displayName is the instance name: from its answer, otherwise from DNS;
// "" — unknown.
func (t *target) displayName() string {
	if t.name != "" {
		return t.name
	}
	return t.dnsName
}

// discovered is an address from discovery and the pod name (from SRV; "" —
// unknown).
type discovered struct {
	addr string
	name string
}

// discoveryState is the outcome of the last discovery.
type discoveryState struct {
	addrs   []string
	err     string // DNS error (plain, from the resolver); "" — none
	errAt   time.Time
	srvErr  error // SRV gave no names (addresses come from A/AAAA); nil — it did or was not asked
	lastRun time.Time
	// found: discovery has returned at least one address since the
	// controller started. Until then a discovery that fails or finds
	// nothing is not yet a fact about the instances (the network or DNS of
	// a new pod may not be ready in its first seconds, #82): unknown within
	// the startup window, see discoveryPending.
	found bool
}

// failStreak is a run of consecutive cycles in which a discovery lookup
// failed, for the log only (/status and the report show the error from the
// first failed cycle). A lookup may fail once and answer in the next cycle:
// the SRV record of the headless Service lags a little behind its endpoints
// while an instance is replaced (#77), the DNS of a controller pod is not
// reachable in its first second (#82). That is logged as INFO. A warning is
// logged once the run has lasted poll.stale_after (by default three poll
// intervals): the time after which the controller also takes an instance's
// own data for stale, and after which a starting controller that has found
// no instance reports critical. The first failure is at most as old as the
// current cycle, so one failed lookup never reaches it.
type failStreak struct {
	since  time.Time // the first cycle of the run; zero — the lookup works (or is not made)
	cycles int       // failed cycles in the run
	warned bool      // the run was logged as a warning
	last   string    // the class of the error last logged (errClass)
}

// reEphemeral is the local address of a connection in an error text
// ("read udp 10.42.0.7:41234->10.43.0.10:53: i/o timeout"): its port is a
// new one in every lookup.
var reEphemeral = regexp.MustCompile(`:\d+->`)

// errClass is an error text without what changes between two failures of
// the same kind (the local port of a DNS query, #102): a run that keeps
// failing the same way is not a new error every cycle.
func errClass(err error) string {
	return reEphemeral.ReplaceAllString(err.Error(), "->")
}

// streakStep is what the outcome of a cycle means for the log of a run.
type streakStep int

const (
	streakQuiet     streakStep = iota // nothing new to log
	streakFirst                       // the first failure of a run: INFO
	streakWarn                        // the run has lasted the grace, or a new error after the warning: WARN
	streakChanged                     // a new error text before the warning: DEBUG
	streakRecovered                   // the lookup works again after a run
)

// step records the outcome of a cycle (err nil — the lookup worked) and
// says what to log. The returned run is the current one; after
// streakRecovered, the one that has just ended.
func (s *failStreak) step(err error, now time.Time, grace time.Duration) (streakStep, failStreak) {
	if err == nil {
		run := *s
		*s = failStreak{}
		if run.since.IsZero() {
			return streakQuiet, run
		}
		return streakRecovered, run
	}
	text := errClass(err)
	s.cycles++
	switch {
	case s.since.IsZero():
		s.since, s.last = now, text
		return streakFirst, *s
	case !s.warned && now.Sub(s.since) >= grace:
		s.warned, s.last = true, text
		return streakWarn, *s
	case text != s.last:
		s.last = text
		if s.warned {
			return streakWarn, *s
		}
		return streakChanged, *s
	}
	return streakQuiet, *s
}

// logSRV logs the outcome of the SRV lookup of a cycle (under c.mu). asked:
// SRV was queried at all (discovery.dns, discovery.port_name and a resolver
// that answers SRV). The end of a run is INFO only after a warning (a
// transient failure that was INFO ends at DEBUG).
func (c *Controller) logSRV(cfg *Config, asked bool, srvErr error, now time.Time) {
	const msg = "no instance names from SRV, discovering by addresses"
	grace := cfg.Poll.StaleAfter.D()
	switch step, run := c.srvLog.step(srvErr, now, grace); step {
	case streakRecovered:
		lvl := slog.LevelDebug
		if run.warned && asked {
			lvl = slog.LevelInfo
		}
		c.log.Log(context.Background(), lvl, "instance names from SRV again",
			"after", now.Sub(run.since).String(), "failed_cycles", run.cycles)
	case streakFirst:
		c.log.Info(msg, "error", srvErr, "warn_after", grace.String())
	case streakWarn:
		c.log.Warn(msg, "error", srvErr, "failing_for", now.Sub(run.since).String(), "failed_cycles", run.cycles)
	case streakChanged:
		c.log.Debug(msg, "error", srvErr, "failed_cycles", run.cycles)
	}
}

// logDiscovery logs the outcome of the address lookup of a cycle (under
// c.mu): derr — its error (nil — it answered), keep — the previous address
// list is kept (a DNS error other than "no such name"). The pattern of
// logSRV (#82): the first failure is INFO, a warning once it has lasted
// poll.stale_after (or for a new error after that), one INFO line when
// discovery answers again.
func (c *Controller) logDiscovery(cfg *Config, derr error, keep bool, now time.Time) {
	const msg = "instance discovery failed"
	grace := cfg.Poll.StaleAfter.D()
	switch step, run := c.discLog.step(derr, now, grace); step {
	case streakRecovered:
		c.log.Info("instance discovery answers again", "after", now.Sub(run.since).String(), "failed_cycles", run.cycles)
	case streakFirst:
		c.log.Info(msg, "error", derr, "keep_previous", keep, "warn_after", grace.String())
	case streakWarn:
		c.log.Warn(msg, "error", derr, "keep_previous", keep, "failing_for", now.Sub(run.since).String(), "failed_cycles", run.cycles)
	case streakChanged:
		c.log.Debug(msg, "error", derr, "keep_previous", keep, "failed_cycles", run.cycles)
	}
}

// Options are the controller's parameters.
type Options struct {
	ConfigPath string
	LogOutput  io.Writer
	Resolver   Resolver         // nil — net.DefaultResolver
	Client     *http.Client     // nil — our own, without a proxy from the environment
	Now        func() time.Time // nil — time.Now
	Version    string
	// SelfIPs: the addresses of this controller replica (to choose the
	// sending replica); nil — the interface addresses.
	SelfIPs func() []netip.Addr
	// AlertRootCAs: root certificates for the Bot API; nil — the system ones
	// (tests substitute their own).
	AlertRootCAs *x509.CertPool
	// Hostname: the name of this controller replica (the pod name); "" —
	// os.Hostname.
	Hostname string
	// Lang — the language from the -lang flag or WATARI_LANG ("" — not set:
	// "language" in the config decides).
	Lang i18n.Lang
	// ConfigMap — the ConfigMap the configuration file is mounted from,
	// "namespace/name" or "name" (the namespace of scaling.kubernetes, else
	// the ServiceAccount's); its key is the file's base name. Set: the
	// controller also watches it through the Kubernetes API and applies a
	// change within seconds instead of waiting for the kubelet to refresh
	// the file (configsource.go). "" — the file only.
	ConfigMap string
}

// Controller is a running controller.
type Controller struct {
	opt   Options
	log   *slog.Logger
	level *slog.LevelVar
	now   func() time.Time

	// regSlots — the slot limit suggested so far (StableRegisterSlots): it
	// only goes up while the controller runs (the operator keeps it across
	// restarts in the object's status).
	regSlotsMu sync.Mutex
	regSlots   int

	cfg        atomic.Pointer[Config]
	cfgApplied atomic.Pointer[appliedCfg] // hash and time of the active configuration
	// cfgMu serializes applying a configuration from its two sources (the
	// mounted file and the ConfigMap through the API) and guards the fields
	// below.
	cfgMu   sync.Mutex
	cfgHash [32]byte // the content last applied or refused, from either source
	// foreignCfgUID: the object_uid of another object's configuration last
	// refused (applyLocked), for the log.
	foreignCfgUID string
	fileHash      [32]byte // the content last read from the file
	cfgReadErr    string
	// apiSeen: recent contents the API has delivered (newest last). The
	// mounted file lags behind the API by up to a kubelet sync period, so
	// when the API stops answering, a file content the API has already
	// delivered is old news (or the active one) and is not applied again
	// from the file: that would step the configuration back until the file
	// catches up. (A content the watch never showed — two writes coalesced
	// by a relist — cannot be told from a new one; with the API down, such
	// a file is applied until the file catches up.)
	apiSeen [][32]byte
	// cfgKick wakes the poll loop after a configuration from the API was
	// applied (intervals, an immediate poll cycle).
	cfgKick    chan struct{}
	cfgSrc     *configSource // nil: no ConfigMap to watch
	replica    string        // the name of this replica (pod)
	reloadMu   sync.Mutex
	reloadErr  error    // why the last changed configuration was not applied; nil — applied
	cfgUnknown []string // keys of the active configuration this version does not know (under reloadMu)
	reloadAt   time.Time

	mu        sync.Mutex
	targets   map[string]*target
	disc      discoveryState
	srvLog    failStreak // for the log of SRV failures (logSRV)
	discLog   failStreak // for the log of discovery failures (logDiscovery)
	cycles    uint64
	lastCycle time.Time
	changed   chan struct{} // closed and replaced after every poll cycle
	verdict   string        // for logging verdict changes
	// answered: some instance has answered a poll since this process
	// started. Until then (within the startup window, see startupGrace)
	// failed polls say nothing about the instances yet.
	answered bool
	// healthySeen: some instance has reported a healthy tunnel since this
	// process started (the tunnels are past their first start).
	healthySeen bool
	// foreignHeld: the last cycle polled nothing because which instances
	// are this object's was not known yet (for the log).
	foreignHeld bool
	// foreignHeldAt: since when (for the log when it ends).
	foreignHeldAt time.Time
	// okSeen: the verdict has been ok since this process started: the
	// egress is past its first start (startPhase).
	okSeen bool
	// foreignSeen: instance addresses of another object of the same name
	// already logged (foreign.go).
	foreignSeen map[string]bool
	// startupRetries: the delays of the quick re-polls after start while no
	// instance has answered yet (tests shorten them).
	startupRetries []time.Duration
	// pollTimeoutFloor is the least time a poll of an instance (or of the
	// other replicas) waits for an answer: zero in production, where
	// poll.timeout applies as configured; tests set it so that a local fake
	// answering slowly on a loaded machine does not count as "not answering"
	// (tests that exercise the timeout leave it zero).
	pollTimeoutFloor time.Duration
	// foreignWait: how long the first poll cycle waits for the lists that
	// tell which instance pods are another object's (foreignWait; tests
	// shorten it).
	foreignWait time.Duration

	started  time.Time
	metrics  *metrics
	waiters  atomic.Int64 // /check requests waiting now
	alert    *alerter
	intro    introTracker // servers being introduced (introduce.go)
	conns    *connTracker // connection statistics windows (connstats.go)
	acc      *accountsManager
	scale    *scaler
	replicas *replicaSync

	addr atomic.Value // the actual address of the service port
	srv  *http.Server
	// The metrics port (metrics_listen); nil and "": not set.
	metricsAddr atomic.Value
	metricsSrv  *http.Server
	stop        context.CancelFunc
	loopDone    chan struct{}
}

// New reads the configuration.
func New(o Options) (*Controller, error) {
	if o.LogOutput == nil {
		o.LogOutput = os.Stdout
	}
	if o.Resolver == nil {
		o.Resolver = net.DefaultResolver
	}
	if o.Client == nil {
		o.Client = &http.Client{Transport: &http.Transport{
			Proxy:               nil, // instances are inside the cluster, HTTP_PROXY from the environment is not wanted
			DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			MaxIdleConnsPerHost: 1,
			IdleConnTimeout:     time.Minute,
		}}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Version == "" {
		o.Version = "dev"
	}
	data, err := os.ReadFile(o.ConfigPath)
	if err != nil {
		return nil, i18n.Wrap(err, "report.config.read")
	}
	// Tolerant: a file written for a newer version (an upgrade in progress)
	// must not keep this one from starting.
	cfg, unknown, err := ParseConfigTolerant(data)
	if err != nil {
		return nil, err
	}
	level := new(slog.LevelVar)
	level.Set(parseLevel(cfg.LogLevel))
	c := &Controller{
		opt:     o,
		log:     slog.New(slog.NewJSONHandler(o.LogOutput, &slog.HandlerOptions{Level: level})).With("component", "controller"),
		level:   level,
		now:     o.Now,
		cfgHash: sha256.Sum256(data),
		targets: map[string]*target{}, foreignSeen: map[string]bool{},
		cfgKick: make(chan struct{}, 1),
		changed: make(chan struct{}),
		conns:   newConnTracker(o.Now()),

		startupRetries: []time.Duration{time.Second, 2 * time.Second},
		foreignWait:    foreignWait,
	}
	c.fileHash = c.cfgHash
	c.cfg.Store(cfg)
	c.cfgApplied.Store(&appliedCfg{hash: hashText(c.cfgHash), at: o.Now()})
	c.setUnknownKeys(unknown)
	c.replica = o.Hostname
	if c.replica == "" {
		c.replica, _ = os.Hostname()
	}
	if !fromSafe(c.replica) {
		c.replica = ""
	}
	c.alert = newAlerter(c)
	c.acc = newAccountsManager(c)
	c.scale = newScaler(c)
	c.replicas = newReplicaSync(c)
	c.metrics = newMetrics(c)
	c.metrics.register(c, c.metrics.reg)
	if o.ConfigMap != "" {
		src, err := newConfigSource(c, o.ConfigMap, filepath.Base(o.ConfigPath), cfg)
		if err != nil {
			return nil, err
		}
		c.cfgSrc = src
	}
	return c, nil
}

func parseLevel(s string) slog.Level {
	switch s {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	}
	return slog.LevelInfo
}

// Addr is the actual address of the service port (after Start).
func (c *Controller) Addr() string {
	s, _ := c.addr.Load().(string)
	return s
}

// MetricsAddr is the actual address of the metrics port (after Start; "":
// metrics_listen is not set).
func (c *Controller) MetricsAddr() string {
	s, _ := c.metricsAddr.Load().(string)
	return s
}

// Start opens the service port and starts polling in the background.
func (c *Controller) Start() error {
	c.started = c.now()
	c.conns.setStarted(c.started)
	cfg := c.cfg.Load()
	ls, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	c.addr.Store(ls.Addr().String())
	// The metrics port: only GET /metrics, none of the service endpoints.
	if cfg.MetricsListen != "" {
		mls, err := net.Listen("tcp", cfg.MetricsListen)
		if err != nil {
			_ = ls.Close()
			return fmt.Errorf("metrics_listen: %w", err)
		}
		c.metricsAddr.Store(mls.Addr().String())
		c.metricsSrv = admin.MetricsServer(c.metrics.reg)
		go func() { _ = c.metricsSrv.Serve(mls) }()
	}
	// No WriteTimeout: /check?wait= holds the answer up to check.max_wait.
	c.srv = &http.Server{Handler: c.Handler(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 2 * time.Minute}
	go func() { _ = c.srv.Serve(ls) }()
	c.log.Info("controller started", "version", c.opt.Version, "listen", c.Addr(), "metrics_listen", c.MetricsAddr(),
		"expected_instances", cfg.ExpectedInstances, "discovery", discoveryMode(cfg), "scaling", scalingMode(cfg))

	ctx, cancel := context.WithCancel(context.Background())
	c.stop = cancel
	c.loopDone = make(chan struct{})
	alertDone := make(chan struct{})
	go func() {
		defer close(alertDone)
		c.alert.run(ctx)
	}()
	accDone := make(chan struct{})
	go func() {
		defer close(accDone)
		c.acc.run(ctx)
	}()
	scaleDone := make(chan struct{})
	go func() {
		defer close(scaleDone)
		c.scale.run(ctx)
	}()
	replicasDone := make(chan struct{})
	go func() {
		defer close(replicasDone)
		c.replicas.run(ctx)
	}()
	srcDone := make(chan struct{})
	go func() {
		defer close(srcDone)
		if c.cfgSrc != nil {
			c.cfgSrc.run(ctx)
		}
	}()
	go func() {
		defer close(c.loopDone)
		c.loop(ctx)
		<-alertDone
		<-accDone
		<-scaleDone
		<-replicasDone
		<-srcDone
	}()
	return nil
}

// Shutdown stops polling and the service port.
func (c *Controller) Shutdown(ctx context.Context) {
	c.stop()
	<-c.loopDone
	_ = c.srv.Shutdown(ctx)
	if c.metricsSrv != nil {
		_ = c.metricsSrv.Shutdown(ctx)
	}
	c.log.Info("controller stopped")
}

// Run runs the controller until ctx is cancelled.
func Run(ctx context.Context, o Options) error {
	c, err := New(o)
	if err != nil {
		return err
	}
	if err := c.Start(); err != nil {
		return err
	}
	<-ctx.Done()
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.Shutdown(sctx)
	return nil
}

// cycleState returns how many poll cycles have completed and when the last one did.
func (c *Controller) cycleState() (uint64, time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cycles, c.lastCycle
}

// stalledFor returns how long the poll cycle has not completed, if longer
// than poll.unknown_after (0 — within the threshold). Before the first cycle
// it counts from the start.
func (c *Controller) stalledFor(now time.Time) time.Duration {
	cycles, last := c.cycleState()
	ref := last
	if cycles == 0 {
		ref = c.started
	}
	if d := now.Sub(ref); d > c.cfg.Load().Poll.UnknownAfter.D() {
		return d
	}
	return 0
}

func scalingMode(cfg *Config) string {
	if cfg.Scaling == nil {
		return "none"
	}
	return cfg.Scaling.describe()
}

func discoveryMode(cfg *Config) string {
	if cfg.Discovery.DNS != "" {
		return "dns"
	}
	return "static"
}

// startupGrace is the startup window: how long after its start a controller
// that has not had a single answer from any instance reports "unknown, still
// collecting" instead of "no instance is answering". It is poll.stale_after:
// an instance that used to answer is given the same time before it counts
// as unreachable.
func startupGrace(cfg *Config) time.Duration { return cfg.Poll.StaleAfter.D() }

// awaitingFirstAnswer reports whether the controller is in the startup
// window with instances to poll and not a single answer yet.
func (c *Controller) awaitingFirstAnswer() bool {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.answered || now.Sub(c.started) > startupGrace(c.cfg.Load()) {
		return false
	}
	for _, t := range c.targets {
		if t.inDiscovery {
			return true
		}
	}
	return false
}

// loop polls at once and every poll.interval; reloads the configuration
// file every reload.interval; polls at once after a configuration from the
// API was applied.
//
// Right after the start the first poll may fail for every instance although
// they are fine (the network has not admitted the new controller pod yet,
// for example a NetworkPolicy that selects it by labels). So while no
// instance has answered yet, the poll is repeated after startupRetries
// instead of a whole interval; after that the usual pace applies.
func (c *Controller) loop(ctx context.Context) {
	cfg := c.cfg.Load()
	pollEvery, reloadEvery := cfg.Poll.Interval.D(), cfg.Reload.Interval.D()
	pollT, reloadT := time.NewTicker(pollEvery), time.NewTicker(reloadEvery)
	defer pollT.Stop()
	defer reloadT.Stop()
	retries := c.startupRetries
	var quick <-chan time.Time
	arm := func() {
		quick = nil
		if len(retries) > 0 && c.awaitingFirstAnswer() {
			c.log.Info("no instance has answered since the start, polling again soon", "after", retries[0].String())
			quick = time.After(retries[0])
			retries = retries[1:]
		}
	}
	c.cycle(ctx)
	arm()
	for {
		select {
		case <-ctx.Done():
			return
		case <-quick:
			c.cycle(ctx)
			arm()
		case <-pollT.C:
			c.cycle(ctx)
		case <-reloadT.C:
			c.reloadOnce()
		case <-c.cfgKick:
			c.cycle(ctx)
		}
		cfg = c.cfg.Load()
		if iv := cfg.Poll.Interval.D(); iv != pollEvery {
			pollEvery = iv
			pollT.Reset(iv)
		}
		if iv := cfg.Reload.Interval.D(); iv != reloadEvery {
			reloadEvery = iv
			reloadT.Reset(iv)
		}
	}
}

// discover returns the instance addresses (and pod names, if SRV gave them).
// A DNS error other than "no such name" keeps the previous list (ok=false):
// a DNS failure must not "erase" instances. srvErr tells why there are no
// names from SRV.
func (c *Controller) discover(ctx context.Context, cfg *Config) (list []discovered, ok bool, srvErr error, err error) {
	if cfg.Discovery.DNS == "" {
		for _, a := range cfg.Discovery.Static {
			list = append(list, discovered{addr: a})
		}
		return list, true, nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, cfg.Poll.Timeout.D())
	defer cancel()
	port := strconv.Itoa(cfg.Discovery.Port)
	if cfg.Discovery.PortName != "" {
		if sr, isSRV := c.opt.Resolver.(SRVResolver); isSRV {
			list, err := c.discoverSRV(ctx, sr, cfg, port)
			if err == nil {
				return list, true, nil, nil
			}
			srvErr = err
		}
	}
	ips, err := c.opt.Resolver.LookupHost(ctx, cfg.Discovery.DNS)
	if err != nil {
		var de *net.DNSError
		if errors.As(err, &de) && de.IsNotFound {
			// No such name: the headless Service has no instances at all.
			return nil, true, srvErr, err
		}
		return nil, false, srvErr, err
	}
	for _, ip := range ips {
		list = append(list, discovered{addr: net.JoinHostPort(ip, port)})
	}
	return compactDiscovered(list), true, srvErr, nil
}

// srvAsked: discovery queries SRV records (see discover).
func (c *Controller) srvAsked(cfg *Config) bool {
	_, isSRV := c.opt.Resolver.(SRVResolver)
	return cfg.Discovery.DNS != "" && cfg.Discovery.PortName != "" && isSRV
}

// discoverSRV returns addresses and pod names from the SRV records of the
// headless Service: _<port_name>._tcp.<dns> → <pod>.<service>… → address.
// Any failure (no records, a target did not resolve) is an error: discovery
// then goes by A/AAAA without names rather than with some of the instances.
func (c *Controller) discoverSRV(ctx context.Context, sr SRVResolver, cfg *Config, port string) ([]discovered, error) {
	_, srvs, err := sr.LookupSRV(ctx, cfg.Discovery.PortName, "tcp", cfg.Discovery.DNS)
	if err != nil {
		return nil, fmt.Errorf("SRV: %w", err)
	}
	if len(srvs) == 0 {
		return nil, i18n.Errorf("report.discovery.srv_none")
	}
	var list []discovered
	for _, r := range srvs {
		ips, err := c.opt.Resolver.LookupHost(ctx, r.Target)
		if err != nil {
			return nil, i18n.Wrap(err, "report.discovery.srv_address", "target", r.Target)
		}
		for _, ip := range ips {
			list = append(list, discovered{addr: net.JoinHostPort(ip, port), name: podName(r.Target, ip)})
		}
	}
	return compactDiscovered(list), nil
}

// podName is the pod name from an SRV target (the first label). For a pod
// without a hostname (not a StatefulSet) the target is the address with
// dashes (10-42-0-7.…): that is not a name.
func podName(target, ip string) string {
	label, _, _ := strings.Cut(strings.TrimSuffix(target, "."), ".")
	dashed := strings.NewReplacer(".", "-", ":", "-").Replace(ip)
	if label == dashed || !nameRe.MatchString(label) {
		return ""
	}
	return label
}

// compactDiscovered sorts by address in ascending order without repeats.
func compactDiscovered(list []discovered) []discovered {
	slices.SortFunc(list, func(a, b discovered) int { return strings.Compare(a.addr, b.addr) })
	return slices.CompactFunc(list, func(a, b discovered) bool { return a.addr == b.addr })
}

type pollResult struct {
	addr string
	st   *instanceStatus
	err  error
	at   time.Time
}

// changedCh — the channel closed when the next poll cycle finishes. A
// waiter keeps it until it fires (and only then takes the next one), so
// that a cycle finishing while the waiter is busy is not lost.
func (c *Controller) changedCh() chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.changed
}

// cycle is one cycle: discovery, polling all addresses in parallel, state
// update, waking up waiting /check requests.
func (c *Controller) cycle(ctx context.Context) {
	cfg := c.cfg.Load()
	found, dok, srvErr, derr := c.discover(ctx, cfg)
	foreign, verified := c.foreignIPs(ctx, cfg)
	now := c.now()

	c.mu.Lock()
	c.disc.lastRun = now
	if ctx.Err() == nil { // a lookup cut short by the shutdown says nothing about DNS
		c.logSRV(cfg, c.srvAsked(cfg), srvErr, now)
		c.logDiscovery(cfg, derr, !dok, now)
	}
	c.disc.srvErr = srvErr
	if derr != nil {
		c.disc.err, c.disc.errAt = derr.Error(), now
	} else {
		c.disc.err = ""
	}
	if dok && len(found) > 0 {
		c.disc.found = true
	}
	if dok {
		c.disc.addrs = c.disc.addrs[:0:0]
		for _, d := range found {
			c.disc.addrs = append(c.disc.addrs, d.addr)
		}
		c.applyDiscovery(c.dropForeign(found, foreign), now)
	}
	list := make([]string, 0, len(c.targets))
	for a := range c.targets {
		list = append(list, a)
	}
	// byStart: which instances are this object's is not known from the
	// lists yet, but the object's creation time is: an answer is taken
	// only from an instance that started at or after it (foreign.go).
	created := cfg.ObjectCreated
	byStart := !verified && !created.IsZero()
	switch {
	case byStart:
		if !c.foreignHeld {
			c.foreignHeld, c.foreignHeldAt = true, now
			c.log.Info("pod lists not taken yet: taking the answers of instances started after the object was created",
				"addresses", len(c.targets), "object_created", created)
		}
	case !verified:
		// Which instances are this object's is not known yet: an answer
		// now may be a deleted object's pod (same name, terminating), and
		// what it says would stay (its healthy tunnel, its readiness). The
		// instances are polled once that is known (foreign.go).
		list = list[:0]
		if !c.foreignHeld {
			c.foreignHeld, c.foreignHeldAt = true, now
			c.log.Info("instances not polled until the pod lists tell which are this object's", "addresses", len(c.targets))
		}
	case c.foreignHeld:
		c.foreignHeld = false
		c.log.Info("which instances are this object's is known (pod lists, or the startup window is over): every instance found is polled",
			"after", now.Sub(c.foreignHeldAt).String())
	}
	c.mu.Unlock()

	results := make([]pollResult, len(list))
	var wg sync.WaitGroup
	for i, a := range list {
		wg.Go(func() {
			st, err := c.poll(ctx, cfg, a)
			results[i] = pollResult{addr: a, st: st, err: err, at: c.now()}
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return
	}
	// Read before c.mu: the two locks are never held together.
	stop := c.scale.stopping(cfg, c.now())

	c.mu.Lock()
	for _, r := range results {
		if byStart && !c.startedOurs(r, created) {
			continue
		}
		c.applyResult(r, stop)
	}
	c.prune(cfg, c.now())
	c.cycles++
	c.lastCycle = c.now()
	close(c.changed)
	c.changed = make(chan struct{})
	c.mu.Unlock()

	rep := c.Report()
	c.intro.observe(cfg, &rep, c.now())
	c.scale.setHealth(healthOf(&rep, c.now()))
	c.alert.observe(rep, c.now())
	c.metrics.observeCycle(results)
	c.mu.Lock()
	prev := c.verdict
	c.verdict = rep.Verdict
	if rep.Verdict == VerdictOK {
		c.okSeen = true
	}
	c.mu.Unlock()
	if prev != rep.Verdict {
		lvl := slog.LevelInfo
		if rep.Verdict != VerdictOK && (prev != "" || rep.Verdict != VerdictUnknown) && !controllerStarting(&rep) {
			// The first verdict of a controller that does not know the
			// state yet is no warning, and neither is a change into "I have
			// just started and do not know yet" (#84: ok → unknown,
			// lists_pending, when an instance of a planned rollout begins
			// to stop before the lists are read). What the controller
			// finds once it knows is a warning as before.
			lvl = slog.LevelWarn
		}
		reason := rep.Reason
		if rep.Lang() != i18n.Default {
			// Logs are English whatever the controller language is.
			reason = c.ReportIn(i18n.Default).Reason
		}
		c.log.Log(ctx, lvl, "verdict changed", "from", prev, "to", rep.Verdict, "reason", reason)
	}
}

// applyDiscovery reconciles the address set with the known one (under c.mu).
// The pod name from SRV is remembered; if it is missing this time (SRV did
// not answer), the previous one stays.
func (c *Controller) applyDiscovery(found []discovered, now time.Time) {
	in := make(map[string]bool, len(found))
	for _, d := range found {
		in[d.addr] = true
		t, ok := c.targets[d.addr]
		if !ok {
			c.targets[d.addr] = &target{addr: d.addr, dnsName: d.name, inDiscovery: true, firstSeen: now}
			c.log.Info("new instance address", "address", d.addr, "dns_name", d.name)
			continue
		}
		t.inDiscovery, t.goneSince = true, time.Time{}
		if d.name != "" {
			t.dnsName = d.name
		}
	}
	for a, t := range c.targets {
		if !in[a] && t.inDiscovery {
			t.inDiscovery, t.goneSince = false, now
			c.log.Info("address dropped out of discovery", "address", a, "instance", t.displayName())
		}
	}
}

// applyResult takes the result of a poll (under c.mu). A failed poll of an
// instance that is not expected to answer (stop: a rollout replaces it, its
// pod is terminating or gone; or it said it was stopping) is logged at info
// level with why, others as a warning (#72).
func (c *Controller) applyResult(r pollResult, stop stoppingView) {
	t, ok := c.targets[r.addr]
	if !ok {
		return
	}
	t.lastAttempt = r.at
	if r.err != nil {
		if t.pollErr == nil {
			why := stop.why(r.addr)
			if why == "" && t.status != nil && t.status.Stopping {
				why = "it said it was stopping"
			}
			if why != "" {
				c.log.Info("instance poll failed", "address", r.addr, "instance", t.displayName(), "error", r.err, "stopping", why)
			} else {
				c.log.Warn("instance poll failed", "address", r.addr, "instance", t.displayName(), "error", r.err)
			}
		}
		t.pollErr, t.pollErrAt = r.err, r.at
		return
	}
	if t.pollErr != nil {
		c.log.Info("instance answers again", "address", r.addr, "instance", r.st.Instance)
	}
	t.pollErr, t.pollErrAt = nil, time.Time{}
	t.lastOK, t.status, t.name = r.at, r.st, r.st.Instance
	c.answered = true
	if !c.healthySeen && hasHealthyTunnel(r.st) {
		c.healthySeen = true
	}
	c.conns.observe(r.st, r.at)
}

// hasHealthyTunnel reports whether the instance's answer shows a healthy
// tunnel now.
func hasHealthyTunnel(st *instanceStatus) bool {
	if st.Ready {
		return true
	}
	for _, u := range st.Upstreams {
		if u.Healthy {
			return true
		}
	}
	return false
}

// prune removes addresses that no longer need to be shown (under c.mu):
//   - an address gone from discovery without a single successful answer —
//     at once;
//   - a gone address whose name is already in discovery with another
//     address (the pod was recreated with a new address) — at once;
//   - a gone address — after poll.forget_after.
//
// If one name answers from two addresses in discovery, the fresher one is
// shown (the duplicate is dropped in the report, not here).
func (c *Controller) prune(cfg *Config, now time.Time) {
	live := map[string]bool{}
	for _, t := range c.targets {
		if n := t.displayName(); t.inDiscovery && n != "" {
			live[n] = true
		}
	}
	for a, t := range c.targets {
		if t.inDiscovery {
			continue
		}
		if t.status == nil || live[t.displayName()] || now.Sub(t.goneSince) > cfg.Poll.ForgetAfter.D() {
			delete(c.targets, a)
		}
	}
}

// poll requests /status of one instance.
func (c *Controller) poll(ctx context.Context, cfg *Config, addr string) (*instanceStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, max(cfg.Poll.Timeout.D(), c.pollTimeoutFloor))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/status", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "watari-controller/"+c.opt.Version)
	resp, err := c.opt.Client.Do(req)
	if err != nil {
		return nil, shortErr(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxStatusBytes))
		return nil, i18n.Errorf("report.poll.http_status", "code", resp.StatusCode)
	}
	var st instanceStatus
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxStatusBytes)).Decode(&st); err != nil {
		return nil, i18n.Wrap(err, "report.poll.decode")
	}
	if !nameRe.MatchString(st.Instance) {
		return nil, i18n.Errorf("report.poll.no_name", "instance", strconv.Quote(truncate(st.Instance, 64)))
	}
	return &st, nil
}

// shortErr strips the repeated method and address from an HTTP client error
// (the address is in the report anyway).
func shortErr(err error) error {
	var ue interface{ Unwrap() error }
	if errors.As(err, &ue) {
		if inner := ue.Unwrap(); inner != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return i18n.Errorf("report.poll.timeout")
			}
			return inner
		}
	}
	return err
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// reloadOnce re-reads the configuration file; an invalid one is not applied.
// While the API delivers the ConfigMap, the file is not read at all: it only
// lags behind the API (the kubelet refreshes it a minute or more later and
// may show a content the API has already superseded). Otherwise a content
// of the file that the API has already delivered is not applied again (see
// apiSeen).
func (c *Controller) reloadOnce() {
	if c.cfgSrc != nil && c.cfgSrc.serving() {
		return
	}
	data, err := os.ReadFile(c.opt.ConfigPath)
	c.cfgMu.Lock()
	defer c.cfgMu.Unlock()
	if err != nil {
		if err.Error() != c.cfgReadErr {
			c.cfgReadErr = err.Error()
			c.recordReload(i18n.Wrap(err, "report.config.reread"))
		}
		return
	}
	c.cfgReadErr = ""
	h := sha256.Sum256(data)
	if h == c.fileHash {
		return
	}
	c.fileHash = h
	if slices.Contains(c.apiSeen, h) {
		return
	}
	c.applyLocked(data, h, cfgSourceFile)
}

// Where an applied configuration came from (the log field "source").
const (
	cfgSourceFile = "file"
	cfgSourceAPI  = "api"
)

// apiSeenMax is how many recent contents from the API are remembered.
const apiSeenMax = 16

// applyFromAPI applies the configuration the API has delivered (the content
// of the ConfigMap key). The same rules as for the file: an unchanged
// content is not parsed again, an invalid one is refused and the previous
// configuration stays in effect.
func (c *Controller) applyFromAPI(data []byte) {
	h := sha256.Sum256(data)
	c.cfgMu.Lock()
	if i := slices.Index(c.apiSeen, h); i >= 0 {
		c.apiSeen = slices.Delete(c.apiSeen, i, i+1)
	}
	c.apiSeen = append(c.apiSeen, h)
	if len(c.apiSeen) > apiSeenMax {
		c.apiSeen = slices.Delete(c.apiSeen, 0, len(c.apiSeen)-apiSeenMax)
	}
	applied := c.applyLocked(data, h, cfgSourceAPI)
	c.cfgMu.Unlock()
	if applied {
		// Act on it now rather than at the next tick of every loop.
		select {
		case c.cfgKick <- struct{}{}:
		default:
		}
		c.scale.poke()
		c.acc.poke()
	}
}

// applyLocked parses and applies a configuration whose content differs from
// the last one applied or refused (under cfgMu). It reports whether the
// active configuration was replaced.
func (c *Controller) applyLocked(data []byte, h [32]byte, source string) bool {
	if h == c.cfgHash {
		return false
	}
	c.cfgHash = h
	next, unknown, err := ParseConfigTolerant(data)
	if err != nil {
		c.recordReload(err)
		return false
	}
	cur := c.cfg.Load()
	if cur.ObjectUID != "" && next.ObjectUID != "" && next.ObjectUID != cur.ObjectUID {
		// The configuration of another object of the same name: this
		// controller's object was deleted and created again, and the new
		// object's ConfigMap (same name) reaches this pod while it
		// terminates. Taken, it would make this pod — with the previous
		// object's client key still mounted, and its decommission lifted —
		// act and report as the new object's controller (registering slots
		// under the previous key). It stays the previous object's: the
		// operator ignores its answers, and the pod goes with that object.
		if c.foreignCfgUID != next.ObjectUID {
			c.foreignCfgUID = next.ObjectUID
			c.log.Warn("configuration of another object of the same name (re-created); not applied: this controller serves its own object until it stops",
				"source", source, "object_uid", cur.ObjectUID, "configuration_object_uid", next.ObjectUID)
		}
		return false
	}
	c.setUnknownKeys(unknown)
	if cur.Listen != next.Listen {
		c.log.Warn("listen changed; it takes effect after a restart")
	}
	if cur.MetricsListen != next.MetricsListen {
		c.log.Warn("metrics_listen changed; it takes effect after a restart")
	}
	c.cfg.Store(next)
	c.cfgApplied.Store(&appliedCfg{hash: hashText(h), at: c.now()})
	c.level.Set(parseLevel(next.LogLevel))
	c.recordReload(nil)
	c.log.Info("configuration applied", "source", source, "hash", hashText(h), "expected_instances", next.ExpectedInstances,
		"discovery", discoveryMode(next), "scaling", scalingMode(next))
	return true
}

// setUnknownKeys remembers the keys of the active configuration that this
// version does not know (they are skipped) and warns about them: once per
// content of the file, since the file is parsed only when it changes.
func (c *Controller) setUnknownKeys(keys []string) {
	c.reloadMu.Lock()
	c.cfgUnknown = keys
	c.reloadMu.Unlock()
	if len(keys) > 0 {
		c.log.Warn("configuration has keys this version does not know; they are ignored, the rest is applied (written for a newer version?)",
			"unknown_keys", keys, "version", c.opt.Version)
	}
}

// appliedCfg is the active configuration: the file hash and when it was applied.
type appliedCfg struct {
	hash string
	at   time.Time
}

// appliedConfig returns the file hash of the active configuration
// ("sha256:…") and when it was applied.
func (c *Controller) appliedConfig() (string, time.Time) {
	a := c.cfgApplied.Load()
	return a.hash, a.at.UTC()
}

func (c *Controller) recordReload(err error) {
	c.reloadMu.Lock()
	c.reloadAt = c.now()
	c.reloadErr = err
	c.reloadMu.Unlock()
	c.metrics.observeReload(err)
	if err != nil {
		c.log.Error("configuration not applied, the previous one stays in effect", "error", err)
	}
}
