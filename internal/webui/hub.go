package webui

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// The message protocol (WebSocket and the fallback poll GET /api/state) is
// JSON; the field v is the protocol version. The client opens /ws?v=<version>;
// on a different version the server closes the connection with
// closeProtocol and the page reloads (a new controller version — a new
// app.js).
//
//	{"v":1,"type":"state","seq":17,"sent_at":…,"generated_at":…,"verdict":"ok","reason":…,
//	 "title":…,"server":{replica,version,role,role_text,role_note},
//	 "sections":{"head":"<html>",…},"report":{…the whole /status…}}
//	{"v":1,"type":"bye","reason":"session"|"disabled"|"shutdown"}
//
// state is the whole snapshot: the HTML of the sections (rendered by the
// server templates — one source of markup) and the whole report (raw JSON;
// the latency history lives in the browser). It arrives on connect, on every
// change (at most once per minInterval) and at least every heartbeat — that
// is also the pulse: no messages for three pulses means no connection.
//
// A snapshot is in one language: the report, the sections and the texts are
// built for the language of the connection (the page). Viewers of different
// languages get different snapshots; "bye" reasons are machine codes, the
// page shows them in its own language.
const (
	ProtocolVersion = 1

	minInterval = time.Second
	heartbeat   = 15 * time.Second
)

// WebSocket close codes (4000–4999 are for applications).
const (
	closeSession  = 4001 // no session or it expired — go to the login page
	closeDisabled = 4002 // the UI is disabled in the configuration
	closeProtocol = 4003 // another protocol version — reload the page
	closeShutdown = 4004 // the controller replica is stopping — reconnect
)

type stateMsg struct {
	V           int               `json:"v"`
	Type        string            `json:"type"`
	Seq         uint64            `json:"seq"`
	SentAt      time.Time         `json:"sent_at"`
	GeneratedAt time.Time         `json:"generated_at"`
	Verdict     string            `json:"verdict"`
	Reason      string            `json:"reason"`
	Title       string            `json:"title"`
	Server      serverInfo        `json:"server"`
	Sections    map[string]string `json:"sections"`
	Report      json.RawMessage   `json:"report"`
}

type byeMsg struct {
	V      int    `json:"v"`
	Type   string `json:"type"`
	Reason string `json:"reason"`
}

// snapshot is a report and the ready message in one language; shared by all
// connections of that language.
type snapshot struct {
	seq   uint64
	built time.Time
	next  <-chan struct{} // closed after the next poll cycle
	rep   controller.Report
	msg   []byte
}

func (s *snapshot) changed() bool {
	select {
	case <-s.next:
		return true
	default:
		return false
	}
}

// hub builds snapshots lazily: only when somebody asks, at most once per
// minInterval and again after a poll cycle or when the snapshot is older than
// maxAge. One snapshot per language, and only for languages that are asked
// for: no viewers — no work.
type hub struct {
	s   *Server
	mu  sync.Mutex
	cur map[i18n.Lang]*snapshot
	seq uint64
}

// current is a fresh snapshot in language l: rebuilt if a poll cycle has
// finished (and minInterval has passed) or the snapshot is older than maxAge.
func (h *hub) current(l i18n.Lang, maxAge time.Duration) (*snapshot, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.s.now()
	if c := h.cur[l]; c != nil {
		age := now.Sub(c.built)
		if age < maxAge && (age < minInterval || !c.changed()) {
			return c, nil
		}
	}
	snap, err := h.build(l, now)
	if err != nil {
		return nil, err
	}
	if h.cur == nil {
		h.cur = map[i18n.Lang]*snapshot{}
	}
	h.cur[l] = snap
	return snap, nil
}

func (h *hub) build(l i18n.Lang, now time.Time) (*snapshot, error) {
	rep, next := h.s.src.ReportAndWait(l)
	cfg := h.s.src.CurrentConfig()
	v := buildView(l, &rep, h.s.title(cfg), h.s.opt.Hostname, sanitizeConfig(l, cfg), cfg.SettingsFromEgress())
	secs, err := renderSections(h.s.tmpl.in(l), v)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(rep)
	if err != nil {
		return nil, err
	}
	h.seq++
	m := stateMsg{
		V: ProtocolVersion, Type: "state", Seq: h.seq, SentAt: now.UTC(), GeneratedAt: rep.GeneratedAt,
		Verdict: rep.Verdict, Reason: rep.Reason, Title: pageTitle(v), Server: v.Server,
		Sections: secs, Report: raw,
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return &snapshot{seq: h.seq, built: now, next: next, rep: rep, msg: b}, nil
}

// pageTitle is the tab title: the verdict first, so it is visible in the tab list.
func pageTitle(v *pageView) string {
	return v.Verdict.Icon + " " + v.Rep.Verdict + " · " + v.Title + " · watari"
}

func byeJSON(reason string) []byte {
	b, _ := json.Marshal(byeMsg{V: ProtocolVersion, Type: "bye", Reason: reason})
	return b
}
