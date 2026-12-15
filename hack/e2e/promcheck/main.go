// Command promcheck is the metrics step of hack/e2e-k3d.sh:
//
//	promcheck config -doc docs/operator.md -rules FILE > prometheus.yml
//	    the Prometheus configuration of the step: the scrape configuration
//	    exactly as docs/operator.md shows it (the block after the marker
//	    "e2e: prometheus scrape config"), a short scrape interval and the
//	    rules file;
//	promcheck rules < prometheusrule.yaml > rules.yaml
//	    the groups of the chart's PrometheusRule as a Prometheus rules file;
//	promcheck check -url URL -rules prometheusrule.yaml [-wait 5m]
//	    asks the Prometheus every query of the dashboard (internal/dashboard)
//	    and every alert expression: a query expected to have data must have
//	    some (retried until -wait), the others (data only after an event or
//	    in a failure, and the alerts) must run without error; every rule
//	    must be loaded and healthy.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/ifZenElse-team/watari/internal/dashboard"
)

func main() {
	if len(os.Args) < 2 {
		fail(errors.New("usage: promcheck config|rules|check [flags]"))
	}
	var err error
	switch os.Args[1] {
	case "config":
		err = config(os.Args[2:])
	case "rules":
		err = rules(os.Stdin, os.Stdout)
	case "check":
		err = check(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "promcheck:", err)
	os.Exit(1)
}

const marker = "e2e: prometheus scrape config"

// docBlock returns the first fenced yaml block after the marker line.
func docBlock(doc string) (string, error) {
	f, err := os.Open(doc)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	var out []string
	state, indent := 0, ""
	for sc.Scan() {
		line := sc.Text()
		switch state {
		case 0:
			if strings.Contains(line, marker) {
				state = 1
			}
		case 1:
			if t := strings.TrimLeft(line, " "); strings.HasPrefix(t, "```yaml") {
				indent, state = line[:len(line)-len(t)], 2
			}
		case 2:
			if strings.TrimSpace(line) == "```" {
				return strings.Join(out, "\n") + "\n", nil
			}
			out = append(out, strings.TrimPrefix(line, indent))
		}
	}
	return "", fmt.Errorf("%s: no yaml block after %q", doc, marker)
}

func config(args []string) error {
	fs := flag.NewFlagSet("config", flag.ExitOnError)
	doc := fs.String("doc", "docs/operator.md", "")
	rulesFile := fs.String("rules", "/etc/prometheus/rules.yaml", "the rules file as Prometheus sees it")
	_ = fs.Parse(args)
	block, err := docBlock(*doc)
	if err != nil {
		return err
	}
	var parsed struct {
		ScrapeConfigs []any `yaml:"scrape_configs"`
	}
	if err := yaml.Unmarshal([]byte(block), &parsed); err != nil || len(parsed.ScrapeConfigs) == 0 {
		return fmt.Errorf("the documented scrape configuration is not a scrape_configs list: %v", err)
	}
	fmt.Printf("global: {scrape_interval: 10s, evaluation_interval: 10s}\nrule_files: [%s]\n%s", *rulesFile, block)
	return nil
}

func rules(in io.Reader, out io.Writer) error {
	var pr struct {
		Kind string `yaml:"kind"`
		Spec any    `yaml:"spec"`
	}
	dec := yaml.NewDecoder(in)
	for {
		if err := dec.Decode(&pr); err != nil {
			return fmt.Errorf("no PrometheusRule in the input: %w", err)
		}
		if pr.Kind == "PrometheusRule" {
			break
		}
	}
	b, err := yaml.Marshal(pr.Spec)
	if err != nil {
		return err
	}
	_, err = out.Write(b)
	return err
}

type apiResp struct {
	Status string `json:"status"`
	Error  string `json:"error"`
	Data   struct {
		ResultType string            `json:"resultType"`
		Result     []json.RawMessage `json:"result"`
		Groups     []struct {
			Rules []struct {
				Name      string `json:"name"`
				Health    string `json:"health"`
				LastError string `json:"lastError"`
			} `json:"rules"`
		} `json:"groups"`
	} `json:"data"`
}

func get(base, path string, q url.Values) (*apiResp, error) {
	resp, err := http.Get(base + path + "?" + q.Encode())
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	var r apiResp
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("%s: HTTP %d: %.200s", path, resp.StatusCode, body)
	}
	if r.Status != "success" {
		return &r, fmt.Errorf("%s", r.Error)
	}
	return &r, nil
}

func query(base, expr string) (int, error) {
	r, err := get(base, "/api/v1/query", url.Values{"query": {expr}})
	if err != nil {
		return 0, err
	}
	return len(r.Data.Result), nil
}

func check(args []string) error {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	base := fs.String("url", "http://127.0.0.1:19190", "")
	rulesFile := fs.String("rules", "", "the rendered PrometheusRule")
	wait := fs.Duration("wait", 5*time.Minute, "how long the queries that must have data may take")
	_ = fs.Parse(args)
	raw, err := os.ReadFile(*rulesFile)
	if err != nil {
		return err
	}
	var spec bytes.Buffer
	if err := rules(bytes.NewReader(raw), &spec); err != nil {
		return err
	}
	var groups struct {
		Groups []struct {
			Rules []struct {
				Alert string `yaml:"alert"`
				Expr  string `yaml:"expr"`
			} `yaml:"rules"`
		} `yaml:"groups"`
	}
	if err := yaml.Unmarshal(spec.Bytes(), &groups); err != nil {
		return err
	}
	type item struct {
		what, expr string
		data       bool
	}
	// The targets of the documented scrape configuration: the operator, the
	// controllers and the instances are up.
	items := []item{
		{what: "target operator", expr: `up{job="watari-operator"} == 1`, data: true},
		{what: "target controller", expr: `up{job="watari", app_kubernetes_io_name="watari-controller"} == 1`, data: true},
		{what: "target instance", expr: `up{job="watari", app_kubernetes_io_name="watari"} == 1`, data: true},
	}
	for _, q := range dashboard.Queries() {
		items = append(items, item{what: "dashboard " + q.Legend, expr: dashboard.Selector(q.Expr, "2m"), data: q.Expect == dashboard.Data})
	}
	alerts := 0
	for _, g := range groups.Groups {
		for _, r := range g.Rules {
			items = append(items, item{what: "alert " + r.Alert, expr: r.Expr})
			alerts++
		}
	}
	end := time.Now().Add(*wait)
	for {
		var missing, failed []string
		for _, it := range items {
			n, err := query(*base, it.expr)
			switch {
			case err != nil:
				failed = append(failed, fmt.Sprintf("%s: %s: %v", it.what, it.expr, err))
			case it.data && n == 0:
				missing = append(missing, fmt.Sprintf("%s: %s", it.what, it.expr))
			}
		}
		if len(failed) > 0 {
			return fmt.Errorf("queries failed:\n  %s", strings.Join(failed, "\n  "))
		}
		if len(missing) == 0 {
			break
		}
		if time.Now().After(end) {
			return fmt.Errorf("no data after %s:\n  %s", *wait, strings.Join(missing, "\n  "))
		}
		fmt.Printf("  %d queries without data yet (first: %s); retrying\n", len(missing), missing[0])
		time.Sleep(15 * time.Second)
	}
	if n, err := query(*base, `up{job=~"watari|watari-operator"} == 0`); err != nil || n > 0 {
		return fmt.Errorf("%d targets down (%v)", n, err)
	}
	nData, nEvent := 0, 0
	for _, it := range items {
		if it.data {
			nData++
		} else {
			nEvent++
		}
	}
	// The rules: all loaded from the rendered PrometheusRule, all healthy.
	r, err := get(*base, "/api/v1/rules", url.Values{"type": {"alert"}})
	if err != nil {
		return err
	}
	loaded := 0
	for _, g := range r.Data.Groups {
		for _, rule := range g.Rules {
			loaded++
			if rule.Health == "err" {
				return fmt.Errorf("rule %s: %s", rule.Name, rule.LastError)
			}
		}
	}
	if loaded != alerts {
		return fmt.Errorf("%d alert rules loaded, the PrometheusRule has %d", loaded, alerts)
	}
	fmt.Printf("  ok: %d queries with data, %d without an error (data only after an event or in a failure, and %d alert expressions); %d rules loaded and healthy\n",
		nData, nEvent-alerts, alerts, loaded)
	return nil
}
