package managed

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// States of a managed upstream (/status → upstreams[].managed.state).
const (
	StateWaiting  = "waiting"  // no parameters for the current key: waiting for registration with the controller
	StateReady    = "ready"    // parameters received, the tunnel is built from them
	StateRejected = "rejected" // no parameters, the last ones sent were rejected
)

// Outcomes of accepting parameters.
const (
	ResultApplied   = "applied"   // accepted, the tunnel will be rebuilt
	ResultUnchanged = "unchanged" // the same as already held: nothing restarts
)

// Codes of refusing parameters (the error body of the instance endpoint).
const (
	CodeBadRequest        = "bad_request"         // the body did not parse or the parameters have the wrong shape
	CodeUnknownUpstream   = "unknown_upstream"    // no such upstream in the instance configuration
	CodeNotManaged        = "not_managed"         // the upstream uses a key file (key_source: file)
	CodeKeyMismatch       = "key_mismatch"        // the parameters were issued for another public key (stale)
	CodeServerKeyMismatch = "server_key_mismatch" // the server public key differs from the one pinned in the instance configuration
	CodeBadParams         = "bad_params"          // the tunnel config cannot be built from the parameters or was rejected by parsing
)

// OfferError is a refusal to accept parameters: a machine code, an HTTP
// status and a human-readable message (rendered in the reader's language).
type OfferError struct {
	Code   string
	Status int
	Msg    i18n.Message
}

func (e *OfferError) Error() string { return e.Code + ": " + e.Msg.String() }

// Options are the store parameters.
type Options struct {
	// Dir is the state directory (keys and the last parameters survive a
	// container restart); "" — memory only.
	Dir  string
	Log  *slog.Logger
	Now  func() time.Time
	Rand io.Reader // nil — crypto/rand
}

// Store holds the keys and parameters of the instance's managed upstreams.
type Store struct {
	opt  Options
	mu   sync.Mutex
	accs map[string]*account
}

type account struct {
	key          *Key
	createdAt    time.Time
	restored     bool // the key was read from the state directory
	params       *Params
	receivedAt   time.Time
	confirmedAt  time.Time // the last delivery of the same parameters
	from         string
	waitingSince time.Time
	rejectedAt   time.Time
	rejected     []i18n.Message // the last refusal, one message per validation error
	persistErr   error
	persisted    bool
	alerted      bool // the wait has already been notified this time
	// The controller's word that the cluster awaits its registration at
	// this upstream's agent (Awaiting): no waiting notification until
	// awaitingUntil, and the alert clock restarts from awaitingAt. Not
	// persisted: the controller repeats it.
	awaitingAt    time.Time
	awaitingUntil time.Time
}

// New returns an empty store.
func New(o Options) *Store {
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Store{opt: o, accs: map[string]*account{}}
}

// Dir is the state directory ("" — memory only).
func (s *Store) Dir() string { return s.opt.Dir }

// stateFile is the content of an upstream state file.
type stateFile struct {
	Version    int       `json:"version"`
	PrivateKey string    `json:"private_key"`
	PublicKey  string    `json:"public_key"`
	CreatedAt  time.Time `json:"created_at"`
	Params     *Params   `json:"params,omitempty"`
	ReceivedAt time.Time `json:"received_at,omitzero"`
	From       string    `json:"from,omitempty"`
}

func (s *Store) path(upstream string) string {
	return filepath.Join(s.opt.Dir, upstream+".json")
}

// ensureLocked returns the upstream account: from memory, from the state
// directory or a new one.
func (s *Store) ensureLocked(upstream string) (*account, error) {
	if a, ok := s.accs[upstream]; ok {
		return a, nil
	}
	now := s.opt.Now()
	if s.opt.Dir != "" {
		a, err := s.load(upstream)
		switch {
		case err == nil:
			s.accs[upstream] = a
			s.opt.Log.Info("managed key read from the state directory", "upstream", upstream,
				"public_key", a.key.Public(), "params", a.params != nil)
			return a, nil
		case !errors.Is(err, os.ErrNotExist):
			s.opt.Log.Warn("managed upstream state file not read, creating a new key", "upstream", upstream, "error", err)
		}
	}
	k, err := NewKey(s.opt.Rand)
	if err != nil {
		return nil, err
	}
	a := &account{key: k, createdAt: now, waitingSince: now}
	s.accs[upstream] = a
	s.persistLocked(upstream, a)
	s.opt.Log.Info("managed upstream key created", "upstream", upstream, "public_key", k.Public(), "persisted", a.persisted)
	return a, nil
}

func (s *Store) load(upstream string) (*account, error) {
	data, err := os.ReadFile(s.path(upstream))
	if err != nil {
		return nil, err
	}
	var st stateFile
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, errors.New("state file not parsed")
	}
	k, err := parsePrivate(st.PrivateKey)
	if err != nil {
		return nil, err
	}
	if st.PublicKey != "" && st.PublicKey != k.Public() {
		return nil, errors.New("the public key in the state file does not match the private key")
	}
	a := &account{key: k, createdAt: st.CreatedAt, restored: true, persisted: true}
	if a.createdAt.IsZero() {
		a.createdAt = s.opt.Now()
	}
	if st.Params != nil && st.Params.PublicKey == k.Public() && st.Params.Validate() == nil {
		p := *st.Params
		a.params, a.receivedAt, a.from = &p, st.ReceivedAt, st.From
	} else {
		a.waitingSince = s.opt.Now()
	}
	return a, nil
}

// persistLocked writes the upstream state (a temporary 0600 file + rename).
// A write error does not stop the work: the key stays in memory, the error
// goes to /status.
func (s *Store) persistLocked(upstream string, a *account) {
	if s.opt.Dir == "" {
		return
	}
	st := stateFile{Version: 1, PrivateKey: a.key.privateBase64(), PublicKey: a.key.Public(), CreatedAt: a.createdAt,
		Params: a.params, ReceivedAt: a.receivedAt, From: a.from}
	data, _ := json.Marshal(st)
	err := writeFileAtomic(s.path(upstream), data)
	if err != nil {
		a.persisted, a.persistErr = false, err
		s.opt.Log.Error("managed upstream state not written (the key is in memory only)", "upstream", upstream, "error", err)
		return
	}
	a.persisted, a.persistErr = true, nil
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return i18n.Wrap(errors.Unwrap(err), "managed.state_dir")
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	return nil
}

// Ensure creates (or reads from the state directory) the upstream key.
func (s *Store) Ensure(upstream string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.ensureLocked(upstream)
	return err
}

// PublicKey is the upstream public key ("" — no key yet).
func (s *Store) PublicKey(upstream string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a, ok := s.accs[upstream]; ok {
		return a.key.Public()
	}
	return ""
}

// WaitingReason is the text for an upstream without parameters.
var WaitingReason = i18n.M("managed.waiting")

// errorLines splits an error into messages, one per line: config.Errors (the
// parameter validation) gives one per error, anything else one.
func errorLines(err error) []i18n.Message {
	var errs config.Errors
	if errors.As(err, &errs) && len(errs) > 0 {
		out := make([]i18n.Message, len(errs))
		for i, e := range errs {
			out[i] = i18n.ErrMessage(e)
		}
		return out
	}
	return []i18n.Message{i18n.ErrMessage(err)}
}

// joinLines is the full text: every message on its own line, in a stable
// order. It is one nested message, so it travels with its code.
func joinLines(ms []i18n.Message) i18n.Message {
	if len(ms) == 0 {
		return i18n.Message{}
	}
	m := ms[len(ms)-1]
	for i := len(ms) - 2; i >= 0; i-- {
		m = i18n.M("managed.lines", "first", ms[i], "rest", m)
	}
	return m
}

// summary is the first message and "… and N more" (one line, for state_text,
// the waiting reason and notifications).
func summary(ms []i18n.Message) i18n.Message {
	switch len(ms) {
	case 0:
		return i18n.Message{}
	case 1:
		return ms[0]
	}
	return i18n.M("managed.summary", "first", ms[0], "n", len(ms)-1)
}

// Desired returns the tunnel config for the pool (it contains the private
// key — never print it) or the reason why there is none. pin is the pinned
// server public key (upstreams[].server_public_key), endpoint is
// upstreams[].endpoint.
func (s *Store) Desired(upstream, pin, endpoint string) (data []byte, waiting i18n.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := s.ensureLocked(upstream)
	if err != nil {
		return nil, i18n.ErrMessage(i18n.Wrap(err, "managed.key_not_created"))
	}
	reason := WaitingReason
	if a.params == nil {
		if len(a.rejected) > 0 {
			return nil, i18n.M("managed.waiting_rejected", "reason", reason, "error", summary(a.rejected))
		}
		return nil, reason
	}
	if pin != "" && a.params.Server.PublicKey != pin {
		return nil, i18n.M("managed.waiting_pin", "reason", reason)
	}
	data, err = buildConfig(a.key, *a.params, endpoint)
	if err != nil {
		return nil, i18n.M("managed.waiting_build", "reason", reason, "error", err)
	}
	return data, i18n.Message{}
}

// Offer takes parameters from the controller. Checks: the shape, the
// instance key (the parameters were issued for exactly the current key), the
// server public key equals the pinned pin, the config builds and passes
// inspect (parsing by the pool). The same parameters give ResultUnchanged
// (the tunnel is left alone).
func (s *Store) Offer(upstream string, p Params, pin, endpoint, from string, inspect func([]byte) error) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := s.ensureLocked(upstream)
	if err != nil {
		return "", &OfferError{Code: CodeBadParams, Status: http.StatusInternalServerError, Msg: i18n.ErrMessage(err)}
	}
	now := s.opt.Now()
	reject := func(code string, status int, lines []i18n.Message) (string, error) {
		oe := &OfferError{Code: code, Status: status, Msg: joinLines(lines)}
		a.rejectedAt, a.rejected = now, lines
		s.opt.Log.Warn("managed upstream parameters rejected", "upstream", upstream, "code", oe.Code, "error", oe.Msg.String(), "from", from)
		return "", oe
	}
	if err := p.Validate(); err != nil {
		return reject(CodeBadRequest, http.StatusBadRequest, errorLines(err))
	}
	if p.PublicKey != a.key.Public() {
		// A stale delivery (the key has changed) is not a parameter error: the
		// state is not set to "rejected".
		return "", &OfferError{Code: CodeKeyMismatch, Status: http.StatusConflict,
			Msg: i18n.M("managed.offer.key_mismatch", "key", a.key.Public())}
	}
	if pin == "" || p.Server.PublicKey != pin {
		return reject(CodeServerKeyMismatch, http.StatusConflict, []i18n.Message{i18n.M("managed.offer.server_key")})
	}
	data, err := buildConfig(a.key, p, endpoint)
	if err == nil && inspect != nil {
		err = inspect(data)
	}
	if err != nil {
		return reject(CodeBadParams, http.StatusBadRequest, []i18n.Message{i18n.ErrMessage(i18n.Wrap(err, "managed.offer.build"))})
	}
	if a.params != nil && sameParams(*a.params, p) {
		a.confirmedAt, a.from = now, from
		return ResultUnchanged, nil
	}
	cp := p
	cp.Server.Obfuscation = make(map[string]string, len(p.Server.Obfuscation))
	for k, v := range p.Server.Obfuscation {
		cp.Server.Obfuscation[k] = v
	}
	cp.Server.DNS = append([]string(nil), p.Server.DNS...)
	first := a.params == nil
	a.params, a.receivedAt, a.confirmedAt, a.from = &cp, now, now, from
	a.rejectedAt, a.rejected, a.alerted = time.Time{}, nil, false
	a.waitingSince = time.Time{}
	a.awaitingAt, a.awaitingUntil = time.Time{}, time.Time{}
	s.persistLocked(upstream, a)
	s.opt.Log.Info("managed upstream parameters received", "upstream", upstream, "slot", p.Slot, "address", p.Address,
		"server", p.Server.Name, "server_fingerprint", p.Server.Fingerprint, "first", first, "from", from)
	return ResultApplied, nil
}

// Status is the state of a managed upstream for /status (without the private
// key). The human-readable texts (state_text, last_rejected_error,
// persist_error) are rendered in the language of the request; each also
// comes with X_code and X_params (i18n.Encode), so that the controller can
// render it in its own language.
type Status struct {
	PublicKey       string         `json:"public_key"`
	KeyCreatedAt    time.Time      `json:"key_created_at"`
	KeyRestored     bool           `json:"key_restored"` // the key and parameters came from the state directory (container restart)
	State           string         `json:"state"`        // waiting | ready | rejected
	StateText       string         `json:"state_text"`
	StateTextCode   string         `json:"state_text_code,omitempty"`
	StateTextParams map[string]any `json:"state_text_params,omitempty"`
	WaitingSince    *time.Time     `json:"waiting_since"` // waiting for parameters since (null — parameters are there)

	Slot              string `json:"slot"`
	Address           string `json:"address"` // the instance address in the server network
	ServerName        string `json:"server_name"`
	ServerEndpoint    string `json:"server_endpoint"`
	ServerFingerprint string `json:"server_fingerprint"`
	// ServerDNS is the far-side DNS of the applied parameters (never null
	// while the state is ready), so that the controller can tell a delivery
	// that differs only in DNS; the tunnel uses it only when tunnels.dns is
	// not set.
	ServerDNS         []string   `json:"server_dns"`
	ParamsReceivedAt  *time.Time `json:"params_received_at"`
	ParamsConfirmedAt *time.Time `json:"params_confirmed_at"` // the last delivery (including of the same parameters)
	ParamsFrom        string     `json:"params_from"`         // who delivered them (a controller replica)

	LastRejectedAt *time.Time `json:"last_rejected_at"`
	// LastRejectedError is the full text of the refusal: several validation
	// errors are separated by line breaks (the order is stable). state_text
	// and the waiting reason only carry the first one and "… and N more".
	LastRejectedError       string         `json:"last_rejected_error"`
	LastRejectedErrorCode   string         `json:"last_rejected_error_code,omitempty"`
	LastRejectedErrorParams map[string]any `json:"last_rejected_error_params,omitempty"`

	StateDir           bool           `json:"state_dir"` // a state directory is set
	Persisted          bool           `json:"persisted"` // the key is written to the state directory
	PersistError       string         `json:"persist_error"`
	PersistErrorCode   string         `json:"persist_error_code,omitempty"`
	PersistErrorParams map[string]any `json:"persist_error_params,omitempty"`

	// AwaitingRegistrationUntil: the controller said that the cluster awaits
	// its registration at this server's agent; the waiting notification is
	// not sent until then (absent: not said, or no longer in force).
	AwaitingRegistrationUntil *time.Time `json:"awaiting_registration_until,omitempty"`
}

func tp(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

// Status returns the upstream state with texts in language l; nil if the
// upstream has no key yet.
func (s *Store) Status(upstream string, l i18n.Lang) *Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.accs[upstream]
	if !ok {
		return nil
	}
	st := &Status{
		PublicKey: a.key.Public(), KeyCreatedAt: a.createdAt.UTC(), KeyRestored: a.restored,
		LastRejectedAt: tp(a.rejectedAt),
		StateDir:       s.opt.Dir != "", Persisted: a.persisted,
	}
	if len(a.rejected) > 0 {
		m := joinLines(a.rejected)
		st.LastRejectedError = m.In(l)
		st.LastRejectedErrorCode, st.LastRejectedErrorParams = i18n.Encode(m)
	}
	if a.persistErr != nil {
		st.PersistError = i18n.Text(l, a.persistErr)
		st.PersistErrorCode, st.PersistErrorParams = i18n.EncodeErr(a.persistErr)
	}
	var text i18n.Message
	switch {
	case a.params != nil:
		p := a.params
		st.State, text = StateReady, i18n.M("managed.state.ready")
		st.Slot, st.Address = p.Slot, p.Address
		st.ServerName, st.ServerEndpoint, st.ServerFingerprint = p.Server.Name, p.Server.Endpoint, p.Server.Fingerprint
		st.ServerDNS = append([]string{}, p.Server.DNS...)
		st.ParamsReceivedAt, st.ParamsConfirmedAt, st.ParamsFrom = tp(a.receivedAt), tp(a.confirmedAt), a.from
	case len(a.rejected) > 0:
		st.State, text = StateRejected, i18n.M("managed.waiting_rejected", "reason", WaitingReason, "error", summary(a.rejected))
		st.WaitingSince = tp(a.waitingSince)
	default:
		st.State, text = StateWaiting, WaitingReason
		st.WaitingSince = tp(a.waitingSince)
	}
	st.StateText = text.In(l)
	st.StateTextCode, st.StateTextParams = i18n.Encode(text)
	if a.params == nil && s.opt.Now().Before(a.awaitingUntil) {
		st.AwaitingRegistrationUntil = tp(a.awaitingUntil)
	}
	return st
}

// MaxAwaiting bounds how long one word of the controller about an awaited
// registration holds.
const MaxAwaiting = time.Hour

// Awaiting records the controller's word that the cluster awaits its
// registration at the agent of upstream, for d (at most MaxAwaiting): the
// instance cannot tell that the agent refuses the cluster, so without it the
// wait would be notified after managed.alert_after although a person has to
// run the registration command first (and the controller says so). The word
// is accepted only for the current public key (like parameters). While it
// holds no waiting notification is sent, and the alert clock restarts from
// the last word: once the registration is made and the controller stops
// saying it, a wait that still lasts alert_after is notified as usual.
func (s *Store) Awaiting(upstream, publicKey string, d time.Duration, from string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := s.ensureLocked(upstream)
	if err != nil {
		return &OfferError{Code: CodeBadParams, Status: http.StatusInternalServerError, Msg: i18n.ErrMessage(err)}
	}
	if publicKey != a.key.Public() {
		return &OfferError{Code: CodeKeyMismatch, Status: http.StatusConflict,
			Msg: i18n.M("managed.offer.key_mismatch", "key", a.key.Public())}
	}
	if a.params != nil {
		return nil // parameters are there: nothing waits
	}
	now := s.opt.Now()
	first := !now.Before(a.awaitingUntil)
	a.awaitingAt, a.awaitingUntil = now, now.Add(min(max(d, 0), MaxAwaiting))
	if first {
		s.opt.Log.Info("managed upstream awaits the registration of the cluster at the agent", "upstream", upstream,
			"until", a.awaitingUntil.UTC(), "from", from)
	}
	return nil
}

// Alert: an upstream has been waiting for parameters longer than the threshold.
type Alert struct {
	Upstream string
	Since    time.Time
	Reason   i18n.Message
}

// DueAlerts returns the upstreams from names that have been waiting for
// parameters longer than after and have not been reported this time (each
// waiting episode gives one notification).
func (s *Store) DueAlerts(names []string, after time.Duration) []Alert {
	if after <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opt.Now()
	var out []Alert
	for _, n := range names {
		a, ok := s.accs[n]
		if !ok || a.params != nil || a.alerted || a.waitingSince.IsZero() || now.Sub(a.waitingSince) < after {
			continue
		}
		// The controller says the cluster awaits its registration: a
		// person has to act at the agent first, and the controller tells
		// that itself. The wait counts from its last word.
		if now.Before(a.awaitingUntil) || !a.awaitingAt.IsZero() && now.Sub(a.awaitingAt) < after {
			continue
		}
		a.alerted = true
		reason := WaitingReason
		if len(a.rejected) > 0 {
			reason = i18n.M("managed.rejected", "error", summary(a.rejected))
		}
		out = append(out, Alert{Upstream: n, Since: a.waitingSince, Reason: reason})
	}
	return out
}
