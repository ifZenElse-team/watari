package upstream

// Detecting the actual exit of a tunnel to the internet: a GET request through
// the tunnel to a service that answers "which address the request came from"
// (exit_detection). The same path as client traffic and the probe: far-side
// DNS, internal networks forbidden, TLS with certificate verification.
//
// Every exit_detection.interval and out of turn after the tunnel recovers and
// after the server address changes. Only on a healthy tunnel. A failure keeps
// the last known values (with their age) and does not affect the tunnel's
// health.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// ExitInfo is what was learned about the exit.
type ExitInfo struct {
	IP      string // the address the request reached the service from
	Country string // the country of that address, ISO 3166-1 alpha-2 (as the service sees it)
	Colo    string // the service node that took the request (an airport code at Cloudflare)
}

var (
	countryCodeRe = regexp.MustCompile(`^[A-Z][A-Z0-9]$`) // SE, NL; Cloudflare also has XX (unknown) and T1 (Tor)
	coloRe        = regexp.MustCompile(`^[A-Za-z0-9-]{1,16}$`)
)

// ParseExit parses the answer of the exit detection service in the given
// format. Errors are localizable.
func ParseExit(format string, fields config.ExitJSONFields, body []byte) (ExitInfo, error) {
	var raw ExitInfo
	switch format {
	case config.ExitFormatCloudflareTrace:
		for _, line := range strings.Split(string(body), "\n") {
			k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
			if !ok {
				continue
			}
			switch k {
			case "ip":
				raw.IP = v
			case "loc":
				raw.Country = v
			case "colo":
				raw.Colo = v
			}
		}
	case config.ExitFormatPlainIP:
		raw.IP = strings.TrimSpace(string(body))
	case config.ExitFormatJSON:
		var m map[string]any
		if err := json.Unmarshal(body, &m); err != nil {
			return ExitInfo{}, i18n.Errorf("upstream.exit.not_json")
		}
		str := func(k string) string {
			if k == "" {
				return ""
			}
			s, _ := m[k].(string)
			return s
		}
		raw = ExitInfo{IP: str(fields.IP), Country: str(fields.Country), Colo: str(fields.Colo)}
	default:
		return ExitInfo{}, i18n.Errorf("upstream.exit.bad_format", "format", strconv.Quote(format))
	}
	a, err := netip.ParseAddr(strings.TrimSpace(raw.IP))
	if err != nil {
		return ExitInfo{}, i18n.Errorf("upstream.exit.no_ip")
	}
	out := ExitInfo{IP: a.Unmap().String()}
	if c := strings.ToUpper(strings.TrimSpace(raw.Country)); countryCodeRe.MatchString(c) {
		out.Country = c
	}
	if c := strings.TrimSpace(raw.Colo); coloRe.MatchString(c) {
		out.Colo = c
	}
	return out, nil
}

// exitState is the last known information about the exit (under u.mu). It
// survives a tunnel restart: an exit address change is visible after it too.
type exitState struct {
	info      ExitInfo
	at        time.Time // when it was detected
	err       error     // error of the last attempt (nil: it succeeded)
	errAt     time.Time
	prevIP    string
	changedAt time.Time
}

// detectExit detects the exit through the tunnel and records the result.
func (u *Upstream) detectExit(ctx context.Context, t Tunnel, gen uint64) {
	s := u.pool.Settings()
	if !s.Exit.Enabled || !u.healthy.Load() {
		return
	}
	code, body, err := tunnelGET(ctx, t, s.Exit.Target, s, s.Exit.Timeout, 16*1024)
	if ctx.Err() != nil {
		return
	}
	var info ExitInfo
	if err == nil && code != http.StatusOK {
		err = i18n.Errorf("upstream.exit.http_status", "code", code)
	}
	if err == nil {
		info, err = ParseExit(s.Exit.Format, s.Exit.Fields, body)
	}
	now := time.Now()
	u.mu.Lock()
	if gen != u.gen {
		u.mu.Unlock()
		return
	}
	if err != nil {
		u.exitFail.Add(1)
		first := u.exit.err == nil
		u.exit.err, u.exit.errAt = i18n.Wrap(err, "upstream.exit.service", "service", s.Exit.Target.Display()), now
		u.mu.Unlock()
		if first {
			u.log.Warn("exit not detected, keeping the previous information", "service", s.Exit.Target.Display(), "error", err)
		}
		return
	}
	u.exitOK.Add(1)
	prev := u.exit.info
	changed := prev.IP != "" && prev.IP != info.IP
	u.exit.info, u.exit.at, u.exit.err = info, now, nil
	if changed {
		u.exit.prevIP, u.exit.changedAt = prev.IP, now
	}
	expected := u.meta.Country
	u.mu.Unlock()

	switch {
	case changed:
		u.log.Info("exit address changed", "from", prev.IP, "to", info.IP, "country", info.Country, "colo", info.Colo)
		u.pool.emitInfo(Info{Kind: InfoExitChanged, Upstream: u.name, From: prev.IP, To: info.IP, Country: info.Country, At: now})
	case prev.IP == "":
		u.log.Info("exit detected", "exit_ip", info.IP, "country", info.Country, "colo", info.Colo)
	}
	if expected != "" && info.Country != "" && info.Country != expected && (prev.Country != info.Country || changed) {
		u.log.Warn("exit country differs from the expected one", "country", info.Country, "expected", expected)
	}
}

// ExitStatus is the actual exit of the tunnel in /status.
type ExitStatus struct {
	IP         string     `json:"ip,omitempty"`      // exit address to the internet
	Country    string     `json:"country,omitempty"` // country according to the service, ISO 3166-1 alpha-2
	Colo       string     `json:"colo,omitempty"`    // service node (Cloudflare: an airport code)
	DetectedAt *time.Time `json:"detected_at,omitempty"`
	AgeSeconds *float64   `json:"age_seconds,omitempty"` // age of the information at response time
	// Stale: the information is older than two detection intervals (the last attempts failed).
	Stale bool `json:"stale"`
	// CountryMismatch: the country is known and differs from upstreams[].country.
	CountryMismatch bool `json:"country_mismatch"`
	// Error is the error of the last attempt, in the language asked for;
	// ErrorCode/ErrorParams: its code and parameters.
	Error          string         `json:"error,omitempty"`
	ErrorCode      string         `json:"error_code,omitempty"`
	ErrorParams    map[string]any `json:"error_params,omitempty"`
	ErrorAt        *time.Time     `json:"error_at,omitempty"`
	PreviousIP     string         `json:"previous_ip,omitempty"` // address before the last change
	ChangedAt      *time.Time     `json:"changed_at,omitempty"`
	DetectionsOK   uint64         `json:"detections_ok"`
	DetectionsFail uint64         `json:"detections_failed"`
}

func (u *Upstream) exitStatusLocked(now time.Time, s Settings, l i18n.Lang) ExitStatus {
	e := u.exit
	st := ExitStatus{
		IP: e.info.IP, Country: e.info.Country, Colo: e.info.Colo,
		DetectedAt: ptrTime(e.at), Error: i18n.Text(l, e.err), PreviousIP: e.prevIP, ChangedAt: ptrTime(e.changedAt),
		DetectionsOK: u.exitOK.Load(), DetectionsFail: u.exitFail.Load(),
	}
	if e.err != nil {
		st.ErrorAt = ptrTime(e.errAt)
		st.ErrorCode, st.ErrorParams = i18n.EncodeErr(e.err)
	}
	if !e.at.IsZero() {
		age := round1(now.Sub(e.at).Seconds())
		st.AgeSeconds = &age
		st.Stale = s.Exit.Enabled && now.Sub(e.at) > 2*s.Exit.Interval+s.Exit.Timeout
	}
	st.CountryMismatch = u.meta.Country != "" && e.info.Country != "" && e.info.Country != u.meta.Country
	return st
}
