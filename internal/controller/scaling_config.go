package controller

import (
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Scaling modes (scaling.mode).
const (
	ScaleFixed     = "fixed"     // exactly count instances (StatefulSet)
	ScaleDaemonSet = "daemonset" // one instance on every eligible node: a real DaemonSet
	// scaleRemovedPerNode is the former imitation of "one instance per node"
	// with a StatefulSet, removed in 1.9.0 (CHANGELOG.md): a configuration
	// that still names it is refused with a message pointing to daemonset.
	scaleRemovedPerNode = "per-node"
)

// Paths of the in-cluster ServiceAccount credentials (standard).
const (
	saDir           = "/var/run/secrets/kubernetes.io/serviceaccount"
	saTokenFile     = saDir + "/token"
	saCAFile        = saDir + "/ca.crt"
	saNamespaceFile = saDir + "/namespace"
)

// Scaling is the desired number of egress instances and how it is managed
// (docs/reference.md, "Scaling"). Without the block the controller does not
// deal with the number of instances, as before.
type Scaling struct {
	// Mode is fixed (exactly count, StatefulSet) or daemonset (one instance
	// per eligible node, the DaemonSet is run by the controller).
	Mode string `yaml:"mode"`
	// Count is the number of instances in fixed mode.
	Count int `yaml:"count"`
	// Min, Max are the limits (in fixed, count must be within them; in
	// daemonset, min is the number of nodes below which capacity is
	// reported). Max 0 means no limit.
	Min int `yaml:"min"`
	Max int `yaml:"max"`
	// NodeSelector (daemonset): labels an eligible node must have (in
	// addition to the nodeSelector and nodeAffinity of the pod template).
	NodeSelector map[string]string `yaml:"node_selector"`
	// Manage: false only computes and shows what would be done (dry run);
	// true changes the StatefulSet's spec.replicas through the scale
	// subresource.
	Manage bool `yaml:"manage"`
	// StatefulSet is the name of the instances' StatefulSet (also the prefix
	// of the pod names).
	StatefulSet string `yaml:"statefulset"`
	// DaemonSet is the name of the instances' DaemonSet in daemonset mode
	// (the controller creates and deletes it; it is not in git). Default:
	// <statefulset>-node.
	DaemonSet string `yaml:"daemonset"`
	// SwitchGrace is the time allowed for a mode switch (fixed <-> daemonset):
	// longer is degraded, with the reason (what is not ready).
	SwitchGrace Duration `yaml:"switch_grace"`
	// ChangeInterval: at most one change of the number of instances per this
	// interval.
	ChangeInterval Duration `yaml:"change_interval"`
	// NodeGrace: a change of node eligibility (gone, appeared, NotReady,
	// cordon, taint) counts only if it lasts this long.
	NodeGrace Duration `yaml:"node_grace"`
	// RespectCapacity (fixed): do not create instances that cannot be
	// placed. If the pod template requires "one instance per node" (required
	// podAntiAffinity on kubernetes.io/hostname), the effective desired number
	// is min(count, number of nodes able to take an instance). nil means true.
	RespectCapacity *bool `yaml:"respect_capacity"`
	// Deadlines of planned operations (docs/reference.md, "Planned
	// operations"): while a transition caused by a planned change fits its
	// deadline, it does not spoil the verdict.
	// StartGrace: start and registration of a new (or updated) instance.
	StartGrace Duration `yaml:"start_grace"`
	// StopGrace: graceful stop of an instance; 0 means the pod template's
	// terminationGracePeriodSeconds + 30s.
	StopGrace Duration `yaml:"stop_grace"`
	// MaintenanceGrace: how long an instance may wait for a node while the
	// node is under maintenance (fixed) before this becomes degraded.
	MaintenanceGrace Duration `yaml:"maintenance_grace"`
	// RecentKeep: how long finished planned changes are shown.
	RecentKeep Duration `yaml:"recent_keep"`
	// ConfigWait: how long the leader controller replica waits for the other
	// replica to get the same configuration before changing the number of
	// instances according to the new one.
	ConfigWait Duration `yaml:"config_wait"`
	// SettingNames: how texts for people name the settings of this block.
	// config (the default): by the keys of this file (scaling.count); egress:
	// by the fields of the Egress object (spec.copies.count). The operator
	// sets egress: there the person edits the object, and this file is
	// generated from it.
	SettingNames string `yaml:"setting_names"`
	// ControllerSelector: the labels of the controller's own pods (its
	// Deployment's selector; the operator writes it). The controller then
	// lists those pods too and reports, with the instances' pods, which
	// ConfigMaps the pods of the object mount (scaling.config_mounts in
	// /status): the operator deletes the configuration of an earlier
	// generation only when no pod mounts it any more. Empty: the controller
	// pods are not listed.
	ControllerSelector map[string]string `yaml:"controller_selector"`
	Kubernetes         KubeAPI           `yaml:"kubernetes"`
}

// Values of scaling.setting_names.
const (
	SettingNamesConfig = "config"
	SettingNamesEgress = "egress"
)

// egressSettings maps the keys of the scaling block to the fields of
// spec.copies of the Egress object (the ones texts for people name).
var egressSettings = map[string]string{
	"count":            "count",
	"min":              "min",
	"mode":             "mode",
	"manage":           "manage",
	"respect_capacity": "respectCapacity",
	"node_selector":    "nodeSelector",
	"change_interval":  "changeInterval",
}

// setting returns the name of a setting of the scaling block as the person
// who changes it knows it: the key of the configuration file, or, when the
// file is generated from an Egress object, the field of the object.
func (s *Scaling) setting(key string) string {
	if s != nil && s.SettingNames == SettingNamesEgress {
		if f, ok := egressSettings[key]; ok {
			return "spec.copies." + f
		}
	}
	return "scaling." + key
}

// fromEgress: the settings come from an Egress object.
func (s *Scaling) fromEgress() bool { return s != nil && s.SettingNames == SettingNamesEgress }

// respectCapacity is the effective respect_capacity (true by default).
func (s *Scaling) respectCapacity() bool { return s.RespectCapacity == nil || *s.RespectCapacity }

// KubeAPI is access to the Kubernetes API. By default, from inside the
// cluster: the address from $KUBERNETES_SERVICE_HOST/PORT, the token and the
// CA from the standard ServiceAccount paths (the token is re-read: it is
// rotated).
type KubeAPI struct {
	Server    string `yaml:"server"`     // https://host:port; "" means from inside the cluster
	Namespace string `yaml:"namespace"`  // "" means the ServiceAccount's namespace (file), else watari
	TokenFile string `yaml:"token_file"` // "" means the ServiceAccount token
	CAFile    string `yaml:"ca_file"`    // "" means the ServiceAccount CA
	// RequestTimeout: one request (except watch).
	RequestTimeout Duration `yaml:"request_timeout"`
	// StaleAfter: API data older than this (watch broken and not restored)
	// is "stale": no scaling down, no changes at all.
	StaleAfter Duration `yaml:"stale_after"`
}

func (s *Scaling) applyDefaults() {
	if s.Min == 0 {
		s.Min = 1
	}
	if s.StatefulSet == "" {
		s.StatefulSet = "watari"
	}
	if s.DaemonSet == "" {
		s.DaemonSet = s.StatefulSet + "-node"
	}
	if s.SwitchGrace == 0 {
		s.SwitchGrace = Duration(20 * time.Minute)
	}
	if s.ChangeInterval == 0 {
		s.ChangeInterval = Duration(2 * time.Minute)
	}
	if s.NodeGrace == 0 {
		s.NodeGrace = Duration(2 * time.Minute)
	}
	if s.StartGrace == 0 {
		s.StartGrace = Duration(3 * time.Minute)
	}
	if s.MaintenanceGrace == 0 {
		s.MaintenanceGrace = Duration(30 * time.Minute)
	}
	if s.RecentKeep == 0 {
		s.RecentKeep = Duration(15 * time.Minute)
	}
	if s.ConfigWait == 0 {
		s.ConfigWait = Duration(2 * time.Minute)
	}
	if s.Kubernetes.RequestTimeout == 0 {
		s.Kubernetes.RequestTimeout = Duration(10 * time.Second)
	}
	if s.Kubernetes.StaleAfter == 0 {
		s.Kubernetes.StaleAfter = Duration(90 * time.Second)
	}
}

var labelKeyRe = regexp.MustCompile(`^([a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?/)?[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?$`)
var labelValRe = regexp.MustCompile(`^([A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?)?$`)

// validate returns the errors of the scaling block; expectedSet means
// expected_instances is set in the file.
func (s *Scaling) validate(expected int, expectedSet bool, acc *Accounts) []error {
	var errs []error
	switch s.Mode {
	case ScaleFixed:
		if s.Count < 1 {
			errs = append(errs, i18n.Errorf("scaling.config.count_required"))
		}
		if s.Count < s.Min {
			errs = append(errs, i18n.Errorf("scaling.config.count_below_min", "count", s.Count, "min", s.Min))
		}
		if s.Max > 0 && s.Count > s.Max {
			errs = append(errs, i18n.Errorf("scaling.config.count_above_max", "count", s.Count, "max", s.Max))
		}
		if len(s.NodeSelector) > 0 {
			errs = append(errs, i18n.Errorf("scaling.config.node_selector_mode"))
		}
		if expectedSet && expected != s.Count {
			errs = append(errs, i18n.Errorf("scaling.config.expected_vs_count", "expected", expected, "count", s.Count))
		}
	case scaleRemovedPerNode:
		errs = append(errs, i18n.Errorf("scaling.config.per_node_removed"))
	case ScaleDaemonSet:
		if s.Count != 0 {
			errs = append(errs, i18n.Errorf("scaling.config.count_mode", "mode", s.Mode))
		}
		if expectedSet {
			errs = append(errs, i18n.Errorf("scaling.config.expected_vs_mode", "expected", expected, "mode", s.Mode))
		}
		if s.Max > 0 {
			errs = append(errs, i18n.Errorf("scaling.config.max_daemonset"))
		}
	default:
		errs = append(errs, i18n.Errorf("scaling.config.mode", "mode", strconv.Quote(s.Mode)))
	}
	if s.Min < 1 {
		errs = append(errs, i18n.Errorf("scaling.config.min"))
	}
	if n := s.SettingNames; n != "" && n != SettingNamesConfig && n != SettingNamesEgress {
		errs = append(errs, i18n.Errorf("scaling.config.setting_names", "value", strconv.Quote(n)))
	}
	if s.Max < 0 || s.Max > 0 && s.Max < s.Min {
		errs = append(errs, i18n.Errorf("scaling.config.max"))
	}
	for _, k := range slices.Sorted(maps.Keys(s.NodeSelector)) {
		if !labelKeyRe.MatchString(k) || !labelValRe.MatchString(s.NodeSelector[k]) {
			errs = append(errs, i18n.Errorf("scaling.config.node_selector_label", "key", strconv.Quote(k), "value", strconv.Quote(s.NodeSelector[k])))
		}
	}
	for _, k := range slices.Sorted(maps.Keys(s.ControllerSelector)) {
		if !labelKeyRe.MatchString(k) || !labelValRe.MatchString(s.ControllerSelector[k]) {
			errs = append(errs, i18n.Errorf("scaling.config.controller_selector_label", "key", strconv.Quote(k), "value", strconv.Quote(s.ControllerSelector[k])))
		}
	}
	if !nameRe.MatchString(s.StatefulSet) {
		errs = append(errs, i18n.Errorf("scaling.config.statefulset", "name", strconv.Quote(s.StatefulSet)))
	}
	if !nameRe.MatchString(s.DaemonSet) || s.DaemonSet == s.StatefulSet {
		errs = append(errs, i18n.Errorf("scaling.config.daemonset", "name", strconv.Quote(s.DaemonSet)))
	}
	if acc != nil && acc.InstancePrefix != s.StatefulSet {
		errs = append(errs, i18n.Errorf("scaling.config.prefix_mismatch", "prefix", strconv.Quote(acc.InstancePrefix), "statefulset", strconv.Quote(s.StatefulSet)))
	}
	if s.ChangeInterval.D() < 10*time.Second {
		errs = append(errs, i18n.Errorf("scaling.config.change_interval"))
	}
	if s.NodeGrace < 0 {
		errs = append(errs, i18n.Errorf("scaling.config.node_grace"))
	}
	for _, d := range []struct {
		name     string
		v        Duration
		min, max time.Duration
	}{
		{"start_grace", s.StartGrace, 10 * time.Second, time.Hour},
		{"maintenance_grace", s.MaintenanceGrace, time.Minute, 7 * 24 * time.Hour},
		{"recent_keep", s.RecentKeep, time.Minute, 24 * time.Hour},
		{"config_wait", s.ConfigWait, 10 * time.Second, 30 * time.Minute},
		{"switch_grace", s.SwitchGrace, time.Minute, 24 * time.Hour},
	} {
		if d.v.D() < d.min || d.v.D() > d.max {
			errs = append(errs, i18n.Errorf("scaling.config.duration_range", "name", d.name, "min", i18n.Age(d.min), "max", i18n.Age(d.max)))
		}
	}
	if s.StopGrace < 0 || s.StopGrace.D() > time.Hour {
		errs = append(errs, i18n.Errorf("scaling.config.stop_grace"))
	}
	k := s.Kubernetes
	if k.Server != "" {
		u, err := url.Parse(k.Server)
		if err != nil || u.Scheme != "https" || u.Host == "" || (u.Path != "" && u.Path != "/") || u.User != nil || u.RawQuery != "" {
			errs = append(errs, i18n.Errorf("scaling.config.kube_server", "server", strconv.Quote(k.Server)))
		}
	}
	if k.Namespace != "" && !nameRe.MatchString(k.Namespace) {
		errs = append(errs, i18n.Errorf("scaling.config.kube_namespace", "namespace", strconv.Quote(k.Namespace)))
	}
	if k.RequestTimeout.D() <= 0 || k.RequestTimeout.D() > time.Minute {
		errs = append(errs, i18n.Errorf("scaling.config.kube_request_timeout"))
	}
	if k.StaleAfter.D() < 10*time.Second {
		errs = append(errs, i18n.Errorf("scaling.config.kube_stale_after"))
	}
	return errs
}

// tokenFile, caFile are the effective credential paths.
func (k KubeAPI) tokenFile() string {
	if k.TokenFile != "" {
		return k.TokenFile
	}
	return saTokenFile
}

func (k KubeAPI) caFile() string {
	if k.CAFile != "" {
		return k.CAFile
	}
	return saCAFile
}

// describe is the mode in one line for the log (English, stable).
func (s *Scaling) describe() string {
	var b strings.Builder
	b.WriteString(s.Mode)
	switch s.Mode {
	case ScaleFixed:
		fmt.Fprintf(&b, " %d", s.Count)
	case ScaleDaemonSet:
		fmt.Fprintf(&b, " (DaemonSet %s)", s.DaemonSet)
	}
	if s.Manage {
		b.WriteString(", manage on")
	} else {
		b.WriteString(", dry run")
	}
	return b.String()
}
