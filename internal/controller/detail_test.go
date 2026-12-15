package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/app"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/upstream"
)

// servers describes three servers as the instances report them (from their
// configuration) and as exit detection sees them.
var servers = map[string]struct {
	host, addr, exitIP, country, colo, title, hosting, city string
}{
	"vpn-1": {"amnezia-01.example", "198.51.100.1", "198.51.100.1", "NL", "AMS", "VPN-01", "HostCo", "Amsterdam"},
	"vpn-2": {"amnezia-02.example", "198.51.100.2", "198.51.100.2", "SE", "ARN", "VPN-02", "HostCo", "Stockholm"},
	"vpn-3": {"amnezia-03.example", "198.51.100.3", "198.51.100.3", "FR", "CDG", "VPN-03", "", "Paris"},
}

var t0 = time.Date(2026, 12, 9, 11, 0, 0, 0, time.UTC)

func tp(t time.Time) *time.Time { return &t }

// richUpstreams fills a second-version instance /status: server, exit,
// description, counters.
func richUpstreams(r *app.StatusReport, idx int) {
	r.Node = fmt.Sprintf("node-%d", idx)
	r.ActiveConnections = int64(idx + 1)
	r.Upstreams = nil
	healthy := 0
	for _, n := range []string{"vpn-1", "vpn-2", "vpn-3"} {
		sv := servers[n]
		lat, last := 40.0+float64(idx), 42.5
		st := upstream.Status{
			Name: n, ConfigFile: "/etc/watari/tunnels/" + secretMarker + ".conf",
			State: upstream.StateHealthy, Healthy: true, Since: t0,
			ProbeLatencyMs: &lat, ProbeLastLatencyMs: &last, LastProbeAt: tp(t0.Add(time.Hour)),
			LastProbeOKAt: tp(t0.Add(time.Hour)), LastHandshakeAt: tp(t0.Add(59 * time.Minute)),
			TunnelRxBytes: 1000, TunnelTxBytes: 2000, BytesIn: 300, BytesOut: 40,
			ConnectionsActive: 1, ConnectionsTotal: 10, ConnectionsFailed: 1, ProbesOK: 100, ProbesFailed: 2,
			Title: sv.title, Hosting: sv.hosting, City: sv.city, ExpectedCountry: sv.country,
			Server: &upstream.ServerStatus{Host: sv.host, Port: 33355, Source: upstream.EndpointFromConfig, IsName: true,
				Address: sv.addr + ":33355", Addresses: []string{sv.addr}, ResolvedAt: tp(t0.Add(55 * time.Minute))},
			Exit: upstream.ExitStatus{IP: sv.exitIP, Country: sv.country, Colo: sv.colo, DetectedAt: tp(t0.Add(58 * time.Minute))},
		}
		healthy++
		r.Upstreams = append(r.Upstreams, st)
	}
	r.HealthyUpstreams, r.Ready = healthy, true
	r.Reload.OK = true
	r.Notify.Enabled, r.Notify.Store, r.Notify.ActiveStore = true, "redis", "redis"
}

func richThree(t *testing.T) []*fakeInstance {
	t.Helper()
	fs := three(t, "v2")
	for i, f := range fs {
		f.set(func(r *app.StatusReport) { richUpstreams(r, i) })
	}
	return fs
}

// bareConfig is a controller without upstream labels: everything comes from
// the instances' answers.
func bareConfig(expected int, addrs ...string) string {
	return "listen: \"127.0.0.1:0\"\nexpected_instances: " + itoa(expected) + `
upstreams: [{name: vpn-1}, {name: vpn-2}, {name: vpn-3}]
discovery:
  static: [` + strings.Join(quote(addrs), ", ") + `]
poll: {interval: 1s, timeout: 500ms, stale_after: 15s, forget_after: 1m}
reload: {interval: 1h}
`
}

func findTunnel(r Report, id string) *TunnelReport {
	for i := range r.Tunnels {
		if r.Tunnels[i].ID == id {
			return &r.Tunnels[i]
		}
	}
	return nil
}

// Full details: a flat list of tunnels, server and exit, server information
// from the instances' answers, total counters.
func TestDetailTunnelsUpstreamsInstances(t *testing.T) {
	fs := richThree(t)
	tc := newCtl(t, bareConfig(3, addrs(fs)...), nil)
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictOK, "")
	if r.SchemaVersion != SchemaVersion || r.Selection != nil {
		t.Errorf("schema_version %d, selection %+v", r.SchemaVersion, r.Selection)
	}
	if len(r.Tunnels) != 9 {
		t.Fatalf("%d tunnels, want 9", len(r.Tunnels))
	}
	tr := findTunnel(r, "egress-1/vpn-2")
	if tr == nil {
		t.Fatal("no egress-1/vpn-2")
	}
	if tr.Instance != "egress-1" || tr.Upstream != "vpn-2" || tr.Node != "node-1" || tr.InstanceAddress != fs[1].addr() ||
		tr.Title != "VPN-02" || tr.Hosting != "HostCo" || tr.City != "Stockholm" || tr.ExpectedCountry != "SE" {
		t.Errorf("tunnel, description: %+v", tr)
	}
	if tr.Server == nil || tr.Exit == nil {
		t.Fatalf("tunnel without server/exit: %+v", tr)
	}
	if tr.Server.Host != "amnezia-02.example" || tr.Server.Port != 33355 || tr.Server.Address != "198.51.100.2:33355" ||
		!tr.Server.IsName || tr.Server.Source != "config" || tr.Server.ResolvedAt == nil {
		t.Errorf("tunnel, server: %+v", tr.Server)
	}
	if tr.Exit.IP != "198.51.100.2" || tr.Exit.Country != "SE" || tr.Exit.Colo != "ARN" || tr.Exit.AgeSeconds == nil ||
		*tr.Exit.AgeSeconds != 120 || tr.Exit.AgeText != "2m" {
		t.Errorf("tunnel, exit: %+v (age %v)", tr.Exit, tr.Exit.AgeSeconds)
	}
	// The controller's time in the test is 12:00, the state since 11:00.
	if tr.State != "healthy" || !tr.Healthy || tr.StateForSeconds == nil || *tr.StateForSeconds != 3600 || tr.StateForText != "1h 0m" ||
		tr.Since == nil || !tr.Since.Equal(t0) || tr.StatusText != "healthy, latency 41 ms" {
		t.Errorf("tunnel, state: %s %v %q %q", tr.State, tr.StateForSeconds, tr.StateForText, tr.StatusText)
	}
	if *tr.LatencyMs != 41 || *tr.LatencyLastMs != 42.5 || tr.LastProbeOKAt == nil || tr.ProbesOK != 100 ||
		tr.HandshakeAgeSeconds == nil || *tr.HandshakeAgeSeconds != 60 {
		t.Errorf("tunnel, probes: %+v", tr)
	}
	if tr.ConnectionsActive != 1 || tr.ConnectionsTotal != 10 || tr.ConnectionsFailed != 1 || tr.BytesIn != 300 ||
		tr.BytesOut != 40 || tr.TunnelRxBytes != 1000 || tr.TunnelTxBytes != 2000 || tr.Stale || tr.DataAgeSeconds == nil {
		t.Errorf("tunnel, counters: %+v", tr)
	}

	u := findUpstream(r, "vpn-2")
	if u.Title != "VPN-02" || u.Hosting != "HostCo" || u.City != "Stockholm" ||
		u.ExpectedCountry != "SE" || u.Location != "HostCo / Stockholm / SE" {
		t.Errorf("upstream, description from instances: %+v", u)
	}
	if u.Server.Host != "amnezia-02.example" || u.Server.Port == nil || *u.Server.Port != 33355 || !slices.Equal(u.Server.Addresses, []string{"198.51.100.2:33355"}) {
		t.Errorf("upstream, server: %+v", u.Server)
	}
	if u.Exit.IP != "198.51.100.2" || !slices.Equal(u.Exit.IPs, []string{"198.51.100.2"}) || u.Exit.Country != "SE" ||
		!slices.Equal(u.Exit.Colos, []string{"ARN"}) || u.Exit.AgeText != "2m" {
		t.Errorf("upstream, actual exit: %+v", u.Exit)
	}
	if *u.LatencyMinMs != 40 || *u.LatencyAvgMs != 41 || *u.LatencyMaxMs != 42 {
		t.Errorf("latencies: %v %v %v", *u.LatencyMinMs, *u.LatencyAvgMs, *u.LatencyMaxMs)
	}
	if u.ConnectionsTotal != 30 || u.BytesIn != 900 || u.TunnelTxBytes != 6000 || len(u.Discrepancies) != 0 {
		t.Errorf("upstream, totals: %+v", u)
	}

	in := findInstance(r, "egress-2")
	if in.Node != "node-2" || in.PodIP != "127.0.0.1" || in.UptimeSeconds == nil || *in.UptimeSeconds != 7200 ||
		in.UptimeText != "2h 0m" || in.ConnectionsActive != 3 || in.ConnectionsTotal != 30 || in.BytesIn != 900 ||
		in.Reload == nil || !in.Reload.OK || in.Notify == nil || in.Notify.ActiveStore != "redis" || in.DataAgeText != "0s" {
		t.Errorf("instance: %+v reload=%+v notify=%+v", in, in.Reload, in.Notify)
	}
	s := r.Summary
	if s.TunnelsHealthy != 9 || s.ConnectionsActive != 6 || s.ConnectionsTotal != 90 || s.BytesIn != 2700 ||
		s.BytesOut != 360 || s.TunnelRxBytes != 9000 || s.Discrepancies != 0 {
		t.Errorf("summary: %+v", s)
	}
	// A matrix cell has only the state and the latency.
	if c := r.Matrix["egress-0"]["vpn-3"]; c.State != "healthy" || !c.Healthy || c.LatencyMs == nil || *c.LatencyMs != 40 || c.Stale {
		t.Errorf("cell: %+v", c)
	}
	if in.TunnelsHealthy != 3 || in.TunnelsTotal != 3 || in.NameSource != NameFromStatus {
		t.Errorf("instance, tunnels: %+v", in)
	}
}

func discKinds(u *UpstreamReport) []string {
	var out []string
	for _, d := range u.Discrepancies {
		out = append(out, d.Kind)
	}
	return out
}

// Discrepancies are shown explicitly (as notes and per upstream) and do not
// affect the verdict.
func TestDiscrepancies(t *testing.T) {
	fs := richThree(t)
	// vpn-3 actually exits from Germany, from another address on egress-2;
	// on egress-0 the exit address changed an hour ago.
	for i, f := range fs {
		f.set(func(r *app.StatusReport) {
			e := &r.Upstreams[2].Exit
			e.Country, e.CountryMismatch = "DE", true
			if i == 2 {
				e.IP = "203.0.113.30"
			}
			if i == 0 {
				e.PreviousIP, e.ChangedAt = "192.0.2.99", tp(t0)
			}
			// vpn-2 on egress-1: the name does not resolve, the server address is outdated; the exit has not been detected for a while.
			if i == 1 {
				sv := r.Upstreams[1].Server
				sv.ResolveError, sv.ResolveErrorAt = "name amnezia-02.example: DNS did not answer", tp(t0)
				sv.Address = "198.51.100.200:33355"
				r.Upstreams[1].Exit.Stale = true
				r.Upstreams[1].Exit.Error = "https://www.cloudflare.com/cdn-cgi/trace: answer HTTP 502"
			}
		})
	}
	tc := newCtl(t, bareConfig(3, addrs(fs)...), nil)
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictOK, "")
	u3 := findUpstream(r, "vpn-3")
	if got := discKinds(u3); !slices.Equal(got, []string{DiscCountryMismatch, DiscExitIPSplit, DiscExitIPChanged}) {
		t.Fatalf("vpn-3: %v", got)
	}
	wantTexts := []string{
		"vpn-3: exit country DE, expected FR (on egress-0, egress-1, egress-2)",
		"vpn-3: instances reach the internet from different addresses: 198.51.100.3 (egress-0, egress-1); 203.0.113.30 (egress-2)",
		"vpn-3: the exit address changed from 192.0.2.99 to 198.51.100.3 (on egress-0), last time 1h 0m ago",
		"vpn-2: instances have different server addresses: 198.51.100.2:33355 (egress-0, egress-2); 198.51.100.200:33355 (egress-1)",
		"vpn-2: server name amnezia-02.example does not resolve on egress-1, the tunnel works through the last known address 198.51.100.200:33355: name amnezia-02.example: DNS did not answer",
		"vpn-2: exit information is stale on egress-1 (detected 2m ago): https://www.cloudflare.com/cdn-cgi/trace: answer HTTP 502",
	}
	notes := strings.Join(r.Notes, "\n")
	for _, w := range wantTexts {
		if !strings.Contains(notes, w) {
			t.Errorf("missing note:\n  %s\nin\n  %s", w, strings.ReplaceAll(notes, "\n", "\n  "))
		}
	}
	if r.Summary.Discrepancies != 6 {
		t.Errorf("%d discrepancies", r.Summary.Discrepancies)
	}
	if got := discKinds(findUpstream(r, "vpn-2")); !slices.Equal(got, []string{DiscServerSplit, DiscResolveError, DiscExitStale}) {
		t.Errorf("vpn-2: %v", got)
	}
	if u := findUpstream(r, "vpn-3"); !slices.Equal(u.Exit.IPs, []string{"198.51.100.3", "203.0.113.30"}) || u.Exit.IP != "198.51.100.3" {
		t.Errorf("exit addresses: %+v", u.Exit)
	}
	for _, is := range r.Issues {
		if slices.Contains(DiscrepancyKinds, is.Kind) && (is.Severity != SeverityNote || len(is.Upstreams) != 1) {
			t.Errorf("a discrepancy is a note with its upstream by default: %+v", is)
		}
	}
	if tr := findTunnel(r, "egress-0/vpn-3"); !tr.Exit.CountryMismatch || tr.Exit.PreviousIP != "192.0.2.99" {
		t.Errorf("tunnel: %+v", tr.Exit)
	}
	// Text: the servers block with discrepancies as separate lines.
	text := RenderText(r)
	for _, w := range []string{"servers:", "vpn-2 (VPN-02): server amnezia-02.example:33355 → 198.51.100.2, 198.51.100.200",
		"exit 198.51.100.2 (SE, ARN, 2m ago); HostCo, Stockholm, expected SE", "    ⚠️ vpn-3: exit country DE, expected FR"} {
		if !strings.Contains(text, w) {
			t.Errorf("text lacks %q:\n%s", w, text)
		}
	}
	if strings.Count(text, "exit country DE") != 1 {
		t.Errorf("the discrepancy is repeated in the notes:\n%s", text)
	}
	if strings.Contains(text, "(s)") || strings.Contains(text, "(es)") {
		t.Errorf("constructs like \"instance(s)\":\n%s", text)
	}
	// The same report in Russian: the servers block in the Russian catalog.
	ru := tc.ReportIn(i18n.RU)
	ruText := RenderText(ru, i18n.RU)
	for _, w := range []string{i18n.T(i18n.RU, "text.servers"),
		i18n.T(i18n.RU, "text.server", "server", "amnezia-02.example:33355 → 198.51.100.2, 198.51.100.200"),
		i18n.T(i18n.RU, "report.disc.country_mismatch", "upstream", "vpn-3", "country", "DE", "expected", "FR", "names", "egress-0, egress-1, egress-2")} {
		if !strings.Contains(ruText, w) {
			t.Errorf("Russian text lacks %q:\n%s", w, ruText)
		}
	}
}

// Selection ?instance=, ?upstream=: the lists are narrowed, the overall
// verdict is the same, the selection's verdict next to it; an unknown name
// is a 404.
func TestSelectionFilters(t *testing.T) {
	fs := richThree(t)
	fs[1].set(func(r *app.StatusReport) {
		u := &r.Upstreams[1]
		u.State, u.Healthy, u.LastError, u.LastErrorKind = upstream.StateUnhealthy, false, "probe: i/o timeout", upstream.ErrKindProbe
		u.LastErrorAt = tp(t0.Add(50 * time.Minute))
		r.HealthyUpstreams = 2
	})
	tc := newCtl(t, bareConfig(3, addrs(fs)...), nil)
	srv := tc.serve(t)
	tc.cycleNow(t)
	getRep := func(q string) (int, Report) {
		t.Helper()
		code, body := get(t, srv.URL+"/status"+q)
		var r Report
		if code == 200 {
			if err := json.Unmarshal([]byte(body), &r); err != nil {
				t.Fatal(err)
			}
		}
		return code, r
	}
	_, all := getRep("")
	wantVerdict(t, all, VerdictDegraded, "vpn-2 is unhealthy on egress-1")

	_, r := getRep("?upstream=vpn-1")
	if r.Verdict != VerdictDegraded || r.Selection == nil || r.Selection.Verdict != VerdictOK || r.Selection.Upstream != "vpn-1" ||
		len(r.Upstreams) != 1 || len(r.Instances) != 3 || len(r.Tunnels) != 3 || len(r.Selection.Problems) != 0 ||
		r.Selection.TunnelsHealthy != 3 || len(r.Matrix["egress-1"]) != 1 {
		t.Errorf("?upstream=vpn-1: %+v / %+v", r.Selection, r.Upstreams)
	}

	_, r = getRep("?upstream=vpn-2")
	if r.Selection.Verdict != VerdictDegraded || !slices.Equal(r.Selection.Problems, []string{"vpn-2 is unhealthy on egress-1"}) ||
		r.Selection.TunnelsHealthy != 2 || r.Selection.TunnelsTotal != 3 {
		t.Errorf("?upstream=vpn-2: %+v", r.Selection)
	}

	_, r = getRep("?instance=egress-1")
	if r.Selection.Verdict != VerdictDegraded || len(r.Instances) != 1 || len(r.Upstreams) != 3 || len(r.Tunnels) != 3 ||
		len(r.Matrix) != 1 || len(r.Selection.Problems) != 1 {
		t.Errorf("?instance=egress-1: %+v", r.Selection)
	}
	_, r = getRep("?instance=egress-0")
	if r.Selection.Verdict != VerdictOK || len(r.Selection.Problems) != 0 || r.Verdict != VerdictDegraded {
		t.Errorf("?instance=egress-0: %+v", r.Selection)
	}

	_, r = getRep("?instance=egress-1&upstream=vpn-2")
	if len(r.Tunnels) != 1 || r.Selection.Verdict != VerdictCritical || !strings.HasPrefix(r.Selection.Reason, "unhealthy for") ||
		r.Tunnels[0].LastErrorKind != "probe" {
		t.Errorf("tunnel: %+v %+v", r.Selection, r.Tunnels)
	}

	for _, q := range []string{"?instance=egress-9", "?upstream=vpn-9"} {
		code, body := get(t, srv.URL+"/status"+q)
		if code != http.StatusNotFound || !strings.Contains(body, "not found") {
			t.Errorf("%s: %d %s", q, code, body)
		}
	}
	code, text := get(t, srv.URL+"/status?format=text&upstream=vpn-2")
	if code != 200 || !strings.Contains(text, "selection vpn-2: ⚠️ DEGRADED — healthy on 2 of 3") || strings.Contains(text, "vpn-1 (VPN-01)") {
		t.Errorf("text with a selection:\n%s", text)
	}
	if code, _ := get(t, srv.URL+"/?instance=egress-9"); code != http.StatusNotFound {
		t.Errorf("/ with an unknown instance: %d", code)
	}
	// The same in Russian (?lang=ru): the selection line and the 404 reason.
	code, text = get(t, srv.URL+"/status?format=text&upstream=vpn-2&lang=ru")
	want := i18n.T(i18n.RU, "text.selection", "what", "vpn-2", "icon", "⚠️", "verdict", "DEGRADED",
		"reason", i18n.T(i18n.RU, "report.upstream.partial", "healthy", 2, "total", 3, "names", "egress-1"))
	if code != 200 || !strings.Contains(text, want) {
		t.Errorf("Russian text with a selection, want %q:\n%s", want, text)
	}
	code, body := get(t, srv.URL+"/status?instance=egress-9&lang=ru")
	if want := i18n.T(i18n.RU, "selection.instance_not_found", "name", "egress-9"); code != http.StatusNotFound || !strings.Contains(body, want) {
		t.Errorf("Russian 404: %d %s", code, body)
	}
}

// An instance of an older version (a /status answer without the new fields)
// is polled as before: the new fields are empty or null, the verdict and the
// matrix are right.
func TestOldInstanceStatusAccepted(t *testing.T) {
	old := `{
  "instance": "egress-0", "version": "5a6bfece", "ready": true, "stopping": false, "policy": "round_robin",
  "healthy_upstreams": 1, "active_connections": 2, "started_at": "2026-12-09T10:00:00Z",
  "reload": {"ok": true}, "notify": {"enabled": true, "store": "redis", "active_store": "redis", "queued_in_memory": 0},
  "upstreams": [
    {"name": "vpn-1", "config_file": "/etc/watari/tunnels/egress-0.vpn-1.conf", "state": "healthy", "healthy": true,
     "since": "2026-12-09T10:00:01Z", "probe_latency_ms": 44.3, "last_probe_at": "2026-12-09T11:59:58Z",
     "last_handshake_at": "2026-12-09T11:59:00Z", "handshake_age_seconds": 60,
     "tunnel_rx_bytes": 10, "tunnel_tx_bytes": 20, "bytes_in": 3, "bytes_out": 4,
     "connections_active": 1, "connections_total": 5, "connections_failed": 0, "probes_ok": 9, "probes_failed": 0},
    {"name": "vpn-2", "config_file": "/etc/watari/tunnels/egress-0.vpn-2.conf", "state": "unavailable", "healthy": false,
     "since": "2026-12-09T10:00:01Z", "problem": "the key file cannot be read: no such file",
     "tunnel_rx_bytes": 0, "tunnel_tx_bytes": 0, "bytes_in": 0, "bytes_out": 0,
     "connections_active": 0, "connections_total": 0, "connections_failed": 0, "probes_ok": 0, "probes_failed": 0}
  ]
}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(old)) }))
	t.Cleanup(srv.Close)
	tc := newCtl(t, staticConfig(1, srv.Listener.Addr().String()), nil)
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictDegraded, "vpn-2 is unhealthy on all instances")
	tr := findTunnel(r, "egress-0/vpn-1")
	if tr == nil || !tr.Healthy || tr.Server != nil || tr.Exit != nil || tr.ConnectionsTotal != 5 || *tr.LatencyMs != 44.3 ||
		tr.LatencyLastMs != nil || tr.Title != "vpn-1" {
		t.Fatalf("tunnel of an old instance: %+v", tr)
	}
	if tr2 := findTunnel(r, "egress-0/vpn-2"); tr2.StatusText != "tunnel is not up: the key file cannot be read: no such file" {
		t.Errorf("text: %q", tr2.StatusText)
	}
	in := findInstance(r, "egress-0")
	if in.Node != "" || in.ConnectionsActive != 2 || in.Notify == nil || in.Notify.Store != "redis" {
		t.Errorf("instance: %+v", in)
	}
	if u := findUpstream(r, "vpn-1"); u.Location != "" || u.Server.Host != "" || u.Server.Port != nil || len(u.Exit.IPs) != 0 {
		t.Errorf("upstream: %+v", u)
	}
	raw, _ := json.Marshal(r)
	if strings.Contains(string(raw), ".conf") {
		t.Error("the key file path leaked into the answer")
	}
}

// New controller metrics.
func TestDetailMetrics(t *testing.T) {
	fs := richThree(t)
	fs[0].set(func(r *app.StatusReport) { r.Upstreams[2].Exit.Country = "DE" })
	tc := newCtl(t, bareConfig(3, addrs(fs)...), nil)
	srv := tc.serve(t)
	tc.cycleNow(t)
	_, m := get(t, srv.URL+"/metrics")
	for _, want := range []string{
		`watari_controller_tunnels{state="healthy"} 9`,
		`watari_controller_tunnels{state="unavailable"} 0`,
		`watari_controller_upstream_discrepancy{kind="country_mismatch",upstream="vpn-3"} 1`,
		`watari_controller_upstream_discrepancy{kind="country_mismatch",upstream="vpn-1"} 0`,
		`watari_controller_upstream_exit_info{country="SE",exit_ip="198.51.100.2",upstream="vpn-2"} 3`,
		`watari_controller_upstream_exit_info{country="DE",exit_ip="198.51.100.3",upstream="vpn-3"} 1`,
		`watari_controller_instance_node_info{instance="egress-1",node="node-1",watari_instance="egress-1"} 1`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("missing in /metrics: %s", want)
		}
	}
}

// No controller answer with full details has secrets: key paths, unknown
// instance fields, tokens from the address of the detection service.
func TestNoSecretsInDetailedResponses(t *testing.T) {
	fs := richThree(t)
	fs[0].set(func(r *app.StatusReport) {
		r.ExitDetection = app.ExitReport{Enabled: true, URL: "https://ipinfo.example/json?token=" + secretMarker}
	})
	tc := newCtl(t, bareConfig(3, addrs(fs)...), nil)
	srv := tc.serve(t)
	tc.cycleNow(t)
	for _, p := range []string{"/", "/status", "/status?format=text", "/status?instance=egress-0", "/status?upstream=vpn-1&format=text", "/check", "/metrics"} {
		_, body := get(t, srv.URL+p)
		if strings.Contains(body, secretMarker) || strings.Contains(body, ".conf") || strings.Contains(body, "private_key") || strings.Contains(body, "token=") {
			t.Errorf("%s: the answer has extra data", p)
		}
	}
}

// A controller config with the removed override fields (the gitops-repo form
// before 2026-12-09) is a clear error listing all such upstreams at once; the
// current production one (names only) is accepted.
func TestRemovedControllerLabelsRejected(t *testing.T) {
	prev := `
expected_instances: 3
upstreams:
  - name: vpn-1
    title: "VPN-01"
    location: "HostCo / Amsterdam / NLD / 198.51.100.10"
  - name: vpn-2
  - name: vpn-3
    exit_ip: 198.51.100.20
discovery:
  dns: egress-headless.egress.svc.cluster.local.
  port: 9090
`
	_, err := ParseConfig([]byte(prev))
	if err == nil {
		t.Fatal("removed fields must be an error")
	}
	for _, want := range []string{"upstreams[0] (vpn-1): fields title, location were removed", "upstreams[2] (vpn-3): fields exit_ip were removed", "keep only name"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q:\n%v", want, err)
		}
	}
	if _, err := ParseConfig([]byte("discovery: {static: [\"127.0.0.1:1\"]}\nupstreams: [{name: vpn-1, bogus: 1}]\n")); err == nil ||
		!strings.Contains(err.Error(), `upstreams: unknown key "bogus"`) {
		t.Errorf("unknown key in upstreams: %v", err)
	}

	cur := strings.NewReplacer("    title: \"VPN-01\"\n", "", "    location: \"HostCo / Amsterdam / NLD / 198.51.100.10\"\n", "",
		"    exit_ip: 198.51.100.20\n", "").Replace(prev)
	c, err := ParseConfig([]byte(cur))
	if err != nil {
		t.Fatalf("production config (names only): %v", err)
	}
	if len(c.Upstreams) != 3 || c.Upstreams[2].Name != "vpn-3" || c.Discovery.PortName != "admin" ||
		c.Poll.UnknownAfter.D() != 15*time.Second || c.Check.MaxWaiters != 64 || len(c.Verdict.DegradeOn) != 0 {
		t.Errorf("values: %+v", c)
	}
}
