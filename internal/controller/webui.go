package controller

import (
	"log/slog"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Hooks for the web UI (internal/webui). The UI only reads: a snapshot of
// the report, the effective configuration and the logger — it changes nothing.

// ReportAndWait returns the current report with its human texts in language
// l and a channel closed after the next completed poll cycle (the same
// mechanism as /check?wait=).
func (c *Controller) ReportAndWait(l i18n.Lang) (Report, <-chan struct{}) { return c.reportAndWait(l) }

// CurrentConfig is the effective configuration (after a reload, the new one).
// Read-only: the returned value must not be modified.
func (c *Controller) CurrentConfig() *Config { return c.cfg.Load() }

// SettingsFromEgress: the configuration is generated from an Egress object
// (by the operator), so texts for people name the object, its fields and
// annotations, not this file and git.
func (c *Config) SettingsFromEgress() bool { return c != nil && c.Scaling.fromEgress() }

// UILogger is the web UI logger: the same output and level as the
// controller's, component=webui.
func (c *Controller) UILogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(c.opt.LogOutput, &slog.HandlerOptions{Level: c.level})).With("component", "webui")
}

// ReplicasDNS is the name of the headless Service of the controller replicas
// (replicas.dns, otherwise alert.peers.dns); "" — a single replica. The web
// UI shares logouts with the addresses behind it.
func (c *Config) ReplicasDNS() string { return c.replicas().DNS }
