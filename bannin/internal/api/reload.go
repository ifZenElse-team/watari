package api

import (
	"context"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/ifZenElse-team/watari/bannin/internal/agent"
	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/metrics"
)

// Reloader reloads the agent config live: on a signal (SIGHUP, `systemctl
// reload bannin`) and when the file or a file it includes changes, appears or
// disappears (polling config.Stamp). The new config is fully
// validated (as at startup) and, if the tls section changed, together with
// the certificate files; a broken file is not applied and the previous
// config keeps working (the error goes to the log and
// bannin_config_reloads_total{result="error"}). Fields from
// config.RestartOnly take effect only after a restart: when they change, a
// warning is logged and the previous values stay in effect.
type Reloader struct {
	Path  string
	Srv   *Server
	Agent *agent.Agent
	Log   *slog.Logger
	M     *metrics.Metrics
	// OnApply is optional: called with the applied config (log level).
	OnApply func(*config.Config)

	mu    sync.Mutex
	stamp string
}

// Init records the stamp of the config files (the main file and the included
// ones: paths, sizes and mtimes) — changes after it are picked up by polling.
func (r *Reloader) Init() {
	r.mu.Lock()
	r.stamp = config.Stamp(r.Path)
	r.mu.Unlock()
}

// Changed reports whether the config files changed since the last reload.
func (r *Reloader) Changed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return config.Stamp(r.Path) != r.stamp
}

// Reload re-reads and applies the config. reason is for the log (signal, file).
func (r *Reloader) Reload(reason string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stamp = config.Stamp(r.Path)
	fail := func(err error) error {
		r.M.ConfigReloaded("error")
		r.Log.Error("new config not applied; keeping the previous one", "reason", reason, "path", r.Path, "error", err.Error())
		return err
	}
	next, err := config.Load(r.Path)
	if err != nil {
		return fail(err)
	}
	old := r.Srv.conf()
	merged, ignored := config.ForReload(old, next)
	if len(ignored) > 0 {
		r.Log.Warn("changes require a service restart; previous values stay in effect",
			"fields", strings.Join(ignored, ", "))
	}
	changed := changedSections(old, merged)
	if len(changed) == 0 {
		r.M.ConfigReloaded("unchanged")
		r.Log.Info("config reloaded: no changes applicable live", "reason", reason)
		return nil
	}
	apply, err := r.Srv.PrepareConfig(merged)
	if err != nil {
		return fail(err)
	}
	r.Agent.SetConfig(merged)
	apply()
	if r.OnApply != nil {
		r.OnApply(merged)
	}
	r.M.ConfigReloaded("ok")
	r.Log.Info("config reloaded and applied", "reason", reason, "changed", strings.Join(changed, ", "),
		"tls_mode", merged.TLS.Mode, "clients", len(merged.Clients), "read_only", r.Agent.ReadOnly())
	return nil
}

// changedSections lists the config sections that differ.
func changedSections(a, b *config.Config) []string {
	var out []string
	add := func(name string, x, y any) {
		if !reflect.DeepEqual(x, y) {
			out = append(out, name)
		}
	}
	add("server", a.Server, b.Server)
	add("amnezia", a.Amnezia, b.Amnezia)
	add("peers", a.Peers, b.Peers)
	add("state", a.State, b.State)
	add("listen", a.Listen, b.Listen)
	add("tls", a.TLS, b.TLS)
	add("clients", a.Clients, b.Clients)
	add("allowed_sources", a.Sources, b.Sources)
	add("include", a.Include, b.Include)
	add("limits", a.Limits, b.Limits)
	add("read_only", a.ReadOnly, b.ReadOnly)
	add("log_level", a.LogLevel, b.LogLevel)
	add("language", a.Language, b.Language)
	return out
}

// Run polls the file every interval and reloads on hup, until ctx is done.
func (r *Reloader) Run(ctx context.Context, interval time.Duration, hup <-chan os.Signal) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
			_ = r.Reload("signal")
		case <-t.C:
			if r.Changed() {
				_ = r.Reload("file")
			}
		}
	}
}
