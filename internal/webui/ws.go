package webui

import (
	"context"
	"crypto/hmac"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// wsConn is one WebSocket connection of a page.
type wsConn struct {
	sess   session
	lang   i18n.Lang     // language of the page: snapshots and close reasons
	key    []byte        // signing key the session was accepted with
	kicked chan struct{} // closed when the server closes the connection
	once   sync.Once
	mu     sync.Mutex
	reason string // why the server closes the connection
}

// kick closes the connection at the server's request (logout, disable).
func (c *wsConn) kick(reason string) {
	c.mu.Lock()
	if c.reason == "" {
		c.reason = reason
	}
	c.mu.Unlock()
	c.once.Do(func() { close(c.kicked) })
}

func (c *wsConn) kickReason() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reason
}

// handleWS serves live data. Only with a session and from our own page
// (Origin); the client sends nothing — incoming messages are not accepted
// (the read limit is only for control frames). The connection has the
// language of the page (?lang=, the language cookie, Accept-Language).
func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	ui := s.uiConfig()
	l := s.lang(r)
	i18n.SetHeaders(w, l, true)
	sess, cr, err := s.checkSession(r, true)
	if err != nil {
		http.Error(w, i18n.T(l, "ui.err.login_required"), http.StatusUnauthorized)
		return
	}
	if o := r.Header.Get("Origin"); o == "" || originHost(o) != s.publicHost(r) {
		ip, _ := s.clientInfo(r)
		s.log.Warn("web UI: WebSocket from a foreign Origin rejected", "client", ip.String(), "origin", truncate(o, 100))
		http.Error(w, i18n.T(l, "ui.err.foreign_origin"), http.StatusForbidden)
		return
	}
	if v := r.URL.Query().Get("v"); v != strconv.Itoa(ProtocolVersion) {
		// Accept and close at once with a code — otherwise the browser never
		// learns the reason.
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err == nil {
			_ = conn.Close(closeProtocol, i18n.T(l, "ui.ws.protocol", "v", ProtocolVersion))
		}
		return
	}
	c := &wsConn{sess: sess, lang: l, key: cr.key, kicked: make(chan struct{})}
	if err := s.register(c, ui.MaxConnections); err != nil {
		w.Header().Set("Retry-After", "30")
		http.Error(w, i18n.T(l, "ui.err.too_many_connections"), http.StatusTooManyRequests)
		return
	}
	defer s.unregister(c)

	// Origin is checked above (taking the trusted proxy into account), so the
	// library's own check is disabled.
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
		CompressionMode:    websocket.CompressionNoContextTakeover,
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(512)
	// Incoming messages are not needed; ctx is cancelled when the client has
	// closed the connection or sent data. Separate from kicked: cancelling the
	// read context would close the connection without a close code.
	ctx := conn.CloseRead(context.Background())

	reason := s.stream(ctx, conn, c)
	switch reason {
	case "session":
		_ = s.write(conn, byeJSON("session"))
		_ = conn.Close(closeSession, i18n.T(l, "ui.ws.session"))
	case "disabled":
		_ = s.write(conn, byeJSON("disabled"))
		_ = conn.Close(closeDisabled, i18n.T(l, "ui.ws.disabled"))
	case "shutdown":
		_ = s.write(conn, byeJSON("shutdown"))
		_ = conn.Close(closeShutdown, i18n.T(l, "ui.ws.shutdown"))
	default:
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}
}

func (s *Server) write(conn *websocket.Conn, b []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return conn.Write(ctx, websocket.MessageText, b)
}

// stream sends a snapshot at once, then on every change (at most once per
// minInterval) and at least every heartbeat, always in the connection's
// language. It returns the reason when the server closes the connection.
func (s *Server) stream(ctx context.Context, conn *websocket.Conn, c *wsConn) string {
	tick := time.NewTicker(heartbeat)
	defer tick.Stop()
	var lastSeq uint64
	var lastWrite time.Time
	maxAge := heartbeat
	for {
		snap, err := s.hub.current(c.lang, maxAge)
		if err != nil {
			s.log.Error("web UI: snapshot failed", "error", err)
			return "error"
		}
		maxAge = heartbeat
		if snap.seq != lastSeq {
			if err := s.write(conn, snap.msg); err != nil {
				return ""
			}
			lastSeq, lastWrite = snap.seq, s.now()
		}
		select {
		case <-ctx.Done():
			return ""
		case <-c.kicked:
			return c.kickReason()
		case <-snap.next:
			// Coalescing: at most once per minInterval.
			if d := snap.built.Add(minInterval).Sub(s.now()); d > 0 {
				t := time.NewTimer(d)
				select {
				case <-ctx.Done():
					t.Stop()
					return ""
				case <-c.kicked:
					t.Stop()
					return c.kickReason()
				case <-t.C:
				}
			}
		case <-tick.C:
			// Pulse: the session is still valid (lifetime, logout, password
			// change) and the connection is alive.
			if reason := s.recheck(c); reason != "" {
				return reason
			}
			pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := conn.Ping(pctx)
			cancel()
			if err != nil {
				return ""
			}
			if s.now().Sub(lastWrite) >= heartbeat-time.Second {
				maxAge = heartbeat - time.Second // a fresh snapshot: the poll cycle may have stalled (unknown)
			}
		}
	}
}

// recheck returns the reason to close the connection: the session is no
// longer valid.
func (s *Server) recheck(c *wsConn) string {
	ui := s.uiConfig()
	if ui == nil || !ui.Enabled {
		return "disabled"
	}
	cr, _ := s.creds.get(ui, s.now())
	if !cr.usable() {
		return "session"
	}
	// The password or the signing key changed — all sessions are invalid.
	if !hmac.Equal(c.key, cr.key) || s.now().Sub(c.sess.issued) >= ui.SessionTTL.D() || s.revoked.has(c.sess.id) {
		return "session"
	}
	return ""
}
