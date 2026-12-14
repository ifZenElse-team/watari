package api

import (
	"context"
	"errors"
	"io/fs"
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
// reload bannin`), when the file or a file it includes changes, appears or
// disappears (polling config.Stamp), and at once when `bannin client
// add/remove` says it has changed them (Notify, the local POST /reload). The new config is fully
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
	// failed is the error text of the last reload when it did not apply the
	// files of stamp for a cause that may lie outside them (a certificate
	// file that is not there yet, a read error) and go away without them
	// changing; "" otherwise. Such a config is tried again by the poll. A
	// file that is wrong in itself (syntax, validation) is not: it fails the
	// same way until it changes.
	failed string

	// notify: Notify → Run, check the files now (buffer 1: coalesced);
	// made once, without mu (a reload in progress holds mu).
	notifyOnce sync.Once
	notify     chan struct{}
}

// Init records the stamp of the config files (the main file and the included
// ones: paths and their filestamp stamps) — changes after it are picked up by polling.
func (r *Reloader) Init() {
	r.mu.Lock()
	r.stamp = config.Stamp(r.Path)
	r.mu.Unlock()
}

// notifyCh is the channel of Notify, made on first use.
func (r *Reloader) notifyCh() chan struct{} {
	r.notifyOnce.Do(func() { r.notify = make(chan struct{}, 1) })
	return r.notify
}

// Notify asks Run to check the config files now (a command has changed
// them). It never blocks; requests made while one is pending are one check.
func (r *Reloader) Notify() {
	select {
	case r.notifyCh() <- struct{}{}:
	default:
	}
}

// Changed reports whether a reload is due: the config files changed since
// the last reload, or the last reload failed for a cause outside them and
// has to be tried again.
func (r *Reloader) Changed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failed != "" || config.Stamp(r.Path) != r.stamp
}

// Reload re-reads and applies the config. reason is for the log (signal, file).
func (r *Reloader) Reload(reason string) error { return r.reload(reason, false) }

// Poll reloads when a reload is due (Changed). The same files failing in the
// same way again are reported once, not on every call.
func (r *Reloader) Poll() { r.poll("file") }

func (r *Reloader) poll(reason string) {
	if r.Changed() {
		_ = r.reload(reason, true)
	}
}

func (r *Reloader) reload(reason string, quietRepeat bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	stamp := config.Stamp(r.Path)
	prev := r.failed
	if !quietRepeat || stamp != r.stamp {
		prev = ""
	}
	r.stamp, r.failed = stamp, ""
	fail := func(err error, retry bool) error {
		if retry {
			r.failed = err.Error()
		}
		if !retry || r.failed != prev {
			r.M.ConfigReloaded("error")
			r.Log.Error("new config not applied; keeping the previous one", "reason", reason, "path", r.Path,
				"error", err.Error(), "retry", retry)
		}
		return err
	}
	next, err := config.Load(r.Path)
	if err != nil {
		// A problem of the content is final for these files; a file that
		// could not be read is not.
		var ce *config.Error
		var pe *fs.PathError
		return fail(err, !errors.As(err, &ce) || errors.As(err, &pe))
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
		if len(ignored) > 0 {
			// Changed, but only in fields of config.RestartOnly (warned
			// about above): nothing is applied until a restart.
			r.Log.Info("config reloaded: changes need a restart, nothing applied", "reason", reason,
				"fields", strings.Join(ignored, ", "))
		} else {
			r.Log.Info("config reloaded: no changes", "reason", reason)
		}
		return nil
	}
	apply, err := r.Srv.PrepareConfig(merged)
	if err != nil {
		return fail(err, true) // certificate files: not part of the stamp
	}
	r.Agent.SetConfig(merged)
	apply()
	if r.OnApply != nil {
		r.OnApply(merged)
	}
	r.M.ConfigReloaded("ok")
	r.Log.Info("config reloaded and applied", "reason", reason, "changed", strings.Join(changed, ", "),
		"tls_mode", merged.TLS.Mode, "clients", len(merged.Clients), "read_only", r.Agent.ReadOnly())
	if merged.NoClients() {
		r.Log.Warn(NoClientsLog)
	}
	return nil
}

// NoClientsLog is the WARN record of an agent without any client (at start
// and after a reload): valid, but every API request is refused.
const NoClientsLog = "no clients yet: register a cluster with `bannin client add` or a join token; every API request is refused until then"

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

// Run polls the file every interval, reloads on hup and checks the files at
// once on Notify, until ctx is done.
func (r *Reloader) Run(ctx context.Context, interval time.Duration, hup <-chan os.Signal) {
	notify := r.notifyCh()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
			_ = r.Reload("signal")
		case <-notify:
			r.poll("command")
		case <-t.C:
			r.Poll()
		}
	}
}
