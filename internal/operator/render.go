package operator

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/awg"
	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// obj is a Kubernetes object as a map (serialized to JSON deterministically).
type obj = map[string]any

// desired is an object that should exist and where to apply it.
type desired struct {
	group, version, resource string
	name                     string
	body                     obj
}

func (d desired) kind() string { return d.body["kind"].(string) }

// renderInput is everything needed to build the objects of one Egress.
type renderInput struct {
	eg   *v1.Egress // spec with defaults applied
	n    names
	opNS string // operator namespace (the controller's NetworkPolicy lets it in)
	// lang is the operator language: the language of the rendered configs
	// when spec.language is empty.
	lang i18n.Lang

	copiesImage, controllerImage string
	copiesSelector               map[string]string // StatefulSet selector (an existing one is immutable)
	controllerSelector           map[string]string
	// copiesBuild is the build version of the instances' image when it is
	// the operator's own (the operator knows it); "" otherwise.
	copiesBuild string
	// expectedCopies is how many instances there should be according to the
	// controller (0: unknown).
	expectedCopies int
	// promote is the effective rollout gate: the promote annotation if it is
	// set (promoteAnnotated), else spec.rollout.promote.
	promote          string
	promoteAnnotated bool
	decommission     bool
	// leaving are the servers removed from spec.servers whose slots the
	// controller releases (status.peers.leaving, leaving.go).
	leaving        []v1.PeersLeaving
	serviceAccount string // ServiceAccount of the controller pods
	// appliedCluster is the peers cluster of the controller config once it has
	// been applied ("": not applied in this reconciliation).
	appliedCluster string
	clientSecret   string // Secret of the peers client key pair ("": no connection to agents)
	uiSession      *v1.SecretKeyRef

	// configGen is the configuration generation of this operator: the suffix
	// of the ConfigMap names ("" in tests: the bare bases). See configs.go.
	configGen string
	// controllerLiveConfig is the ConfigMap the live Deployment mounts.
	controllerLiveConfig string
	// prevCopiesConfigs and prevControllerConfigs are the ConfigMaps of
	// earlier generations that are not deleted yet; oldCopies and
	// oldControllers: pods that read them may still run.
	prevCopiesConfigs, prevControllerConfigs []string
	oldCopies, oldControllers                bool
	// copiesTemplate is the instances' pod template as the API holds it:
	// the StatefulSet's as read, then as this reconciliation applied it
	// (the status tells a rollout of a new template as pending until the
	// controller reports it, #85).
	copiesTemplate json.RawMessage
}

// withPrevious records the superseded ConfigMaps on a workload.
func withPrevious(meta obj, prev []string) obj {
	if len(prev) > 0 {
		meta["annotations"] = obj{AnnPreviousConfigs: strings.Join(prev, ",")}
	}
	return meta
}

// Instance draining: the pod sleeps preStopSeconds while it leaves the
// Service, then gets SIGTERM and lets the open connections run for the
// shutdown timeout. The timeout is the grace period minus the preStop sleep
// and shutdownMargin (time to close and exit before SIGKILL), and never less
// than minShutdownSeconds, which the default grace period of 35 s gives.
const (
	preStopSeconds     = 5
	shutdownMargin     = 5
	minShutdownSeconds = 25
)

// instanceReadyPath is the readiness probe of the instances (render.go,
// copies container).
const instanceReadyPath = "/readyz?stopping=ready"

// shutdownTimeout is shutdown.timeout of the instances for the pod's
// terminationGracePeriodSeconds (nil: the CRD default, 35).
func shutdownTimeout(grace *int64) string {
	g := int64(35)
	if grace != nil {
		g = *grace
	}
	return fmt.Sprintf("%ds", max(g-preStopSeconds-shutdownMargin, minShutdownSeconds))
}

func ownerRef(eg *v1.Egress) obj {
	return obj{"apiVersion": v1.APIVersion, "kind": v1.Kind, "name": eg.Metadata.Name, "uid": eg.Metadata.UID,
		"controller": true, "blockOwnerDeletion": true}
}

func (in *renderInput) meta(name, app string, extra map[string]string) obj {
	labels := in.n.commonLabels(app)
	maps.Copy(labels, extra)
	return obj{"name": name, "namespace": in.n.ns, "labels": labels, "ownerReferences": []obj{ownerRef(in.eg)}}
}

func (in *renderInput) managed() bool {
	return slices.ContainsFunc(in.eg.Spec.Servers, func(s v1.ServerSpec) bool { return s.KeySource == "managed" })
}

func (in *renderInput) fileKeys() bool {
	return slices.ContainsFunc(in.eg.Spec.Servers, func(s v1.ServerSpec) bool { return s.KeySource == "file" })
}

// redisTLS is the TLS block of the notification queue's Redis when TLS is in
// use (store: redis, the block present and not disabled); nil otherwise.
func redisTLS(s *v1.EgressSpec) *v1.RedisTLSSpec {
	q := s.Notifications.Queue
	if q.Store != "redis" || q.Redis == nil || q.Redis.TLS == nil {
		return nil
	}
	if t := q.Redis.TLS; t.Enabled == nil || *t.Enabled {
		return t
	}
	return nil
}

func socksPort(s *v1.EgressSpec) int32 {
	if s.Proxy.SOCKS5Port == nil {
		return 1080
	}
	return *s.Proxy.SOCKS5Port
}

// render builds all objects of an Egress except the Secrets the operator
// creates once.
func render(in *renderInput) ([]desired, error) {
	cc, err := copiesConfig(in)
	if err != nil {
		return nil, i18n.Wrap(err, "op.render.instance_config")
	}
	ctl, err := controllerConfig(in)
	if err != nil {
		return nil, i18n.Wrap(err, "op.render.controller_config")
	}
	out := []desired{
		// The configurations first: a pod of the new template must find its
		// ConfigMap. The names belong to this operator's generation, so no
		// running pod of an earlier one reads them (configs.go).
		configMap(in, in.copiesCM(), copiesApp, "config.yaml", cc),
		configMap(in, in.controllerCM(), controllerApp, "controller.yaml", ctl),
		statefulSet(in),
		proxyService(in),
		headlessService(in, in.n.headless(), copiesApp, in.copiesSelector),
		copiesPDB(in),
		deployment(in),
		clusterService(in, in.n.controller(), controllerApp, in.controllerSelector, "admin", adminPort, in.eg.Spec.UI.Service, false),
		headlessService(in, in.n.controllerHeadless(), controllerApp, in.controllerSelector),
		controllerPDB(in),
	}
	if in.eg.Spec.UI.Enabled {
		out = append(out, clusterService(in, in.n.ui(), controllerApp, in.controllerSelector, "ui", uiPort, in.eg.Spec.UI.Service, true))
	}
	if np := in.eg.Spec.Proxy.NetworkPolicy; np.Enabled == nil || *np.Enabled {
		out = append(out, copiesNetpol(in), controllerNetpol(in))
	}
	return out, nil
}

// optionalObjects are objects that may be absent (disabled in spec): the
// operator deletes them if they are its own and were not rendered.
func optionalObjects(n names) []desired {
	return []desired{
		{group: "", version: "v1", resource: "services", name: n.ui(), body: obj{"kind": "Service"}},
		{group: "networking.k8s.io", version: "v1", resource: "networkpolicies", name: n.netpol(), body: obj{"kind": "NetworkPolicy"}},
		{group: "networking.k8s.io", version: "v1", resource: "networkpolicies", name: n.controllerNetpol(), body: obj{"kind": "NetworkPolicy"}},
	}
}

func configMap(in *renderInput, name, app, key, data string) desired {
	return desired{group: "", version: "v1", resource: "configmaps", name: name, body: obj{
		"apiVersion": "v1", "kind": "ConfigMap", "metadata": in.meta(name, app, nil),
		"data": obj{key: data},
	}}
}

func toYAML(v any) (string, error) {
	b, err := yaml.Marshal(v)
	return string(b), err
}

func durOr(d v1.Duration, def string) string { return cmp.Or(string(d), def) }

// language is the language of the rendered configs: spec.language, or the
// operator language when it is empty.
func (in *renderInput) language() string {
	return cmp.Or(in.eg.Spec.Language, string(in.lang), string(i18n.Default))
}

// copiesConfig is the instance config (schema of internal/config); it is
// checked by the same parser the instance uses, so the operator never writes
// what an instance would reject.
func copiesConfig(in *renderInput) (string, error) {
	s := &in.eg.Spec
	ups := []obj{}
	for _, sv := range s.Servers {
		u := obj{"name": sv.Name, "key_source": sv.KeySource}
		set := func(k, v string) {
			if v != "" {
				u[k] = v
			}
		}
		set("endpoint", sv.Endpoint)
		set("title", sv.Title)
		set("hosting", sv.Hosting)
		set("city", sv.City)
		set("country", sv.Country)
		if sv.KeySource == "managed" {
			u["server_public_key"] = sv.ServerPublicKey
		}
		ups = append(ups, u)
	}
	socks := ""
	if p := socksPort(s); p > 0 {
		socks = fmt.Sprintf(":%d", p)
	}
	tunnels := obj{"config_file": tunnelsDir + "/{instance}.{upstream}.conf", "endpoint_resolve_interval": durOr(s.Tunnels.EndpointResolveInterval, "5m")}
	switch {
	case len(s.Tunnels.DNS) > 0:
		tunnels["dns"] = s.Tunnels.DNS
	case in.managed() && !s.Tunnels.DNSFromServer:
		// The parameters of a managed upstream arrive on the instance's
		// service port, which has no authentication: unless the object asks
		// for the server's DNS, the far-side DNS is pinned here, so a spoofed
		// delivery cannot replace it.
		dns := make([]string, 0, len(awg.DefaultDNS))
		for _, a := range awg.DefaultDNS {
			dns = append(dns, a.String())
		}
		tunnels["dns"] = dns
	}
	if s.Tunnels.MTU > 0 {
		tunnels["mtu"] = s.Tunnels.MTU
	}
	health := obj{"targets": s.Health.Targets, "interval": durOr(s.Health.Interval, "15s"), "timeout": durOr(s.Health.Timeout, "5s"),
		"fall": s.Health.Fall, "rise": s.Health.Rise}
	if len(s.Health.ExpectStatus) > 0 {
		health["expect_status"] = s.Health.ExpectStatus
	}
	exit := obj{"enabled": s.ExitDetection.Enabled == nil || *s.ExitDetection.Enabled, "url": s.ExitDetection.URL,
		"format": s.ExitDetection.Format, "interval": durOr(s.ExitDetection.Interval, "5m")}
	if len(s.ExitDetection.JSONFields) > 0 {
		exit["json_fields"] = s.ExitDetection.JSONFields
	}
	proxy := obj{"max_connections": s.Proxy.MaxConnections, "connect_timeout": durOr(s.Proxy.ConnectTimeout, "5s"),
		"idle_timeout": durOr(s.Proxy.IdleTimeout, "10m"), "allowed_clients": s.Proxy.AllowedClients, "connect_ports": s.Proxy.ConnectPorts}
	if len(s.Proxy.AllowedDestinations) > 0 {
		proxy["allowed_destinations"] = s.Proxy.AllowedDestinations
	}
	// Written only when set: the instance has the defaults.
	if s.Proxy.ResponseHeaderTimeout != "" {
		proxy["response_header_timeout"] = string(s.Proxy.ResponseHeaderTimeout)
	}
	if s.Proxy.MaxConnectionsPerClient != nil {
		proxy["max_connections_per_client"] = *s.Proxy.MaxConnectionsPerClient
	}
	listen := obj{"http": fmt.Sprintf(":%d", s.Proxy.HTTPPort), "socks5": socks, "admin": fmt.Sprintf(":%d", adminPort)}
	if s.Metrics.Enabled {
		listen["metrics"] = fmt.Sprintf(":%d", metricsPort)
	}
	cfg := obj{
		"language":  in.language(),
		"log_level": s.LogLevel,
		"listen":    listen,
		"tunnels":   tunnels,
		"upstreams": ups,
		"selection": obj{"policy": s.Proxy.Selection},
		"health":    health, "exit_detection": exit, "proxy": proxy,
		"managed":  obj{"state_dir": stateDir},
		"shutdown": obj{"timeout": shutdownTimeout(s.Copies.TerminationGracePeriodSeconds)},
	}
	notify := obj{}
	if tg := s.Notifications.Telegram; tg != nil {
		t := obj{"enabled": true, "token_file": telegramDir + "/token", "chat_id": tg.ChatID, "hold": durOr(tg.Hold, "45s"),
			"min_interval": durOr(tg.MinInterval, "10m")}
		if tg.ThreadID != 0 {
			t["thread_id"] = tg.ThreadID
		}
		if tg.Prefix != "" {
			t["prefix"] = tg.Prefix
		}
		// Empty: omitted, the notifications follow the instance language.
		if l := s.Notifications.Language; l != "" {
			t["language"] = l
		}
		notify["telegram"] = t
	}
	if q := s.Notifications.Queue; q.Store == "redis" && q.Redis != nil {
		r := obj{}
		if q.Redis.Addr != "" {
			r["addr"] = q.Redis.Addr
		}
		if len(q.Redis.SentinelAddrs) > 0 {
			r["sentinel_addrs"] = q.Redis.SentinelAddrs
		}
		for k, v := range map[string]string{"master_name": q.Redis.MasterName, "username": q.Redis.Username, "key_prefix": q.Redis.KeyPrefix} {
			if v != "" {
				r[k] = v
			}
		}
		if q.Redis.DB > 0 {
			r["db"] = q.Redis.DB
		}
		if q.Redis.PasswordSecretRef != nil {
			r["password_file"] = redisDir + "/password"
		}
		if t := redisTLS(s); t != nil {
			tl := obj{"enabled": true}
			if t.CASecretRef != nil {
				tl["ca_file"] = redisCADir + "/ca.crt"
			}
			if t.ServerName != "" {
				tl["server_name"] = t.ServerName
			}
			if t.InsecureSkipVerify {
				tl["insecure_skip_verify"] = true
			}
			r["tls"] = tl
		}
		notify["queue"] = obj{"store": "redis", "redis": r}
	}
	if len(notify) > 0 {
		cfg["notify"] = notify
	}
	text, err := toYAML(cfg)
	if err != nil {
		return "", err
	}
	if _, err := config.Parse([]byte(text)); err != nil {
		return "", err
	}
	return text, nil
}

// controllerConfig is the controller config (schema of internal/controller),
// checked by the controller's own parser.
func controllerConfig(in *renderInput) (string, error) {
	s := &in.eg.Spec
	n := in.n
	ups := []obj{}
	for _, sv := range s.Servers {
		ups = append(ups, obj{"name": sv.Name})
	}
	cfg := obj{
		"language":  in.language(),
		"log_level": s.LogLevel,
		"listen":    fmt.Sprintf(":%d", adminPort),
		"upstreams": ups,
		"discovery": obj{"dns": n.svcDNS(n.headless()), "port": adminPort, "port_name": "admin"},
		"poll":      obj{"interval": durOr(s.Controller.PollInterval, "5s")},
		"reload":    obj{"interval": "5s"},
		"replicas":  obj{"dns": n.svcDNS(n.controllerHeadless()), "port": adminPort},
	}
	if s.Metrics.Enabled {
		cfg["metrics_listen"] = fmt.Sprintf(":%d", metricsPort)
	}
	if uid := in.eg.Metadata.UID; uid != "" {
		// Whose controller it is: the operator takes the status only from the
		// controller of this object, not from the one of a deleted object of
		// the same name that is still terminating behind the same Service.
		cfg["object_uid"] = uid
	}
	if ts := in.eg.Metadata.CreationTimestamp; ts != "" {
		// When it was created: the controller takes the answers of the
		// instances started after it before it has the pod lists (a
		// controller restarted in a running object does not wait for
		// them). An older controller ignores the key (with a warning).
		cfg["object_created"] = ts
	}
	if len(s.Controller.DegradeOn) > 0 {
		cfg["verdict"] = obj{"degrade_on": s.Controller.DegradeOn}
	}
	if tg := s.Notifications.Telegram; tg != nil && (tg.Alert == nil || *tg.Alert) {
		a := obj{"enabled": true, "token_file": ctlTelegramDir + "/token", "chat_id": tg.ChatID,
			"hold": durOr(tg.AlertHold, "60s"), "repeat": durOr(tg.AlertRepeat, "30m"),
			"paths": obj{"proxy_port": s.Proxy.HTTPPort, "egress_service": n.svcDNS(n.proxyService()) + fmt.Sprintf(":%d", s.Proxy.HTTPPort)},
			"peers": obj{"dns": n.svcDNS(n.controllerHeadless()), "port": adminPort}}
		if tg.ThreadID != 0 {
			a["thread_id"] = tg.ThreadID
		}
		a["prefix"] = cmp.Or(tg.Prefix, in.eg.Metadata.Name)
		// Empty: omitted, the alert follows the controller language.
		if l := s.Notifications.Language; l != "" {
			a["language"] = l
		}
		cfg["alert"] = a
	}
	if in.peersOn() {
		p := s.Peers
		if p == nil { // the operator always sets it (withDefaults); the parser below rejects the empty cluster
			p = &v1.PeersSpec{}
		}
		tls := obj{"cert_file": ctlPeersTLSDir + "/tls.crt", "key_file": ctlPeersTLSDir + "/tls.key"}
		if p.CASecretRef != nil {
			tls["ca_file"] = ctlPeersCADir + "/ca.crt"
		}
		servers := []obj{}
		for _, sv := range s.Servers {
			if sv.KeySource != "managed" || sv.Agent == nil {
				continue
			}
			srv := obj{"upstream": sv.Name, "agent": sv.Agent.URL}
			if sv.Agent.ServerName != "" {
				srv["server_name"] = sv.Agent.ServerName
			}
			if len(sv.Agent.Pins) > 0 {
				srv["pins"] = sv.Agent.Pins
			}
			if sv.Agent.JoinTokenSecretRef != nil {
				srv["join_token_file"] = ctlPeersJoinDir + "/" + sv.Name
			}
			// Where slots of the cluster were seen (status.peers.slotsHeldAt):
			// on deletion the controller waits only for such an agent that
			// does not answer; while the object works, a refusal there is a
			// lost registration, and at any other agent one not made yet
			// (awaiting_registration). Written once, when the first slot is
			// seen: the status is the memory across controller restarts.
			if in.eg.Status != nil && in.eg.Status.Peers != nil && slices.Contains(in.eg.Status.Peers.SlotsHeldAt, sv.Name) {
				srv["held"] = true
			}
			servers = append(servers, srv)
		}
		acc := obj{"cluster": p.Cluster, "instance_prefix": n.copies(), "tls": tls, "servers": servers,
			"interval": durOr(p.Interval, "30s"), "renew_interval": durOr(p.RenewInterval, "1h"),
			"orphan_after": durOr(p.OrphanAfter, "30m"), "active_handshake": durOr(p.ActiveHandshake, "3m"),
			"pending_grace": durOr(p.PendingGrace, "2m"), "request_timeout": durOr(p.RequestTimeout, "15s")}
		if p.Label != "" {
			acc["label"] = p.Label
		}
		if in.decommission {
			acc["decommission"] = true
		}
		if l := in.leavingConfig(); len(l) > 0 {
			acc["leaving"] = l
		}
		cfg["accounts"] = acc
	}
	if s.UI.Enabled {
		ui := obj{"enabled": true, "listen": fmt.Sprintf(":%d", uiPort), "password_file": ctlUIDir + "/password",
			"session_secret_file": ctlUIDir + "/session-secret", "session_ttl": durOr(s.UI.SessionTTL, "12h"),
			"title": cmp.Or(s.UI.Title, in.eg.Metadata.Name)}
		if len(s.UI.TrustedProxies) > 0 {
			ui["trusted_proxies"] = s.UI.TrustedProxies
		}
		// auto is the controller's default: written only when it differs.
		if m := s.UI.SecureCookies; m != "" && m != "auto" {
			ui["secure_cookies"] = m
		}
		cfg["ui"] = ui
	}
	c := s.Copies
	sc := obj{"mode": c.Mode, "min": c.Min, "manage": c.Manage == nil || *c.Manage,
		"statefulset": n.copies(), "daemonset": n.daemonSet(),
		"change_interval": durOr(c.ChangeInterval, "2m"), "switch_grace": durOr(c.SwitchGrace, "20m"),
		"start_grace": durOr(c.StartGrace, "3m"), "maintenance_grace": durOr(c.MaintenanceGrace, "30m"),
		"kubernetes": obj{"namespace": n.ns},
		// Texts for people name the fields of the Egress object
		// (spec.copies.count), not the keys of this generated file.
		"setting_names": "egress",
		// The controller lists its own pods by it and reports the ConfigMaps
		// they mount: a previous configuration is deleted only when no pod
		// mounts it (configs.go).
		"controller_selector": in.controllerSelector}
	if c.Mode == "fixed" {
		sc["count"] = c.Count
		sc["respect_capacity"] = c.RespectCapacity == nil || *c.RespectCapacity
	}
	cfg["scaling"] = sc
	r := s.Rollout
	ro := obj{"promote": cmp.Or(in.promote, r.Promote, "manual"), "soak": durOr(r.Soak, "2m"), "pause": durOr(r.Pause, "30s"),
		"verify_timeout": durOr(r.VerifyTimeout, "10m"), "min_available": r.MinAvailable}
	if r.Canary != "" {
		ro["canary"] = r.Canary
	}
	// Texts for people say where the promotion is set on the Egress object:
	// the annotation (it overrides the field) or spec.rollout.promote.
	ro["promote_source"] = controller.PromoteSourceSpec
	if in.promoteAnnotated {
		ro["promote_source"] = controller.PromoteSourceAnnotation
	}
	// The full resource name: a short "egress" may name the kind of another
	// API group installed in the same cluster.
	ro["promote_hint"] = fmt.Sprintf("kubectl -n %s annotate %s %s %s={version} --overwrite", n.ns, Resource, in.eg.Metadata.Name, AnnPromote)
	cfg["rollout"] = ro
	text, err := toYAML(cfg)
	if err != nil {
		return "", err
	}
	if _, err := controller.ParseConfig([]byte(text)); err != nil {
		return "", err
	}
	return text, nil
}

// raw returns an arbitrary spec object (tolerations, resources...) as a value.
func raw(m json.RawMessage, def any) any {
	if len(m) == 0 || string(m) == "null" {
		return def
	}
	var v any
	if err := json.Unmarshal(m, &v); err != nil {
		return def
	}
	return v
}

func rawList(l []v1.Object) []any {
	out := make([]any, 0, len(l))
	for _, m := range l {
		out = append(out, raw(m, obj{}))
	}
	return out
}

func strictPodSC() obj {
	return obj{"runAsNonRoot": true, "runAsUser": 65534, "runAsGroup": 65534, "fsGroup": 65534,
		"seccompProfile": obj{"type": "RuntimeDefault"}}
}

func strictContainerSC() obj {
	return obj{"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "privileged": false,
		"capabilities": obj{"drop": []string{"ALL"}}}
}

func pullSecrets(s *v1.EgressSpec) []obj {
	out := []obj{}
	for _, r := range s.ImagePullSecrets {
		out = append(out, obj{"name": r.Name})
	}
	return out
}

func secretVolume(name, secret string, items []obj) obj {
	sv := obj{"secretName": secret, "defaultMode": 0o440}
	if len(items) > 0 {
		sv["items"] = items
	}
	return obj{"name": name, "secret": sv}
}

// joinTokenSources is the content of the controller's join token volume: the
// token of every managed server that has agent.joinTokenSecretRef, in a file
// named after the server. The Secrets are optional: one that appears later
// shows up in the running pod, and one deleted after the registration does
// not keep the controller from starting. The kubelet mounts them, so the
// controller's ServiceAccount needs no access to Secrets.
func joinTokenSources(s *v1.EgressSpec) []obj {
	var out []obj
	for _, sv := range s.Servers {
		if sv.KeySource != "managed" || sv.Agent == nil || sv.Agent.JoinTokenSecretRef == nil {
			continue
		}
		ref := sv.Agent.JoinTokenSecretRef
		out = append(out, obj{"secret": obj{"name": ref.Name, "items": keyItem(cmp.Or(ref.Key, "token"), sv.Name), "optional": true}})
	}
	return out
}

func keyItem(key, path string) []obj { return []obj{{"key": key, "path": path}} }

// statefulSet is the instances (the template is built from spec).
// spec.replicas is not set: the controller owns the number (scale
// subresource).
func statefulSet(in *renderInput) desired {
	s := &in.eg.Spec
	n := in.n
	labels := n.commonLabels(copiesApp)
	maps.Copy(labels, in.copiesSelector)
	podLabels := maps.Clone(labels)
	maps.Copy(podLabels, s.Copies.PodLabels)
	maps.Copy(podLabels, in.copiesSelector)
	mounts := []obj{
		{"name": "config", "mountPath": copiesConfDir, "readOnly": true},
		{"name": "state", "mountPath": stateDir},
	}
	vols := []obj{
		{"name": "config", "configMap": obj{"name": in.copiesCM()}},
		{"name": "state", "emptyDir": obj{"medium": "Memory", "sizeLimit": "1Mi"}},
	}
	if in.fileKeys() {
		mounts = append(mounts, obj{"name": "tunnels", "mountPath": tunnelsDir, "readOnly": true})
		vols = append(vols, obj{"name": "tunnels", "secret": obj{"secretName": s.Tunnels.KeysSecretName, "defaultMode": 0o400}})
	}
	if tg := s.Notifications.Telegram; tg != nil {
		mounts = append(mounts, obj{"name": "telegram", "mountPath": telegramDir, "readOnly": true})
		vols = append(vols, secretVolume("telegram", tg.TokenSecretRef.Name, keyItem(tg.TokenSecretRef.Key, "token")))
	}
	if q := s.Notifications.Queue; q.Store == "redis" && q.Redis != nil && q.Redis.PasswordSecretRef != nil {
		mounts = append(mounts, obj{"name": "redis", "mountPath": redisDir, "readOnly": true})
		vols = append(vols, secretVolume("redis", q.Redis.PasswordSecretRef.Name, keyItem(q.Redis.PasswordSecretRef.Key, "password")))
	}
	if t := redisTLS(s); t != nil && t.CASecretRef != nil {
		mounts = append(mounts, obj{"name": "redis-ca", "mountPath": redisCADir, "readOnly": true})
		vols = append(vols, secretVolume("redis-ca", t.CASecretRef.Name, keyItem(t.CASecretRef.Key, "ca.crt")))
	}
	ports := []obj{{"name": "http-proxy", "containerPort": s.Proxy.HTTPPort}}
	if p := socksPort(s); p > 0 {
		ports = append(ports, obj{"name": "socks5", "containerPort": p})
	}
	ports = append(ports, obj{"name": "admin", "containerPort": adminPort})
	if s.Metrics.Enabled {
		ports = append(ports, obj{"name": "metrics", "containerPort": metricsPort})
	}
	container := obj{
		"name": "watari", "image": in.copiesImage, "imagePullPolicy": s.Image.PullPolicy,
		"args": []string{"-config", copiesConfDir + "/config.yaml"},
		"env": []obj{
			{"name": "WATARI_INSTANCE", "valueFrom": obj{"fieldRef": obj{"fieldPath": "metadata.name"}}},
			{"name": "WATARI_NODE", "valueFrom": obj{"fieldRef": obj{"fieldPath": "spec.nodeName"}}},
			{"name": "GOMEMLIMIT", "valueFrom": obj{"resourceFieldRef": obj{"resource": "limits.memory", "divisor": "1"}}},
		},
		"ports":           ports,
		"securityContext": raw(s.Copies.SecurityContext, strictContainerSC()),
		"resources": raw(s.Copies.Resources, obj{"requests": obj{"cpu": "50m", "memory": "64Mi"},
			"limits": obj{"memory": "256Mi"}}),
		"startupProbe": obj{"httpGet": obj{"path": "/healthz", "port": "admin"}, "periodSeconds": 1, "failureThreshold": 30},
		// stopping=ready: a pod being deleted is out of the Service anyway;
		// its drain is not a failed probe, a Warning event, every 5 s (#59).
		// An instance older than 1.9.1 ignores the parameter.
		"readinessProbe": obj{"httpGet": obj{"path": instanceReadyPath, "port": "admin"}, "periodSeconds": 5, "failureThreshold": 2},
		"livenessProbe":  obj{"httpGet": obj{"path": "/healthz", "port": "admin"}, "periodSeconds": 20, "failureThreshold": 3},
		"lifecycle":      obj{"preStop": obj{"sleep": obj{"seconds": preStopSeconds}}},
		"volumeMounts":   mounts,
	}
	podSpec := obj{
		"automountServiceAccountToken":  false,
		"enableServiceLinks":            false,
		"terminationGracePeriodSeconds": *s.Copies.TerminationGracePeriodSeconds,
		"securityContext":               raw(s.Copies.PodSecurityContext, strictPodSC()),
		"containers":                    []obj{container},
		"volumes":                       vols,
		// At most one StatefulSet instance per node; the rule does not apply to
		// DaemonSet instances (label <group>/copies): while the mode is being
		// switched there may be two on a node.
		"affinity": obj{"podAntiAffinity": obj{"requiredDuringSchedulingIgnoredDuringExecution": []obj{{
			"labelSelector": obj{"matchLabels": in.copiesSelector,
				"matchExpressions": []obj{{"key": controller.LabelCopies, "operator": "DoesNotExist"}}},
			"topologyKey": "kubernetes.io/hostname",
		}}}},
	}
	if ps := pullSecrets(s); len(ps) > 0 {
		podSpec["imagePullSecrets"] = ps
	}
	if len(s.Copies.NodeSelector) > 0 {
		podSpec["nodeSelector"] = s.Copies.NodeSelector
	}
	if len(s.Copies.Tolerations) > 0 {
		podSpec["tolerations"] = rawList(s.Copies.Tolerations)
	}
	if s.Copies.PriorityClassName != "" {
		podSpec["priorityClassName"] = s.Copies.PriorityClassName
	}
	tmplMeta := obj{"labels": podLabels}
	// The values of spec.copies.podAnnotations win over the scrape annotations.
	ann := scrapeAnnotations(s)
	maps.Copy(ann, s.Copies.PodAnnotations)
	if in.copiesBuild != "" {
		// The build the image runs: the controller shows it as the version
		// being rolled out when the tag of the image reference names another
		// one (controller.AnnVersion).
		ann[controller.AnnVersion] = in.copiesBuild
	}
	if len(ann) > 0 {
		tmplMeta["annotations"] = ann
	}
	meta := withPrevious(in.meta(n.copies(), copiesApp, in.copiesSelector), in.prevCopiesConfigs)
	return desired{group: "apps", version: "v1", resource: "statefulsets", name: n.copies(), body: obj{
		"apiVersion": "apps/v1", "kind": "StatefulSet", "metadata": meta,
		"spec": obj{
			"serviceName":         n.headless(),
			"podManagementPolicy": "Parallel",
			"minReadySeconds":     s.Copies.MinReadySeconds,
			// The controller runs rollouts: Kubernetes does not recreate pods by itself.
			"updateStrategy": obj{"type": "OnDelete"},
			"selector":       obj{"matchLabels": in.copiesSelector},
			"template":       obj{"metadata": tmplMeta, "spec": podSpec},
		},
	}}
}

func servicePorts(s *v1.EgressSpec) []obj {
	ports := []obj{{"name": "http-proxy", "port": s.Proxy.HTTPPort, "targetPort": "http-proxy"}}
	if p := socksPort(s); p > 0 {
		ports = append(ports, obj{"name": "socks5", "port": p, "targetPort": "socks5"})
	}
	return ports
}

func proxyService(in *renderInput) desired {
	sv := in.eg.Spec.Proxy.Service
	meta := in.meta(in.n.proxyService(), copiesApp, sv.Labels)
	if len(sv.Annotations) > 0 {
		meta["annotations"] = sv.Annotations
	}
	return desired{group: "", version: "v1", resource: "services", name: in.n.proxyService(), body: obj{
		"apiVersion": "v1", "kind": "Service", "metadata": meta,
		"spec": obj{"type": cmp.Or(sv.Type, "ClusterIP"), "selector": in.copiesSelector, "ports": servicePorts(&in.eg.Spec)},
	}}
}

// headlessService is DNS of all instances, including those not ready
// (discovery of instances and of controller replicas).
func headlessService(in *renderInput, name, app string, sel map[string]string) desired {
	return desired{group: "", version: "v1", resource: "services", name: name, body: obj{
		"apiVersion": "v1", "kind": "Service", "metadata": in.meta(name, app, nil),
		"spec": obj{"clusterIP": "None", "publishNotReadyAddresses": true, "selector": sel,
			"ports": []obj{{"name": "admin", "port": adminPort, "targetPort": "admin"}}},
	}}
}

func clusterService(in *renderInput, name, app string, sel map[string]string, port string, num int, sv v1.ServiceSpec, useSpec bool) desired {
	meta := in.meta(name, app, nil)
	typ := "ClusterIP"
	if useSpec {
		typ = cmp.Or(sv.Type, typ)
		maps.Copy(meta["labels"].(map[string]string), sv.Labels)
		if len(sv.Annotations) > 0 {
			meta["annotations"] = sv.Annotations
		}
	}
	return desired{group: "", version: "v1", resource: "services", name: name, body: obj{
		"apiVersion": "v1", "kind": "Service", "metadata": meta,
		"spec": obj{"type": typ, "selector": sel, "ports": []obj{{"name": port, "port": num, "targetPort": port}}},
	}}
}

// copiesPDB uses minAvailable as an integer (a DaemonSet has no scale
// subresource, so maxUnavailable does not work with it): instances - 1.
func copiesPDB(in *renderInput) desired {
	exp := in.expectedCopies
	if exp == 0 && in.eg.Spec.Copies.Mode == "fixed" {
		exp = int(in.eg.Spec.Copies.Count)
	}
	minAvail := max(exp-1, 0)
	if exp == 0 {
		minAvail = 1
	}
	return desired{group: "policy", version: "v1", resource: "poddisruptionbudgets", name: in.n.pdb(), body: obj{
		"apiVersion": "policy/v1", "kind": "PodDisruptionBudget", "metadata": in.meta(in.n.pdb(), copiesApp, nil),
		"spec": obj{"minAvailable": minAvail, "selector": obj{"matchLabels": in.copiesSelector}},
	}}
}

func controllerPDB(in *renderInput) desired {
	return desired{group: "policy", version: "v1", resource: "poddisruptionbudgets", name: in.n.controller(), body: obj{
		"apiVersion": "policy/v1", "kind": "PodDisruptionBudget", "metadata": in.meta(in.n.controller(), controllerApp, nil),
		// minAvailable (not maxUnavailable), as for the instances and in previous installations.
		"spec": obj{"minAvailable": max(in.eg.Spec.Controller.Replicas-1, 0), "selector": obj{"matchLabels": in.controllerSelector}},
	}}
}

// deployment is the controller (`watari controller`) in the operator image.
func deployment(in *renderInput) desired {
	s := &in.eg.Spec
	n := in.n
	labels := n.commonLabels(controllerApp)
	maps.Copy(labels, in.controllerSelector)
	mounts := []obj{{"name": "config", "mountPath": ctlConfDir, "readOnly": true}}
	vols := []obj{{"name": "config", "configMap": obj{"name": in.controllerCM()}}}
	if in.peersOn() && in.clientSecret != "" {
		mounts = append(mounts, obj{"name": "peers-tls", "mountPath": ctlPeersTLSDir, "readOnly": true})
		vols = append(vols, secretVolume("peers-tls", in.clientSecret, []obj{{"key": "tls.crt", "path": "tls.crt"}, {"key": "tls.key", "path": "tls.key"}}))
		if ca := s.Peers.CASecretRef; ca != nil {
			mounts = append(mounts, obj{"name": "peers-ca", "mountPath": ctlPeersCADir, "readOnly": true})
			vols = append(vols, secretVolume("peers-ca", ca.Name, keyItem(ca.Key, "ca.crt")))
		}
		if src := joinTokenSources(s); len(src) > 0 {
			mounts = append(mounts, obj{"name": "peers-join", "mountPath": ctlPeersJoinDir, "readOnly": true})
			vols = append(vols, obj{"name": "peers-join", "projected": obj{"defaultMode": 0o440, "sources": src}})
		}
	}
	if tg := s.Notifications.Telegram; tg != nil && (tg.Alert == nil || *tg.Alert) {
		mounts = append(mounts, obj{"name": "telegram", "mountPath": ctlTelegramDir, "readOnly": true})
		vols = append(vols, secretVolume("telegram", tg.TokenSecretRef.Name, keyItem(tg.TokenSecretRef.Key, "token")))
	}
	ports := []obj{{"name": "admin", "containerPort": adminPort}}
	if s.UI.Enabled && s.UI.PasswordSecretRef != nil && in.uiSession != nil {
		ports = append(ports, obj{"name": "ui", "containerPort": uiPort})
		mounts = append(mounts, obj{"name": "ui", "mountPath": ctlUIDir, "readOnly": true})
		vols = append(vols, obj{"name": "ui", "projected": obj{"defaultMode": 0o440, "sources": []obj{
			{"secret": obj{"name": s.UI.PasswordSecretRef.Name, "items": keyItem(s.UI.PasswordSecretRef.Key, "password")}},
			{"secret": obj{"name": in.uiSession.Name, "items": keyItem(in.uiSession.Key, "session-secret")}},
		}}})
	}
	if s.Metrics.Enabled {
		ports = append(ports, obj{"name": "metrics", "containerPort": metricsPort})
	}
	container := obj{
		"name": "controller", "image": in.controllerImage, "imagePullPolicy": s.Image.PullPolicy,
		"args": []string{"controller", "-config", ctlConfDir + "/controller.yaml"},
		"env": []obj{
			{"name": "GOMEMLIMIT", "valueFrom": obj{"resourceFieldRef": obj{"resource": "limits.memory", "divisor": "1"}}},
			// The ConfigMap of the mounted file: the controller watches it
			// through the API and applies a change within seconds, not when
			// the kubelet refreshes the file (a minute or more).
			{"name": "WATARI_CONFIGMAP", "value": n.ns + "/" + in.controllerCM()},
		},
		"ports":           ports,
		"securityContext": strictContainerSC(),
		"resources": raw(s.Controller.Resources, obj{"requests": obj{"cpu": "10m", "memory": "32Mi"},
			"limits": obj{"memory": "128Mi"}}),
		"startupProbe":   obj{"httpGet": obj{"path": "/healthz", "port": "admin"}, "periodSeconds": 1, "failureThreshold": 30},
		"readinessProbe": obj{"httpGet": obj{"path": "/readyz", "port": "admin"}, "periodSeconds": 5, "failureThreshold": 3},
		"livenessProbe":  obj{"httpGet": obj{"path": "/healthz", "port": "admin"}, "periodSeconds": 20, "failureThreshold": 3},
		"volumeMounts":   mounts,
	}
	podSpec := obj{
		"serviceAccountName":            in.serviceAccount,
		"automountServiceAccountToken":  true,
		"enableServiceLinks":            false,
		"terminationGracePeriodSeconds": 10,
		"securityContext":               strictPodSC(),
		"containers":                    []obj{container},
		"volumes":                       vols,
		"affinity": obj{"podAntiAffinity": obj{"preferredDuringSchedulingIgnoredDuringExecution": []obj{{
			"weight": 100, "podAffinityTerm": obj{"labelSelector": obj{"matchLabels": in.controllerSelector}, "topologyKey": "kubernetes.io/hostname"},
		}}}},
		// The preference alone is not enough: during a rolling update the
		// scheduler happily puts both new replicas on one node. The spread is
		// mandatory and counted among the pods of the same revision
		// (pod-template-hash) and only over the nodes the pod can run on
		// (taints honoured), so a single-node cluster and a cordoned node do
		// not leave a replica Pending.
		"topologySpreadConstraints": []obj{{
			"maxSkew": 1, "topologyKey": "kubernetes.io/hostname", "whenUnsatisfiable": "DoNotSchedule",
			"labelSelector":      obj{"matchLabels": in.controllerSelector},
			"matchLabelKeys":     []string{"pod-template-hash"},
			"nodeAffinityPolicy": "Honor", "nodeTaintsPolicy": "Honor",
		}},
	}
	if ps := pullSecrets(s); len(ps) > 0 {
		podSpec["imagePullSecrets"] = ps
	}
	if len(s.Controller.NodeSelector) > 0 {
		podSpec["nodeSelector"] = s.Controller.NodeSelector
	}
	if len(s.Controller.Tolerations) > 0 {
		podSpec["tolerations"] = rawList(s.Controller.Tolerations)
	}
	if s.Controller.PriorityClassName != "" {
		podSpec["priorityClassName"] = s.Controller.PriorityClassName
	}
	tmplMeta := obj{"labels": labels}
	if ann := scrapeAnnotations(s); len(ann) > 0 {
		tmplMeta["annotations"] = ann
	}
	return desired{group: "apps", version: "v1", resource: "deployments", name: n.controller(), body: obj{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": withPrevious(in.meta(n.controller(), controllerApp, in.controllerSelector), in.prevControllerConfigs),
		"spec": obj{
			"replicas": s.Controller.Replicas, "revisionHistoryLimit": 3,
			"selector": obj{"matchLabels": in.controllerSelector},
			"template": obj{"metadata": tmplMeta, "spec": podSpec},
		},
	}}
}

func port(p any) obj { return obj{"protocol": "TCP", "port": p} }

// scrapeAnnotations are the pod annotations that point a Prometheus with
// annotation-based discovery at the metrics port (empty: the port is off or
// spec.metrics.podAnnotations is false).
func scrapeAnnotations(s *v1.EgressSpec) map[string]string {
	if !s.Metrics.Enabled || (s.Metrics.PodAnnotations != nil && !*s.Metrics.PodAnnotations) {
		return map[string]string{}
	}
	return map[string]string{"prometheus.io/scrape": "true", "prometheus.io/port": fmt.Sprint(metricsPort), "prometheus.io/path": "/metrics"}
}

// metricsRule is the ingress rule of the metrics port: open to
// spec.metrics.from, or to everyone when it is empty (the port serves only
// GET /metrics). nil: the port is off.
func metricsRule(s *v1.EgressSpec) obj {
	if !s.Metrics.Enabled {
		return nil
	}
	rule := obj{"ports": []obj{port(metricsPort)}}
	if from := rawList(s.Metrics.From); len(from) > 0 {
		rule["from"] = from
	}
	return rule
}

// copiesNetpol: the proxy is open to this Egress's own namespace (unless
// allowSameNamespace is false), to "from" (added to it, not replacing it)
// and to the controller; the instances' service port (it has PUT
// /v1/tunnels/{upstream}) only to the controller; the metrics port (when
// enabled) to spec.metrics.from.
func copiesNetpol(in *renderInput) desired {
	s := &in.eg.Spec
	ctlPeer := obj{"podSelector": obj{"matchLabels": in.controllerSelector}}
	var from []any
	if same := s.Proxy.NetworkPolicy.AllowSameNamespace; same == nil || *same {
		from = append(from, obj{"podSelector": obj{}})
	}
	from = append(from, rawList(s.Proxy.NetworkPolicy.From)...)
	from = append(from, ctlPeer)
	proxyPorts := []obj{port(s.Proxy.HTTPPort)}
	if p := socksPort(s); p > 0 {
		proxyPorts = append(proxyPorts, port(p))
	}
	ingress := []obj{
		{"from": from, "ports": proxyPorts},
		{"from": []obj{ctlPeer}, "ports": []obj{port(adminPort)}},
	}
	if r := metricsRule(s); r != nil {
		ingress = append(ingress, r)
	}
	return desired{group: "networking.k8s.io", version: "v1", resource: "networkpolicies", name: in.n.netpol(), body: obj{
		"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy", "metadata": in.meta(in.n.netpol(), copiesApp, nil),
		"spec": obj{
			"podSelector": obj{"matchLabels": in.copiesSelector},
			"policyTypes": []string{"Ingress"},
			"ingress":     ingress,
		},
	}}
}

// controllerNetpol: the controller's service port is open to its replicas
// (leader/follower coordination) and the operator pods (object status);
// the UI is open to everyone (password login; from outside only through an
// Ingress with TLS); the metrics port (when enabled) to spec.metrics.from.
func controllerNetpol(in *renderInput) desired {
	ctlPeer := obj{"podSelector": obj{"matchLabels": in.controllerSelector}}
	// The operator pods of the operator namespace (its own namespace is known
	// from POD_NAMESPACE): it reads the controller's /status for the object
	// status, also from another namespace.
	opPeer := obj{"namespaceSelector": obj{"matchLabels": obj{"kubernetes.io/metadata.name": in.opNS}},
		"podSelector": obj{"matchLabels": obj{"app.kubernetes.io/name": operatorApp}}}
	ingress := []obj{{"from": []obj{ctlPeer, opPeer}, "ports": []obj{port(adminPort)}}}
	if in.eg.Spec.UI.Enabled {
		ingress = append(ingress, obj{"ports": []obj{port(uiPort)}})
	}
	if r := metricsRule(&in.eg.Spec); r != nil {
		ingress = append(ingress, r)
	}
	return desired{group: "networking.k8s.io", version: "v1", resource: "networkpolicies", name: in.n.controllerNetpol(), body: obj{
		"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy", "metadata": in.meta(in.n.controllerNetpol(), controllerApp, nil),
		"spec": obj{"podSelector": obj{"matchLabels": in.controllerSelector}, "policyTypes": []string{"Ingress"}, "ingress": ingress},
	}}
}

// imageRef builds an image reference: repository[:tag][@digest].
func imageRef(repo, tag, digest string) string {
	ref := repo
	if tag != "" {
		ref += ":" + tag
	}
	if digest != "" {
		ref += "@" + digest
	}
	return ref
}

// splitImage splits an image reference into repository, tag and digest.
func splitImage(ref string) (repo, tag, digest string) {
	ref, digest, _ = strings.Cut(ref, "@")
	slash := strings.LastIndex(ref, "/")
	if i := strings.LastIndex(ref, ":"); i > slash {
		return ref[:i], ref[i+1:], digest
	}
	return ref, "", digest
}

// copiesImage is the instance image: spec.image, with the missing parts taken
// from the operator image.
func copiesImage(img v1.ImageSpec, operatorImage string) string {
	repo, tag, digest := splitImage(operatorImage)
	if img.Repository == "" && img.Tag == "" && img.Digest == "" {
		return operatorImage
	}
	if img.Repository != "" && img.Repository != repo {
		tag, digest = "", ""
	}
	if img.Tag != "" && img.Tag != tag {
		digest = ""
	}
	return imageRef(cmp.Or(img.Repository, repo), cmp.Or(img.Tag, tag), cmp.Or(img.Digest, digest))
}
