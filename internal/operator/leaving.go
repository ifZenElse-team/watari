package operator

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/kube"
)

// Servers removed from spec.servers (#43).
//
// A server removed from a working object leaves the instances' configuration
// at once, but the cluster's slots at its bannin agent are released by the
// controller, which needs the agent's address and fingerprints that are no
// longer in the spec. The operator takes them from the controller
// configuration it applied last (the live ConfigMap: what the controller
// runs with) and keeps them in status.peers.leaving, written before the new
// configuration is applied: the status is the memory across operator and
// controller restarts, never the ConfigMap. The controller configuration
// lists them in accounts.leaving (with held from status.peers.slotsHeldAt)
// until the controller reports the release (accounts.leaving[].released) or
// spec.deletion.timeout has passed since the removal; then the entry is
// dropped. Events: SlotsReleasing when it starts, SlotsReleased or the
// Warning SlotsReleaseTimeout (with the slots that may be left and the
// command) when it ends; SlotsReleaseSkipped when nothing is to be released
// by the controller.
//
// A server added back (the same name) before the release finished stops
// leaving and keeps its slots. A server renamed (the same agent URL under
// another name) is not released either: the slots are named after the
// cluster and the instance, so they are the renamed server's slots; where
// the cluster held slots moves to the new name. A controller older than
// 1.9.0 ignores accounts.leaving and forgets the server, as before: the entry
// then ends with the timeout and its Warning event.

// leavingConfig is accounts.leaving of the controller configuration: the
// leaving servers the controller can verify (by their pins or the CA of
// spec.peers.caSecretRef).
func (in *renderInput) leavingConfig() []obj {
	p := in.eg.Spec.Peers
	ca := p != nil && p.CASecretRef != nil
	var held []string
	if in.eg.Status != nil && in.eg.Status.Peers != nil {
		held = in.eg.Status.Peers.SlotsHeldAt
	}
	var out []obj
	for _, l := range in.leaving {
		if len(l.Pins) == 0 && !ca {
			continue // nothing to verify the agent with: the entry ends with its timeout
		}
		if slices.ContainsFunc(in.eg.Spec.Servers, func(s v1.ServerSpec) bool { return s.Name == l.Server }) {
			continue
		}
		e := obj{"upstream": l.Server, "agent": l.AgentURL, "since": l.Since}
		if l.ServerName != "" {
			e["server_name"] = l.ServerName
		}
		if len(l.Pins) > 0 {
			e["pins"] = l.Pins
		}
		if slices.Contains(held, l.Server) {
			e["held"] = true
		}
		out = append(out, e)
	}
	return out
}

// appliedAgent is a server of the controller configuration as applied.
type appliedAgent struct {
	Upstream   string   `yaml:"upstream"`
	Agent      string   `yaml:"agent"`
	ServerName string   `yaml:"server_name"`
	Pins       []string `yaml:"pins"`
}

// appliedAgents reads accounts.servers of the controller configuration the
// controller runs with (the live ConfigMap); none when there is no such
// ConfigMap yet.
func (o *Operator) appliedAgents(ctx context.Context, in *renderInput) ([]appliedAgent, error) {
	name := in.controllerLiveConfig
	if name == "" {
		name = in.controllerCM()
	}
	var cm struct {
		existing
		Data map[string]string `json:"data"`
	}
	err := o.kc.Get(ctx, kube.Path("", "v1", in.n.ns, "configmaps", name), &cm)
	if kube.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if how, _ := ownedBy(&cm.existing, in.eg); how != ownMine {
		return nil, nil // not this object's configuration: nothing to take over
	}
	var cfg struct {
		Accounts *struct {
			Servers []appliedAgent `yaml:"servers"`
		} `yaml:"accounts"`
	}
	if err := yaml.Unmarshal([]byte(cm.Data["controller.yaml"]), &cfg); err != nil || cfg.Accounts == nil {
		return nil, nil //nolint:nilerr // not a configuration of ours: nothing to take over
	}
	return cfg.Accounts.Servers, nil
}

// updateLeaving brings status.peers.leaving up to date before the objects
// are applied: a server gone from the spec (by the live controller
// configuration) starts leaving; one whose release the controller reported,
// whose time is up, that was added back or renamed, stops. The status is
// written first (retry: it changed meanwhile, reconcile again); the events
// follow it. in.leaving gets the list to render.
func (o *Operator) updateLeaving(ctx context.Context, eg *v1.Egress, in *renderInput) (bool, error) {
	spec := in.eg.Spec
	var prev []v1.PeersLeaving
	var held []string
	if eg.Status != nil && eg.Status.Peers != nil {
		prev, held = eg.Status.Peers.Leaving, slices.Clone(eg.Status.Peers.SlotsHeldAt)
	}
	managed := spec.Peers != nil && in.managed()
	// The last managed server removed: the controller still releases its
	// slots, in the cluster it was given (status.peers.cluster).
	held0 := heldCluster(eg)
	current := map[string]string{} // name -> agent URL of the managed servers
	for _, s := range spec.Servers {
		if s.KeySource == "managed" && s.Agent != nil {
			current[s.Name] = s.Agent.URL
		}
	}
	applied, err := o.appliedAgents(ctx, in)
	if err != nil {
		o.log.Warn("controller configuration not read: a removed server is noticed on the next reconciliation", "egress", in.n.ns+"/"+in.n.egress, "error", err)
	}
	now := o.now()
	cands := slices.Clone(prev)
	fresh := map[string]bool{}
	for _, a := range applied {
		if _, ok := current[a.Upstream]; ok || a.Agent == "" || slices.ContainsFunc(cands, func(l v1.PeersLeaving) bool { return l.Server == a.Upstream }) {
			continue
		}
		cands = append(cands, v1.PeersLeaving{Server: a.Upstream, AgentURL: a.Agent, ServerName: a.ServerName, Pins: slices.Clone(a.Pins),
			Since: now.UTC().Format(time.RFC3339)})
		fresh[a.Upstream] = true
	}
	release := spec.Deletion.ReleaseSlots == nil || *spec.Deletion.ReleaseSlots
	timeout, _ := time.ParseDuration(string(spec.Deletion.Timeout))
	if timeout == 0 {
		timeout = 5 * time.Minute
	}
	cluster := held0
	if managed {
		cluster = cmp.Or(spec.Peers.Cluster, held0)
	}
	command := controller.DeleteSlotsCommand(cluster)
	rep, pollErr := o.report(in.n)
	var out []v1.PeersLeaving
	var events []func() // written once the status is stored
	ns := in.n.ns + "/" + in.n.egress
	for _, l := range cands {
		renamed := ""
		for name, url := range current {
			if sameAgentURL(url, l.AgentURL) {
				renamed = name
			}
		}
		state, released := leavingReport(rep, pollErr, l.Server)
		since, _ := time.Parse(time.RFC3339, l.Since)
		switch {
		case current[l.Server] != "":
			o.log.Info("server added back before its slots were released: the slots are kept", "egress", ns, "server", l.Server)
		case renamed != "":
			o.log.Info("server renamed (the same agent): its slots are the renamed server's, nothing is released", "egress", ns,
				"server", l.Server, "now", renamed)
			if i := slices.Index(held, l.Server); i >= 0 {
				held = slices.Delete(held, i, i+1)
				if !slices.Contains(held, renamed) {
					held = append(held, renamed)
					slices.Sort(held)
				}
			}
		case !release:
			m := i18n.M("op.server_slots_release_skipped", "server", l.Server, "cluster", cluster, "command", command)
			events = append(events, func() { o.event(ctx, eg, "Normal", ReasonSlotsReleaseSkipped, m) })
		case !managed && cluster == "":
			m := i18n.M("op.server_slots_no_agents", "server", l.Server)
			events = append(events, func() { o.event(ctx, eg, "Normal", ReasonSlotsReleaseSkipped, m) })
		case released:
			held = slices.DeleteFunc(held, func(s string) bool { return s == l.Server })
			m := i18n.M("op.server_slots_released", "server", l.Server, "text", state)
			events = append(events, func() { o.event(ctx, eg, "Normal", ReasonSlotsReleased, m) })
		case !fresh[l.Server] && (since.IsZero() || now.Sub(since) > timeout):
			m := i18n.M("op.server_slots_release_timeout", "server", l.Server, "timeout", i18n.Compact(timeout), "text", state,
				"cluster", cluster, "command", command)
			events = append(events, func() { o.event(ctx, eg, "Warning", ReasonSlotsReleaseTimeout, m) })
		default:
			out = append(out, l)
			if fresh[l.Server] {
				m := i18n.M("op.server_slots_releasing", "server", l.Server, "cluster", cluster, "timeout", i18n.Compact(timeout))
				events = append(events, func() { o.event(ctx, eg, "Normal", ReasonSlotsReleasing, m) })
			}
		}
	}
	in.leaving = out
	o.leavingPeers(eg, in)
	if !slices.EqualFunc(out, prev, sameLeaving) || !slices.Equal(held, slotsHeldAt(eg)) {
		upd := *eg
		st := v1.EgressStatus{}
		if eg.Status != nil {
			st = *eg.Status
		}
		p := v1.PeersStatus{}
		if st.Peers != nil {
			p = *st.Peers
		}
		p.Leaving, p.SlotsHeldAt = out, held
		st.Peers = &p
		upd.Status = &st
		var got v1.Egress
		err := o.kc.Request(ctx, http.MethodPut, egressPath(eg.Metadata.Namespace, eg.Metadata.Name, "status"), nil, "", upd, &got)
		if kube.IsConflict(err) {
			return true, nil
		}
		if err != nil {
			return false, fmt.Errorf("status.peers.leaving: %w", err)
		}
		*eg = got
		in.eg.Status = got.Status
	}
	for _, ev := range events {
		ev()
	}
	return false, nil
}

// peersOn reports whether the controller talks to the bannin agents: a
// managed server, or a server being removed whose slots it releases (also
// after the last managed server is gone: the accounts block, the client
// key pair and the CA stay mounted until the release is over).
func (in *renderInput) peersOn() bool {
	return in.eg.Spec.Peers != nil && (in.managed() || len(in.leavingConfig()) > 0)
}

// leavingPeers prepares the connection to the agents for the leaving
// servers when no managed server is left: spec.peers with the cluster the
// controller was given, and the client key pair it used.
func (o *Operator) leavingPeers(eg *v1.Egress, in *renderInput) {
	if in.managed() || len(in.leaving) == 0 {
		return
	}
	if in.eg.Spec.Peers == nil {
		in.eg.Spec.Peers = &v1.PeersSpec{}
	}
	if in.eg.Spec.Peers.Cluster == "" {
		in.eg.Spec.Peers.Cluster = heldCluster(eg)
	}
	if in.clientSecret == "" {
		in.clientSecret = in.eg.Spec.Peers.ClientSecretName
		if in.clientSecret == "" && eg.Status != nil && eg.Status.Peers != nil {
			in.clientSecret = eg.Status.Peers.ClientSecretName
		}
		if in.clientSecret == "" {
			in.clientSecret = in.n.peersClient()
		}
	}
}

// leavingReport is the controller's word on a leaving server: its text and
// whether nothing is left there to release. A controller older than 1.9.0
// says nothing.
func leavingReport(rep *engineReport, pollErr, server string) (i18n.Message, bool) {
	switch {
	case rep == nil && pollErr != "":
		return i18n.Plain(pollErr), false
	case rep == nil:
		return i18n.M("op.server_slots_no_report"), false
	case rep.Accounts.Leaving == nil:
		return i18n.M("op.server_slots_old_controller"), false
	}
	for _, l := range rep.Accounts.Leaving {
		if l.Upstream == server {
			return i18n.Plain(l.Text), l.Released
		}
	}
	return i18n.M("op.server_slots_no_report"), false
}

func sameLeaving(a, b v1.PeersLeaving) bool {
	return a.Server == b.Server && a.AgentURL == b.AgentURL && a.ServerName == b.ServerName && slices.Equal(a.Pins, b.Pins) && a.Since == b.Since
}

func slotsHeldAt(eg *v1.Egress) []string {
	if eg.Status == nil || eg.Status.Peers == nil {
		return nil
	}
	return eg.Status.Peers.SlotsHeldAt
}

// sameAgentURL reports whether two agent URLs name the same agent (as the
// controller compares them).
func sameAgentURL(a, b string) bool {
	norm := func(s string) string { return strings.ToLower(strings.TrimSuffix(s, "/")) }
	return norm(a) == norm(b)
}
