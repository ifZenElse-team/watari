package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/managed"
)

// Telling the instances that the cluster awaits its registration.
//
// An instance on a managed key that gets no parameters notifies the wait
// after managed.alert_after (managed_waiting). It cannot tell why the
// parameters do not come; the controller can: while an agent at which the
// cluster has never held a slot refuses it (awaiting_registration, a note
// with the command to run), the leader says so to every instance of that
// server that still waits — PUT /v1/tunnels/<upstream>/awaiting with the
// instance's current public key and how long the word holds (until the next
// attempt at the agent, plus margin). The instance then sends no waiting
// notification, and counts the wait from the controller's last word: once
// the registration is made, parameters normally follow within seconds.
//
// An instance older than 1.9.0 has no such endpoint (404): it is not told
// again (per instance and version), and notifies as before.

// awaitingMargin is added to the time until the next attempt at the agent
// in what the instances are told: a word holds past the next attempt, which
// repeats it while the agent still refuses.
func awaitingMargin(acc *Accounts) time.Duration {
	return 2*acc.Interval.D() + acc.RequestTimeout.D()
}

// tellAwaiting says to the waiting instances of srv that the cluster awaits
// its registration at the agent, until the next attempt (next) plus margin.
// Only the leader calls it.
func (m *accountsManager) tellAwaiting(ctx context.Context, acc *Accounts, srv AgentServer, in accInput, next time.Time) {
	d := next.Sub(m.c.now()) + awaitingMargin(acc)
	secs := int((d + time.Second - 1) / time.Second)
	for _, inst := range sortedInsts(in.insts) {
		us := inst.ups[srv.Upstream]
		if us == nil || us.KeySource != config.KeySourceManaged || us.Managed == nil || us.Managed.State == managed.StateReady {
			continue
		}
		key := inst.name + "@" + inst.version
		m.mu.Lock()
		skip := m.noAwaiting[key]
		m.mu.Unlock()
		if skip {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, acc.RequestTimeout.D())
		status, err := m.sendAwaiting(cctx, inst.addr, srv.Upstream, us.Managed.PublicKey, secs)
		cancel()
		switch {
		case err != nil:
			m.c.log.Debug("instance not told that the cluster awaits its registration", "instance", inst.name, "upstream", srv.Upstream, "error", err)
		case status == http.StatusNotFound || status == http.StatusMethodNotAllowed:
			// An instance older than 1.9.0.
			m.mu.Lock()
			if m.noAwaiting == nil {
				m.noAwaiting = map[string]bool{}
			}
			m.noAwaiting[key] = true
			m.mu.Unlock()
			m.c.log.Info("instance does not take the awaiting-registration word (older version); it notifies the wait as before",
				"instance", inst.name, "version", inst.version, "upstream", srv.Upstream)
		case status != http.StatusOK:
			m.c.log.Debug("instance refused the awaiting-registration word", "instance", inst.name, "upstream", srv.Upstream, "status", status)
		}
	}
}

// sendAwaiting is PUT /v1/tunnels/<upstream>/awaiting to the instance's
// service port; it returns the HTTP status.
func (m *accountsManager) sendAwaiting(ctx context.Context, addr, upstream, publicKey string, secs int) (int, error) {
	body, _ := json.Marshal(struct {
		PublicKey  string `json:"public_key"`
		ForSeconds int    `json:"for_seconds"`
	}{publicKey, secs})
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://"+addr+"/v1/tunnels/"+upstream+"/awaiting", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "watari-controller/"+m.c.opt.Version)
	if m.identity != "" {
		req.Header.Set("X-Watari-Controller", m.identity)
	}
	resp, err := m.c.opt.Client.Do(req)
	if err != nil {
		return 0, shortErr(err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}
