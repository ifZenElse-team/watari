package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/ifZenElse-team/watari/internal/app"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// fleetEnv is a controller with a scaling block over a fake Kubernetes API
// (StatefulSet, DaemonSet, pods, nodes) and fake egress instances: an
// instance responds only while it has a running pod; after the pod is
// recreated it is a "restart" (tunnel times and version come from the new
// pod).
type fleetEnv struct {
	t    *testing.T
	kube *fakeKube
	tc   *testCtl
	inst map[string]*fakeInstance
	// instance version by StatefulSet revision / DaemonSet template hash.
	verOf map[string]string
	// broken: versions on which an instance is unhealthy (tunnels do not come up).
	broken map[string]bool
	// breakNext: after the next recreation, this instance's tunnels do not come up.
	breakNext map[string]bool
	podUID    map[string]string
	down      map[string]bool // the instance does not respond (node is off), although the API still has its pod
	extra     string
	live      string // instances in discovery (like the DNS of a headless Service: only with pods)
	// extraAddrs: addresses in discovery beyond the instances with pods (the pod exists, the instance does not respond yet).
	extraAddrs []string
}

// sampleTemplate is the pod template from deploy/k8s/statefulset.yaml (as in
// production) with the image of version tag.
func sampleTemplate(t *testing.T, tag string, edit func(m map[string]any)) []byte {
	t.Helper()
	raw, err := os.ReadFile("../../deploy/k8s/statefulset.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	tmpl := doc["spec"].(map[string]any)["template"].(map[string]any)
	sum := sha256.Sum256([]byte(tag))
	c := tmpl["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	c["image"] = "registry.example.com/infrastructure/watari:" + tag + "@sha256:" + hex.EncodeToString(sum[:])
	if edit != nil {
		edit(tmpl)
	}
	b, err := json.Marshal(tmpl)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// fixAntiAffinity adds the "not a DaemonSet instance" condition to the
// template's anti-affinity (docs/reference.md, "Moving from the former
// scheme").
func fixAntiAffinity(m map[string]any) {
	terms := m["spec"].(map[string]any)["affinity"].(map[string]any)["podAntiAffinity"].(map[string]any)["requiredDuringSchedulingIgnoredDuringExecution"].([]any)
	sel := terms[0].(map[string]any)["labelSelector"].(map[string]any)
	sel["matchExpressions"] = []any{map[string]any{"key": LabelCopies, "operator": "DoesNotExist"}}
}

// stripAntiAffinityFix: anti-affinity as in production before the transition (without the DoesNotExist condition).
func stripAntiAffinityFix(m map[string]any) {
	terms := m["spec"].(map[string]any)["affinity"].(map[string]any)["podAntiAffinity"].(map[string]any)["requiredDuringSchedulingIgnoredDuringExecution"].([]any)
	delete(terms[0].(map[string]any)["labelSelector"].(map[string]any), "matchExpressions")
}

func newFleetEnv(t *testing.T, replicas int32, extra string, nodes []string, names []string) *fleetEnv {
	t.Helper()
	e := &fleetEnv{t: t, inst: map[string]*fakeInstance{}, verOf: map[string]string{}, broken: map[string]bool{}, podUID: map[string]string{}, extra: extra,
		breakNext: map[string]bool{}, down: map[string]bool{}}
	var addrs []string
	for _, n := range names {
		f := newFake(t, n, "old", map[string]bool{"vpn-1": true, "vpn-2": true})
		f.setFail(true)
		e.inst[n] = f
		addrs = append(addrs, f.addr())
	}
	var clk func() time.Time
	e.kube = newFakeKube(t, func() time.Time { return clk() })
	e.tc = newCtlOpts(t, fleetCtlConfig(e.kube, extra, addrs), Options{Hostname: "egress-controller-0"})
	e.live = "-" // the very first sync step rewrites the address list
	clk = e.tc.clk.Now
	e.kube.createStatefulSet(replicas)
	e.kube.updateSTS(func(s *kStatefulSet) { s.Spec.UpdateStrategy.Type = "OnDelete" })
	e.setVersion("v1", fixAntiAffinity)
	for _, n := range nodes {
		e.kube.addNode(n, nil)
	}
	return e
}

func fleetCtlConfig(k *fakeKube, extra string, addrs []string) string {
	return `listen: "127.0.0.1:0"
upstreams: [{name: vpn-1}, {name: vpn-2}]
discovery:
  static: [` + strings.Join(quote(addrs), ", ") + `]
poll: {interval: 1s, timeout: 500ms, stale_after: 15s, forget_after: 1m}
check: {max_wait: 5s}
reload: {interval: 1h}
` + k.scalingYAML(extra)
}

// setVersion: a new template in git (the image of version tag).
func (e *fleetEnv) setVersion(tag string, edit func(m map[string]any)) {
	e.t.Helper()
	raw := sampleTemplate(e.t, tag, edit)
	e.kube.setTemplate(raw)
	e.kube.mu.Lock()
	rev := e.kube.sts.Status.UpdateRevision
	e.kube.mu.Unlock()
	e.verOf[rev] = tag
	e.verOf[templateHash(raw)] = tag
}

func (e *fleetEnv) reload(extra string) {
	e.t.Helper()
	e.extra = extra
	e.writeConfig()
}

// writeConfig writes the configuration with the addresses of the instances that have a pod.
func (e *fleetEnv) writeConfig() {
	e.t.Helper()
	var addrs []string
	for _, n := range strings.Split(e.live, ",") {
		if f := e.inst[n]; f != nil {
			addrs = append(addrs, f.addr())
		}
	}
	addrs = append(addrs, e.extraAddrs...)
	if len(addrs) == 0 {
		addrs = []string{e.inst[sortedKeysOf(e.inst)[0]].addr()} // static is never empty
	}
	writeConfig(e.t, e.tc.path, fleetCtlConfig(e.kube, e.extra, addrs))
	e.tc.reloadOnce()
	if r := e.tc.Report(); r.Controller.ConfigError != "" {
		e.t.Fatalf("configuration: %s", r.Controller.ConfigError)
	}
}

// syncInstances: the instances respond according to their pods.
func (e *fleetEnv) syncInstances() {
	e.kube.mu.Lock()
	pods := map[string]kPod{}
	for _, p := range e.kube.pods {
		name := p.Metadata.Name
		if ordinal("egress", name) < 0 {
			name = podNodeIntent(p)
		}
		pods[name] = *p
	}
	e.kube.mu.Unlock()
	var live []string
	for _, name := range sortedKeysOf(e.inst) {
		f := e.inst[name]
		p, ok := pods[name]
		if ok && p.Spec.NodeName != "" {
			live = append(live, name)
		}
		running := ok && p.Status.Phase == "Running" && p.Metadata.DeletionTimestamp == nil && podProblemMsg(&p).IsZero()
		f.setFail(!running || e.down[name])
		if !running {
			continue
		}
		key := p.Metadata.Labels["controller-revision-hash"]
		if ordinal("egress", name) < 0 {
			key = p.Metadata.Annotations[AnnTemplateHash]
		}
		ver := e.verOf[key]
		if e.podUID[name] != p.Metadata.UID {
			at := *p.Metadata.CreationTimestamp
			healthy := !e.broken[ver]
			if e.podUID[name] != "" && e.breakNext[name] {
				healthy = false
			}
			f.setUpstreams(map[string]bool{"vpn-1": healthy, "vpn-2": healthy})
			f.set(func(r *app.StatusReport) {
				r.Version, r.StartedAt, r.Node = ver, at, p.Spec.NodeName
				for i := range r.Upstreams {
					r.Upstreams[i].Since = at
				}
			})
			e.podUID[name] = p.Metadata.UID
		}
	}
	if l := strings.Join(live, ","); l != e.live {
		e.live = l
		e.writeConfig()
	}
}

// waitAll: the controller's lists have caught up with the API (and the DaemonSet).
func (e *fleetEnv) waitAll() {
	e.t.Helper()
	waitUntil(e.t, "API lists synced", func() bool {
		k := e.kube
		k.mu.Lock()
		wantSTS := k.sts.Metadata.ResourceVersion
		wantPods := map[string]string{}
		for n, p := range k.pods {
			wantPods[n] = p.Metadata.ResourceVersion
		}
		wantDS := ""
		if k.ds != nil {
			wantDS = k.ds.Metadata.ResourceVersion
		}
		wantNodes := len(k.nodes)
		k.mu.Unlock()
		s := e.tc.scale
		s.mu.Lock()
		defer s.mu.Unlock()
		if sc := e.tc.cfg.Load().Scaling; sc != nil {
			s.enabled = true
			s.ensure(sc)
		}
		if s.sts == nil || s.pods == nil || s.ds == nil || s.nodes == nil {
			return false
		}
		sts, _ := s.sts.snapshot()
		if len(sts) != 1 || sts[0].Metadata.ResourceVersion != wantSTS {
			return false
		}
		pods, _ := s.pods.snapshot()
		if len(pods) != len(wantPods) {
			return false
		}
		for _, p := range pods {
			if wantPods[p.Metadata.Name] != p.Metadata.ResourceVersion {
				return false
			}
		}
		ds, st := s.ds.snapshot()
		if !st.synced {
			return false
		}
		switch {
		case wantDS == "" && len(ds) != 0, wantDS != "" && (len(ds) != 1 || ds[0].Metadata.ResourceVersion != wantDS):
			return false
		}
		nodes, _ := s.nodes.snapshot()
		if len(nodes) != wantNodes {
			return false
		}
		confirmLists(s)
		return true
	})
}

// step: Kubernetes does its part, the instances respond, the controller polls and decides.
func (e *fleetEnv) step() Report {
	e.t.Helper()
	e.kube.reconcile()
	e.kube.dsReconcile()
	e.syncInstances()
	e.waitAll()
	e.tc.cycle(e.t.Context())
	e.tc.scale.step(e.t.Context())
	e.kube.reconcile()
	e.kube.dsReconcile()
	e.syncInstances()
	e.waitAll()
	e.tc.cycle(e.t.Context())
	return e.tc.Report()
}

// healthyCopies are the healthy instances in the report (ready, all tunnels healthy).
func healthyCopies(r Report) []string {
	var out []string
	for _, ir := range r.Instances {
		if ir.Ready && ir.Reachable && ir.TunnelsHealthy == ir.TunnelsTotal && ir.TunnelsTotal > 0 {
			out = append(out, ir.Name)
		}
	}
	slices.Sort(out)
	return out
}

// run steps by tick until cond holds (at most n steps), checking the
// invariant at every step.
func (e *fleetEnv) run(n int, tick time.Duration, inv func(r Report), cond func(r Report) bool) Report {
	e.t.Helper()
	var r Report
	for i := range n {
		r = e.step()
		if inv != nil {
			inv(r)
		}
		if cond(r) {
			return r
		}
		e.tc.clk.Add(tick)
		_ = i
	}
	e.t.Fatalf("condition not met in %d steps; report: verdict=%s reason=%s switch=%+v rollout=%s/%s plan=%+v ds=%+v pods=%s",
		n, r.Verdict, r.Reason, r.Scaling.Switch, r.Rollout.Phase, r.Rollout.PhaseText, r.Scaling.Plan, dsPlanOf(r), podNamesOf(r))
	return r
}

func dsPlanOf(r Report) any {
	if r.Scaling.DaemonSet == nil {
		return nil
	}
	return r.Scaling.DaemonSet.Plan
}

func podNamesOf(r Report) string {
	var out []string
	for _, p := range r.Scaling.Pods {
		out = append(out, fmt.Sprintf("%s(%s,%s,%s)", p.Instance, p.Set, p.State, p.Version))
	}
	return strings.Join(out, " ")
}

func issueList(r Report) []string {
	var out []string
	for _, is := range r.Issues {
		out = append(out, is.Severity+":"+is.Kind)
	}
	return out
}

func hasKind(r Report, kind string) bool {
	return slices.ContainsFunc(r.Issues, func(is Issue) bool { return is.Kind == kind })
}

// ---- deriving the DaemonSet from the template ----

func TestDeriveDaemonSetFromSampleTemplate(t *testing.T) {
	raw := sampleTemplate(t, "v1.5.0", fixAntiAffinity)
	var sts kStatefulSet
	sts.Metadata.Name = "egress"
	sts.Spec.Selector.MatchLabels = map[string]string{"app.kubernetes.io/name": "egress"}
	sts.Spec.MinReadySeconds = 60
	if err := json.Unmarshal(raw, &sts.Spec.Template); err != nil {
		t.Fatal(err)
	}
	d, err := deriveDaemonSet("egress-node", "egress", &sts, []string{"node-c", "node-b"}, map[string]string{"node-role": "edge"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(d.obj)
	var ds kDaemonSet
	if err := json.Unmarshal(b, &ds); err != nil {
		t.Fatal(err)
	}
	if !ds.ours() || ds.Spec.UpdateStrategy.Type != "OnDelete" || ds.Spec.MinReadySeconds != 60 {
		t.Fatalf("owner/strategy: %+v", ds.Metadata.Annotations)
	}
	if got := ds.excluded(); !slices.Equal(got, []string{"node-b", "node-c"}) {
		t.Fatalf("exclusions in the annotation: %v", got)
	}
	tm := ds.Spec.Template
	if tm.Metadata.Labels[LabelCopies] != CopiesDaemonSet || tm.Metadata.Labels["app.kubernetes.io/name"] != "egress" {
		t.Fatalf("template labels: %v", tm.Metadata.Labels)
	}
	if tm.Metadata.Annotations[AnnTemplateHash] != templateHash(raw) || tm.Metadata.Annotations["prometheus.io/scrape"] != "true" {
		t.Fatalf("template annotations: %v", tm.Metadata.Annotations)
	}
	if ds.Spec.Selector.MatchLabels[LabelCopies] != CopiesDaemonSet || ds.Spec.Selector.MatchLabels["app.kubernetes.io/name"] != "egress" {
		t.Fatalf("selector: %v", ds.Spec.Selector.MatchLabels)
	}
	if a := tm.Spec.Affinity; a == nil || a.PodAntiAffinity != nil || a.NodeAffinity == nil {
		t.Fatalf("affinity: %+v", a)
	}
	terms := tm.Spec.Affinity.NodeAffinity.Required.NodeSelectorTerms
	// One condition per node: for matchFields metadata.name the API accepts one value (else 422).
	if len(terms) != 1 || len(terms[0].MatchFields) != 2 {
		t.Fatalf("excluded nodes: %+v", terms)
	}
	for i, n := range []string{"node-b", "node-c"} {
		if f := terms[0].MatchFields[i]; f.Key != "metadata.name" || f.Operator != "NotIn" || !slices.Equal(f.Values, []string{n}) {
			t.Fatalf("condition %d: %+v", i, f)
		}
	}
	if tm.Spec.NodeSelector["node-role"] != "edge" {
		t.Fatalf("node_selector: %v", tm.Spec.NodeSelector)
	}
	// EGRESS_INSTANCE is the node name; the rest of the template is as in the StatefulSet.
	var full struct {
		Spec struct {
			Containers []struct {
				Name  string `json:"name"`
				Image string `json:"image"`
				Env   []struct {
					Name      string `json:"name"`
					ValueFrom struct {
						FieldRef struct {
							FieldPath string `json:"fieldPath"`
						} `json:"fieldRef"`
					} `json:"valueFrom"`
				} `json:"env"`
				ReadinessProbe map[string]any `json:"readinessProbe"`
			} `json:"containers"`
			Volumes         []map[string]any `json:"volumes"`
			SecurityContext map[string]any   `json:"securityContext"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(tm.Raw, &full); err != nil {
		t.Fatal(err)
	}
	c := full.Spec.Containers[0]
	env := map[string]string{}
	for _, e := range c.Env {
		env[e.Name] = e.ValueFrom.FieldRef.FieldPath
	}
	if env["EGRESS_INSTANCE"] != "spec.nodeName" || env["EGRESS_NODE"] != "spec.nodeName" || !strings.Contains(c.Image, ":v1.5.0@sha256:") {
		t.Fatalf("container: %+v", c)
	}
	if c.ReadinessProbe == nil || len(full.Spec.Volumes) != 4 || full.Spec.SecurityContext["runAsNonRoot"] != true {
		t.Fatalf("probes/volumes/securityContext not carried over: %+v", full.Spec)
	}
	// The spec hash is stable and depends on the exclusions.
	d2, _ := deriveDaemonSet("egress-node", "egress", &sts, []string{"node-b", "node-c"}, map[string]string{"node-role": "edge"})
	d3, _ := deriveDaemonSet("egress-node", "egress", &sts, []string{"node-b"}, map[string]string{"node-role": "edge"})
	if d.specHash != d2.specHash || d.specHash == d3.specHash || d.sourceHash != d3.sourceHash {
		t.Fatalf("hashes: %s %s %s", d.specHash, d2.specHash, d3.specHash)
	}
	// Anti-affinity conflict: in production (without the DoesNotExist
	// condition) there is one, with it there is none.
	if c := antiAffinityConflict(&sts); !c.IsZero() {
		t.Fatalf("no conflict expected with DoesNotExist: %s", c)
	}
	var bad kStatefulSet
	_ = json.Unmarshal(sampleTemplate(t, "v1", stripAntiAffinityFix), &bad.Spec.Template)
	if c := antiAffinityConflict(&bad); c.IsZero() {
		t.Fatal("template without DoesNotExist: the anti-affinity selects the DaemonSet instances")
	} else if ru := c.In(i18n.RU); !strings.Contains(ru, "DoesNotExist") || !strings.Contains(c.String(), "DoesNotExist") {
		t.Fatalf("conflict text: %q / %q", c.String(), ru)
	}
}

func TestImageVersionAndPromote(t *testing.T) {
	img := "registry.example.com/infrastructure/watari:v1.4.0@sha256:44a314a8b60aefd54a375b898f9f189736f16d60138fdd05ad5ebb83c12aa411"
	if v := versionLabel(img, "abc"); v != "v1.4.0" {
		t.Fatalf("version: %s", v)
	}
	if v := versionLabel("registry:5000/egress@sha256:44a314a8b60aefd5", ""); v != "sha256:44a314a8b60a" {
		t.Fatalf("version without a tag: %s", v)
	}
	for _, p := range []string{"v1.4.0", img, "sha256:44a314a8b60aefd54a375b898f9f189736f16d60138fdd05ad5ebb83c12aa411", "44a314a8b60a", "hash123"} {
		if !promoteMatches(p, img, "hash123") {
			t.Errorf("%s should promote", p)
		}
	}
	for _, p := range []string{"manual", "auto", "v1.4.1", "44a3", ""} {
		if promoteMatches(p, img, "hash123") {
			t.Errorf("%s should not promote", p)
		}
	}
}

func TestDaemonSetPlacement(t *testing.T) {
	var tmpl kPodSpecLite
	tmpl.Tolerations = []kToleration{{Key: "dedicated", Value: "egress", Effect: "NoSchedule"}}
	node := func(name string, f func(n *kNode)) *kNode {
		n := &kNode{Metadata: kMeta{Name: name, Labels: map[string]string{}}}
		if f != nil {
			f(n)
		}
		return n
	}
	cases := []struct {
		n           *kNode
		place, keep bool
	}{
		{node("node-c", nil), true, true},
		{node("node-c", func(n *kNode) { n.Spec.Unschedulable = true }), true, true}, // a DaemonSet tolerates cordon
		{node("node-c", func(n *kNode) {
			n.Spec.Taints = []kTaint{{Key: "node.kubernetes.io/unreachable", Effect: "NoExecute"}}
		}), true, true},
		{node("cp-1", func(n *kNode) {
			n.Spec.Taints = []kTaint{{Key: "node-role.kubernetes.io/control-plane", Effect: "NoSchedule"}}
		}), false, true}, // NoSchedule: a new pod will not be scheduled, a running one stays
		{node("node-b", func(n *kNode) { n.Spec.Taints = []kTaint{{Key: "maint", Effect: "NoExecute"}} }), false, false},
		{node("dedicated", func(n *kNode) { n.Spec.Taints = []kTaint{{Key: "dedicated", Value: "egress", Effect: "NoSchedule"}} }), true, true},
		{node("Node.Example", nil), false, false}, // the name is not usable for a slot
		{node("egress-1", nil), false, false},     // matches a StatefulSet instance
	}
	for _, c := range cases {
		pl := dsPlace(c.n, tmpl, nil, nil, "egress")
		if pl.place != c.place || pl.keep != c.keep {
			t.Errorf("%s %v: place=%v keep=%v, reasons %v", c.n.Metadata.Name, c.n.Spec.Taints, pl.place, pl.keep, pl.reasons)
		}
	}
	if pl := dsPlace(node("node-c", nil), tmpl, nil, []string{"node-c"}, "egress"); pl.place || pl.keep {
		t.Fatal("excluded node")
	}
}

// TestDeriveDaemonSetInheritsOwners: the StatefulSet's owners (the
// operator's Egress object) pass to the DaemonSet; a file-based installation
// has none, and neither does the DaemonSet; a change of owners changes the
// spec-hash (the DaemonSet gets updated).
func TestDeriveDaemonSetInheritsOwners(t *testing.T) {
	var sts kStatefulSet
	sts.Metadata.Name = "egress"
	sts.Spec.Selector.MatchLabels = map[string]string{"app.kubernetes.io/name": "egress"}
	if err := json.Unmarshal(sampleTemplate(t, "v1.5.0", fixAntiAffinity), &sts.Spec.Template); err != nil {
		t.Fatal(err)
	}
	plain, err := deriveDaemonSet("egress-node", "egress", &sts, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := plain.obj["metadata"].(map[string]any)["ownerReferences"]; ok {
		t.Fatal("the DaemonSet of a file-based installation got owners")
	}
	yes := true
	sts.Metadata.OwnerReferences = []kOwnerRef{
		{APIVersion: "egress.example.com/v1alpha1", Kind: "Egress", Name: "egress", UID: "u-1", Controller: &yes},
		{Kind: "Broken", UID: "u-2"}, // an incomplete reference is not carried over
	}
	owned, err := deriveDaemonSet("egress-node", "egress", &sts, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	refs, _ := owned.obj["metadata"].(map[string]any)["ownerReferences"].([]map[string]any)
	if len(refs) != 1 || refs[0]["uid"] != "u-1" || refs[0]["kind"] != "Egress" || refs[0]["controller"] != true {
		t.Fatalf("DaemonSet owners: %+v", refs)
	}
	if _, ok := refs[0]["blockOwnerDeletion"]; ok {
		t.Fatal("blockOwnerDeletion must not be set")
	}
	if owned.specHash == plain.specHash {
		t.Fatal("spec-hash ignores the owners")
	}
}
