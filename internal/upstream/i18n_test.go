package upstream_test

import (
	"encoding/json"
	"io/fs"
	"testing"

	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/upstream"
	"github.com/ifZenElse-team/watari/internal/upstream/upstreamtest"
)

func statusIn(p *upstream.Pool, l i18n.Lang, name string) upstream.Status {
	for _, s := range p.StatusIn(l) {
		if s.Name == name {
			return s
		}
	}
	return upstream.Status{}
}

// StatusIn renders problem and last_error in the requested language from the
// catalog, Status stays English, and the codes and parameters carried next to
// the texts let a reader (the controller) rebuild the same text after a trip
// through JSON.
func TestStatusInLanguage(t *testing.T) {
	p := upstream.NewPool(upstreamtest.NewBackend(), quietLog())
	t.Cleanup(p.Close)
	s := settings(probeServer(t))
	_ = p.Apply(t.Context(), []upstream.Desired{{Name: "a", Path: "/keys/a", Err: fs.ErrNotExist}}, s)

	problem := i18n.M("upstream.problem.key_unreadable", "error", i18n.M("upstream.key.no_file"))
	lastErr := i18n.M("upstream.last_error.config", "error", problem)

	en := statusOf(p, "a")
	if en.Problem != problem.In(i18n.EN) || en.LastError != lastErr.In(i18n.EN) {
		t.Errorf("en: problem %q, last_error %q", en.Problem, en.LastError)
	}
	ru := statusIn(p, i18n.RU, "a")
	if ru.Problem != problem.In(i18n.RU) || ru.LastError != lastErr.In(i18n.RU) || ru.Problem == en.Problem {
		t.Errorf("ru: problem %q, last_error %q", ru.Problem, ru.LastError)
	}
	if ru.LastErrorKind != upstream.ErrKindConfig || ru.State != upstream.StateUnavailable {
		t.Errorf("machine values changed with the language: kind %q state %q", ru.LastErrorKind, ru.State)
	}
	if en.ProblemCode != "upstream.problem.key_unreadable" || en.LastErrorCode != "upstream.last_error.config" ||
		en.ProblemParams == nil || en.LastErrorParams == nil {
		t.Fatalf("codes: %q %v / %q %v", en.ProblemCode, en.ProblemParams, en.LastErrorCode, en.LastErrorParams)
	}

	// The English document travels as JSON; the reader renders it in Russian.
	raw, err := json.Marshal(en)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Problem         string         `json:"problem"`
		ProblemCode     string         `json:"problem_code"`
		ProblemParams   map[string]any `json:"problem_params"`
		LastError       string         `json:"last_error"`
		LastErrorCode   string         `json:"last_error_code"`
		LastErrorParams map[string]any `json:"last_error_params"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if got := i18n.Decode(wire.ProblemCode, wire.ProblemParams, wire.Problem).In(i18n.RU); got != ru.Problem {
		t.Errorf("decoded problem %q, want %q", got, ru.Problem)
	}
	if got := i18n.Decode(wire.LastErrorCode, wire.LastErrorParams, wire.LastError).In(i18n.RU); got != ru.LastError {
		t.Errorf("decoded last_error %q, want %q", got, ru.LastError)
	}
}

// Desired.WaitingMsg is the problem of an upstream without a tunnel; with a
// running tunnel it becomes a note and the tunnel keeps working.
func TestWaitingMsg(t *testing.T) {
	b := upstreamtest.NewBackend()
	s := settings(probeServer(t))
	p := upstream.NewPool(b, quietLog())
	t.Cleanup(p.Close)
	why := i18n.M("upstream.resolve.not_found", "host", "ctl.example")
	_ = p.Apply(t.Context(), []upstream.Desired{{Name: "w", Path: "/keys/w", WaitingMsg: why}}, s)
	st := statusIn(p, i18n.RU, "w")
	if st.State != upstream.StateUnavailable || st.Problem != why.In(i18n.RU) || st.ProblemCode != "upstream.resolve.not_found" || st.LastError != "" {
		t.Fatalf("waiting without a tunnel: %s %q %q last_error %q", st.State, st.Problem, st.ProblemCode, st.LastError)
	}

	if err := p.Apply(t.Context(), desired("a"), s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a healthy", func() bool { return statusOf(p, "a").Healthy })
	_ = p.Apply(t.Context(), []upstream.Desired{{Name: "a", Path: "/keys/a", WaitingMsg: why}}, s)
	st = statusOf(p, "a")
	want := i18n.M("upstream.note.waiting_previous_key", "reason", why).In(i18n.EN)
	if !st.Healthy || b.Tunnel("a").Closed() || st.Problem != want || st.ProblemCode != "upstream.note.waiting_previous_key" {
		t.Errorf("waiting with a running tunnel: healthy=%v %q (%s), want %q", st.Healthy, st.Problem, st.ProblemCode, want)
	}
}
