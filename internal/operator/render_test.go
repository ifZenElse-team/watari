package operator

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/apigroup"
	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/controller"
)

func sampleEgress() *v1.Egress {
	eg := &v1.Egress{APIVersion: v1.APIVersion, Kind: v1.Kind}
	eg.Metadata = v1.ObjectMeta{Name: "egress", Namespace: "egress", UID: "uid-1", Generation: 1}
	eg.Spec.Peers = &v1.PeersSpec{Cluster: "demo"}
	eg.Spec.Servers = []v1.ServerSpec{
		{Name: "vpn-1", Endpoint: "vpn-1.example.com", ServerPublicKey: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaA=",
			Agent: &v1.AgentSpec{URL: "https://vpn-1.example.com:7443", Pins: []string{"sha256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}}, Country: "NL"},
		{Name: "vpn-2", KeySource: "file", Endpoint: "192.0.2.10:51820"},
	}
	eg.Spec.Tunnels.KeysSecretName = "egress-tunnels"
	v1.Default(&eg.Spec)
	return eg
}

func sampleInput(eg *v1.Egress) *renderInput {
	n := names{ns: eg.Metadata.Namespace, egress: eg.Metadata.Name}
	return &renderInput{eg: eg, n: n, opNS: "watari-system", copiesImage: "example.com/watari:v1", controllerImage: "example.com/watari:v1",
		copiesSelector: n.selector(copiesApp), controllerSelector: n.selector(controllerApp), serviceAccount: "egress-controller",
		clientSecret: n.peersClient(), uiSession: &v1.SecretKeyRef{Name: n.uiSession(), Key: "session-secret"}}
}

// The rendered configs pass the instance and controller parsers, all objects
// are owned by the Egress, the StatefulSet has no replicas and uses OnDelete.
func TestRenderSample(t *testing.T) {
	eg := sampleEgress()
	tok := v1.SecretKeyRef{Name: "tg", Key: "token"}
	eg.Spec.Notifications.Telegram = &v1.TelegramSpec{TokenSecretRef: tok, ChatID: "-100123"}
	eg.Spec.UI.Enabled = true
	eg.Spec.UI.PasswordSecretRef = &v1.SecretKeyRef{Name: "ui", Key: "password"}
	v1.Default(&eg.Spec)
	objs, err := render(sampleInput(eg))
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, d := range objs {
		kinds[d.kind()]++
		refs := d.body["metadata"].(obj)["ownerReferences"].([]obj)
		if len(refs) != 1 || refs[0]["uid"] != "uid-1" {
			t.Errorf("%s/%s: owner %v", d.kind(), d.name, refs)
		}
	}
	want := map[string]int{"ConfigMap": 2, "StatefulSet": 1, "Service": 5, "PodDisruptionBudget": 2, "Deployment": 1, "NetworkPolicy": 2}
	for k, n := range want {
		if kinds[k] != n {
			t.Errorf("%s: %d, want %d (%v)", k, kinds[k], n, kinds)
		}
	}
	for _, d := range objs {
		if d.kind() != "StatefulSet" {
			continue
		}
		spec := d.body["spec"].(obj)
		if _, ok := spec["replicas"]; ok {
			t.Error("StatefulSet has replicas; the controller owns the number")
		}
		b, _ := json.Marshal(spec)
		for _, s := range []string{`"OnDelete"`, controller.LabelCopies, `"egress-tunnels"`, `"runAsNonRoot":true`} {
			if !strings.Contains(string(b), s) {
				t.Errorf("StatefulSet lacks %s", s)
			}
		}
	}
}

// The controller replicas must land on different nodes: a mandatory spread
// counted within one revision and over the nodes the pod can run on.
func TestRenderControllerSpread(t *testing.T) {
	objs, err := render(sampleInput(sampleEgress()))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range objs {
		if d.kind() != "Deployment" {
			continue
		}
		b, _ := json.Marshal(d.body["spec"].(obj)["template"].(obj)["spec"].(obj)["topologySpreadConstraints"])
		for _, s := range []string{`"whenUnsatisfiable":"DoNotSchedule"`, `"topologyKey":"kubernetes.io/hostname"`, `"maxSkew":1`,
			`"matchLabelKeys":["pod-template-hash"]`, `"nodeTaintsPolicy":"Honor"`} {
			if !strings.Contains(string(b), s) {
				t.Errorf("controller Deployment spread lacks %s: %s", s, b)
			}
		}
		return
	}
	t.Fatal("no controller Deployment rendered")
}

func TestRenderDecommissionAndPromote(t *testing.T) {
	eg := sampleEgress()
	in := sampleInput(eg)
	in.promote = "v1.6.0"
	in.decommission = true
	text, err := controllerConfig(in)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := controller.ParseConfig([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Accounts.Decommission || cfg.Accounts.Cluster != "demo" || cfg.Accounts.InstancePrefix != "egress" {
		t.Fatalf("accounts: %+v", cfg.Accounts)
	}
	if cfg.Rollout.Promote != "v1.6.0" || cfg.Scaling.StatefulSet != "egress" || cfg.Scaling.DaemonSet != "egress-node" {
		t.Fatalf("rollout/scaling: %+v %+v", cfg.Rollout, cfg.Scaling)
	}
	// The person edits the Egress object: the controller's texts name its fields.
	if cfg.Scaling.SettingNames != controller.SettingNamesEgress {
		t.Fatalf("scaling.setting_names: %q", cfg.Scaling.SettingNames)
	}
	// The same for the promotion: the texts say where on the object it is
	// set. Here the value came from spec.rollout.promote.
	if cfg.Rollout.PromoteSource != controller.PromoteSourceSpec {
		t.Fatalf("rollout.promote_source: %q", cfg.Rollout.PromoteSource)
	}
	if want := "kubectl -n egress annotate egresses.watari.ifzenelse.space egress " + AnnPromote + "={version} --overwrite"; cfg.Rollout.PromoteHint != want {
		t.Fatalf("rollout.promote_hint: %q, want %q", cfg.Rollout.PromoteHint, want)
	}
	// The annotation the controller's texts name is the one the operator reads.
	if AnnPromote != controller.PromoteAnnotation || AnnPromote != apigroup.Key("promote") {
		t.Fatalf("promote annotation: operator %q, controller %q", AnnPromote, controller.PromoteAnnotation)
	}
	in.promoteAnnotated = true
	if text, err = controllerConfig(in); err != nil {
		t.Fatal(err)
	}
	if cfg, err = controller.ParseConfig([]byte(text)); err != nil || cfg.Rollout.PromoteSource != controller.PromoteSourceAnnotation {
		t.Fatalf("promoted by the annotation: %+v, %v", cfg, err)
	}
	// Nothing set on the object: the default gate, to be promoted on the object.
	if text, err = controllerConfig(sampleInput(sampleEgress())); err != nil {
		t.Fatal(err)
	}
	if cfg, err = controller.ParseConfig([]byte(text)); err != nil || cfg.Rollout.Promote != controller.PromoteManual ||
		cfg.Rollout.PromoteSource != controller.PromoteSourceSpec {
		t.Fatalf("default gate: %+v, %v", cfg, err)
	}
}

func TestCopiesImage(t *testing.T) {
	op := "example.com/watari:v1.6.0@sha256:" + strings.Repeat("a", 64)
	cases := []struct {
		img  v1.ImageSpec
		want string
	}{
		{v1.ImageSpec{}, op},
		{v1.ImageSpec{Tag: "v1.5.0"}, "example.com/watari:v1.5.0"},
		{v1.ImageSpec{Repository: "mirror.example.org/watari"}, "mirror.example.org/watari"},
		{v1.ImageSpec{Repository: "mirror.example.org/watari", Tag: "v2"}, "mirror.example.org/watari:v2"},
		{v1.ImageSpec{Digest: "sha256:" + strings.Repeat("b", 64)}, "example.com/watari:v1.6.0@sha256:" + strings.Repeat("b", 64)},
	}
	for _, c := range cases {
		if got := copiesImage(c.img, op); got != c.want {
			t.Errorf("%+v: %s, want %s", c.img, got, c.want)
		}
	}
	if r, tg, d := splitImage("localhost:5000/egress:dev"); r != "localhost:5000/egress" || tg != "dev" || d != "" {
		t.Errorf("splitImage with a registry port: %s %s %s", r, tg, d)
	}
}

func renderByName(t *testing.T, eg *v1.Egress) map[string]obj {
	t.Helper()
	objs, err := render(sampleInput(eg))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]obj{}
	for _, d := range objs {
		out[d.kind()+"/"+d.name] = d.body
	}
	return out
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Without spec.metrics.enabled nothing mentions the metrics port: the
// objects are exactly what they were before the field existed, whatever the
// other fields of the block say.
func TestRenderMetricsDisabled(t *testing.T) {
	base := renderByName(t, sampleEgress())
	eg := sampleEgress()
	no := false
	eg.Spec.Metrics = v1.MetricsSpec{PodAnnotations: &no, From: []v1.Object{v1.Object(`{"namespaceSelector":{}}`)}}
	off := renderByName(t, eg)
	if len(base) != len(off) {
		t.Fatalf("objects: %d, with the block %d", len(base), len(off))
	}
	for name, body := range base {
		b := mustJSON(t, body)
		if got := mustJSON(t, off[name]); got != b {
			t.Errorf("%s changes with a disabled metrics block:\n%s\n%s", name, b, got)
		}
		for _, s := range []string{"9091", "prometheus.io", `"metrics"`, "metrics_listen", "annotations"} {
			if strings.Contains(b, s) {
				t.Errorf("%s mentions %s with metrics disabled: %s", name, s, b)
			}
		}
	}
}

// spec.metrics.enabled: the listen addresses in both configs, the container
// port and the scrape annotations on both pod templates, an ingress rule for
// the port in both NetworkPolicies (to everyone when "from" is empty).
func TestRenderMetricsEnabled(t *testing.T) {
	eg := sampleEgress()
	eg.Spec.Metrics.Enabled = true
	eg.Spec.Copies.PodAnnotations = map[string]string{"example.com/team": "net"}
	objs := renderByName(t, eg)

	ic, err := config.Parse([]byte(objs["ConfigMap/egress-config"]["data"].(obj)["config.yaml"].(string)))
	if err != nil {
		t.Fatal(err)
	}
	if ic.Listen.Metrics != ":9091" || ic.Listen.Admin != ":9090" {
		t.Errorf("instance listen: %+v", ic.Listen)
	}
	cc, err := controller.ParseConfig([]byte(objs["ConfigMap/egress-controller-config"]["data"].(obj)["controller.yaml"].(string)))
	if err != nil {
		t.Fatal(err)
	}
	if cc.MetricsListen != ":9091" || cc.Listen != ":9090" {
		t.Errorf("controller listen: %q, metrics %q", cc.Listen, cc.MetricsListen)
	}

	wantAnn := map[string]string{"prometheus.io/scrape": "true", "prometheus.io/port": "9091", "prometheus.io/path": "/metrics"}
	for _, name := range []string{"StatefulSet/egress", "Deployment/egress-controller"} {
		tmpl := objs[name]["spec"].(obj)["template"].(obj)
		ann, _ := tmpl["metadata"].(obj)["annotations"].(map[string]string)
		for k, v := range wantAnn {
			if ann[k] != v {
				t.Errorf("%s: annotation %s = %q, want %q", name, k, ann[k], v)
			}
		}
		ports := mustJSON(t, tmpl["spec"].(obj)["containers"].([]obj)[0]["ports"])
		if !strings.Contains(ports, `{"containerPort":9091,"name":"metrics"}`) || !strings.Contains(ports, `{"containerPort":9090,"name":"admin"}`) {
			t.Errorf("%s: ports %s", name, ports)
		}
	}
	if ann := objs["StatefulSet/egress"]["spec"].(obj)["template"].(obj)["metadata"].(obj)["annotations"].(map[string]string); ann["example.com/team"] != "net" || len(ann) != 4 {
		t.Errorf("instance annotations: %v", ann)
	}
	if len(eg.Spec.Copies.PodAnnotations) != 1 {
		t.Errorf("render changed spec.copies.podAnnotations: %v", eg.Spec.Copies.PodAnnotations)
	}

	// Empty "from": the rule has no peers (everyone); the other rules stay as they were.
	const open = `{"ports":[{"port":9091,"protocol":"TCP"}]}`
	base := renderByName(t, sampleEgress())
	for _, name := range []string{"NetworkPolicy/egress-clients", "NetworkPolicy/egress-controller"} {
		ingress := mustJSON(t, objs[name]["spec"].(obj)["ingress"])
		if !strings.Contains(ingress, open) {
			t.Errorf("%s: no open rule for the metrics port: %s", name, ingress)
		}
		if strings.Count(ingress, "9091") != 1 || strings.Count(ingress, "9090") != 1 {
			t.Errorf("%s: %s", name, ingress)
		}
		was := base[name]["spec"].(obj)["ingress"].([]obj)
		now := objs[name]["spec"].(obj)["ingress"].([]obj)
		if len(now) != len(was)+1 || mustJSON(t, now[:len(was)]) != mustJSON(t, was) {
			t.Errorf("%s: the other rules changed:\n%s\n%s", name, mustJSON(t, was), mustJSON(t, now))
		}
	}
}

// spec.metrics.from limits the metrics port to the listed peers;
// podAnnotations: false leaves the pod templates without annotations, and
// the values of spec.copies.podAnnotations win over the scrape annotations.
func TestRenderMetricsFromAndAnnotations(t *testing.T) {
	eg := sampleEgress()
	no := false
	eg.Spec.Metrics = v1.MetricsSpec{Enabled: true, PodAnnotations: &no, From: []v1.Object{
		v1.Object(`{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"monitoring"}},"podSelector":{"matchLabels":{"app.kubernetes.io/name":"prometheus"}}}`),
		v1.Object(`{"ipBlock":{"cidr":"192.0.2.0/24"}}`),
	}}
	objs := renderByName(t, eg)
	const rule = `{"from":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"monitoring"}},"podSelector":{"matchLabels":{"app.kubernetes.io/name":"prometheus"}}},{"ipBlock":{"cidr":"192.0.2.0/24"}}],"ports":[{"port":9091,"protocol":"TCP"}]}`
	for _, name := range []string{"NetworkPolicy/egress-clients", "NetworkPolicy/egress-controller"} {
		ingress := mustJSON(t, objs[name]["spec"].(obj)["ingress"])
		if !strings.Contains(ingress, rule) {
			t.Errorf("%s: %s", name, ingress)
		}
		// The scraper gets the metrics port only, not the service port.
		for _, r := range objs[name]["spec"].(obj)["ingress"].([]obj) {
			if b := mustJSON(t, r); strings.Contains(b, "monitoring") && strings.Contains(b, "9090") {
				t.Errorf("%s: the metrics peers reach the service port: %s", name, b)
			}
		}
	}
	for _, name := range []string{"StatefulSet/egress", "Deployment/egress-controller"} {
		tmpl := objs[name]["spec"].(obj)["template"].(obj)
		if _, ok := tmpl["metadata"].(obj)["annotations"]; ok {
			t.Errorf("%s: annotations with podAnnotations: false: %v", name, tmpl["metadata"])
		}
		if ports := mustJSON(t, tmpl["spec"].(obj)["containers"].([]obj)[0]["ports"]); !strings.Contains(ports, `"metrics"`) {
			t.Errorf("%s: ports %s", name, ports)
		}
	}

	eg = sampleEgress()
	eg.Spec.Metrics.Enabled = true
	eg.Spec.Copies.PodAnnotations = map[string]string{"prometheus.io/scrape": "false"}
	ann := renderByName(t, eg)["StatefulSet/egress"]["spec"].(obj)["template"].(obj)["metadata"].(obj)["annotations"].(map[string]string)
	if ann["prometheus.io/scrape"] != "false" || ann["prometheus.io/port"] != "9091" {
		t.Errorf("spec.copies.podAnnotations must win: %v", ann)
	}

	// Without the NetworkPolicies the port is still served and annotated.
	eg = sampleEgress()
	eg.Spec.Metrics.Enabled = true
	eg.Spec.Proxy.NetworkPolicy.Enabled = &no
	objs = renderByName(t, eg)
	if _, ok := objs["NetworkPolicy/egress-clients"]; ok {
		t.Error("NetworkPolicy rendered with networkPolicy.enabled: false")
	}
	if b := mustJSON(t, objs["StatefulSet/egress"]); !strings.Contains(b, `"prometheus.io/port":"9091"`) {
		t.Errorf("StatefulSet: %s", b)
	}
}

// A join token reaches the controller as a file mounted by the kubelet: the
// config names the file, the Deployment projects the Secret key into it, and
// nothing else changes (no access to Secrets for the controller).
func TestRenderJoinToken(t *testing.T) {
	base, err := render(sampleInput(sampleEgress()))
	if err != nil {
		t.Fatal(err)
	}
	eg := sampleEgress()
	eg.Spec.Servers[0].Agent.JoinTokenSecretRef = &v1.JoinTokenSecretRef{Name: "vpn-1-join"}
	// a server on a key file has no agent to join
	eg.Spec.Servers[1].Agent = &v1.AgentSpec{URL: "https://vpn-2.example.com:7443", JoinTokenSecretRef: &v1.JoinTokenSecretRef{Name: "other", Key: "t"}}
	v1.Default(&eg.Spec)
	if k := eg.Spec.Servers[0].Agent.JoinTokenSecretRef.Key; k != "token" {
		t.Fatalf("default key %q", k)
	}
	in := sampleInput(eg)
	text, err := controllerConfig(in)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := controller.ParseConfig([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Accounts.Servers) != 1 || cfg.Accounts.Servers[0].JoinTokenFile != "/etc/watari-controller/peers-join/vpn-1" {
		t.Fatalf("servers: %+v", cfg.Accounts.Servers)
	}
	objs, err := render(in)
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != len(base) {
		t.Fatalf("%d objects, %d without the token", len(objs), len(base))
	}
	for i, d := range objs {
		b, _ := json.Marshal(d.body)
		was, _ := json.Marshal(base[i].body)
		switch {
		case d.kind() == "Deployment":
			for _, s := range []string{
				`{"name":"peers-join","projected":{"defaultMode":288,"sources":[{"secret":{"items":[{"key":"token","path":"vpn-1"}],"name":"vpn-1-join","optional":true}}]}}`,
				`{"mountPath":"/etc/watari-controller/peers-join","name":"peers-join","readOnly":true}`,
			} {
				if !strings.Contains(string(b), s) {
					t.Errorf("Deployment lacks %s:\n%s", s, b)
				}
			}
			if strings.Contains(string(b), `"other"`) {
				t.Error("the token of a file-key server is mounted")
			}
		case d.kind() == "ConfigMap" && d.name == in.n.controllerConfig():
		case string(b) != string(was):
			t.Errorf("%s/%s changed by a join token", d.kind(), d.name)
		}
	}
}

// Without the field nothing about join tokens is rendered.
func TestRenderNoJoinToken(t *testing.T) {
	objs, err := render(sampleInput(sampleEgress()))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range objs {
		b, _ := json.Marshal(d.body)
		if strings.Contains(string(b), "join") {
			t.Errorf("%s/%s mentions join without a token: %s", d.kind(), d.name, b)
		}
	}
}

// instanceTunnelsDNS returns tunnels.dns of the rendered instance config.
func instanceTunnelsDNS(t *testing.T, eg *v1.Egress) []string {
	t.Helper()
	text, err := copiesConfig(sampleInput(eg))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Tunnels.DNS
}

// The far-side DNS of an object with managed servers is always pinned in the
// instance config, so the DNS of parameters delivered to the unauthenticated
// service port is never used, unless the object asks for the server's DNS.
// Objects with key files only keep the DNS line of the key file.
func TestRenderTunnelsDNSPinned(t *testing.T) {
	eg := sampleEgress()
	if got := instanceTunnelsDNS(t, eg); !slices.Equal(got, []string{"1.1.1.1", "1.0.0.1"}) {
		t.Errorf("default: tunnels.dns %v, want the built-in resolvers", got)
	}
	eg.Spec.Tunnels.DNS = []string{"192.0.2.53"}
	eg.Spec.Tunnels.DNSFromServer = true
	if got := instanceTunnelsDNS(t, eg); !slices.Equal(got, []string{"192.0.2.53"}) {
		t.Errorf("explicit: tunnels.dns %v", got)
	}
	eg.Spec.Tunnels.DNS = nil
	if got := instanceTunnelsDNS(t, eg); len(got) != 0 {
		t.Errorf("dnsFromServer: tunnels.dns %v, want none", got)
	}
	eg = sampleEgress()
	eg.Spec.Servers = eg.Spec.Servers[1:] // key files only
	if got := instanceTunnelsDNS(t, eg); len(got) != 0 {
		t.Errorf("key files only: tunnels.dns %v, want none (the DNS line of the key file)", got)
	}
}

// spec.ui.secureCookies reaches the controller config; the default (auto) is
// not written.
func TestRenderUISecureCookies(t *testing.T) {
	for mode, want := range map[string]string{"": "", "auto": "", "always": "always", "never": "never"} {
		eg := sampleEgress()
		eg.Spec.UI.Enabled = true
		eg.Spec.UI.PasswordSecretRef = &v1.SecretKeyRef{Name: "ui", Key: "password"}
		eg.Spec.UI.SecureCookies = mode
		v1.Default(&eg.Spec)
		text, err := controllerConfig(sampleInput(eg))
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := controller.ParseConfig([]byte(text))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.UI.SecureCookies != want || strings.Contains(text, "secure_cookies") != (want != "") {
			t.Errorf("%q: secure_cookies %q, want %q\n%s", mode, cfg.UI.SecureCookies, want, text)
		}
	}
}

// The proxy limits added later reach the instance config only when the
// object sets them (an older instance image rejects unknown keys); both are
// opt-in, so an unset field leaves the instance without the limit.
func TestRenderProxyLimits(t *testing.T) {
	eg := sampleEgress()
	text, err := copiesConfig(sampleInput(eg))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, "response_header_timeout") || strings.Contains(text, "max_connections_per_client") {
		t.Fatalf("unset limits are written:\n%s", text)
	}
	if cfg, err := config.Parse([]byte(text)); err != nil || cfg.Proxy.PerClientLimit() != 0 || cfg.Proxy.ResponseHeaderTimeout.D() != 0 {
		t.Fatalf("unset limits must mean no limit: %v\n%s", err, text)
	}
	perClient := int32(300)
	eg.Spec.Proxy.ResponseHeaderTimeout, eg.Spec.Proxy.MaxConnectionsPerClient = "90s", &perClient
	text, err = copiesConfig(sampleInput(eg))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Proxy.ResponseHeaderTimeout.D().String() != "1m30s" || cfg.Proxy.PerClientLimit() != 300 {
		t.Fatalf("limits: %v %d\n%s", cfg.Proxy.ResponseHeaderTimeout.D(), cfg.Proxy.PerClientLimit(), text)
	}
}

// spec.notifications.queue.redis.tls reaches the instance config, and the CA
// Secret is mounted into the instances; without the block nothing about TLS
// is written.
func TestRenderRedisTLS(t *testing.T) {
	eg := sampleEgress()
	tok := v1.SecretKeyRef{Name: "tg", Key: "token"}
	eg.Spec.Notifications.Telegram = &v1.TelegramSpec{TokenSecretRef: tok, ChatID: "-100123"}
	eg.Spec.Notifications.Queue = v1.QueueSpec{Store: "redis", Redis: &v1.RedisSpec{Addr: "redis.example.com:6379"}}
	v1.Default(&eg.Spec)
	text, err := copiesConfig(sampleInput(eg))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, "tls") {
		t.Fatalf("TLS written without the block:\n%s", text)
	}
	eg.Spec.Notifications.Queue.Redis.TLS = &v1.RedisTLSSpec{CASecretRef: &v1.SecretKeyRef{Name: "redis-ca", Key: "ca.pem"}, ServerName: "redis.example.com"}
	v1.Default(&eg.Spec)
	text, err = copiesConfig(sampleInput(eg))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Notify.Queue.Redis.TLS; !got.Enabled || got.CAFile != "/etc/watari/redis-ca/ca.crt" || got.ServerName != "redis.example.com" || got.InsecureSkipVerify {
		t.Fatalf("tls: %+v\n%s", got, text)
	}
	b, _ := json.Marshal(statefulSet(sampleInput(eg)).body)
	for _, want := range []string{`"mountPath":"/etc/watari/redis-ca"`, `"secretName":"redis-ca"`, `"key":"ca.pem","path":"ca.crt"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("StatefulSet lacks %s", want)
		}
	}
	off := false
	eg.Spec.Notifications.Queue.Redis.TLS.Enabled = &off
	text, err = copiesConfig(sampleInput(eg))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(statefulSet(sampleInput(eg)).body); strings.Contains(text, "tls") || strings.Contains(string(b), "redis-ca") {
		t.Fatalf("TLS disabled but written:\n%s", text)
	}
}

// The instance shutdown timeout follows the pod's grace period: grace minus
// the preStop sleep and a margin, never less than the 25s of the default 35.
func TestRenderShutdownFollowsGrace(t *testing.T) {
	ptr := func(v int64) *int64 { return &v }
	for _, tc := range []struct {
		grace *int64
		want  time.Duration
	}{{nil, 25 * time.Second}, {ptr(35), 25 * time.Second}, {ptr(20), 25 * time.Second},
		{ptr(120), 110 * time.Second}, {ptr(600), 590 * time.Second}} {
		eg := sampleEgress()
		if tc.grace != nil {
			eg.Spec.Copies.TerminationGracePeriodSeconds = tc.grace
		}
		text, err := copiesConfig(sampleInput(eg))
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Parse([]byte(text))
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.Shutdown.Timeout.D(); got != tc.want {
			t.Errorf("grace %v: shutdown.timeout %v, want %v", tc.grace, got, tc.want)
		}
	}
}
