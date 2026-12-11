package controller

import (
	"strconv"
	"strings"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Rollout run by the controller (docs/reference.md, "Rollout").

// Values of rollout.promote other than a version.
const (
	PromoteManual = "manual" // after the canary, wait for promotion in git
	PromoteAuto   = "auto"   // after the canary, continue on its own
)

// Rollout is a staged rollout: canary, verification, promotion gate, then the
// rest one by one. It applies when the controller drives instance updates:
// StatefulSet updateStrategy OnDelete, and always for a DaemonSet. It needs the
// scaling block (access to the Kubernetes API). No block means the defaults.
type Rollout struct {
	// Promote is the gate after the canary: manual (wait for promotion), auto
	// (continue after soak) or a version — promotion of exactly that version
	// (image tag, reference, digest or template hash; written by the CI job
	// promote). Any other version is treated as manual.
	Promote string `yaml:"promote"`
	// Soak is how long the canary must be healthy before the rollout goes on
	// (or starts waiting for promotion).
	Soak Duration `yaml:"soak"`
	// Pause is how long each further updated instance must be healthy before
	// the next one is touched.
	Pause Duration `yaml:"pause"`
	// VerifyTimeout is how soon an updated instance must become healthy
	// (counted from pod creation); if it does not, the rollout is stopped and
	// the verdict is degraded with the reason.
	VerifyTimeout Duration `yaml:"verify_timeout"`
	// MinAvailable is how many healthy instances must remain while the next
	// one is recreated; 0 means all the others (N-1).
	MinAvailable int `yaml:"min_available"`
	// Canary is the instance to update first; "" means by rule (fixed: the
	// highest ordinal, daemonset: the last by node name).
	Canary string `yaml:"canary"`
	// PromoteHint is what to do to promote the rollout (rollout.promote_hint
	// in /status): a template with {canary} and {version}; "" means the
	// generic text (catalog key rollout.promote_hint). The operator puts its
	// kubectl annotate command here. A configured hint is shown as is in every
	// language.
	PromoteHint string `yaml:"promote_hint"`
}

// DefaultRollout returns the default values.
func DefaultRollout() Rollout {
	return Rollout{Promote: PromoteManual, Soak: Duration(2 * time.Minute), Pause: Duration(30 * time.Second),
		VerifyTimeout: Duration(10 * time.Minute)}
}

func (r *Rollout) applyDefaults() {
	d := DefaultRollout()
	if strings.TrimSpace(r.Promote) == "" {
		r.Promote = d.Promote
	}
	r.Promote = strings.TrimSpace(r.Promote)
	if r.Soak == 0 {
		r.Soak = d.Soak
	}
	if r.Pause == 0 {
		r.Pause = d.Pause
	}
	if r.VerifyTimeout == 0 {
		r.VerifyTimeout = d.VerifyTimeout
	}
}

// validate returns localizable configuration errors (i18n.Error).
func (r *Rollout) validate(sc *Scaling) []error {
	var errs []error
	if sc == nil {
		errs = append(errs, i18n.Errorf("rollout.config.need_scaling"))
	}
	if len(r.Promote) > 200 || strings.ContainsAny(r.Promote, " \t\n") {
		errs = append(errs, i18n.Errorf("rollout.config.promote", "value", strconv.Quote(truncate(r.Promote, 60))))
	}
	for _, d := range []struct {
		name     string
		v        Duration
		min, max time.Duration
	}{
		{"soak", r.Soak, 10 * time.Second, 24 * time.Hour},
		{"pause", r.Pause, 0, time.Hour},
		{"verify_timeout", r.VerifyTimeout, time.Minute, 2 * time.Hour},
	} {
		if d.v.D() < d.min || d.v.D() > d.max {
			errs = append(errs, i18n.Errorf("rollout.config.range", "name", d.name, "min", i18n.Age(d.min), "max", i18n.Age(d.max)))
		}
	}
	if r.MinAvailable < 0 {
		errs = append(errs, i18n.Errorf("rollout.config.min_available"))
	}
	if r.Canary != "" && !slotNameRe.MatchString(r.Canary) {
		errs = append(errs, i18n.Errorf("rollout.config.canary", "value", strconv.Quote(r.Canary)))
	}
	return errs
}

// promoteText is the gate in words.
func (r *Rollout) promoteText() i18n.Message {
	switch r.Promote {
	case PromoteManual:
		return i18n.M("rollout.promote.manual")
	case PromoteAuto:
		return i18n.M("rollout.promote.auto", "soak", i18n.Age(r.Soak.D()))
	}
	return i18n.M("rollout.promote.version", "version", r.Promote)
}

// ScalingCheckLinesIn returns the controller -check lines about the scaling
// mode and the rollout in language l.
func ScalingCheckLinesIn(cfg *Config, l i18n.Lang) (lines, warnings []string) {
	sc := cfg.Scaling
	if sc == nil {
		return nil, nil
	}
	switch sc.Mode {
	case ScaleDaemonSet:
		lines = append(lines, i18n.T(l, "rollout.check.daemonset", "daemonset", sc.DaemonSet, "statefulset", sc.StatefulSet))
	case ScalePerNode:
		warnings = append(warnings, i18n.T(l, "rollout.check.per_node_deprecated"))
	}
	rc := cfg.rollout()
	lines = append(lines, i18n.T(l, "rollout.check.rollout", "promote", rc.promoteText(), "soak", i18n.Age(rc.Soak.D()),
		"pause", i18n.Age(rc.Pause.D()), "verify_timeout", i18n.Age(rc.VerifyTimeout.D())))
	if rc.Promote == PromoteAuto {
		warnings = append(warnings, i18n.T(l, "rollout.check.auto_warning"))
	}
	return lines, warnings
}
