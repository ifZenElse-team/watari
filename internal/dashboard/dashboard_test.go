package dashboard

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/internal/app"
	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/operator"
)

func repoFile(t *testing.T, rel string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", rel))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// registered is every metric name the instance, the controller (with the
// agents' metrics it re-exposes) and the operator register, from their own
// constructors.
func registered() map[string]bool {
	set := map[string]bool{}
	for _, names := range [][]string{app.MetricNames(), controller.MetricNames(), operator.MetricNames()} {
		for _, n := range names {
			set[n] = true
		}
	}
	return set
}

func TestFileUpToDate(t *testing.T) {
	want, err := JSON()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(repoFile(t, File), want) {
		t.Errorf("%s is not what internal/dashboard generates: run go generate ./internal/dashboard", File)
	}
}

// The committed file is a sound Grafana dashboard model.
func TestModel(t *testing.T) {
	var d struct {
		Title         string `json:"title"`
		UID           string `json:"uid"`
		SchemaVersion int    `json:"schemaVersion"`
		Panels        []struct {
			ID         int                         `json:"id"`
			Type       string                      `json:"type"`
			Title      string                      `json:"title"`
			Datasource *struct{ Type, UID string } `json:"datasource"`
			GridPos    struct{ H, W, X, Y int }
			Targets    []struct {
				Datasource struct{ Type, UID string }
				Expr       string `json:"expr"`
				RefID      string `json:"refId"`
			} `json:"targets"`
		} `json:"panels"`
		Templating struct {
			List []struct {
				Name  string `json:"name"`
				Type  string `json:"type"`
				Query any    `json:"query"`
			} `json:"list"`
		} `json:"templating"`
	}
	dec := json.NewDecoder(bytes.NewReader(repoFile(t, File)))
	if err := dec.Decode(&d); err != nil {
		t.Fatal(err)
	}
	if d.Title == "" || d.UID != UID || d.SchemaVersion < 36 || len(d.Panels) == 0 {
		t.Fatalf("title %q uid %q schemaVersion %d panels %d", d.Title, d.UID, d.SchemaVersion, len(d.Panels))
	}
	vars := map[string]string{}
	for _, v := range d.Templating.List {
		vars[v.Name] = v.Type
	}
	if vars["datasource"] != "datasource" {
		t.Errorf("no datasource variable: %v", vars)
	}
	for _, v := range d.Templating.List {
		if v.Name == "datasource" && v.Query != "prometheus" {
			t.Errorf("datasource variable of %v", v.Query)
		}
	}
	for _, name := range []string{"namespace", "egress", "server", "instance"} {
		if vars[name] != "query" {
			t.Errorf("no variable %s", name)
		}
	}
	ids := map[int]bool{}
	reVar := regexp.MustCompile(`\$\{?([A-Za-z_]+)`)
	for _, p := range d.Panels {
		if p.ID <= 0 || ids[p.ID] {
			t.Errorf("panel %q: id %d not unique", p.Title, p.ID)
		}
		ids[p.ID] = true
		if p.GridPos.W < 1 || p.GridPos.X+p.GridPos.W > 24 || p.GridPos.H < 1 {
			t.Errorf("panel %q: gridPos %+v", p.Title, p.GridPos)
		}
		switch p.Type {
		case "row":
			continue
		case "stat", "timeseries", "table":
		default:
			t.Errorf("panel %q: type %q", p.Title, p.Type)
		}
		if p.Datasource == nil || p.Datasource.Type != "prometheus" || p.Datasource.UID != "${datasource}" {
			t.Errorf("panel %q: datasource %+v", p.Title, p.Datasource)
		}
		if len(p.Targets) == 0 {
			t.Errorf("panel %q: no targets", p.Title)
		}
		refs := map[string]bool{}
		for _, tg := range p.Targets {
			if tg.Expr == "" || tg.RefID == "" || refs[tg.RefID] || tg.Datasource.UID != "${datasource}" {
				t.Errorf("panel %q: target %+v", p.Title, tg)
			}
			refs[tg.RefID] = true
			for _, m := range reVar.FindAllStringSubmatch(tg.Expr, -1) {
				if _, ok := vars[m[1]]; !ok && !strings.HasPrefix(m[1], "__") {
					t.Errorf("panel %q: undefined variable $%s", p.Title, m[1])
				}
			}
		}
	}
}

// Every expression of the dashboard names only registered metrics.
func TestQueriesUseRegisteredMetrics(t *testing.T) {
	names := registered()
	used := map[string]bool{}
	for _, q := range Queries() {
		ms, err := MetricNames(Selector(q.Expr, "5m"))
		if err != nil {
			t.Error(err)
			continue
		}
		if len(ms) == 0 {
			t.Errorf("no metric in %s", q.Expr)
		}
		for _, m := range ms {
			used[m] = true
			if !Known(m, names) {
				t.Errorf("%s: no such metric is registered (%s)", m, q.Expr)
			}
		}
	}
	// A guard of the check itself: a name nobody registers is caught.
	if Known("watari_no_such_metric", names) || !Known("watari_controller_tunnel_first_byte_seconds_bucket", names) {
		t.Error("Known is wrong")
	}
	if len(used) < 30 {
		t.Errorf("only %d metrics used: the extraction is broken", len(used))
	}
}

// The chart's alerts (the PrometheusRule template) name only registered
// metrics too; the template's placeholders are replaced by a number.
func TestAlertsUseRegisteredMetrics(t *testing.T) {
	names := registered()
	exprs := AlertExprs(repoFile(t, "charts/watari/templates/prometheusrule.yaml"))
	if len(exprs) < 9 {
		t.Fatalf("%d alert expressions found", len(exprs))
	}
	for _, e := range exprs {
		ms, err := MetricNames(e)
		if err != nil {
			t.Error(err)
			continue
		}
		if len(ms) == 0 {
			t.Errorf("no metric in %s", e)
		}
		for _, m := range ms {
			if !Known(m, names) {
				t.Errorf("%s: no such metric is registered (%s)", m, e)
			}
		}
	}
}

func TestMetricNames(t *testing.T) {
	for expr, want := range map[string][]string{
		`sum by (a, b) (rate(x_total{a=~"$v", b!="c"}[5m])) / ignoring(c) group_left sum(y)`:                 {"x_total", "y"},
		`histogram_quantile(0.95, sum by (le) (rate(h_bucket[1m])))`:                                         {"h_bucket"},
		`(sum(watari_operator_leader{namespace="w", job="w-operator"}) or vector(0)) < 1`:                    {"watari_operator_leader"},
		`time() - max by (u) (z{a="1"} > 0)`:                                                                 {"z"},
		`(m_seconds - time()) < 14 * 86400 and on (namespace) n == 1`:                                        {"m_seconds", "n"},
		`max by (namespace, app_kubernetes_io_instance) (a / b > 0) >= 1e-2`:                                 {"a", "b"},
		`count by (state) (max by (namespace, app_kubernetes_io_instance, upstream, state) (s{x="1"}) == 1)`: {"s"},
	} {
		got, err := MetricNames(expr)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: %v %v, want %v", expr, got, err, want)
		}
	}
	if _, err := MetricNames(`ratee(x[5m])`); err == nil {
		t.Error("an unknown function passed")
	}
}

// #86: the agents' bannin_* series are served only by the controller that
// leads the connection manager; a leader change moves them to another pod.
// Every expression that reads them (dashboard and alerts) aggregates them
// into the object (by namespace and app_kubernetes_io_instance, never by
// pod or instance), and a counter is merged across the pods before rate
// (rate((max by (...) (c))[...])), so a leader change neither doubles nor
// halves it, and cannot fire or resolve an alert by itself.
func TestAgentSeriesSurviveALeaderChange(t *testing.T) {
	exprs := AlertExprs(repoFile(t, "charts/watari/templates/prometheusrule.yaml"))
	for _, q := range Queries() {
		exprs = append(exprs, Selector(q.Expr, "5m"))
	}
	reBy := regexp.MustCompile(`\b(by|without)\s*\(([^()]*)\)`)
	reCounter := regexp.MustCompile(`bannin_[a-z_]*_total\b`)
	n := 0
	for _, e := range exprs {
		if !strings.Contains(e, "bannin_") {
			continue
		}
		n++
		if !strings.Contains(e, "max by (namespace, app_kubernetes_io_instance") && !strings.Contains(e, "min by (namespace, app_kubernetes_io_instance") {
			t.Errorf("not aggregated into the object: %s", e)
		}
		for _, m := range reBy.FindAllStringSubmatch(e, -1) {
			for l := range strings.SplitSeq(m[2], ",") {
				if l = strings.TrimSpace(l); m[1] == "by" && (l == "pod" || l == "instance") {
					t.Errorf("by %s: the series move between pods on a leader change: %s", l, e)
				}
			}
			if m[1] == "without" {
				t.Errorf("without keeps pod: %s", e)
			}
		}
		if reCounter.MatchString(e) && !strings.HasPrefix(e, "rate((max by (") {
			t.Errorf("a counter of the leader not merged across pods before rate: %s", e)
		}
	}
	if n < 8 {
		t.Errorf("only %d expressions read bannin_*: the check is broken", n)
	}
}

// #101: every controller replica serves watari_controller_tunnel_* with
// the same values (each counts from the instances' answers). A rate of
// them is merged across the replicas by max (never by pod or instance)
// before it is summed, so two replicas do not double it.
func TestControllerTunnelRatesNotSummedOverReplicas(t *testing.T) {
	reRate := regexp.MustCompile(`rate\(watari_controller_tunnel_`)
	reMerged := regexp.MustCompile(`max by \(([^()]*)\) \(rate\(watari_controller_tunnel_`)
	n := 0
	for _, q := range Queries() {
		e := q.Expr
		all := len(reRate.FindAllStringIndex(e, -1))
		if all == 0 {
			continue
		}
		n++
		merged := reMerged.FindAllStringSubmatch(e, -1)
		if len(merged) != all {
			t.Errorf("a rate not merged across the controller replicas: %s", e)
		}
		for _, m := range merged {
			for l := range strings.SplitSeq(m[1], ",") {
				if l = strings.TrimSpace(l); l == "pod" || l == "instance" {
					t.Errorf("merged by %s, which names the replica: %s", l, e)
				}
			}
		}
	}
	if n < 5 {
		t.Errorf("only %d expressions read watari_controller_tunnel_*: the check is broken", n)
	}
}

// #101: $instance holds instance names (watari_instance), which are pod
// names in the StatefulSet mode but node names in the DaemonSet mode. A
// panel of the instances' own metrics (by the scrape's pod label) does not
// select by pod=~"$instance" alone: it finds the pods by the instance name
// in watari_build_info.
func TestInstanceSelectionByName(t *testing.T) {
	n := 0
	for _, q := range Queries() {
		e := q.Expr
		if !strings.Contains(e, `pod=~"$instance"`) {
			continue
		}
		n++
		if !strings.Contains(e, `watari_build_info{`+selObj+`, exported_instance=~"$instance"}`) ||
			!strings.Contains(e, "and on (namespace, app_kubernetes_io_instance, pod)") {
			t.Errorf("selects the instance by its pod name only: %s", e)
		}
	}
	if n < 2 {
		t.Errorf("only %d expressions select instances by pod: the check is broken", n)
	}
}
