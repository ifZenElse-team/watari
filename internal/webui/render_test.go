package webui

import (
	"bytes"
	"encoding/json"
	"html"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/webui/uiconfig"
)

// ruExpect are the Russian expectations of the tests (testdata/expect.ru.json):
// Russian text lives only in *.ru.* files.
type ruExpectations struct {
	Render        map[string][]string `json:"render"`
	Rel           map[string]string   `json:"rel"`
	Bytes         map[string]string   `json:"bytes"`
	Num           map[string]string   `json:"num"`
	Ms            map[string]string   `json:"ms"`
	MissingBlocks string              `json:"missing_blocks"`
	Partial       map[string]string   `json:"partial"`
	Warnings      []string            `json:"warnings"`
	Login         map[string]string   `json:"login"`
}

var ruExpect = sync.OnceValue(func() ruExpectations {
	var e ruExpectations
	b, err := os.ReadFile("testdata/expect.ru.json")
	if err != nil {
		panic(err)
	}
	if err := json.Unmarshal(b, &e); err != nil {
		panic(err)
	}
	return e
})

// enWants: what the English page of each scenario must contain (template
// texts, report texts of the English scenarios, machine codes). Fleet
// reports are dumps of the real controller: until it writes English dumps,
// their English pages carry Russian report texts, so only template texts and
// codes are checked there.
var enWants = map[string][]string{
	"ok": {"OK", "all good", "egress-0", "vpn1.example.net:37146", "203.0.113.10", "leader", "demo/egress-0", "10.8.1.19/32", "No problems or notes",
		// instances and nodes
		"Instances and nodes", "StatefulSet instances", "of 3 desired", "scaling enabled", "matches the desired number", "nothing to do",
		"scale up 2 → 3", "reachable, data fresh", "not read",
		// controller replica, configuration, agents
		"egress-controller-7d9f-x2k4q", "sha256:5c1f0a9e2b7d…", "Controller replicas", "egress-controller-7d9f-m8p2z",
		"by the pinned key", "key not pinned yet (transition)", "by the certificate authority", "sha256:47DEQpj8HBSa…",
		"lease term 1d", "peers-pins.yaml", "Own key pair", "1.3 MB", "176 ms"},
	"degraded": {"DEGRADED", "unreachable", "data is stale", "mismatch", "instance_unreachable", "demo/egress-3", "disabled"},
	"critical": {"CRITICAL", "outage", "unhealthy", "parameters rejected", "no_healthy_tunnels", "direct_dns", "unreachable",
		// an unreachable agent: since when, failed attempts, the next attempt
		"Unreachable since", "4 failed attempts", "Next attempt"},
	"unknown": {"UNKNOWN", "unknown", "poll_stalled"},
	"empty":   {"UNKNOWN", "No instances or servers visible", "No servers in the report", "No tunnels in the report", "Disabled in the configuration", "Scaling is disabled"},
	"scaling-dry": {"dry run — only shows", "of 2 desired", "would act, but does not", "scale down 3 → 2", "dry run (manage: false)",
		"dry_run", "scaling_pending"},
	"scaling-rollout": {"rolling update in progress", "1 of 3 updated", "scale up 3 → 4", "egress-7c9a1e2f5", "the number of instances does not change until it ends"},
	"planned-down": {"OK", "planned change in progress", "Planned changes", "egress-2 is stopping gracefully", "initiated by: configuration in git",
		"egress-3 stopped gracefully", "connections of egress-3 removed from vpn-1, vpn-2, vpn-3", "planned_change"},
	"planned-up": {"starting", "s-info", "egress-2 is starting, 25s of 3m", "not counted as a problem yet: instance_not_ready", ", 1 in a planned change"},
	"capacity": {"Configuration warning", "5 instances requested, 3 can be placed — not enough nodes", "lower the requested number to 3",
		"add a worker node", "The service is fine", "cp-1 — taint", "of 5 — not enough nodes", `id="w-scaling_capacity"`, "warning",
		`href="#w-scaling_capacity" data-open="w-scaling_capacity"`},
	"maint-fixed": {"under maintenance", "which is under maintenance (stays until evicted)", "node_maintenance"},
	"maint-wait":  {"waiting for a node: node-c under maintenance, no free eligible nodes", "scheduler message", "didn&#39;t match pod anti-affinity", "waiting for a node (maintenance)"},
	"config-wait": {"waiting for the second controller replica", "config_wait"},
	"follower": {"follower", "replicas differ", "controller_config_split", "from the leader replica egress-controller-7d9f-x2k4q", "leader actions come from the leader",
		"sha256:9e8d7c6b5a4f…", "renewal — leader's data"},
	"follower-unknown": {"leader data unknown", "unknown: the leader replica did not answer", "older version", "leader's renewal unknown",
		"Changes of the number of instances", "nothing to do"},
	// Reports of the real controller (testdata/fleet).
	"fleet-switch-to-daemonset": {"OK", "planned change in progress", "Instance DaemonSet", "egress-node",
		"instance name = node name", "mode switch in progress", "mode switch", "DaemonSet", "StatefulSet", "Rollout"},
	"fleet-switch-blocked":        {"would act, but does not", "anti-affinity blocks the switch", "watari.ifzenelse.space/copies DoesNotExist", "affinity_conflict"},
	"fleet-daemonset-maintenance": {"daemonset — one instance on every eligible node", "under maintenance: node-c — the instance runs until the node is shut down", "node_maintenance", "OnDelete"},
	"fleet-rollout-verify":        {"verifying the updated instance", "v1.5.0", "Verification of node-c", "canary, on the new version"},
	"fleet-rollout-waiting": {"Awaiting promotion", "awaiting promotion", "rollout.promote", "rollout_waiting", `canary <a href="#i-node-c">node-c</a>`,
		"the others run the previous version", "on the previous version", `class="actionbar"`},
	"fleet-rollout-promoting": {"promotion", "2 of 3"},
	"fleet-rollout-stopped":   {"DEGRADED", "stopped: the new version did not become healthy", "rollout_failed", "completed"},
}

var (
	// rawParamRe: a catalog parameter left unrendered ({name} or {n:a|b}).
	rawParamRe = regexp.MustCompile(`\{[a-z_][a-z0-9_]*(:[^}]*)?\}`)
	// rawKeyRe: a catalog key rendered as itself (missing from the catalog).
	rawKeyRe = regexp.MustCompile(`\b(ui|lang|dur)\.[a-z0-9_]+(\.[a-z0-9_]+)*`)
	// dictRe: the embedded script dictionary (holds raw templates by design).
	dictRe = regexp.MustCompile(`(?s)<script type="application/json" id="i18n">.*?</script>`)
)

func hasCyrillic(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Cyrillic, r) {
			return true
		}
	}
	return false
}

// renderPage renders the whole page of a scenario report in language l and
// returns the page plus all section HTML.
func renderPage(t *testing.T, tm templateSet, l i18n.Lang, rep controller.Report) string {
	t.Helper()
	v := buildView(l, &rep, "demo", "egress-controller-0", sanitizeConfig(l, testConfig()), false)
	secs, err := renderSections(tm.in(l), v)
	if err != nil {
		t.Fatal(err)
	}
	v.LogoutCSRF, v.Protocol, v.Initial, v.Dict = "x", ProtocolVersion, json.RawMessage(`{"v":1}`), jsDict(l)
	var page bytes.Buffer
	if err := tm.in(l).ExecuteTemplate(&page, "page", v); err != nil {
		t.Fatal(err)
	}
	all := page.String()
	for _, s := range sections {
		if !strings.Contains(all, `id="s-`+s+`"`) {
			t.Errorf("section %s is missing from the page", s)
		}
		all += secs[s]
	}
	return all
}

// The templates render on a real example and on states lacking some blocks,
// in both languages: no errors, no missing keys or unrendered parameters,
// the expected content, English pages without Cyrillic (except report data
// that is still Russian), Russian pages in Russian.
func TestRenderScenarios(t *testing.T) {
	tm := parseTemplates(func() time.Time { return time.Date(2026, 12, 9, 22, 35, 0, 0, time.UTC) })
	ru := ruExpect().Render
	for name, wants := range enWants {
		if _, ok := ru[name]; !ok {
			t.Errorf("%s: no Russian expectations in testdata/expect.ru.json", name)
		}
		for _, l := range i18n.Supported {
			t.Run(name+"/"+string(l), func(t *testing.T) {
				rep, native := scenarioIn(t, name, l)
				all := renderPage(t, tm, l, rep)
				want := wants
				if l == i18n.RU {
					want = ru[name]
				}
				for _, w := range want {
					if !strings.Contains(all, w) {
						t.Errorf("missing %q", w)
					}
				}
				for _, bad := range []string{"<no value>", "%!", "ZgotmplZ", "style=\"", "<script>"} {
					if strings.Contains(all, bad) {
						t.Errorf("%q in the HTML", bad)
					}
				}
				text := dictRe.ReplaceAllString(all, "")
				if m := rawParamRe.FindString(text); m != "" {
					t.Errorf("unrendered parameter %q", m)
				}
				if m := rawKeyRe.FindString(text); m != "" {
					t.Errorf("catalog key rendered as text: %q", m)
				}
				if !strings.Contains(all, `<html lang="`+string(l)+`">`) {
					t.Errorf("no <html lang=%q>", l)
				}
				switch {
				case l == i18n.EN && native && hasCyrillic(all):
					i := strings.IndexFunc(all, func(r rune) bool { return unicode.Is(unicode.Cyrillic, r) })
					t.Errorf("Cyrillic on the English page: …%s…", all[max(0, i-80):min(len(all), i+80)])
				case l == i18n.EN && !native:
					t.Logf("report fixture is Russian only (testdata/fleet/*.ru.json): Cyrillic check skipped")
				case l == i18n.RU && !hasCyrillic(all):
					t.Error("no Cyrillic on the Russian page")
				}
			})
		}
	}
}

// A report without nested blocks (an older instance version): server, exit,
// account, agent are null.
func TestRenderMissingBlocks(t *testing.T) {
	for _, l := range i18n.Supported {
		rep := scenario(t, "ok")
		for i := range rep.Tunnels {
			rep.Tunnels[i].Server, rep.Tunnels[i].Exit, rep.Tunnels[i].Account = nil, nil, nil
			rep.Tunnels[i].Since, rep.Tunnels[i].LatencyMs = nil, nil
		}
		for i := range rep.Upstreams {
			rep.Upstreams[i].Agent = nil
		}
		for i := range rep.Instances {
			rep.Instances[i].Reload, rep.Instances[i].Notify, rep.Instances[i].StartedAt = nil, nil, nil
		}
		delete(rep.Matrix, "egress-1")
		rep.Accounts = controller.AccountsInfo{}
		tm := parseTemplates(time.Now)
		v := buildView(l, &rep, "demo", "", nil, false)
		secs, err := renderSections(tm.in(l), v)
		if err != nil {
			t.Fatal(err)
		}
		want := "no data"
		if l == i18n.RU {
			want = ruExpect().MissingBlocks
		}
		if !strings.Contains(secs["matrix"], want) {
			t.Errorf("%s: cells without data are not marked", l)
		}
	}
}

// The labels of the page itself follow the way the installation is run: a
// controller with its own configuration file speaks of git, one generated by
// the operator from an Egress object does not.
func TestLabelsUnderOperator(t *testing.T) {
	for _, l := range []i18n.Lang{i18n.EN, i18n.RU} {
		rep, _ := loadFleet(t, "rollout-waiting", l)
		tm := parseTemplates(time.Now)
		render := func(egress bool) string {
			secs, err := renderSections(tm.in(l), buildView(l, &rep, "demo", "", nil, egress))
			if err != nil {
				t.Fatal(err)
			}
			return secs["rollout"] + secs["scaling"] + secs["planned"]
		}
		file, egress := render(false), render(true)
		for _, key := range []string{"ui.rollout.target", "ui.pods.on_target"} {
			own, obj := string(tHTML(l, key)), string(tHTML(l, key+"_egress"))
			if !strings.Contains(file, own) || strings.Contains(file, ">"+obj+"<") {
				t.Errorf("%s, configuration file: want %q, not %q", l, own, obj)
			}
			if !strings.Contains(egress, obj) || strings.Contains(egress, own) {
				t.Errorf("%s, Egress object: want %q, not %q", l, obj, own)
			}
		}
		if got := initiatorLabel(l, controller.InitConfig, true); got != i18n.T(l, "ui.initiator.config_egress") || strings.Contains(got, "git") {
			t.Errorf("%s: initiator under the operator: %q", l, got)
		}
		if got := rolloutPhaseState(l, controller.RolloutIdle, true).Label; got != i18n.T(l, "ui.rollout.phase.idle_egress") || strings.Contains(got, "git") {
			t.Errorf("%s: idle phase under the operator: %q", l, got)
		}
		if got := rolloutPhaseState(l, controller.RolloutIdle, false).Label; !strings.Contains(got, "git") {
			t.Errorf("%s: idle phase from a configuration file: %q", l, got)
		}
		// A controller that has just started does not know the phase: it
		// is not "the controller does not run rollouts".
		if got := rolloutPhaseState(l, controller.RolloutUnknown, true).Label; got != i18n.T(l, "ui.rollout.phase.unknown") {
			t.Errorf("%s: unknown phase: %q", l, got)
		}
	}
}

// The embedded initial JSON cannot close the script tag.
func TestInitialJSONEscaped(t *testing.T) {
	rep := scenario(t, "ok")
	rep.Reason = `</script><script>alert(1)</script>`
	tm := parseTemplates(time.Now)
	v := buildView(i18n.EN, &rep, "demo", "x", nil, false)
	b, _ := json.Marshal(map[string]any{"reason": rep.Reason})
	v.Initial = json.RawMessage(b)
	v.Dict = jsDict(i18n.EN)
	var page bytes.Buffer
	if err := tm.in(i18n.EN).ExecuteTemplate(&page, "page", v); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(page.String(), "<script>alert") {
		t.Fatal("a report string escaped its context")
	}
}

// Catalog parameters are escaped: a report text never becomes markup, while
// the catalog's own markup stays.
func TestCatalogParamsEscaped(t *testing.T) {
	got := string(tHTML(i18n.EN, "ui.warnings.code", "kind", `<b>x</b>`))
	if strings.Contains(got, "<b>") || !strings.Contains(got, "&lt;b&gt;") || !strings.Contains(got, "<code>") {
		t.Errorf("escaping: %s", got)
	}
}

func TestFormatters(t *testing.T) {
	ru := ruExpect()
	for d, want := range map[time.Duration]string{
		3 * time.Second: "just now", 45 * time.Second: "45s ago", 192 * time.Second: "3m 12s ago",
		2*time.Hour + 5*time.Minute: "2h 5m ago", -23 * time.Hour: "in 23h", 50 * time.Hour: "2d 2h ago",
	} {
		if got := relText(i18n.EN, d); got != want {
			t.Errorf("relText(en, %s) = %q, want %q", d, got, want)
		}
	}
	for ds, want := range ru.Rel {
		d, err := time.ParseDuration(ds)
		if err != nil {
			t.Fatal(err)
		}
		if got := relText(i18n.RU, d); got != want {
			t.Errorf("relText(ru, %s) = %q, want %q", d, got, want)
		}
	}
	for n, want := range map[float64]string{0: "0 B", 1000: "1000 B", 1340879: "1.3 MB", 8536052: "8.1 MB", 300 << 20: "300 MB"} {
		if got := fmtBytes(i18n.EN, n); got != want {
			t.Errorf("fmtBytes(en, %v) = %q, want %q", n, got, want)
		}
	}
	for ns, want := range ru.Bytes {
		n, _ := strconv.ParseFloat(ns, 64)
		if got := fmtBytes(i18n.RU, n); got != want {
			t.Errorf("fmtBytes(ru, %v) = %q, want %q", n, got, want)
		}
	}
	if got := fmtNum(i18n.EN, uint64(1340879)); got != "1,340,879" {
		t.Errorf("fmtNum(en): %q", got)
	}
	if got := fmtNum(i18n.RU, uint64(1340879)); got != ru.Num["1340879"] {
		t.Errorf("fmtNum(ru): %q", got)
	}
	for vs, want := range map[string]string{"176.1": "176 ms", "4.36": "4.4 ms"} {
		v, _ := strconv.ParseFloat(vs, 64)
		if got := fmtMs(i18n.EN, &v); got != want {
			t.Errorf("fmtMs(en, %s) = %q, want %q", vs, got, want)
		}
	}
	for vs, want := range ru.Ms {
		v, _ := strconv.ParseFloat(vs, 64)
		if got := fmtMs(i18n.RU, &v); got != want {
			t.Errorf("fmtMs(ru, %s) = %q, want %q", vs, got, want)
		}
	}
	if fmtMs(i18n.EN, nil) != "—" {
		t.Error("fmtMs(nil)")
	}
}

// The script dictionary has only ui.js.* entries, in the page language.
func TestJSDict(t *testing.T) {
	for _, l := range i18n.Supported {
		var d struct {
			Lang string            `json:"lang"`
			T    map[string]string `json:"t"`
		}
		if err := json.Unmarshal(jsDict(l), &d); err != nil {
			t.Fatal(err)
		}
		if d.Lang != string(l) || len(d.T) == 0 {
			t.Fatalf("%s: %+v", l, d.Lang)
		}
		for k, v := range d.T {
			if !strings.HasPrefix(k, "ui.js.") {
				t.Errorf("%s: %s in the script dictionary", l, k)
			}
			if want, _ := i18n.Template(l, k); v != want {
				t.Errorf("%s: %s = %q", l, k, v)
			}
		}
		if _, ok := d.T["ui.js.rel_now"]; !ok {
			t.Errorf("%s: no ui.js.rel_now", l)
		}
	}
}

// The ui block goes through the controller configuration parser.
func TestControllerConfigUIBlock(t *testing.T) {
	base := "discovery: {static: [\"127.0.0.1:19090\"]}\n"
	ok := base + "ui:\n  enabled: true\n  listen: \":8080\"\n  password_file: /etc/watari-controller/ui/password\n  session_secret_file: /etc/watari-controller/ui/session-secret\n"
	cfg, err := controller.ParseConfig([]byte(ok))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.UI.SessionTTL.D() != 12*time.Hour || cfg.UI.IdleTimeout.D() != 30*time.Minute || cfg.UI.MaxConnections != 16 {
		t.Errorf("defaults: %+v", cfg.UI)
	}
	// No block — disabled.
	cfg, err = controller.ParseConfig([]byte(base))
	if err != nil || cfg.UI != nil {
		t.Fatalf("no block: %v %v", err, cfg.UI)
	}
	for name, text := range map[string]string{
		"empty password":    base + "ui: {enabled: true}\n",
		"service port":      base + "ui: {enabled: true, listen: \":9090\", password: \"long-password\"}\n",
		"two ways":          base + "ui: {enabled: true, password: \"a-long-pass\", password_file: /x}\n",
		"not a hash":        base + "ui: {enabled: true, password_hash: \"abc\", session_secret_file: /s}\n",
		"hash without key":  base + "ui: {enabled: true, password_hash: \"" + testHash + "\"}\n",
		"unknown key":       base + "ui: {enabled: true, password: \"x\", user: admin}\n",
		"short lifetime":    base + "ui: {enabled: true, password: \"x\", session_ttl: 1m}\n",
		"bad proxy":         base + "ui: {enabled: true, password: \"x\", trusted_proxies: [\"nope\"]}\n",
		"short session key": base + "ui: {enabled: true, password: \"x\", session_secret: \"short\"}\n",
	} {
		if _, err := controller.ParseConfig([]byte(text)); err == nil {
			t.Errorf("%s: no error", name)
		} else if !strings.Contains(err.Error(), "ui") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A disabled block without a password is fine.
	if _, err := controller.ParseConfig([]byte(base + "ui: {enabled: false}\n")); err != nil {
		t.Errorf("disabled: %v", err)
	}
}

// Validation errors of the ui block are localizable; English by default.
func TestUIValidateLocalized(t *testing.T) {
	c := &uiconfig.Config{Enabled: true, Listen: "nope", PasswordHash: "abc"}
	c.ApplyDefaults()
	errs := c.Validate(":9090")
	if len(errs) == 0 {
		t.Fatal("no errors")
	}
	var en, ru []string
	for _, err := range errs {
		en, ru = append(en, err.Error()), append(ru, i18n.Text(i18n.RU, err))
	}
	if s := strings.Join(en, "\n"); hasCyrillic(s) || !strings.Contains(s, "ui.listen: \"nope\"") || !strings.Contains(s, "not a bcrypt hash") {
		t.Errorf("English errors:\n%s", s)
	}
	if s := strings.Join(ru, "\n"); !hasCyrillic(s) {
		t.Errorf("Russian errors:\n%s", s)
	}
}

func TestUIWarnings(t *testing.T) {
	c := &uiconfig.Config{Enabled: true, Password: "plain password"}
	c.ApplyDefaults()
	w := strings.Join(c.Warnings(), "\n")
	if !strings.Contains(w, "ui.password: a plain password") || !strings.Contains(w, "session_secret_file is not set") {
		t.Errorf("warnings: %s", w)
	}
	c = &uiconfig.Config{Enabled: true, PasswordHash: testHash, SessionSecretFile: "/s"}
	c.ApplyDefaults()
	if w := strings.Join(c.Warnings(), "\n"); !strings.Contains(w, "bcrypt cost 4") {
		t.Errorf("cost: %s", w)
	}
	// The same warnings in Russian.
	c = &uiconfig.Config{Enabled: true, Password: "plain password", PasswordHash: testHash}
	c.ApplyDefaults()
	var ru []string
	for _, m := range c.WarningMessages() {
		ru = append(ru, m.In(i18n.RU))
	}
	for _, want := range ruExpect().Warnings {
		if s := strings.Join(ru, "\n"); !strings.Contains(s, want) {
			t.Errorf("Russian warnings: no %q in\n%s", want, s)
		}
	}
	if err := uiconfig.CheckHash("$2a$15$" + strings.Repeat("a", 53)); err == nil {
		t.Error("cost 15 accepted")
	}
}

// The scaling block in intermediate states (StatefulSet not read, no
// evaluation yet, no lists), a report without the new controller fields (an
// older version) — the templates do not fail; the replica name is the
// fallback (Hostname).
func TestRenderScalingPartial(t *testing.T) {
	tm := parseTemplates(time.Now)
	states := map[string]func(r *controller.Report){
		"only enabled": func(r *controller.Report) {
			r.Scaling = controller.ScalingInfo{Enabled: true, Mode: controller.ScaleFixed, Plan: controller.ScalingPlan{Action: controller.ScaleNone,
				Blocked: true, BlockedBy: controller.BlockAPI, BlockedText: "Kubernetes API unreachable"}}
		},
		"daemonset without nodes": func(r *controller.Report) {
			r.Scaling = controller.ScalingInfo{Enabled: true, Mode: controller.ScaleDaemonSet, Manage: true, Nodes: []controller.ScalingNode{{Name: "x"}},
				Pods: []controller.ScalingPod{{Name: "egress-0", State: controller.PodMissing}}, ActionsSource: controller.SourceUnknown,
				API: controller.ScalingAPI{Forbidden: true, Error: "403"}}
		},
		// A follower shows the plan of a 1.8.0 leader that still runs the
		// removed per-node mode: codes this version does not know.
		"leader of 1.8.0": func(r *controller.Report) {
			r.Scaling.PlanSource, r.Scaling.DesiredSource = controller.SourceLeader, "nodes"
			r.Scaling.Plan = controller.ScalingPlan{Action: controller.ScaleDown, From: ip(3), To: ip(2), Reason: "scale down 3 → 2",
				Blocked: true, BlockedBy: "no_gain", BlockedText: "a replacement with no gain"}
		},
		// ... or the removed rollout scheme of 1.8.0: mode and phase "partition".
		"partition leader of 1.8.0": func(r *controller.Report) {
			r.Rollout = controller.RolloutInfo{Mode: "partition", Phase: "partition", ModeText: "legacy scheme", PhaseText: "rollout via partition: canary",
				Set: "statefulset", Source: controller.SourceLeader, Checks: []controller.RolloutCheck{}, Copies: []controller.RolloutCopyInfo{},
				History: []controller.RolloutEvent{}}
		},
		"older controller": func(r *controller.Report) {
			r.Controller = controller.ControllerInfo{Version: "v1.2.0"}
			for i := range r.Upstreams {
				if a := r.Upstreams[i].Agent; a != nil {
					*a = controller.UpstreamAgent{URL: a.URL, Reachable: true}
				}
			}
		},
	}
	want := map[i18n.Lang]map[string]string{
		i18n.EN: {"fallback": "No data", "forbidden": "no permissions", "unknown": "unknown"},
		i18n.RU: ruExpect().Partial,
	}
	for name, f := range states {
		for _, l := range i18n.Supported {
			t.Run(name+"/"+string(l), func(t *testing.T) {
				rep := scenario(t, "ok")
				f(&rep)
				v := buildView(l, &rep, "demo", "egress-controller-fallback", nil, false)
				secs, err := renderSections(tm.in(l), v)
				if err != nil {
					t.Fatal(err)
				}
				all := strings.Join([]string{secs["head"], secs["summary"], secs["scaling"], secs["servers"], secs["ctl"], secs["rollout"]}, "")
				if name == "partition leader of 1.8.0" && (!strings.Contains(secs["rollout"], "rollout via partition: canary") ||
					!strings.Contains(secs["rollout"], "</span> partition</span>")) {
					t.Errorf("the 1.8.0 leader's rollout:\n%s", secs["rollout"])
				}
				for _, bad := range []string{"<no value>", "%!", "ZgotmplZ"} {
					if strings.Contains(all, bad) {
						t.Errorf("%q in the HTML", bad)
					}
				}
				w := want[l]
				if name == "older controller" && (!strings.Contains(secs["head"], "egress-controller-fallback") || !strings.Contains(secs["ctl"], w["fallback"])) {
					t.Errorf("fallback replica name and empty replica list:\n%s", secs["head"])
				}
				if name == "leader of 1.8.0" && (!strings.Contains(secs["scaling"], "no_gain") || !strings.Contains(secs["scaling"], "a replacement with no gain")) {
					t.Errorf("the 1.8.0 leader's plan:\n%s", secs["scaling"])
				}
				if name == "daemonset without nodes" && (!strings.Contains(secs["scaling"], w["forbidden"]) || !strings.Contains(secs["scaling"], w["unknown"])) {
					t.Errorf("instances section:\n%s", secs["scaling"])
				}
			})
		}
	}
}

// An unreachable agent shows since when it has not answered, how many
// attempts failed and when the next one is: a relative time that app.js keeps
// current (time[data-rel]) while it is ahead, and "due now" once it has
// passed (the attempt is made by the next reconciliation). A reachable agent
// and a report of an older controller (no such fields) show none of it.
func TestRenderAgentRetry(t *testing.T) {
	now := time.Date(2026, 12, 9, 22, 35, 0, 0, time.UTC)
	tm := parseTemplates(func() time.Time { return now })
	tp := func(t time.Time) *time.Time { return &t }
	render := func(t *testing.T, l i18n.Lang, f func(a *controller.UpstreamAgent)) string {
		t.Helper()
		rep := scenario(t, "ok")
		for i := range rep.Upstreams {
			if a := rep.Upstreams[i].Agent; a != nil && rep.Upstreams[i].Name == "vpn-1" {
				f(a)
			}
		}
		v := buildView(l, &rep, "demo", "egress-controller-0", nil, false)
		secs, err := renderSections(tm.in(l), v)
		if err != nil {
			t.Fatal(err)
		}
		return secs["servers"]
	}
	next := now.Add(3*time.Minute + 40*time.Second)
	for _, l := range i18n.Supported {
		t.Run(string(l), func(t *testing.T) {
			since, tries, nextTry, due := i18n.T(l, "ui.agent.down_since"), i18n.T(l, "ui.agent.attempts", "n", 4),
				i18n.T(l, "ui.agent.next_try"), i18n.T(l, "ui.agent.next_try_due")
			html := render(t, l, func(a *controller.UpstreamAgent) {
				a.Reachable, a.LastError = false, "dial tcp 192.0.2.10:7443: i/o timeout"
				a.UnreachableSince, a.Attempts, a.NextTryAt = tp(now.Add(-8*time.Minute)), 4, tp(next)
				a.SlotsExpireAt = tp(now.Add(5 * time.Hour))
			})
			rel := `<time datetime="` + next.Format(time.RFC3339Nano) + `"`
			for _, w := range []string{since, tries, nextTry, rel, i18n.T(l, "ui.agent.slots_expire"), i18n.T(l, "ui.agent.slots_expire_hint"), i18n.T(l, "ui.js.rel_future", "d", i18n.Compact(3*time.Minute+40*time.Second)),
				i18n.T(l, "ui.js.rel_past", "d", i18n.Compact(8*time.Minute))} {
				if !strings.Contains(html, w) {
					t.Errorf("missing %q", w)
				}
			}
			if i := strings.Index(html, rel); i < 0 || !strings.Contains(html[i:i+200], " data-rel>") {
				t.Error("the next attempt is not a live relative time (data-rel)")
			}
			if strings.Contains(html, due) {
				t.Errorf("%q shown while the attempt is still ahead", due)
			}
			// The time has passed: no "N ago" for an attempt that has not been made yet.
			html = render(t, l, func(a *controller.UpstreamAgent) {
				a.Reachable = false
				a.UnreachableSince, a.Attempts, a.NextTryAt = tp(now.Add(-8*time.Minute)), 4, tp(now.Add(-10*time.Second))
			})
			if !strings.Contains(html, due) || !strings.Contains(html, nextTry) {
				t.Errorf("a passed next attempt must read %q", due)
			}
			// Reachable (and an older controller): nothing.
			html = render(t, l, func(*controller.UpstreamAgent) {})
			for _, w := range []string{since, nextTry, due, i18n.T(l, "ui.agent.slots_expire")} {
				if strings.Contains(html, w) {
					t.Errorf("%q shown for a reachable agent", w)
				}
			}
		})
	}
}

// Every report of the testdata/fleet stand is covered by the template check.
func TestFleetFixturesCovered(t *testing.T) {
	for _, name := range fleetScenarios {
		if _, ok := enWants["fleet-"+name]; !ok {
			t.Errorf("%s: not in the render check", name)
		}
		for _, l := range i18n.Supported {
			rep, _ := scenarioIn(t, "fleet-"+name, l)
			if rep.Scaling.DaemonSet == nil || rep.Rollout.Phase == "" {
				t.Errorf("%s/%s: report without scaling.daemonset or rollout", name, l)
			}
		}
	}
}

// TestRenderNotRegistered — before the cluster is registered at an agent the
// page says which refusal it is, shows the issue with the command, and the
// command itself next to the controller's own key pair.
func TestRenderNotRegistered(t *testing.T) {
	now := time.Date(2026, 12, 9, 22, 35, 0, 0, time.UTC)
	tm := parseTemplates(func() time.Time { return now })
	cmd := "bannin client add -name demo -key sha256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA= -cluster demo -source <address>"
	for _, refused := range []string{"key", "source"} {
		for _, l := range i18n.Supported {
			t.Run(refused+"/"+string(l), func(t *testing.T) {
				rep := scenario(t, "ok")
				rep.Accounts.RegisterCommand = cmd
				for i := range rep.Upstreams {
					if a := rep.Upstreams[i].Agent; a != nil && rep.Upstreams[i].Name == "vpn-1" {
						a.Reachable, a.Refused = false, refused
					}
				}
				text := "vpn-1: not registered at the bannin agent https://vpn-1.example.com:7443 … run: " + cmd
				rep.Issues = append([]controller.Issue{{Severity: "critical", Kind: controller.IssueNotRegisteredAtAgent,
					Instances: []string{}, Upstreams: []string{"vpn-1"}, Text: text}}, rep.Issues...)
				rep.Problems = append([]string{text}, rep.Problems...)
				rep.Verdict, rep.Reason = controller.VerdictCritical, text
				v := buildView(l, &rep, "demo", "egress-controller-0", nil, false)
				secs, err := renderSections(tm.in(l), v)
				if err != nil {
					t.Fatal(err)
				}
				all := strings.Join(slices.Collect(maps.Values(secs)), "\n")
				esc := html.EscapeString(cmd)
				badge := i18n.T(l, "ui.agent.refused_"+refused)
				for _, w := range []string{badge, esc, i18n.T(l, "ui.acc.register_note"), html.EscapeString("not registered at the bannin agent")} {
					if !strings.Contains(all, w) {
						t.Errorf("missing %q in %s", w, secs["ctl"])
					}
				}
				if strings.Contains(secs["servers"], ">"+" "+i18n.T(l, "ui.agent.unreachable")+"<") {
					t.Error("a refusing agent is shown as unreachable")
				}
			})
		}
	}
}
