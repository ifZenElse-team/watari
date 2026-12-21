// Package api is the agent HTTPS API (mTLS only) and the local service port.
package api

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/agent"
	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
	"github.com/ifZenElse-team/watari/bannin/internal/lograte"
	"github.com/ifZenElse-team/watari/bannin/internal/metrics"
	"github.com/ifZenElse-team/watari/bannin/internal/rejected"
	"github.com/ifZenElse-team/watari/bannin/internal/seen"
	"golang.org/x/net/netutil"
)

// Server is the agent API. The config, certificates and rate limiter are
// replaced live (PrepareConfig) — every handshake and request takes the
// current ones.
type Server struct {
	cfg   atomic.Pointer[config.Config]
	ag    *agent.Agent
	log   *slog.Logger
	m     *metrics.Metrics
	certs atomic.Pointer[certStore]
	lim   atomic.Pointer[limiter]
	// join is set by EnableJoin; nil — no join endpoint for unknown clients.
	join atomic.Pointer[joiner]
	// rejects is the bounded log of connections closed by the source filter.
	rejects *rejectLog
	// repeats limits the log of repeated refusals of a client (lograte).
	repeats *lograte.Limiter
	// handshakes bounds the records of refused handshakes per source
	// address across keys (the peer chooses its key, so every handshake
	// with a fresh one is a new key of repeats).
	handshakes *lograte.Sources
	// recent remembers the refused source addresses for `bannin rejected`
	// (nil: not kept, see RecordRejected).
	recent atomic.Pointer[rejected.Recorder]
	// seen remembers when each client last reached the agent (nil: not
	// kept, see RecordSeen).
	seen atomic.Pointer[seen.Recorder]
	// maxConns bounds the connections to the API port open at a time
	// (Wrap; defaultMaxConnections).
	maxConns int
}

// MaxConnections is how many connections the API port accepts at a time.
func (srv *Server) MaxConnections() int { return srv.maxConns }

// RecordSeen keeps when each registered client last reached the agent in r
// (written to the state directory for `bannin client list`).
func (srv *Server) RecordSeen(r *seen.Recorder) { srv.seen.Store(r) }

// RecordRejected keeps the recently refused source addresses in r (written
// to the state directory for `bannin rejected`).
func (srv *Server) RecordRejected(r *rejected.Recorder) {
	srv.recent.Store(r)
	srv.rejects.mu.Lock()
	srv.rejects.onFlush = r.Flush
	srv.rejects.mu.Unlock()
}

// rejectedFrom records a refused source address (a no-op without a recorder).
func (srv *Server) rejectedFrom(addr netip.Addr, reason, client string) {
	srv.recent.Load().Add(addr, reason, client)
}

// New creates the API (reads the certificates — an error if they are missing or invalid).
func New(cfg *config.Config, ag *agent.Agent, log *slog.Logger, m *metrics.Metrics) (*Server, error) {
	certs, err := newCertStore(cfg.TLS, log, m)
	if err != nil {
		return nil, err
	}
	srv := &Server{ag: ag, log: log, m: m, rejects: newRejectLog(log), repeats: lograte.New(), handshakes: lograte.NewSources(),
		maxConns: defaultMaxConnections()}
	srv.repeats.OnFull = func(dropped int) {
		log.Warn("log rate limiter full: records of new refusals not logged one by one", "not_logged", dropped)
	}
	srv.rejects.admitted = func(a netip.Addr) bool { return srv.conf().SourceAllowed(a) || srv.joinAdmits(a) }
	srv.cfg.Store(cfg)
	srv.certs.Store(certs)
	srv.lim.Store(newLimiter(cfg.Limits.RequestsPerMinute, cfg.Limits.Burst))
	m.SetTLSMode(cfg.TLS.Mode)
	return srv, nil
}

func (srv *Server) conf() *config.Config { return srv.cfg.Load() }

// PrepareConfig checks a new config from the API side (when the tls section
// changes — reads the new certificate files) and returns a function that
// applies it. On error nothing changes.
func (srv *Server) PrepareConfig(next *config.Config) (apply func(), err error) {
	old := srv.conf()
	certs := srv.certs.Load()
	if next.TLS != old.TLS {
		if certs, err = newCertStore(next.TLS, srv.log, nil); err != nil {
			return nil, err
		}
		certs.m = srv.m
	}
	lim := srv.lim.Load()
	if next.Limits.RequestsPerMinute != old.Limits.RequestsPerMinute || next.Limits.Burst != old.Limits.Burst {
		lim = newLimiter(next.Limits.RequestsPerMinute, next.Limits.Burst)
	}
	return func() {
		srv.certs.Store(certs)
		srv.lim.Store(lim)
		srv.cfg.Store(next)
		srv.m.SetTLSMode(next.TLS.Mode)
		if c, _ := certs.current(); c != nil && c.Leaf != nil {
			srv.m.SetCert(c.Leaf.NotAfter, "")
		}
	}, nil
}

// sourceListener closes connections not from allowed_sources before TLS.
// While a join token is active, its sources are accepted too (joinAdmits).
type sourceListener struct {
	net.Listener
	srv *Server
}

func (l sourceListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		ap, perr := netip.ParseAddrPort(c.RemoteAddr().String())
		if perr == nil && (l.srv.conf().SourceAllowed(ap.Addr()) || l.srv.joinAdmits(ap.Addr())) {
			return c, nil
		}
		l.srv.m.Rejected("source")
		l.srv.rejects.reject(c.RemoteAddr().String(), ap.Addr())
		l.srv.rejectedFrom(ap.Addr(), rejected.ReasonSource, "")
		_ = c.Close()
	}
}

// Listen opens the API port (TCP → source filter → TLS).
func (srv *Server) Listen() (net.Listener, error) {
	ln, err := net.Listen("tcp", srv.conf().Listen.API)
	if err != nil {
		return nil, err
	}
	return srv.Wrap(ln), nil
}

// Wrap wraps a ready listener with the source filter, the connection limit
// and TLS (tests).
//
// The limit counts the connections the source filter has let through, from
// their acceptance until they are closed (a TLS handshake included; it is
// bounded by ReadHeaderTimeout). While MaxConnections are open no new one is
// accepted: the next ones wait in the kernel's listen backlog until one
// closes, and once the backlog is full the kernel drops new connection
// attempts, which clients retry (TCP SYN retransmission) — the process
// never runs out of descriptors. A connection from a source that is not
// allowed is closed by the filter and takes no place in the limit.
func (srv *Server) Wrap(ln net.Listener) net.Listener {
	return tls.NewListener(netutil.LimitListener(sourceListener{Listener: ln, srv: srv}, srv.maxConns), srv.tlsConfig())
}

// HTTPServer returns an http.Server with limits.
func (srv *Server) HTTPServer() *http.Server {
	return &http.Server{
		Handler:           srv,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      90 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    8 << 10,
		ErrorLog:          log.New(&slogWriter{log: srv.log, m: srv.m, repeats: srv.repeats}, "", 0),
	}
}

// slogWriter sends http.Server errors (failed TLS handshakes) to the log,
// rate-limited like the refusals (lograte): one record a minute per source
// address and error, with the number left out since. A handshake failed by
// VerifyConnection for the client's identity (errClientNotAllowed) is not
// logged here at all: reject has logged and counted it already ("rejected:
// client not allowed", once a minute), and every attempt would otherwise add
// lines of its own.
type slogWriter struct {
	log     *slog.Logger
	m       *metrics.Metrics
	repeats *lograte.Limiter
}

// handshakePrefix starts the line http.Server writes for a failed TLS
// handshake: "http: TLS handshake error from ADDR:PORT: ERROR".
const handshakePrefix = "http: TLS handshake error from "

func (w *slogWriter) Write(p []byte) (int, error) {
	msg := strings.TrimSpace(string(p))
	key := "http|" + msg
	if rest, ok := strings.CutPrefix(msg, handshakePrefix); ok {
		w.m.Rejected("tls")
		addr, cause, _ := strings.Cut(rest, ": ")
		if cause == errClientNotAllowed.Error() {
			return len(p), nil
		}
		host := addr
		if ap, err := netip.ParseAddrPort(addr); err == nil {
			host = ap.Addr().Unmap().String()
		}
		key = "tls_handshake|" + host + "|" + cause
	} else if strings.Contains(msg, "TLS handshake error") {
		w.m.Rejected("tls")
	}
	ok, skipped := w.repeats.Allow(key)
	if !ok {
		return len(p), nil
	}
	// The message may quote what a peer sent before it was authenticated:
	// cleaned like the names of a refused certificate (rejected.Printable).
	args := []any{"message", rejected.Printable(msg, 1024)}
	if skipped > 0 {
		args = append(args, "repeated", skipped)
	}
	w.log.Warn("http", args...)
	return len(p), nil
}

// LockWait is how long a request waits for the agent's lock, held by the
// operations of other clients (or by a reconciliation), before it is
// answered 503 busy with Retry-After — or less, when its client gives up
// first (the request context). Well below the request timeout of the
// watari controller (accounts.request_timeout, 15 s by default), so that the
// controller gets an answer it shows as a passing note and retries, not a
// timeout of its own; a full registration takes several `docker exec`, well
// under a second each on a healthy server, so a few operations queued ahead
// still fit in. A variable for the tests only.
var LockWait = 5 * time.Second

type ctxKey int

const keyActor ctxKey = 0

type reqInfo struct {
	client config.Client
	actor  agent.Actor
	id     string
	lang   i18n.Lang // language of human-readable response fields
}

func newID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// LangOf returns the language of human-readable response fields: the
// Accept-Language header, otherwise the configured language, otherwise English.
func LangOf(r *http.Request, cfg *config.Config) i18n.Lang {
	return i18n.FromAcceptLanguage(r.Header.Get("Accept-Language"), cfg.Lang())
}

// ServeHTTP is the entry: source, certificate, identity, rate limit, body size, route.
func (srv *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	cfg := srv.conf()
	lang := LangOf(r, cfg)
	w.Header().Set("Content-Language", string(lang))
	w.Header().Add("Vary", "Accept-Language")
	defer func() {
		if v := recover(); v != nil {
			srv.log.Error("panic in handler", "panic", fmt.Sprint(v))
			writeErr(w, lang, http.StatusInternalServerError, client.CodeInternal, i18n.M("agent.internal"))
		}
	}()
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	// The join path is also open to the sources of an active join token.
	isJoin := r.URL.Path == joinPath && r.URL.RawPath == ""
	admitted := err == nil && (cfg.SourceAllowed(ap.Addr()) || isJoin && srv.joinAdmits(ap.Addr()))
	if !admitted {
		srv.m.Rejected("source")
		if err == nil {
			srv.rejectedFrom(ap.Addr(), rejected.ReasonSource, "")
		}
		writeErr(w, lang, http.StatusForbidden, client.CodeForbiddenSource, i18n.M("api.forbidden_source"))
		return
	}
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		srv.m.Rejected("no_certificate")
		writeErr(w, lang, http.StatusUnauthorized, client.CodeUnauthenticated, i18n.M("api.no_certificate"))
		return
	}
	// The client is identified anew on every request from the current config:
	// a client removed from clients (or its fingerprint) loses access on
	// already open connections too. So is the chain of a certificate from
	// the CA (ca and mixed modes): against the client CA and the time of
	// this request, not those of the handshake — a CA changed since, or a
	// certificate expired since, refuses the requests of connections already
	// open as it refuses a new handshake (#98). A pinned key is still
	// accepted whatever the validity of its certificate.
	now := time.Now()
	_, pool := srv.certs.Load().current()
	cs := *r.TLS
	cs.VerifiedChains = nil
	cl, actor, reason, chainOK := authenticate(cfg, pool, cs, now)
	if reason != "" {
		// A client the agent does not know may do one thing, and only while a
		// join token for its address is active: present the token.
		if isJoin && srv.joinAdmits(ap.Addr()) {
			srv.serveJoin(w, r, cfg, lang, ap.Addr().Unmap(), r.TLS.PeerCertificates[0])
			return
		}
		srv.m.Rejected(reason)
		leaf := r.TLS.PeerCertificates[0]
		if reason == "identity" {
			srv.recent.Load().AddIdentity(ap.Addr(), cfg.TLS.Mode, client.PinOf(leaf).String(), leaf.Subject.CommonName, uriStrings(leaf), chainOK)
		}
		srv.refusedOnConn(cfg, reason, r.TLS.PeerCertificates, ap.Addr(), now)
		// It got this far only because a join token let its handshake through
		// (or its rule was removed a moment ago): do not keep the connection.
		w.Header().Set("Connection", "close")
		writeErr(w, lang, http.StatusForbidden, client.CodeUnauthenticated, i18n.M("api.client_not_allowed"))
		return
	}
	// The address must be one this client may use: its own allowed_sources
	// when it has them, the common list otherwise. The listener lets in the
	// addresses of every client, so the key of one client would otherwise be
	// accepted from the addresses of another.
	if !cfg.ClientSourceAllowed(cl, ap.Addr()) {
		srv.m.RejectedClient(actor, "client_source")
		if ok, skipped := srv.repeats.Allow("client_source|" + actor + "|" + ap.Addr().String()); ok {
			args := []any{"actor", actor, "remote", ap.Addr().String()}
			if skipped > 0 {
				args = append(args, "repeated", skipped)
			}
			srv.log.Warn("rejected: source address not allowed for this client", args...)
		}
		srv.rejectedFrom(ap.Addr(), rejected.ReasonClientSource, cmp.Or(cl.Name, cl.Identity()))
		w.Header().Set("Connection", "close")
		writeErr(w, lang, http.StatusForbidden, client.CodeForbiddenSource, i18n.M("api.forbidden_source"))
		return
	}
	if chainOK && notAfter(r.TLS.PeerCertificates).Sub(now) < certCloseMargin {
		// The certificate expires soon: the client is asked to open a new
		// connection for its next request, with the certificate it has by
		// then, rather than to find this one refused once it has expired.
		w.Header().Set("Connection", "close")
	}
	info := &reqInfo{client: cl, actor: agent.Actor{Identity: actor, Remote: ap.Addr().String(),
		Clusters: cl.Clusters, MaxSlots: cl.MaxSlots}, id: newID(), lang: lang}
	if !srv.lim.Load().allow(cl.Identity()) {
		srv.m.RejectedClient(actor, "rate_limit")
		w.Header().Set("Retry-After", "10")
		writeErr(w, lang, http.StatusTooManyRequests, client.CodeRateLimited, i18n.M("api.rate_limited"))
		return
	}
	// The client reached the agent (no log line per request: seen.go).
	srv.seen.Load().Seen(cl.Identity(), cl.Name, ap.Addr())
	r.Body = http.MaxBytesReader(w, r.Body, cfg.Limits.MaxBodyBytes)
	ctx := i18n.WithLang(context.WithValue(r.Context(), keyActor, info), lang)
	ctx = agent.WithLockWait(ctx, LockWait)
	r = r.WithContext(ctx)
	srv.route(w, r, info)
}

// certCloseMargin: a connection whose client certificate from the CA expires
// within this time is closed after each response (ServeHTTP). A variable for
// the tests only.
var certCloseMargin = 5 * time.Minute

// notAfter is the earliest expiry of the certificates the client presented.
func notAfter(chain []*x509.Certificate) time.Time {
	var t time.Time
	for _, c := range chain {
		if t.IsZero() || c.NotAfter.Before(t) {
			t = c.NotAfter
		}
	}
	return t
}

// refusedOnConn logs a request refused on a connection whose TLS handshake
// was accepted: the client was removed from the config since, its
// certificate has expired since or no longer chains to the client CA, or
// the connection was let in only for a join token. Rate-limited like the
// other refusals (lograte): once a minute per reason, key and address.
func (srv *Server) refusedOnConn(cfg *config.Config, reason string, chain []*x509.Certificate, remote netip.Addr, now time.Time) {
	leaf := chain[0]
	pin := client.PinOf(leaf).String()
	src := remote.Unmap().String()
	ok, skipped := srv.repeats.Allow("conn|" + reason + "|" + pin + "|" + src)
	if !ok {
		return
	}
	args := []any{"reason", reason, "mode", cfg.TLS.Mode, "public_key_sha256", pin,
		"cn", rejected.Printable(leaf.Subject.CommonName, rejected.MaxNameLen), "remote", src}
	if cfg.TLS.UsesCA() && now.After(notAfter(chain)) {
		args = append(args, "certificate_expired_at", notAfter(chain).UTC().Format(time.RFC3339))
	}
	if skipped > 0 {
		args = append(args, "repeated", skipped)
	}
	srv.log.Warn("rejected: request on an open connection: client no longer allowed", args...)
}

// route dispatches /v1. The path is compared unescaped: "%2F" and the like
// give 404, not another slot.
func (srv *Server) route(w http.ResponseWriter, r *http.Request, info *reqInfo) {
	if r.URL.RawPath != "" || r.URL.RawQuery != "" && r.Method != http.MethodGet {
		writeErr(w, info.lang, http.StatusNotFound, client.CodeNotFound, i18n.M("api.no_route"))
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if len(parts) < 2 || parts[0] != client.APIVersion {
		writeErr(w, info.lang, http.StatusNotFound, client.CodeNotFound, i18n.M("api.no_route"))
		return
	}
	switch {
	case len(parts) == 2 && parts[1] == "server":
		srv.only(w, r, http.MethodGet, srv.getServer)
	case len(parts) == 2 && parts[1] == "peers":
		srv.only(w, r, http.MethodGet, srv.listPeers)
	case len(parts) == 2 && parts[1] == "metrics":
		srv.only(w, r, http.MethodGet, srv.clientMetrics)
	case len(parts) == 2 && parts[1] == "renew":
		srv.only(w, r, http.MethodPost, srv.renewMany)
	case len(parts) == 2 && parts[1] == "join":
		// A registered client has nothing to join; an unknown one never gets
		// here (ServeHTTP, serveJoin).
		srv.only(w, r, http.MethodPost, srv.joinKnown)
	case len(parts) == 4 && parts[1] == "peers":
		slot, ok := srv.slotFrom(w, parts[2], parts[3], info)
		if !ok {
			return
		}
		switch r.Method {
		case http.MethodGet:
			srv.getPeer(w, r, slot)
		case http.MethodPut:
			srv.putPeer(w, r, slot, info)
		case http.MethodDelete:
			srv.deletePeer(w, r, slot, info)
		default:
			w.Header().Set("Allow", "GET, PUT, DELETE")
			writeErr(w, info.lang, http.StatusMethodNotAllowed, client.CodeMethodNotAllowed, i18n.M("api.method_not_allowed"))
		}
	case len(parts) == 5 && parts[1] == "peers" && parts[4] == "renew":
		slot, ok := srv.slotFrom(w, parts[2], parts[3], info)
		if !ok {
			return
		}
		srv.only(w, r, http.MethodPost, func(w http.ResponseWriter, r *http.Request) {
			srv.renew(w, r, []client.Slot{slot}, info, true)
		})
	default:
		writeErr(w, info.lang, http.StatusNotFound, client.CodeNotFound, i18n.M("api.no_route"))
	}
}

func (srv *Server) only(w http.ResponseWriter, r *http.Request, method string, h http.HandlerFunc) {
	if r.Method != method {
		w.Header().Set("Allow", method)
		writeErr(w, i18n.FromContext(r.Context()), http.StatusMethodNotAllowed, client.CodeMethodNotAllowed, i18n.M("api.method_not_allowed"))
		return
	}
	h(w, r)
}

// slotFrom checks the slot and the client's right to its cluster.
func (srv *Server) slotFrom(w http.ResponseWriter, cluster, instance string, info *reqInfo) (client.Slot, bool) {
	slot, err := client.MakeSlot(cluster, instance)
	if err != nil {
		writeErr(w, info.lang, http.StatusBadRequest, client.CodeInvalidSlot, i18n.M("api.invalid_slot"))
		return client.Slot{}, false
	}
	if !slices.Contains(info.client.Clusters, slot.Cluster) {
		srv.m.RejectedClient(info.actor.Identity, "cluster")
		if ok, skipped := srv.repeats.Allow("cluster|" + info.actor.Identity + "|" + slot.Cluster); ok {
			args := []any{"op", "access", "actor", info.actor.Identity, "remote", info.actor.Remote,
				"slot", slot.String(), "result", "error", "code", client.CodeForbiddenCluster}
			if skipped > 0 {
				args = append(args, "repeated", skipped)
			}
			srv.log.Warn("audit", args...)
		}
		writeErr(w, info.lang, http.StatusForbidden, client.CodeForbiddenCluster, i18n.M("api.forbidden_cluster", "cluster", slot.Cluster))
		return client.Slot{}, false
	}
	return slot, true
}

func (info *reqInfo) allowed(s client.Slot) bool {
	return slices.Contains(info.client.Clusters, s.Cluster)
}

func (srv *Server) getServer(w http.ResponseWriter, r *http.Request) {
	si, err := srv.ag.Server(r.Context())
	if err != nil {
		srv.agentErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, si)
}

// liveParam parses ?live=: 1/true (default) — with the live interface,
// 0/false — without it (`awg show` is not called). Anything else — 400.
func liveParam(w http.ResponseWriter, r *http.Request) (live, ok bool) {
	switch r.URL.Query().Get("live") {
	case "", "1", "true":
		return true, true
	case "0", "false":
		return false, true
	default:
		writeErr(w, i18n.FromContext(r.Context()), http.StatusBadRequest, client.CodeBadRequest, i18n.M("api.live_param"))
		return false, false
	}
}

func (srv *Server) listPeers(w http.ResponseWriter, r *http.Request) {
	info := r.Context().Value(keyActor).(*reqInfo)
	live, ok := liveParam(w, r)
	if !ok {
		return
	}
	l, err := srv.ag.ListOpts(r.Context(), info.allowed, live)
	if err != nil {
		srv.agentErr(w, r, err)
		return
	}
	lim, err := srv.ag.Limits(info.client.Clusters, info.actor.MaxSlots)
	if err != nil {
		srv.agentErr(w, r, err)
		return
	}
	lim.Client = cmp.Or(info.client.Name, info.client.Identity())
	lim.Sources = slices.Clone(info.client.Sources)
	if lim.Sources == nil {
		lim.Sources = []string{}
	}
	// How this client is identified, as registered: a controller repeats it
	// in an -update command (a client registered by its URI SAN stays one).
	lim.URI, lim.CN = info.client.URI, info.client.CN
	lim.Keys = slices.Clone(info.client.PublicKeySHA256)
	l.Limits = lim
	writeJSON(w, http.StatusOK, l)
}

// clientMetrics serves GET /v1/metrics: the metrics this client may read
// (metrics.WriteClient) in the Prometheus text format. The watari
// controller re-exposes them, so the agent's metrics leave the server over
// the API it already uses, with no listener or firewall rule of their own.
func (srv *Server) clientMetrics(w http.ResponseWriter, r *http.Request) {
	info := r.Context().Value(keyActor).(*reqInfo)
	lim, err := srv.ag.Limits(info.client.Clusters, info.actor.MaxSlots)
	if err != nil {
		srv.agentErr(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = srv.m.WriteClient(w, metrics.ClientView{Identity: info.actor.Identity, Slots: lim.Slots, MaxSlots: lim.MaxSlots})
}

func (srv *Server) getPeer(w http.ResponseWriter, r *http.Request, slot client.Slot) {
	live, ok := liveParam(w, r)
	if !ok {
		return
	}
	p, err := srv.ag.GetOpts(r.Context(), slot, live)
	if err != nil {
		srv.agentErr(w, r, err)
		return
	}
	if p == nil {
		writeErr(w, i18n.FromContext(r.Context()), http.StatusNotFound, client.CodeNotFound, i18n.M("api.slot_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (srv *Server) putPeer(w http.ResponseWriter, r *http.Request, slot client.Slot, info *reqInfo) {
	var req client.PutRequest
	if !srv.decode(w, r, &req) {
		return
	}
	res, err := srv.ag.Put(r.Context(), info.actor, slot, req)
	if err != nil {
		srv.agentErr(w, r, err)
		return
	}
	status := http.StatusOK
	if res.Result == client.ResultCreated {
		status = http.StatusCreated
	}
	writeJSON(w, status, client.PutResponse{Result: res.Result, Peer: res.Peer, Applied: res.Applied,
		Problem: res.Problem.In(info.lang), Server: res.Server})
}

func (srv *Server) deletePeer(w http.ResponseWriter, r *http.Request, slot client.Slot, info *reqInfo) {
	res, err := srv.ag.Delete(r.Context(), info.actor, slot)
	if err != nil {
		srv.agentErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, client.DeleteResponse{Slot: slot, Result: res.Result, Applied: res.Applied, Problem: res.Problem.In(info.lang)})
}

func (srv *Server) renewMany(w http.ResponseWriter, r *http.Request) {
	info := r.Context().Value(keyActor).(*reqInfo)
	var req client.RenewRequest
	if !srv.decode(w, r, &req) {
		return
	}
	if maxSlots := srv.conf().Limits.MaxRenewSlots; len(req.Slots) == 0 || len(req.Slots) > maxSlots {
		writeErr(w, info.lang, http.StatusBadRequest, client.CodeBadRequest, i18n.M("api.renew_slots", "max", maxSlots))
		return
	}
	srv.renew(w, r, req.Slots, info, false)
}

func (srv *Server) renew(w http.ResponseWriter, r *http.Request, slots []client.Slot, info *reqInfo, single bool) {
	res, err := srv.ag.Renew(r.Context(), info.actor, slots, info.allowed)
	if err != nil {
		srv.agentErr(w, r, err)
		return
	}
	if single { // POST /v1/peers/{c}/{i}/renew
		if res.Results[0].Result == client.ResultNotFound {
			writeErr(w, info.lang, http.StatusNotFound, client.CodeNotFound, i18n.M("api.slot_not_found"))
			return
		}
	}
	writeJSON(w, http.StatusOK, res)
}

// decode parses JSON strictly: one object, no unknown fields.
func (srv *Server) decode(w http.ResponseWriter, r *http.Request, v any) bool {
	lang := i18n.FromContext(r.Context())
	if ct := r.Header.Get("Content-Type"); ct != "" && !strings.HasPrefix(strings.ToLower(ct), "application/json") {
		writeErr(w, lang, http.StatusUnsupportedMediaType, client.CodeBadRequest, i18n.M("api.content_type"))
		return false
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeErr(w, lang, http.StatusRequestEntityTooLarge, client.CodeBodyTooLarge, i18n.M("api.body_too_large", "max", mbe.Limit))
			return false
		}
		writeErr(w, lang, http.StatusBadRequest, client.CodeBadRequest, i18n.M("api.body_unreadable"))
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		code, msg := client.CodeBadRequest, i18n.M("api.body_schema")
		var se *json.SyntaxError
		if errors.As(err, &se) {
			msg = i18n.M("api.body_invalid_json")
		} else if strings.HasPrefix(err.Error(), "json: unknown field") {
			msg = i18n.M("api.body_unknown_field")
		} else if errors.Is(err, client.ErrInvalidSlot) {
			code, msg = client.CodeInvalidSlot, i18n.M("api.invalid_slot")
		}
		writeErr(w, lang, http.StatusBadRequest, code, msg)
		return false
	}
	if dec.More() {
		writeErr(w, lang, http.StatusBadRequest, client.CodeBadRequest, i18n.M("api.body_trailing"))
		return false
	}
	return true
}

// statusOf maps a machine code to an HTTP status.
func statusOf(code string) int {
	switch code {
	case client.CodeInvalidSlot, client.CodeInvalidPublicKey, client.CodeInvalidPSK, client.CodeInvalidLabel, client.CodeBadRequest:
		return http.StatusBadRequest
	case client.CodePublicKeyInUse, client.CodeSlotLimit, client.CodeAddressExhausted,
		client.CodeAlreadyRegistered, client.CodeJoinConflict:
		return http.StatusConflict
	case client.CodeNotFound:
		return http.StatusNotFound
	case client.CodeReadOnly, client.CodeServerUnavailable, client.CodeBusy:
		return http.StatusServiceUnavailable
	case client.CodeServerState:
		return http.StatusBadGateway
	default:
		return http.StatusInternalServerError
	}
}

func (srv *Server) agentErr(w http.ResponseWriter, r *http.Request, err error) {
	code := agent.CodeOf(err)
	if code == client.CodeInternal {
		srv.log.Error("internal error", "error", err.Error())
	}
	if code == client.CodeServerUnavailable || code == client.CodeBusy {
		w.Header().Set("Retry-After", "30")
	}
	lang := i18n.FromContext(r.Context())
	writeJSON(w, statusOf(code), client.ErrorBody{Error: client.ErrorInfo{Code: code, Message: agent.MessageOf(err).In(lang),
		Limit: agent.LimitOf(err)}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// writeErr writes the error body: the machine code is always English, the
// message is rendered in lang.
func writeErr(w http.ResponseWriter, lang i18n.Lang, status int, code string, msg i18n.Message) {
	writeJSON(w, status, client.ErrorBody{Error: client.ErrorInfo{Code: code, Message: msg.In(lang)}})
}

// LocalHandler serves the local port: /healthz and /metrics (127.0.0.1/::1 only).
//
// reload, when not nil, serves POST /reload: `bannin client add/remove`
// (run on the server) tells the running service that it has changed the
// config files, and the service checks them at once instead of at its next
// poll. It only asks for a check of the files (the same as the poll does), so
// anyone who can reach the local port can at most make the service read its
// config; the answer is 202 at once, the check runs in the background.
func LocalHandler(ag *agent.Agent, m *metrics.Metrics, reload func()) http.Handler {
	mux := http.NewServeMux()
	if reload != nil {
		mux.HandleFunc("POST /reload", func(w http.ResponseWriter, _ *http.Request) {
			reload()
			writeJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
		})
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		ok, reason := ag.Health()
		if !ok {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "fail", "reason": reason})
			return
		}
		body := map[string]string{"status": "ok"}
		if reason != "" {
			body["note"] = reason
		}
		writeJSON(w, http.StatusOK, body)
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = m.WriteTo(w)
	})
	return mux
}
