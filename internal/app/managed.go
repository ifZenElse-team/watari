package app

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"regexp"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/managed"
	"github.com/ifZenElse-team/watari/internal/upstream"
)

// Managed upstreams (key_source: managed): the instance creates the key, the
// controller sends the server parameters to the service port —
// PUT /v1/tunnels/{upstream}.

// maxParamsBody is the limit of the parameters body.
const maxParamsBody = 64 << 10

// HeaderController is the header in which the controller names itself
// (informational: /status → managed.params_from and the log).
const HeaderController = "X-Watari-Controller"

var fromRe = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,80}$`)

type managedMetrics struct {
	params  *prometheus.CounterVec
	waiting *prometheus.GaugeVec
}

func newManagedMetrics(reg prometheus.Registerer) *managedMetrics {
	m := &managedMetrics{
		params: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "watari_managed_params_total",
			Help: "Deliveries of managed upstream parameters from the controller: result=applied|unchanged|rejected|stale.",
		}, []string{"upstream", "result"}),
		waiting: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "watari_managed_waiting",
			Help: "The managed upstream is waiting for parameters from the controller (1/0).",
		}, []string{"upstream"}),
	}
	reg.MustRegister(m.params, m.waiting)
	return m
}

// managedDesired is the desired state of a managed upstream for the pool:
// the tunnel config from the instance key and the controller parameters, or
// the reason for waiting (in language l, the instance language). The hash is
// for change detection (as with key files).
func (a *App) managedDesired(u config.Upstream, d *upstream.Desired, l i18n.Lang) [32]byte {
	d.Managed = true
	data, waiting := a.managed.Desired(u.Name, u.ServerPublicKey, u.Endpoint)
	if !waiting.IsZero() {
		d.Waiting, d.WaitingMsg = waiting.In(l), waiting
		return sha256.Sum256([]byte("waiting:" + d.Waiting))
	}
	d.Data = data
	return sha256.Sum256(append([]byte("managed\x00"), data...))
}

// observeManaged updates the waiting metric and notifies about a long wait
// (once per reload).
func (a *App) observeManaged(cfg *config.Config) {
	var names []string
	for _, u := range cfg.Upstreams {
		if !u.Managed() {
			continue
		}
		names = append(names, u.Name)
		w := 0.0
		if st := a.managed.Status(u.Name, i18n.Default); st != nil && st.State != managed.StateReady {
			w = 1
		}
		a.mManaged.waiting.WithLabelValues(u.Name).Set(w)
	}
	for _, al := range a.managed.DueAlerts(names, cfg.Managed.AlertAfter.D()) {
		a.log.Warn("managed upstream has been waiting for controller parameters for a long time", "upstream", al.Upstream,
			"since", al.Since.UTC(), "reason", al.Reason.String())
		a.notifier.ManagedWaiting(al.Upstream, al.Since, al.Reason)
	}
}

// kickReload asks for a reload now (parameters of a managed upstream arrived).
func (a *App) kickReload() {
	select {
	case a.kick <- struct{}{}:
	default:
	}
}

type apiError struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeAPIError writes an error with a machine code (never translated) and a
// message in language l.
func writeAPIError(w http.ResponseWriter, l i18n.Lang, status int, code string, msg i18n.Message) {
	var e apiError
	e.Error.Code, e.Error.Message = code, msg.In(l)
	writeJSON(w, status, e)
}

// ParamsResponse is the answer to a successful parameters delivery.
type ParamsResponse struct {
	Result            string `json:"result"` // applied | unchanged
	Upstream          string `json:"upstream"`
	PublicKey         string `json:"public_key"`
	Address           string `json:"address"`
	ServerFingerprint string `json:"server_fingerprint"`
}

// handleTunnelParams is PUT /v1/tunnels/{upstream}: the parameters of a
// managed upstream from the controller. The parameters themselves
// authenticate the sender: they must be issued for the current public key
// of the instance, and the server public key must equal the one pinned in
// the instance configuration (upstreams[].server_public_key), see
// docs/reference.md, "Threat model of the parameters endpoint". Error
// messages are in the request language; the codes are machine values.
func (a *App) handleTunnelParams(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("upstream")
	up, l, ok := a.managedUpstream(w, r, name)
	if !ok {
		return
	}
	var p managed.Params
	if !readManagedBody(w, r, l, &p) {
		return
	}
	from := controllerFrom(r)
	res, err := a.managed.Offer(name, p, up.ServerPublicKey, up.Endpoint, from, func(data []byte) error {
		_, err := a.opt.Backend.Inspect(data)
		return err
	})
	if err != nil {
		var oe *managed.OfferError
		if !errors.As(err, &oe) {
			writeAPIError(w, l, http.StatusInternalServerError, "internal", i18n.ErrMessage(err))
			return
		}
		result := "rejected"
		if oe.Code == managed.CodeKeyMismatch {
			result = "stale"
		}
		a.mManaged.params.WithLabelValues(name, result).Inc()
		writeAPIError(w, l, oe.Status, oe.Code, oe.Msg)
		return
	}
	a.mManaged.params.WithLabelValues(name, res).Inc()
	if res == managed.ResultApplied {
		a.kickReload()
	}
	writeJSON(w, http.StatusOK, ParamsResponse{Result: res, Upstream: name, PublicKey: a.managed.PublicKey(name),
		Address: p.Address, ServerFingerprint: p.Server.Fingerprint})
}

// managedUpstream finds the managed upstream of a request to the
// parameters endpoints; false: the error is already answered.
func (a *App) managedUpstream(w http.ResponseWriter, r *http.Request, name string) (*config.Upstream, i18n.Lang, bool) {
	cfg := a.cfg.Load()
	l := i18n.FromRequest(r, cfg.Lang())
	i18n.SetHeaders(w, l, false)
	var up *config.Upstream
	for i := range cfg.Upstreams {
		if cfg.Upstreams[i].Name == name {
			up = &cfg.Upstreams[i]
		}
	}
	if up == nil {
		writeAPIError(w, l, http.StatusNotFound, managed.CodeUnknownUpstream, i18n.M("app.params.unknown_upstream"))
		return nil, l, false
	}
	if !up.Managed() {
		writeAPIError(w, l, http.StatusConflict, managed.CodeNotManaged, i18n.M("app.params.not_managed"))
		return nil, l, false
	}
	return up, l, true
}

// readManagedBody reads a JSON body of at most maxParamsBody into v; false:
// the error is already answered.
func readManagedBody(w http.ResponseWriter, r *http.Request, l i18n.Lang, v any) bool {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxParamsBody+1))
	if err != nil || len(body) > maxParamsBody {
		writeAPIError(w, l, http.StatusBadRequest, managed.CodeBadRequest, i18n.M("app.params.body_read"))
		return false
	}
	if err := json.Unmarshal(body, v); err != nil {
		writeAPIError(w, l, http.StatusBadRequest, managed.CodeBadRequest, i18n.M("app.params.body_json"))
		return false
	}
	return true
}

// controllerFrom is who sent a request to the parameters endpoints: the
// controller's name from HeaderController and the remote address.
func controllerFrom(r *http.Request) string {
	from := r.Header.Get(HeaderController)
	if !fromRe.MatchString(from) {
		from = ""
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		if from == "" {
			from = host
		} else {
			from += "@" + host
		}
	}
	return from
}

// AwaitingRequest is the body of PUT /v1/tunnels/{upstream}/awaiting: the
// controller says the cluster awaits its registration at the upstream's
// agent, for ForSeconds (at most an hour). PublicKey is the instance's
// current public key, as with parameters.
type AwaitingRequest struct {
	PublicKey  string `json:"public_key"`
	ForSeconds int    `json:"for_seconds"`
}

// handleTunnelAwaiting is PUT /v1/tunnels/{upstream}/awaiting (added in
// 1.9.0; an older instance answers 404 and is not told): while the
// controller says so, the instance sends no notification that the upstream
// waits for parameters (docs/reference.md, managed.alert_after).
func (a *App) handleTunnelAwaiting(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("upstream")
	_, l, ok := a.managedUpstream(w, r, name)
	if !ok {
		return
	}
	var req AwaitingRequest
	if !readManagedBody(w, r, l, &req) {
		return
	}
	if req.PublicKey == "" || req.ForSeconds <= 0 {
		writeAPIError(w, l, http.StatusBadRequest, managed.CodeBadRequest, i18n.M("app.params.awaiting_body"))
		return
	}
	if err := a.managed.Awaiting(name, req.PublicKey, time.Duration(req.ForSeconds)*time.Second, controllerFrom(r)); err != nil {
		var oe *managed.OfferError
		if !errors.As(err, &oe) {
			writeAPIError(w, l, http.StatusInternalServerError, "internal", i18n.ErrMessage(err))
			return
		}
		writeAPIError(w, l, oe.Status, oe.Code, oe.Msg)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Result string `json:"result"`
	}{"accepted"})
}

// decorateStatus adds the key source and the managed key state (texts in
// language l) to the upstreams.
func (a *App) decorateStatus(cfg *config.Config, ups []upstream.Status, l i18n.Lang) {
	byName := make(map[string]config.Upstream, len(cfg.Upstreams))
	for _, u := range cfg.Upstreams {
		byName[u.Name] = u
	}
	for i := range ups {
		u := byName[ups[i].Name]
		if !u.Managed() {
			ups[i].KeySource = config.KeySourceFile
			continue
		}
		ups[i].KeySource = config.KeySourceManaged
		if st := a.managed.Status(u.Name, l); st != nil {
			ups[i].Managed = st
		}
	}
}
