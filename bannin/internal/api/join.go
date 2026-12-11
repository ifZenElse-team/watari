package api

import (
	"crypto/x509"
	"errors"
	iofs "io/fs"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
	"github.com/ifZenElse-team/watari/bannin/internal/tokens"
)

// Registration with a join token (POST /v1/join).
//
// A server administrator issues a one-time token (`bannin token create`)
// bound to the addresses the cluster's controller connects from. While such
// a token is active — and only then — the agent lets a client it does not
// know yet do exactly one thing: present the token. Everything else stays as
// it is without tokens:
//
//   - the connection filter (sourceListener) additionally accepts the
//     sources of active tokens;
//   - the TLS handshake of a certificate that is not a client completes only
//     for a connection from such a source (pinned and mixed modes; ca mode
//     has no clients by key, so join does not exist there);
//   - an unknown client is identified on every request, as always, and gets
//     the usual 403 on every path except POST /v1/join.
//
// The handler registers the public key of the caller's certificate — the TLS
// 1.3 handshake proved possession of the private key — through the same code
// as `bannin client add` (config.AddClient): the whole configuration is
// validated with the new file in place, so a taken cluster or name fails and
// leaves the token unused. Then the token is marked used and the config is
// reloaded at once, so the caller can use the API on the same connection. If
// that reload fails, the registration is taken back (the client file is
// removed, the token is valid again) and the caller may simply retry.

// joinPath is the only path an unknown client may call.
const joinPath = "/" + client.APIVersion + "/join"

// JoinOptions wire the join endpoint into the service.
type JoinOptions struct {
	// ConfigPath is the main config file: client files go next to it.
	ConfigPath string
	// Tokens is the tokens file of the state directory.
	Tokens *tokens.Store
	// Reload applies the config from disk right after a registration.
	Reload func(reason string) error
	// RatePerMinute and RateBurst bound join attempts per source address
	// (0 — the defaults, joinPerMinute and joinBurst).
	RatePerMinute, RateBurst int
	// CheckEvery — how often the tokens file is looked at for the connection
	// filter (0 — once a second; negative — on every connection).
	CheckEvery time.Duration
}

type joiner struct {
	opt   JoinOptions
	cache *tokens.Cache
	// lim bounds attempts per source address, far below the API limit: a
	// controller presents a token once.
	lim *limiter
}

// Join attempts allowed per source address: a burst of joinBurst, then
// joinPerMinute a minute.
const (
	joinPerMinute = 6
	joinBurst     = 3
)

// EnableJoin turns the join endpoint on. Without it the server never admits
// an unknown client, whatever the tokens file holds.
func (srv *Server) EnableJoin(o JoinOptions) {
	if o.RatePerMinute <= 0 {
		o.RatePerMinute = joinPerMinute
	}
	if o.RateBurst <= 0 {
		o.RateBurst = joinBurst
	}
	j := &joiner{opt: o, lim: newLimiter(o.RatePerMinute, o.RateBurst)}
	j.cache = &tokens.Cache{Store: o.Tokens, CheckEvery: o.CheckEvery, OnError: func(err error) {
		srv.log.Error("join tokens file is unreadable; no join token is accepted", "error", err.Error())
	}}
	srv.join.Store(j)
}

// joinAdmits reports whether a not-yet-known client connecting from addr may
// reach the join endpoint: join is enabled, the TLS mode has clients by key
// and an active token lists the address.
func (srv *Server) joinAdmits(addr netip.Addr) bool {
	j := srv.join.Load()
	if j == nil || !srv.conf().TLS.UsesPins() {
		return false
	}
	return j.cache.Admits(addr)
}

// joinKnown answers a client that is already registered: there is nothing to
// join, and a token it may have sent is not looked at.
func (srv *Server) joinKnown(w http.ResponseWriter, r *http.Request) {
	info := r.Context().Value(keyActor).(*reqInfo)
	srv.joinDone(w, info.lang, info.actor.Remote, "", "", info.actor.Identity,
		http.StatusConflict, client.CodeAlreadyRegistered, "", i18n.M("api.join.already_registered"))
}

// joinDone writes the audit line, the metric and the error response of a
// failed attempt. The token itself is never logged — only its id.
func (srv *Server) joinDone(w http.ResponseWriter, lang i18n.Lang, remote, tokenID, pin, actor string,
	status int, code, reason string, msg i18n.Message) {
	srv.m.Join(code)
	args := []any{"op", "join", "remote", remote, "result", "error", "code", code}
	if reason != "" {
		args = append(args, "reason", reason)
	}
	if tokenID != "" {
		args = append(args, "token_id", tokenID)
	}
	if pin != "" {
		args = append(args, "public_key_sha256", pin)
	}
	if actor != "" {
		args = append(args, "actor", actor)
	}
	srv.log.Warn("audit", args...)
	writeErr(w, lang, status, code, msg)
}

// serveJoin handles a request of an unknown client to the join path. The
// caller has checked the source (joinAdmits) and that a client certificate
// is present.
func (srv *Server) serveJoin(w http.ResponseWriter, r *http.Request, cfg *config.Config, lang i18n.Lang,
	addr netip.Addr, leaf *x509.Certificate) {
	j := srv.join.Load()
	remote, pin := addr.String(), client.PinOf(leaf)
	// A failed attempt ends the connection: the client is still unknown.
	w.Header().Set("Connection", "close")
	fail := func(status int, code, reason, tokenID string, msg i18n.Message) {
		srv.joinDone(w, lang, remote, tokenID, pin.String(), "", status, code, reason, msg)
	}
	if r.URL.RawQuery != "" {
		writeErr(w, lang, http.StatusNotFound, client.CodeNotFound, i18n.M("api.no_route"))
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeErr(w, lang, http.StatusMethodNotAllowed, client.CodeMethodNotAllowed, i18n.M("api.method_not_allowed"))
		return
	}
	if !j.lim.allow(remote) {
		srv.m.Rejected("rate_limit")
		w.Header().Set("Retry-After", "30")
		fail(http.StatusTooManyRequests, client.CodeRateLimited, "", "", i18n.M("api.rate_limited"))
		return
	}
	if srv.ag.ReadOnly() {
		fail(http.StatusServiceUnavailable, client.CodeReadOnly, "", "", i18n.M("api.join.read_only"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, cfg.Limits.MaxBodyBytes)
	r = r.WithContext(i18n.WithLang(r.Context(), lang))
	var req client.JoinRequest
	if !srv.decode(w, r, &req) {
		srv.m.Join(client.CodeBadRequest)
		srv.log.Warn("audit", "op", "join", "remote", remote, "result", "error", "code", client.CodeBadRequest,
			"public_key_sha256", pin.String())
		return
	}
	tokenID := tokens.IDOf(req.Token)
	if req.Cluster != "" {
		if _, err := client.MakeSlot(req.Cluster, "x"); err != nil {
			fail(http.StatusBadRequest, client.CodeBadRequest, "", tokenID, i18n.M("api.join.cluster"))
			return
		}
	}
	var forbidden, written string
	tok, err := j.opt.Tokens.Redeem(r.Context(), req.Token, addr, func(t tokens.Token) (string, func(), error) {
		if req.Cluster != "" && !slices.Contains(t.Clusters, req.Cluster) {
			forbidden = req.Cluster
			return "", nil, errJoinCluster
		}
		res, err := config.AddClient(j.opt.ConfigPath, config.Client{Name: t.Name, PublicKeySHA256: []string{pin.String()},
			Clusters: t.Clusters, MaxSlots: t.MaxSlots}, t.Sources, config.AddOptions{})
		if err != nil {
			return "", nil, err
		}
		written = res.Path
		return pin.String(), func() { _ = os.Remove(res.Path) }, nil
	})
	if err != nil {
		var rej *tokens.RejectError
		var exists *config.ClientExistsError
		var invalid *config.InvalidError
		var notIncluded *config.NotIncludedError
		switch {
		case errors.As(err, &rej):
			// One answer for every reason: it does not tell whether the id exists.
			fail(http.StatusForbidden, client.CodeInvalidJoinToken, rej.Reason, rej.ID, i18n.M("api.join.invalid_token"))
		case errors.Is(err, errJoinCluster):
			srv.m.Rejected("cluster")
			fail(http.StatusForbidden, client.CodeForbiddenCluster, "", tokenID, i18n.M("api.join.forbidden_cluster", "cluster", forbidden))
		case errors.As(err, &exists):
			fail(http.StatusConflict, client.CodeJoinConflict, "client file exists: "+exists.Path, tokenID, i18n.M("api.join.conflict"))
		case errors.As(err, &invalid):
			fail(http.StatusConflict, client.CodeJoinConflict, oneLine(invalid.Error()), tokenID, i18n.M("api.join.conflict"))
		case errors.As(err, &notIncluded):
			fail(http.StatusServiceUnavailable, client.CodeJoinUnavailable, notIncluded.Error(), tokenID, i18n.M("api.join.unavailable"))
		case errors.Is(err, iofs.ErrPermission), errors.Is(err, syscall.EROFS):
			fail(http.StatusServiceUnavailable, client.CodeJoinUnavailable, "clients directory is not writable for the service: "+err.Error(),
				tokenID, i18n.M("api.join.unavailable"))
		default:
			srv.log.Error("join failed", "error", err.Error(), "token_id", tokenID)
			fail(http.StatusInternalServerError, client.CodeInternal, "", tokenID, i18n.M("agent.internal"))
		}
		return
	}
	j.cache.Invalidate()
	// Apply now: the caller continues on this connection as a known client.
	if err := j.opt.Reload("join"); err != nil {
		// Take the registration back, so that the caller's retry finds the
		// token valid instead of a token used up by a client that never came
		// into effect. If that fails, the file stays and the config poll
		// applies it once the cause is gone (Reloader retries a failed reload).
		rolledBack := false
		if rerr := os.Remove(written); rerr != nil && !errors.Is(rerr, iofs.ErrNotExist) {
			srv.log.Error("join: cannot remove the client file of a failed registration", "file", written, "error", rerr.Error())
		} else if ok, uerr := j.opt.Tokens.Unredeem(r.Context(), tok.ID, pin.String()); uerr != nil {
			srv.log.Error("join: cannot make the token valid again; issue a new one", "token_id", tok.ID, "error", uerr.Error())
		} else {
			rolledBack = ok
		}
		j.cache.Invalidate()
		srv.log.Error("join: the config was not applied", "file", written, "token_id", tok.ID,
			"rolled_back", rolledBack, "error", err.Error())
		fail(http.StatusInternalServerError, client.CodeInternal, "config not applied", tok.ID, i18n.M("agent.internal"))
		return
	}
	srv.m.Join("ok")
	srv.log.Info("audit", "op", "join", "remote", remote, "result", "ok", "token_id", tok.ID, "name", tok.Name,
		"clusters", strings.Join(tok.Clusters, ","), "max_slots", tok.MaxSlots, "public_key_sha256", pin.String(), "file", written)
	w.Header().Del("Connection")
	writeJSON(w, http.StatusOK, client.JoinResponse{Name: tok.Name, Clusters: tok.Clusters, MaxSlots: tok.MaxSlots})
}

var errJoinCluster = errors.New("cluster not in the token")

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
