// Package app assembles the service: configuration, tunnel pool, proxy,
// service port and reload on the fly.
//
// Language: the instance language is i18n.ServiceLang(cfg.Language)
// (WATARI_LANG, set from -lang by the command line, then "language" in the
// configuration, then English), re-read after every reload. /status and the
// PUT /v1/tunnels/{upstream} errors are rendered in the request language
// (?lang=, Accept-Language), falling back to the instance language.
package app

import (
	"context"
	"crypto/sha256"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/ifZenElse-team/watari/internal/admin"
	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/managed"
	"github.com/ifZenElse-team/watari/internal/metricnames"
	"github.com/ifZenElse-team/watari/internal/notify"
	"github.com/ifZenElse-team/watari/internal/proxy"
	"github.com/ifZenElse-team/watari/internal/upstream"
)

// Version is the build version (set with -ldflags).
var Version = "dev"

// Options are the start parameters.
type Options struct {
	ConfigPath string
	LogOutput  io.Writer              // nil — stdout
	Getenv     func(string) string    // nil — os.Getenv
	Hostname   func() (string, error) // nil — os.Hostname
	Backend    upstream.Backend       // nil — AmneziaWG
	Registry   *prometheus.Registry   // nil — a new one
	Resolver   upstream.Resolver      // server names; nil — the system resolver
}

// App is the running service.
type App struct {
	opt      Options
	log      *slog.Logger
	level    *slog.LevelVar
	instance string
	node     string // the cluster node ($WATARI_NODE from the downward API spec.nodeName)
	reg      *prometheus.Registry
	pool     *upstream.Pool
	proxy    *proxy.Server
	admin    *http.Server
	metrics  *http.Server // the metrics port (nil: listen.metrics is not set)
	notifier *notify.Notifier
	stopNote context.CancelFunc
	noteDone chan struct{}

	cfg        atomic.Pointer[config.Config]
	cfgHash    [32]byte
	cfgReadErr string
	cfgHashErr error    // the outcome of parsing the content with hash cfgHash (nil — applied)
	cfgUnknown []string // keys of the active configuration this version does not know (under reloadMu)
	keyHashes  map[string][32]byte

	addrMu sync.Mutex
	addrs  map[string]string

	started      time.Time
	shutdownOnce sync.Once
	ready        atomic.Bool
	stopping     atomic.Bool
	stopLoop     context.CancelFunc
	loopDone     chan struct{}

	// Reload state, per source: config (the configuration file) and tunnel
	// (the key files). The overall "ok" means both are ok: a successful key
	// change does not mask a broken configuration and vice versa.
	reloadMu sync.Mutex
	reloads  map[string]*reloadState

	mReloads   *prometheus.CounterVec
	mReloadOK  prometheus.Gauge
	mReloadSrc *prometheus.GaugeVec
	mReloadTS  prometheus.Gauge
	mBuildInfo *prometheus.GaugeVec

	// Managed upstreams: keys and parameters from the controller; kick —
	// reload now (parameters arrived).
	managed  *managed.Store
	kick     chan struct{}
	mManaged *managedMetrics
}

// Reload sources.
const (
	reloadConfig = "config" // the configuration file
	reloadTunnel = "tunnel" // the key files
)

// reloadState is the last reload of one source.
type reloadState struct {
	at  time.Time
	err error // nil — applied
}

// New reads the configuration and determines the instance name. A broken
// configuration at start is an error (there is nothing to work with).
func New(o Options) (*App, error) {
	if o.LogOutput == nil {
		o.LogOutput = os.Stdout
	}
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.Hostname == nil {
		o.Hostname = os.Hostname
	}
	if o.Backend == nil {
		o.Backend = awgBackend{}
	}
	if o.Registry == nil {
		o.Registry = prometheus.NewRegistry()
		o.Registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	}
	data, err := os.ReadFile(o.ConfigPath)
	if err != nil {
		return nil, i18n.Wrap(err, "config.read")
	}
	// Tolerant: a file written for a newer version (an upgrade in progress)
	// must not keep this one from starting.
	cfg, unknown, err := config.ParseTolerant(data)
	if err != nil {
		return nil, err
	}
	inst, err := config.ResolveInstance(cfg.Instance, o.Getenv, o.Hostname)
	if err != nil {
		return nil, err
	}
	level := new(slog.LevelVar)
	level.Set(parseLevel(cfg.LogLevel))
	log := slog.New(slog.NewJSONHandler(o.LogOutput, &slog.HandlerOptions{Level: level})).With("instance", inst)

	a := &App{
		opt:       o,
		log:       log,
		level:     level,
		instance:  inst,
		node:      o.Getenv("WATARI_NODE"),
		reg:       o.Registry,
		cfgHash:   sha256.Sum256(data),
		keyHashes: map[string][32]byte{},
		addrs:     map[string]string{},
		reloads:   map[string]*reloadState{reloadConfig: {}, reloadTunnel: {}},
		kick:      make(chan struct{}, 1),
	}
	a.setUnknownKeys(unknown)
	a.managed = managed.New(managed.Options{Dir: cfg.Managed.StateDir, Log: log.With("component", "managed")})
	a.cfg.Store(cfg)
	a.newMetrics(a.reg)
	a.mReloadSrc.WithLabelValues(reloadConfig).Set(1)
	a.mReloadSrc.WithLabelValues(reloadTunnel).Set(1)
	a.mBuildInfo.WithLabelValues(Version, inst).Set(1)
	a.mReloadOK.Set(1)
	return a, nil
}

// newMetrics creates the instance's own metrics and registers them with reg
// (the pool's, the proxy's and the notifier's are registered by Run).
func (a *App) newMetrics(reg prometheus.Registerer) {
	a.mReloads = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "watari_config_reloads_total",
		Help: "Reloads: source=config (the configuration file) or tunnel (the key files), result=success|error.",
	}, []string{"source", "result"})
	a.mReloadOK = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "watari_config_last_reload_success",
		Help: "Reload is ok (1/0): both the configuration and the key files were applied without errors.",
	})
	a.mReloadSrc = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "watari_config_reload_source_success",
		Help: "The last reload of the source was applied without errors (1/0): source=config or tunnel.",
	}, []string{"source"})
	a.mReloadTS = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "watari_config_last_reload_timestamp_seconds",
		Help: "Time of the last reload (Unix).",
	})
	a.mBuildInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "watari_build_info",
		Help: "Build version and instance name.",
	}, []string{"version", "instance"})
	reg.MustRegister(a.mReloads, a.mReloadOK, a.mReloadSrc, a.mReloadTS, a.mBuildInfo)
	a.mManaged = newManagedMetrics(reg)
	if a.node != "" {
		nodeInfo := prometheus.NewGauge(prometheus.GaugeOpts{
			Name:        "watari_instance_node_info",
			Help:        "The cluster node the instance runs on (the value is always 1).",
			ConstLabels: prometheus.Labels{"instance": a.instance, "node": a.node},
		})
		nodeInfo.Set(1)
		reg.MustRegister(nodeInfo)
	}
}

// MetricNames returns the names of the metrics an instance registers (for
// the dashboard and alert tests), from the constructors New and Run use.
func MetricNames() []string {
	var r metricnames.Recorder
	r.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	a := &App{instance: "x", node: "x"}
	a.newMetrics(&r)
	notify.New(config.Notify{}, notify.Options{Registerer: &r})
	r.MustRegister(upstream.NewCollector(nil))
	proxy.RegisterMetrics(&r)
	return r.Names()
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

// Instance is the instance name.
func (a *App) Instance() string { return a.instance }

// Addr is the actual listener address: "http", "socks5", "admin".
func (a *App) Addr(kind string) string {
	a.addrMu.Lock()
	defer a.addrMu.Unlock()
	return a.addrs[kind]
}

// Start brings up the tunnels and listeners and returns; the work goes on in
// the background.
func (a *App) Start(ctx context.Context) error {
	a.started = time.Now()
	cfg := a.cfg.Load()
	a.log.Info("starting", "version", Version, "language", string(cfg.Lang()), "upstreams", len(cfg.Upstreams), "policy", cfg.Selection.Policy)

	a.pool = upstream.NewPool(a.opt.Backend, a.log)
	a.pool.SetResolver(a.opt.Resolver)
	a.pool.SetOnChange(a.readinessChanged)
	// Notifications: sent through the same pool (a healthy tunnel), in their own goroutine.
	a.notifier = notify.New(cfg.Notify, notify.Options{
		Instance:   a.instance,
		Version:    Version,
		Dial:       a.pool.Dial,
		Healthy:    func() bool { return a.pool.HealthyCount() > 0 },
		Log:        a.log.With("component", "notify"),
		Registerer: a.reg,
		Lang:       a.lang,
	})
	a.pool.SetOnInfo(func(i upstream.Info) {
		switch i.Kind {
		case upstream.InfoEndpointChanged:
			a.notifier.EndpointChanged(i.Upstream, i.Host, i.From, i.To, i.Reason, i.At)
		case upstream.InfoExitChanged:
			a.notifier.ExitChanged(i.Upstream, i.From, i.To, i.Country, i.At)
		}
	})
	a.pool.SetOnEvent(func(e upstream.Event) {
		if e.Removed {
			a.notifier.Removed(e.Upstream)
			return
		}
		a.notifier.Upstream(e.Upstream, e.Healthy, e.At, e.ErrorMsg.In(a.notifier.Lang()))
	})
	noteCtx, noteCancel := context.WithCancel(context.Background())
	a.stopNote, a.noteDone = noteCancel, make(chan struct{})
	go func() {
		defer close(a.noteDone)
		a.notifier.Run(noteCtx)
	}()
	a.notifier.Started(len(cfg.Upstreams))
	a.reg.MustRegister(upstream.NewCollector(a.pool))
	a.proxy = proxy.New(a.pool, proxy.PolicyFrom(cfg), proxy.Options{
		ReadHeaderTimeout: cfg.Proxy.ReadHeaderTimeout.D(),
		Registerer:        a.reg,
	}, a.log)

	// Listeners before tunnels: a busy port must fail the start at once.
	lsHTTP, err := net.Listen("tcp", cfg.Listen.HTTP)
	if err != nil {
		return i18n.Wrap(err, "config.field", "field", "listen.http")
	}
	var lsSOCKS net.Listener
	if cfg.Listen.SOCKS5 != "" {
		if lsSOCKS, err = net.Listen("tcp", cfg.Listen.SOCKS5); err != nil {
			_ = lsHTTP.Close()
			return i18n.Wrap(err, "config.field", "field", "listen.socks5")
		}
	}
	lsAdmin, err := net.Listen("tcp", cfg.Listen.Admin)
	if err != nil {
		_ = lsHTTP.Close()
		if lsSOCKS != nil {
			_ = lsSOCKS.Close()
		}
		return i18n.Wrap(err, "config.field", "field", "listen.admin")
	}
	var lsMetrics net.Listener
	if cfg.Listen.Metrics != "" {
		if lsMetrics, err = net.Listen("tcp", cfg.Listen.Metrics); err != nil {
			_ = lsHTTP.Close()
			if lsSOCKS != nil {
				_ = lsSOCKS.Close()
			}
			_ = lsAdmin.Close()
			return i18n.Wrap(err, "config.field", "field", "listen.metrics")
		}
	}
	a.addrMu.Lock()
	a.addrs["http"] = lsHTTP.Addr().String()
	a.addrs["admin"] = lsAdmin.Addr().String()
	if lsMetrics != nil {
		a.addrs["metrics"] = lsMetrics.Addr().String()
	}
	if lsSOCKS != nil {
		a.addrs["socks5"] = lsSOCKS.Addr().String()
	}
	a.addrMu.Unlock()

	mux := http.NewServeMux()
	// /status and /readyz answer in the request language (?lang=,
	// Accept-Language), else in the instance language (probes send none).
	mux.Handle("/", admin.New(admin.Endpoints{
		Gatherer: a.reg,
		Ready:    a.readyText,
		Stopping: a.stopping.Load,
		Status:   func(l i18n.Lang) any { return a.status(l) },
		Lang:     a.lang,
	}))
	mux.HandleFunc("PUT /v1/tunnels/{upstream}", a.handleTunnelParams)
	mux.HandleFunc("PUT /v1/tunnels/{upstream}/awaiting", a.handleTunnelAwaiting)
	a.admin = adminServer(mux)
	go func() { _ = a.admin.Serve(lsAdmin) }()
	// The metrics port: only GET /metrics, none of the service endpoints.
	if lsMetrics != nil {
		a.metrics = admin.MetricsServer(a.reg)
		go func() { _ = a.metrics.Serve(lsMetrics) }()
	}

	// Tunnels: the first Apply is synchronous, but bringing them up takes
	// milliseconds (the handshake already runs in the background, with the
	// first probe).
	desired, hashes := a.readKeys(cfg)
	a.keyHashes = hashes
	if err := a.pool.Apply(ctx, desired, upstream.SettingsFrom(cfg)); err != nil {
		a.log.Error("some key files rejected", "error", err)
	}
	a.observeManaged(cfg)

	go func() {
		if err := a.proxy.ServeHTTP(lsHTTP); err != nil {
			a.log.Error("HTTP proxy stopped", "error", err)
		}
	}()
	if lsSOCKS != nil {
		go func() {
			if err := a.proxy.ServeSOCKS5(lsSOCKS); err != nil {
				a.log.Error("SOCKS5 proxy stopped", "error", err)
			}
		}()
	}
	a.log.Info("listening", "http", a.Addr("http"), "socks5", a.Addr("socks5"), "admin", a.Addr("admin"), "metrics", a.Addr("metrics"))

	loopCtx, cancel := context.WithCancel(context.Background())
	a.stopLoop = cancel
	a.loopDone = make(chan struct{})
	go func() {
		defer close(a.loopDone)
		a.reloadLoop(loopCtx)
	}()
	return nil
}

// Shutdown: the service port reports "not ready", the proxy stops accepting
// connections and waits for the current ones until the deadline (the rest
// are closed), then the tunnel probes stop. The tunnels themselves are not
// closed: there are no client connections any more, and the process exit
// closes the devices — closing a device at the last moment gives nothing and
// only adds risk.
func (a *App) Shutdown(ctx context.Context) {
	a.shutdownOnce.Do(func() { a.shutdown(ctx) })
}

func (a *App) shutdown(ctx context.Context) {
	a.stopping.Store(true)
	a.log.Info("shutting down: no new connections accepted", "active_connections", a.proxy.ActiveConnections())
	a.stopLoop()
	<-a.loopDone
	a.proxy.Shutdown(ctx)
	a.stopNote()
	<-a.noteDone
	a.notifier.Close()
	a.pool.Stop()
	sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = a.admin.Shutdown(sctx)
	if a.metrics != nil {
		_ = a.metrics.Shutdown(sctx)
	}
	a.log.Info("shut down")
}

// Run starts the service, runs until ctx is cancelled (SIGTERM) and shuts down.
func Run(ctx context.Context, o Options) error {
	a, err := New(o)
	if err != nil {
		return err
	}
	if err := a.Start(ctx); err != nil {
		return err
	}
	<-ctx.Done()
	sctx, cancel := context.WithTimeout(context.Background(), a.cfg.Load().Shutdown.Timeout.D())
	defer cancel()
	a.Shutdown(sctx)
	return nil
}

func (a *App) readinessChanged() {
	now := a.pool.HealthyCount() > 0
	if a.ready.Swap(now) == now {
		return
	}
	if !a.stopping.Load() {
		a.notifier.Instance(now, time.Now())
	}
	if now {
		a.log.Info("ready: a healthy tunnel is up", "since_start_ms", time.Since(a.started).Milliseconds())
	} else {
		a.log.Warn("not ready: no healthy tunnel")
	}
}

// lang is the instance language (it follows the configuration on reload).
func (a *App) lang() i18n.Lang { return a.cfg.Load().Lang() }

// readyState is the readiness and its explanation.
func (a *App) readyState() (bool, i18n.Message) {
	if a.stopping.Load() {
		return false, i18n.M("app.ready.stopping")
	}
	if f := a.proxy.FailureMsg(); !f.IsZero() {
		return false, f
	}
	if n := a.pool.HealthyCount(); n > 0 {
		return true, i18n.M("app.ready.ok", "n", n)
	}
	return false, i18n.M("app.ready.no_tunnels")
}

// readyText is readyState for /readyz, in language l.
func (a *App) readyText(l i18n.Lang) (bool, string) {
	ok, m := a.readyState()
	return ok, m.In(l)
}

// readKeys reads the key files of all upstreams. The hashes are for change
// detection (in Kubernetes a secret changes by swapping a symlink, so the
// files are always read again rather than watched with file system events).
func (a *App) readKeys(cfg *config.Config) ([]upstream.Desired, map[string][32]byte) {
	out := make([]upstream.Desired, 0, len(cfg.Upstreams))
	hashes := make(map[string][32]byte, len(cfg.Upstreams))
	for _, u := range cfg.Upstreams {
		d := upstream.DesiredFor(u)
		if u.Managed() {
			hashes[u.Name] = a.managedDesired(u, &d, cfg.Lang())
			out = append(out, d)
			continue
		}
		path := cfg.TunnelConfigPath(u, a.instance)
		data, err := os.ReadFile(path) //nolint:gosec // the path comes from the operator's configuration
		d.Path = path
		if err != nil {
			d.Err = err
			hashes[u.Name] = sha256.Sum256([]byte("error:" + err.Error()))
		} else {
			d.Data = data
			hashes[u.Name] = sha256.Sum256(append([]byte(path+"\x00"), data...))
		}
		out = append(out, d)
	}
	return out, hashes
}

func (a *App) reloadLoop(ctx context.Context) {
	interval := a.cfg.Load().Reload.Interval.D()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.kick: // parameters of a managed upstream arrived: apply at once
		}
		a.reloadOnce(ctx)
		if iv := a.cfg.Load().Reload.Interval.D(); iv != interval {
			interval = iv
			t.Reset(interval)
		}
	}
}

// reloadOnce is one reload step: the configuration, then the key files. A
// broken configuration is not applied: the previous one keeps working, the
// error goes to the log and the metrics. If nothing changed, only the
// tunnels that are not up are retried.
func (a *App) reloadOnce(ctx context.Context) {
	cur := a.cfg.Load()
	cfgChanged := false
	data, err := os.ReadFile(a.opt.ConfigPath)
	if err != nil {
		if err.Error() != a.cfgReadErr {
			a.cfgReadErr = err.Error()
			a.recordReload(reloadConfig, i18n.Wrap(err, "app.reload.read"))
		}
	} else if h := sha256.Sum256(data); h == a.cfgHash && a.cfgReadErr != "" {
		// The file is readable again and the content is the same as before the
		// read failure: the source state is the outcome of parsing this content
		// (applied or still broken), not a stale read error.
		a.cfgReadErr = ""
		a.recordReload(reloadConfig, a.cfgHashErr)
		a.log.Info("configuration file readable again, content unchanged")
	} else if h != a.cfgHash {
		a.cfgHash = h
		a.cfgReadErr = ""
		next, unknown, perr := config.ParseTolerant(data)
		if perr == nil {
			if inst, ierr := config.ResolveInstance(next.Instance, a.opt.Getenv, a.opt.Hostname); ierr != nil {
				perr = ierr
			} else if inst != a.instance {
				perr = i18n.Errorf("app.reload.instance_changed", "from", a.instance, "to", inst)
			}
		}
		a.cfgHashErr = perr
		if perr != nil {
			a.recordReload(reloadConfig, perr)
		} else {
			a.setUnknownKeys(unknown)
			a.warnRestartOnly(cur, next)
			// A server added to a running instance is being introduced: its
			// loss is not reported until it has been healthy once or the
			// start grace has passed (notify.DefaultIntroGrace).
			for _, u := range next.Upstreams {
				if !slices.ContainsFunc(cur.Upstreams, func(o config.Upstream) bool { return o.Name == u.Name }) {
					a.notifier.Added(u.Name)
				}
			}
			cur = next
			cfgChanged = true
			a.cfg.Store(next)
			a.level.Set(parseLevel(next.LogLevel))
			a.proxy.SetPolicy(proxy.PolicyFrom(next))
			a.notifier.SetConfig(next.Notify)
		}
	}

	defer a.observeManaged(cur)
	desired, hashes := a.readKeys(cur)
	keysChanged := len(hashes) != len(a.keyHashes)
	for k, v := range hashes {
		if a.keyHashes[k] != v {
			keysChanged = true
		}
	}
	// A key file is unreadable: the pool must see every reload, as it counts
	// them before stopping a running tunnel (tunnels.missing_key_reloads).
	unreadable := slices.ContainsFunc(desired, func(d upstream.Desired) bool { return d.Err != nil })
	if !cfgChanged && !keysChanged {
		if unreadable {
			_ = a.pool.Apply(ctx, desired, upstream.SettingsFrom(cur)) // unreadable files are not a reload error
		}
		a.pool.Retry(ctx)
		return
	}
	a.keyHashes = hashes
	aerr := a.pool.Apply(ctx, desired, upstream.SettingsFrom(cur))
	if cfgChanged {
		a.recordReload(reloadConfig, nil)
		a.log.Info("configuration applied", "upstreams", len(cur.Upstreams), "language", string(cur.Lang()))
	}
	if keysChanged || aerr != nil {
		a.recordReload(reloadTunnel, aerr)
	}
}

// warnRestartOnly warns about parameters that only change with a restart.
func (a *App) warnRestartOnly(cur, next *config.Config) {
	if cur.Listen != next.Listen {
		a.log.Warn("listen addresses changed, applied after a restart")
	}
	if cur.Proxy.ReadHeaderTimeout != next.Proxy.ReadHeaderTimeout {
		a.log.Warn("proxy.read_header_timeout changed, applied after a restart")
	}
	if cur.Managed.StateDir != next.Managed.StateDir {
		a.log.Warn("managed.state_dir changed, applied after a restart")
	}
}

// setUnknownKeys remembers the keys of the active configuration that this
// version does not know (they are skipped) and warns about them: once per
// content of the file, since the file is parsed only when it changes.
func (a *App) setUnknownKeys(keys []string) {
	a.reloadMu.Lock()
	a.cfgUnknown = keys
	a.reloadMu.Unlock()
	if len(keys) > 0 {
		a.log.Warn("configuration has keys this version does not know; they are ignored, the rest is applied (written for a newer version?)",
			"unknown_keys", keys, "version", Version)
	}
}

// recordReload remembers the outcome of a source reload. The overall metric
// watari_config_last_reload_success is 1 only if both sources are ok.
func (a *App) recordReload(source string, err error) {
	now := time.Now()
	a.reloadMu.Lock()
	st := a.reloads[source]
	st.at = now
	st.err = err
	allOK := true
	for _, s := range a.reloads {
		allOK = allOK && s.err == nil
	}
	a.reloadMu.Unlock()
	a.mReloadTS.Set(float64(now.Unix()))
	a.mReloadOK.Set(b2f(allOK))
	a.mReloadSrc.WithLabelValues(source).Set(b2f(err == nil))
	if err != nil {
		a.mReloads.WithLabelValues(source, "error").Inc()
		a.log.Error("reload not applied, the previous state keeps working", "source", source, "error", err)
		return
	}
	a.mReloads.WithLabelValues(source, "success").Inc()
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// StatusReport is the /status answer.
type StatusReport struct {
	Instance          string            `json:"instance"`
	Version           string            `json:"version"`
	Ready             bool              `json:"ready"`
	Stopping          bool              `json:"stopping"`
	Policy            string            `json:"policy"`
	HealthyUpstreams  int               `json:"healthy_upstreams"`
	ActiveConnections int64             `json:"active_connections"`
	StartedAt         time.Time         `json:"started_at"`
	Reload            ReloadReport      `json:"reload"`
	Notify            NotifyReport      `json:"notify"`
	Upstreams         []upstream.Status `json:"upstreams"`

	// The fields below were added in the second version of /status (additions only).

	// Node is the cluster node ($WATARI_NODE, spec.nodeName in the manifest); "" — not set.
	Node          string     `json:"node"`
	GeneratedAt   time.Time  `json:"generated_at"`   // when the answer was generated (UTC)
	UptimeSeconds float64    `json:"uptime_seconds"` // since the process start
	ExitDetection ExitReport `json:"exit_detection"`
}

// ExitReport is the exit detection settings (the address without query parameters).
type ExitReport struct {
	Enabled         bool    `json:"enabled"`
	URL             string  `json:"url,omitempty"`
	Format          string  `json:"format,omitempty"`
	IntervalSeconds float64 `json:"interval_seconds,omitempty"`
}

// NotifyReport is the notification state.
type NotifyReport struct {
	Enabled bool `json:"enabled"`
	// Store is the queue store by configuration, ActiveStore the one in use
	// now (redis unavailable — memory).
	Store       string `json:"store"`
	ActiveStore string `json:"active_store"`
	Queued      int    `json:"queued_in_memory"`
	// RestartNeeded: notify.queue in the configuration differs from the one
	// in use (Store is the one in use); it is applied only by a restart.
	RestartNeeded bool `json:"restart_needed,omitempty"`
}

// ReloadReport is the reload state. ok — both sources are ok; last_error —
// the errors of the sources that are not ok now (config, then tunnel);
// last_at — the latest reload of any source. last_error is in the request
// language; last_error_code and last_error_params let a reader (the
// controller) render it in its own language.
type ReloadReport struct {
	LastAt          *time.Time     `json:"last_at,omitempty"`
	OK              bool           `json:"ok"`
	LastError       string         `json:"last_error,omitempty"`
	LastErrorCode   string         `json:"last_error_code,omitempty"`
	LastErrorParams map[string]any `json:"last_error_params,omitempty"`

	// The field below was added later (additions only): the split by source
	// — config (the configuration file) and tunnel (the key files).
	Sources map[string]ReloadSource `json:"sources"`
	// UnknownConfigKeys: keys of the active configuration that this version
	// does not know and ignores (the file was written for a newer version).
	UnknownConfigKeys []string `json:"unknown_config_keys,omitempty"`
}

// ReloadSource is the last reload of one source.
type ReloadSource struct {
	LastAt          *time.Time     `json:"last_at,omitempty"`
	OK              bool           `json:"ok"`
	LastError       string         `json:"last_error,omitempty"`
	LastErrorCode   string         `json:"last_error_code,omitempty"`
	LastErrorParams map[string]any `json:"last_error_params,omitempty"`
}

// status is the /status answer with human-readable texts in language l.
func (a *App) status(l i18n.Lang) StatusReport {
	ready, _ := a.readyState()
	cfg := a.cfg.Load()
	now := time.Now()
	r := StatusReport{
		Instance:          a.instance,
		Version:           Version,
		Ready:             ready,
		Stopping:          a.stopping.Load(),
		Policy:            cfg.Selection.Policy,
		HealthyUpstreams:  a.pool.HealthyCount(),
		ActiveConnections: a.proxy.ActiveConnections(),
		StartedAt:         a.started.UTC(),
		Upstreams:         a.pool.StatusIn(l),
		Node:              a.node,
		GeneratedAt:       now.UTC(),
		UptimeSeconds:     math.Round(now.Sub(a.started).Seconds()*10) / 10,
	}
	if e := a.pool.Settings().Exit; e.Enabled {
		r.ExitDetection = ExitReport{Enabled: true, URL: e.Target.Display(), Format: e.Format, IntervalSeconds: e.Interval.Seconds()}
	}
	a.decorateStatus(cfg, r.Upstreams, l)
	r.Notify.Enabled, r.Notify.Queued = a.notifier.Enabled(), a.notifier.QueueLen()
	r.Notify.Store, r.Notify.ActiveStore = a.notifier.StoreState()
	r.Notify.RestartNeeded = a.notifier.QueueRestartNeeded()
	r.Reload = a.reloadReport(l)
	return r
}

func (a *App) reloadReport(l i18n.Lang) ReloadReport {
	a.reloadMu.Lock()
	defer a.reloadMu.Unlock()
	rep := ReloadReport{OK: true, Sources: make(map[string]ReloadSource, len(a.reloads)), UnknownConfigKeys: slices.Clone(a.cfgUnknown)}
	var last time.Time
	var errs []i18n.Message
	for _, src := range []string{reloadConfig, reloadTunnel} {
		st := a.reloads[src]
		rs := ReloadSource{OK: st.err == nil}
		if !st.at.IsZero() {
			at := st.at.UTC()
			rs.LastAt = &at
			if st.at.After(last) {
				last = st.at
			}
		}
		if st.err != nil {
			rep.OK = false
			m := config.ErrorMessage(st.err)
			rs.LastError = m.In(l)
			rs.LastErrorCode, rs.LastErrorParams = i18n.Encode(m)
			errs = append(errs, i18n.M("app.reload.source_error", "source", src, "error", m))
		}
		rep.Sources[src] = rs
	}
	if len(errs) > 0 {
		m := errs[0]
		if len(errs) == 2 {
			m = i18n.M("app.reload.two_errors", "first", errs[0], "second", errs[1])
		}
		rep.LastError = m.In(l)
		rep.LastErrorCode, rep.LastErrorParams = i18n.Encode(m)
	}
	if !last.IsZero() {
		at := last.UTC()
		rep.LastAt = &at
	}
	return rep
}

// adminServer is the HTTP server of the service port (/status, /readyz,
// /metrics, the parameters endpoints), with the limits of the metrics port
// (admin.MetricsServer): a client that sends slowly or keeps an idle
// connection open does not hold it. Every handler answers at once (none
// streams or waits for an event), and a request body is at most
// maxParamsBody (64 KiB).
func adminServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
	}
}
