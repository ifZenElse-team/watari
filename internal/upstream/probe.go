package upstream

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// probe checks the tunnel with real HTTP(S) requests to all configured targets
// in parallel; success is the first answer with an expected code. It returns
// the latency of the first successful answer. The decision rests on the probe
// alone: the handshake age does not affect it (it is only shown).
//
// The error of a failed probe is localizable: one target's error as is, or
// probeErrors for several targets.
func (u *Upstream) probe(ctx context.Context, t Tunnel, s Settings) (time.Duration, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		lat time.Duration
		err error
	}
	results := make(chan result, len(s.Targets))
	start := time.Now()
	for _, tg := range s.Targets {
		go func() {
			err := probeTarget(ctx, t, tg, s)
			if err != nil {
				err = i18n.Wrap(err, "upstream.probe.target", "target", tg.Display()) // without query parameters: they may carry tokens
			}
			results <- result{time.Since(start), err}
		}()
	}
	var errs []error
	for range s.Targets {
		r := <-results
		if r.err == nil {
			return r.lat, nil
		}
		errs = append(errs, r.err)
	}
	switch len(errs) {
	case 0:
		return 0, i18n.Errorf("upstream.probe.no_targets")
	case 1:
		return 0, errs[0]
	}
	return 0, probeErrors(errs)
}

// probeErrors are the errors of several probe targets, one per line (like
// errors.Join), each rendered in the reader's language.
type probeErrors []error

func (e probeErrors) Error() string { return e.Localize(i18n.Default) }

// Localize implements i18n.Localizer.
func (e probeErrors) Localize(l i18n.Lang) string {
	out := make([]string, len(e))
	for i, err := range e {
		out[i] = i18n.Text(l, err)
	}
	return strings.Join(out, "\n")
}

func (e probeErrors) Unwrap() []error { return e }

// lookupTimeout is the deadline of one DNS attempt through the tunnel. The
// built-in resolver retries only after 5 s, and the first packet before the
// handshake completes is lost, so we retry ourselves, more often.
const lookupTimeout = 1500 * time.Millisecond

// lookup resolves a name with the far-side DNS, retrying until the ctx deadline.
func lookup(ctx context.Context, t Tunnel, host string) ([]netip.Addr, error) {
	for {
		actx, cancel := context.WithTimeout(ctx, lookupTimeout)
		addrs, err := t.LookupHost(actx, host)
		attemptExpired := actx.Err() != nil
		cancel()
		if err == nil || ctx.Err() != nil || !attemptExpired && !IsTimeout(err) {
			return addrs, err
		}
	}
}

// awaitHandshake waits for the first handshake of a new tunnel (up to timeout)
// so that the first probe does not lose packets. If the handshake does not
// start by itself (no PersistentKeepalive), a test DNS query triggers it.
func awaitHandshake(ctx context.Context, t Tunnel, timeout time.Duration) {
	if !t.Stats().LastHandshake.IsZero() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	go func() { _, _ = t.LookupHost(ctx, "localhost") }()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if !t.Stats().LastHandshake.IsZero() {
				return
			}
		}
	}
}

// probeTarget is one GET request through the tunnel. The path is the same as
// for clients: the name is resolved by the far-side DNS, internal networks are
// forbidden, TLS verifies the certificate against the system roots.
func probeTarget(ctx context.Context, t Tunnel, tg config.Target, s Settings) error {
	code, _, err := tunnelGET(ctx, t, tg, s, s.Timeout, 64*1024)
	if err != nil {
		return err
	}
	if len(s.ExpectStatus) > 0 && !slices.Contains(s.ExpectStatus, code) {
		return i18n.Errorf("upstream.probe.unexpected_status", "code", code, "expected", fmt.Sprint(s.ExpectStatus))
	}
	return nil
}

// tunnelGET is a GET request through the tunnel with the given timeout; at
// most limit bytes of the body are read. Used by the probe and by exit
// detection.
func tunnelGET(ctx context.Context, t Tunnel, tg config.Target, s Settings, timeout time.Duration, limit int64) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			p, err := strconv.ParseUint(port, 10, 16)
			if err != nil {
				return nil, err
			}
			var addrs []netip.Addr
			if a, err := netip.ParseAddr(host); err == nil {
				addrs = []netip.Addr{a.Unmap()}
			} else if addrs, err = lookup(ctx, t, host); err != nil {
				return nil, err
			}
			var lastErr error = i18n.Errorf("upstream.probe.no_addresses", "host", host)
			for _, a := range addrs {
				if s.Destinations != nil && !s.Destinations.Allowed(a) {
					lastErr = i18n.Errorf("upstream.probe.forbidden", "host", host, "addr", a.String())
					continue
				}
				c, err := t.DialContext(ctx, netip.AddrPortFrom(a, uint16(p)))
				if err == nil {
					return c, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
		DisableKeepAlives:   true, // every request is a new connection, like a new client
		TLSHandshakeTimeout: timeout,
	}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, tg.URL, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("User-Agent", "egress-probe/1")
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return 0, nil, err
	}
	// A body read error does not make the request fail (as before for the
	// probe: an HTTP answer arrived); exit detection will not parse an
	// incomplete body.
	body, _ := io.ReadAll(io.LimitReader(resp.Body, limit))
	_ = resp.Body.Close()
	return resp.StatusCode, body, nil
}
