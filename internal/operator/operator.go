package operator

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/kube"
	"github.com/ifZenElse-team/watari/internal/metricnames"
)

// Options are the operator parameters (flags of `watari operator`).
type Options struct {
	// WatchNamespaces are the namespaces of the Egress objects; empty means
	// all of them (the default layout: the operator in its own namespace, the
	// objects anywhere).
	WatchNamespaces []string
	// OperatorNamespace is the operator's own namespace (Lease; the
	// controller's NetworkPolicy lets the operator pods of this namespace in).
	OperatorNamespace string
	// Image is the operator's own image: the image of the controller and the
	// default image of the instances.
	Image string
	// Version is the build version of the operator. With Image it makes the
	// configuration generation (configs.go), so that a rebuilt image under
	// the same tag still gets its own ConfigMaps.
	Version string
	// ControllerRole is the role the operator binds the controller of every
	// Egress to (a RoleBinding in the object's namespace); ControllerRoleKind
	// is ClusterRole (any namespace) or Role (it must exist in every watched
	// namespace). The operator may bind only this role (RBAC bind with
	// resourceNames).
	ControllerRole     string
	ControllerRoleKind string
	// NodesClusterRoleBinding is the ClusterRoleBinding for reading nodes
	// whose subjects the operator keeps equal to the controllers of the
	// Egress objects it sees ("": the controllers do not read nodes).
	NodesClusterRoleBinding string
	// ClusterName is the name of this Kubernetes cluster ([a-z0-9-]{1,20},
	// ValidClusterName) for the default peers cluster (defaultPeersCluster):
	// "<ClusterName>-<name>" (or "<ClusterName>-<namespace>-<name>") instead
	// of the same with the identifier the operator derives from the cluster
	// at the end. "": the identifier. An explicit spec.peers.cluster is taken
	// as is.
	ClusterName string
	// AllowUnsafeSecurityContext lifts the check of the security contexts an
	// Egress passes to the instance pods (unsafeSecurityContexts): privileged,
	// added capabilities and the like are then applied as written. Off by
	// default; the cluster administrator's decision (chart value
	// allowUnsafeSecurityContext).
	AllowUnsafeSecurityContext bool
	LeaseName                  string
	Identity                   string
	Listen                     string
	Resync                     time.Duration
	Workers                    int
	Log                        *slog.Logger
	// Lang is the operator language: condition and event messages,
	// status.message, and the default spec.language of the rendered configs.
	// "" means English.
	Lang i18n.Lang
	// StatusURL returns the URL of the controller's /status (tests); nil means
	// the Service in the cluster.
	StatusURL func(ns, name string) string
	Now       func() time.Time
}

// Operator is a running operator.
type Operator struct {
	opt  Options
	kc   *kube.Client
	http *http.Client
	log  *slog.Logger
	now  func() time.Time

	mu    sync.Mutex
	state map[string]*egState // ns/name
	// cache holds the Egress objects seen by the watch (ns/name): the
	// peers.cluster conflict check and the node-reader subjects are computed
	// from it. synced: the watch scopes ("" = all namespaces) listed at least
	// once by this leader.
	cache  map[string]*v1.Egress
	synced map[string]bool
	// nodesDirty: the set of cached objects changed since the node-reader
	// binding was last synced.
	nodesDirty bool

	// id is the identifier of the Kubernetes cluster in the default peers
	// cluster (resolveKubeID); idKnown: resolved, with or without a value.
	idMu    sync.Mutex
	id      string
	idKnown bool
	idAt    time.Time // the last attempt to read it

	queue   chan string
	pending map[string]bool
	running map[string]bool

	metrics *metrics
	ready   chan struct{}
	elector *kube.Elector

	// Readiness (probeReady): listed holds the watch scopes this replica has
	// listed at least once, listErr the last error of each scope not listed
	// yet (nil: not tried yet). They are this replica's own and do not depend
	// on leadership: resetTerm does not touch them, and once every scope is
	// listed the replica stays ready.
	readyMu sync.Mutex
	listed  map[string]bool
	listErr map[string]error
	// wait sleeps between readiness attempts (tests replace it).
	wait func(context.Context, time.Duration)
	// pendingHold: how long a pending rollout this replica stored is shown
	// at least (forwardRollout); tests set 0 unless they follow the clock.
	pendingHold time.Duration
}

// egState is what the operator remembers about an object between
// reconciliations (in memory only).
type egState struct {
	// uid: the object this state belongs to (bindUID); an object deleted
	// and created again under the same name starts with a new state.
	uid      string
	rep      *engineReport
	repErr   string
	ctlReady int32
	flags    map[string]bool
	// quietSince: since when the controller has not told the state (it is
	// unreachable or has just started); zero while it does.
	quietSince time.Time
	// restHash: the template hash of the last report at rest (idle or
	// done); "" before one or while the controller reports a rollout
	// (restState).
	restHash string
	// pendingTarget, pendingAt: the target of the rollout this replica
	// last stored as pending, and when (pendingSince).
	pendingTarget string
	pendingAt     time.Time
	// claim is the peers cluster this leader decided to apply for the object
	// (before its status shows it): the conflict check sees it at once.
	claim string
	// expected is the last number of instances the controller told
	// (expectedCopies); 0: none yet.
	expected int
	// secrets: when each generated Secret was last created or found to
	// exist (secretDue).
	secrets map[string]time.Time
	// startHeld: since when Ready events of a never-ready object have been
	// held back (holdStartEvent); zero: none held. startLoud: a held run
	// outlasted startQuietFor, the events are written as usual.
	startHeld time.Time
	startLoud bool
	// followFrom: since when the status has followed the controller closely
	// (followAfter): the object is not at its target and this is the last
	// time its status changed; zero while it is at its target.
	followFrom time.Time
	// previousSince: since when the reconciliation has waited for the
	// objects of a deleted Egress of the same name to be removed
	// (ownerResult); zero while it does not.
	previousSince time.Time
	// previousSeen: when this object first found a dependent of a deleted
	// Egress of the same name (zero: never); secretsMade: the generated
	// Secrets this object created itself (secretPrevious).
	previousSeen time.Time
	secretsMade  map[string]bool
}

type metrics struct {
	reg        *prometheus.Registry
	reconciles *prometheus.CounterVec
	objects    prometheus.Gauge
	leader     prometheus.Gauge
	build      *prometheus.GaugeVec
}

// New returns an operator.
func New(kc *kube.Client, opt Options) *Operator {
	if opt.Log == nil {
		opt.Log = slog.Default()
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.Resync == 0 {
		opt.Resync = 15 * time.Second
	}
	if opt.Workers == 0 {
		opt.Workers = 2
	}
	if opt.Lang == "" {
		opt.Lang = i18n.Default
	}
	if opt.ControllerRoleKind == "" {
		opt.ControllerRoleKind = "ClusterRole"
	}
	if img := canonicalImage(opt.Image, opt.Version); img != opt.Image {
		opt.Log.Info("the image tag is not the build version; the build version is used as the tag (the digest decides what runs)",
			"image", opt.Image, "as", img, "version", opt.Version)
		opt.Image = img
	}
	m := newMetrics(opt.Version)
	m.register(m.reg)
	return &Operator{opt: opt, kc: kc, log: opt.Log, now: opt.Now,
		http:  &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 5 * time.Second},
		state: map[string]*egState{}, cache: map[string]*v1.Egress{}, synced: map[string]bool{},
		queue: make(chan string, 1024), pending: map[string]bool{}, running: map[string]bool{},
		metrics: m, ready: make(chan struct{}),
		listed: map[string]bool{}, listErr: map[string]error{}, wait: sleep, pendingHold: pendingHold}
}

func newMetrics(version string) *metrics {
	m := &metrics{reg: prometheus.NewRegistry(),
		reconciles: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "watari_operator_reconciles_total", Help: "Reconciliations of Egress objects by result."}, []string{"result"}),
		objects:    prometheus.NewGauge(prometheus.GaugeOpts{Name: "watari_operator_egresses", Help: "Egress objects under management."}),
		leader:     prometheus.NewGauge(prometheus.GaugeOpts{Name: "watari_operator_leader", Help: "1 if this operator replica is the leader."}),
		build: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "watari_operator_build_info",
			Help: "The operator's build version (the value is always 1)."}, []string{"version"}),
	}
	m.build.WithLabelValues(version).Set(1)
	return m
}

func (m *metrics) register(reg prometheus.Registerer) {
	reg.MustRegister(m.reconciles, m.objects, m.leader, m.build, collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
}

// MetricNames returns the names of the metrics the operator registers (for
// the dashboard and alert tests), from the constructor New uses.
func MetricNames() []string {
	var r metricnames.Recorder
	newMetrics("").register(&r)
	return r.Names()
}

func key(ns, name string) string { return ns + "/" + name }

func (o *Operator) st(n names) *egState {
	o.mu.Lock()
	defer o.mu.Unlock()
	k := key(n.ns, n.egress)
	s := o.state[k]
	if s == nil {
		s = &egState{flags: map[string]bool{}}
		o.state[k] = s
	}
	return s
}

// bindUID ties the state of ns/name to the object with this UID: the state
// of a previous object of the same name (deleted and created again before
// the operator forgot it: its last report, held events, flags, the peers
// cluster claim) is dropped, never carried over to the new object.
func (o *Operator) bindUID(n names, uid string) {
	if uid == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	k := key(n.ns, n.egress)
	s := o.state[k]
	switch {
	case s == nil:
		o.state[k] = &egState{uid: uid, flags: map[string]bool{}}
	case s.uid == "":
		s.uid = uid
	case s.uid != uid:
		o.state[k] = &egState{uid: uid, flags: map[string]bool{}}
	}
}

func (o *Operator) forget(ns, name string) {
	o.mu.Lock()
	delete(o.state, key(ns, name))
	o.mu.Unlock()
}

// once reports true on the first call with this flag.
func (o *Operator) once(n names, f string) bool {
	s := o.st(n)
	o.mu.Lock()
	defer o.mu.Unlock()
	if s.flags[f] {
		return false
	}
	s.flags[f] = true
	return true
}

func (o *Operator) setReport(n names, rep *engineReport, err error) {
	s := o.st(n)
	o.mu.Lock()
	defer o.mu.Unlock()
	if err != nil {
		s.repErr = err.Error()
		s.rep = nil
		return
	}
	s.rep, s.repErr = rep, ""
}

func (o *Operator) report(n names) (*engineReport, string) {
	s := o.st(n)
	o.mu.Lock()
	defer o.mu.Unlock()
	return s.rep, s.repErr
}

// holdState reports whether the last known state of the object is to be
// kept: the controller does not tell the state (rep is nil or "just
// started") and has not for less than controllerQuietHold.
func (o *Operator) holdState(n names, rep *engineReport) bool {
	_, starting := rep.starting()
	s := o.st(n)
	now := o.now()
	o.mu.Lock()
	defer o.mu.Unlock()
	if rep != nil && !starting {
		s.quietSince = time.Time{}
		return false
	}
	if s.quietSince.IsZero() {
		s.quietSince = now
	}
	return now.Sub(s.quietSince) <= controllerQuietHold
}

// notePending records a stored status whose rollout is pending: when this
// replica first stored pending for its target.
func (o *Operator) notePending(n names, st *v1.EgressStatus) {
	if st.Rollout.Phase != controller.RolloutPending {
		return
	}
	s := o.st(n)
	o.mu.Lock()
	defer o.mu.Unlock()
	if s.pendingTarget != st.Rollout.Target || s.pendingAt.IsZero() {
		s.pendingTarget, s.pendingAt = st.Rollout.Target, o.now()
	}
}

// pendingSince is when this replica stored the pending rollout of the
// stored status (prev); zero when prev is not pending, or this replica has
// not stored it (another replica did, before it took over).
func (o *Operator) pendingSince(n names, prev *v1.EgressStatus) time.Time {
	if prev == nil || prev.Rollout.Phase != controller.RolloutPending || o.pendingHold <= 0 {
		return time.Time{}
	}
	s := o.st(n)
	o.mu.Lock()
	defer o.mu.Unlock()
	if s.pendingTarget != prev.Rollout.Target {
		return time.Time{}
	}
	return s.pendingAt
}

// restState records the template the controller reports its rollout at
// rest on (restHash) and returns what the operator knows of it: the report
// of this reconciliation or, when that does not tell (the controller is
// not reachable or has just started), the last one that did.
func (o *Operator) restState(n names, rep *engineReport) string {
	s := o.st(n)
	o.mu.Lock()
	defer o.mu.Unlock()
	if h, ok := restHash(rep); ok {
		s.restHash = h
	}
	return s.restHash
}

func (o *Operator) setCtlReady(n names, v int32) {
	s := o.st(n)
	o.mu.Lock()
	s.ctlReady = v
	o.mu.Unlock()
}

func (o *Operator) ctlReady(n names) int32 {
	s := o.st(n)
	o.mu.Lock()
	defer o.mu.Unlock()
	return s.ctlReady
}

// event writes a Kubernetes event about an Egress object: reason is a
// machine value (CamelCase), the message is rendered in the operator
// language. The log line carries the same event with the message in English.
func (o *Operator) event(ctx context.Context, eg *v1.Egress, typ, reason string, m i18n.Message) {
	o.eventText(ctx, eg, typ, reason, m.In(o.opt.Lang), m.In(i18n.EN))
}

func (o *Operator) eventText(ctx context.Context, eg *v1.Egress, typ, reason, text, logText string) {
	now := o.now().UTC().Format(time.RFC3339)
	ev := obj{"apiVersion": "v1", "kind": "Event",
		"metadata": obj{"generateName": eg.Metadata.Name + ".", "namespace": eg.Metadata.Namespace},
		"involvedObject": obj{"apiVersion": v1.APIVersion, "kind": v1.Kind, "name": eg.Metadata.Name,
			"namespace": eg.Metadata.Namespace, "uid": eg.Metadata.UID},
		"reason": reason, "message": truncate(text, 1024), "type": typ,
		"source": obj{"component": managedBy}, "firstTimestamp": now, "lastTimestamp": now, "count": 1,
		"reportingComponent": managedBy, "reportingInstance": o.opt.Identity}
	if err := o.kc.Create(ctx, kube.Path("", "v1", eg.Metadata.Namespace, "events", ""), ev, nil); err != nil {
		o.log.Debug("event not recorded", "error", err)
	}
	level := slog.LevelInfo
	if typ == "Warning" {
		level = slog.LevelWarn
	}
	o.log.Log(ctx, level, "event", "egress", eg.Metadata.Namespace+"/"+eg.Metadata.Name, "type", typ, "reason", reason, "message", logText)
}

// truncate cuts s to at most n bytes (an event message), with "..." at the
// end, at a rune boundary: a multi-byte character is never split into
// invalid UTF-8 (#121).
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n - 3
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

// Run runs until ctx is cancelled: the service port, leader election and, on
// the leader, watching and reconciling.
func (o *Operator) Run(ctx context.Context) error {
	srv := &http.Server{Addr: o.opt.Listen, Handler: o.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			o.log.Error("service port failed", "error", err)
		}
	}()
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	go o.probeReady(ctx)
	o.elector = &kube.Elector{Client: o.kc, Namespace: o.opt.OperatorNamespace, Name: o.opt.LeaseName, Identity: o.opt.Identity, Log: o.log}
	o.elector.Run(ctx, func(lctx context.Context) {
		o.metrics.leader.Set(1)
		defer o.metrics.leader.Set(0)
		o.lead(lctx)
	})
	return nil
}

// readyBackoffMax caps the pause between readiness attempts: a replica
// becomes ready at most this long (plus the requests) after the Egress kind
// can be listed in every watch scope.
const readyBackoffMax = 15 * time.Second

// probeReady makes the replica ready after the first successful list of the
// Egress kind in every watch scope: an operator that cannot work at all (the
// CRD is not installed, no permission to list) stays not ready, so
// `helm install --wait` and the Deployment status show it. Every replica
// probes, the leader or not, on its own (the leader's watch and its "listed"
// marks are not used). A scope once listed is not listed again; the others
// are retried with a backoff of 1 s doubling up to readyBackoffMax. Every
// scope that fails is logged once per change of its error; /readyz tells
// the same.
func (o *Operator) probeReady(ctx context.Context) {
	start := time.Now()
	backoff := time.Second
	said := map[string]string{} // scope -> the error last logged
	for ctx.Err() == nil {
		left := 0
		for _, scope := range o.scopes() {
			o.readyMu.Lock()
			done := o.listed[scope]
			o.readyMu.Unlock()
			if done {
				continue
			}
			var list struct {
				Kind string `json:"kind"`
			}
			err := o.kc.Request(ctx, http.MethodGet, kube.Path(v1.Group, v1.Version, scope, v1.Plural, ""), url.Values{"limit": {"1"}}, "", nil, &list)
			if ctx.Err() != nil {
				return
			}
			o.readyMu.Lock()
			if err == nil {
				o.listed[scope] = true
				delete(o.listErr, scope)
			} else {
				o.listErr[scope] = err
			}
			o.readyMu.Unlock()
			if err == nil {
				if _, failed := said[scope]; failed {
					o.log.Info("Egress objects listed in watch scope", "namespace", cmp.Or(scope, "*"))
				}
				continue
			}
			left++
			if said[scope] != err.Error() {
				said[scope] = err.Error()
				o.log.Warn("not ready: Egress objects of a watch scope cannot be listed (CRD not installed, or no permission yet?), will retry",
					"namespace", cmp.Or(scope, "*"), "error", err)
			}
		}
		if left == 0 {
			close(o.ready)
			o.log.Info("ready: Egress objects listed in every watch scope", "scopes", len(o.scopes()), "after", time.Since(start).Round(time.Millisecond).String())
			return
		}
		o.wait(ctx, backoff)
		backoff = min(backoff*2, readyBackoffMax)
	}
}

// notReady is the /readyz text of a replica that is not ready yet, in
// language l: every watch scope not listed yet with its last error.
func (o *Operator) notReady(l i18n.Lang) string {
	o.readyMu.Lock()
	defer o.readyMu.Unlock()
	var b strings.Builder
	for _, scope := range o.scopes() {
		if o.listed[scope] {
			continue
		}
		where := i18n.M("op.readyz.scope_all")
		if scope != "" {
			where = i18n.M("op.readyz.scope_ns", "namespace", scope)
		}
		if err := o.listErr[scope]; err != nil {
			b.WriteString(i18n.T(l, "op.readyz.not_listed", "scope", where, "error", err))
		} else {
			b.WriteString(i18n.T(l, "op.readyz.not_tried", "scope", where))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// Handler serves /healthz, /readyz and /metrics.
func (o *Operator) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-o.ready:
			_, _ = w.Write([]byte("ok\n"))
		default:
			l := i18n.FromRequest(r, o.opt.Lang)
			i18n.SetHeaders(w, l, false)
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(o.notReady(l)))
		}
	})
	mux.Handle("GET /metrics", promhttp.HandlerFor(o.metrics.reg, promhttp.HandlerOpts{}))
	return mux
}

// lead is the leader's work: watching Egress objects and reconciling them.
func (o *Operator) lead(ctx context.Context) {
	// The cluster identifier is read before the first object is reconciled
	// (every reconciliation makes sure of it again, so a failure here only
	// delays them).
	if err := o.resolveKubeID(ctx); err != nil && ctx.Err() == nil {
		o.log.Warn("cluster identifier not read yet, will retry", "error", err)
	}
	// Nothing of a previous leadership term is trusted: the workers start
	// with an empty cache and an empty queue.
	o.resetTerm()
	var wg sync.WaitGroup
	for range o.opt.Workers {
		wg.Go(func() { o.worker(ctx) })
	}
	for _, ns := range o.scopes() {
		wg.Go(func() { o.watch(ctx, ns) })
	}
	wg.Go(func() {
		t := time.NewTicker(o.opt.Resync)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				o.mu.Lock()
				keys := make([]string, 0, len(o.state))
				for k := range o.state {
					keys = append(keys, k)
				}
				o.metrics.objects.Set(float64(len(keys)))
				o.mu.Unlock()
				for _, k := range keys {
					o.enqueue(k)
				}
				o.mu.Lock()
				o.nodesDirty = true // also repairs manual edits of the binding
				o.mu.Unlock()
			}
		}
	})
	// The node-reader binding follows the set of objects within seconds: a new
	// controller can read nodes almost at once.
	wg.Go(func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				o.mu.Lock()
				dirty := o.nodesDirty
				o.nodesDirty = false
				o.mu.Unlock()
				if !dirty {
					continue
				}
				if err := o.syncNodeReaders(ctx); err != nil && ctx.Err() == nil {
					o.log.Warn("node reader binding not updated", "binding", o.opt.NodesClusterRoleBinding, "error", err)
					o.mu.Lock()
					o.nodesDirty = true
					o.mu.Unlock()
				}
			}
		}
	})
	wg.Wait()
}

// resetTerm forgets what a previous leadership term of this process knew
// about the set of objects: the cache and its "listed" marks (those of the
// leader's watch, not the readiness ones of probeReady), the queued
// keys and the peers clusters claimed in memory. Another replica led in
// between, so a decision (the peers cluster conflict check first of all)
// taken from them would be taken from stale data.
func (o *Operator) resetTerm() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.cache, o.synced = map[string]*v1.Egress{}, map[string]bool{}
	for {
		select {
		case <-o.queue:
			continue
		default:
		}
		break
	}
	clear(o.pending)
	for _, s := range o.state {
		s.claim = ""
	}
}

// scopes are the watch scopes: the namespaces, or "" for all of them.
func (o *Operator) scopes() []string {
	if len(o.opt.WatchNamespaces) == 0 {
		return []string{""}
	}
	return o.opt.WatchNamespaces
}

// cached updates the cache with an object from the watch (nil: deleted).
func (o *Operator) cached(k string, eg *v1.Egress) {
	o.mu.Lock()
	defer o.mu.Unlock()
	_, had := o.cache[k]
	if eg == nil {
		delete(o.cache, k)
	} else {
		o.cache[k] = eg
	}
	if had != (eg != nil) {
		o.nodesDirty = true
	}
}

// relisted replaces the cache of a scope with a fresh list.
func (o *Operator) relisted(scope string, items []v1.Egress) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for k, e := range o.cache {
		if scope == "" || e.Metadata.Namespace == scope {
			delete(o.cache, k)
		}
	}
	for i := range items {
		e := items[i]
		o.cache[key(e.Metadata.Namespace, e.Metadata.Name)] = &e
	}
	o.synced[scope] = true
	o.nodesDirty = true
}

// allSynced reports whether every watch scope has been listed.
func (o *Operator) allSynced() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, s := range o.scopes() {
		if !o.synced[s] {
			return false
		}
	}
	return true
}

// syncNodeReaders keeps the subjects of the node-reader ClusterRoleBinding
// equal to the controller ServiceAccounts of the Egress objects in the cache:
// an entry appears with the object and disappears with it (also when its
// namespace was deleted). Only a ServiceAccount whose controlling owner is
// that Egress (by UID) is bound: one of the same name made by someone else
// (ensureControllerRBAC refuses it) gets no node read. The binding is a
// single object of the chart, so objects with the same name in different
// namespaces do not clash (a subject is namespace + name). The operator may
// only get and update this binding (resourceNames) and bind only the
// node-reader role.
func (o *Operator) syncNodeReaders(ctx context.Context) error {
	crb := o.opt.NodesClusterRoleBinding
	if crb == "" || !o.allSynced() {
		return nil
	}
	o.mu.Lock()
	egs := make([]*v1.Egress, 0, len(o.cache))
	for _, e := range o.cache {
		egs = append(egs, e)
	}
	o.mu.Unlock()
	want := map[string]obj{}
	for _, e := range egs {
		n := names{ns: e.Metadata.Namespace, egress: e.Metadata.Name}
		var sa existing
		err := o.kc.Get(ctx, kube.Path("", "v1", n.ns, "serviceaccounts", n.controllerSA()), &sa)
		if kube.IsNotFound(err) {
			continue // not created yet: ensureControllerRBAC marks the binding dirty when it is
		}
		if err != nil {
			return err
		}
		if how, _ := ownedBy(&sa, e); how != ownMine {
			continue
		}
		want[n.ns+"/"+n.controllerSA()] = obj{"kind": "ServiceAccount", "name": n.controllerSA(), "namespace": n.ns}
	}
	path := kube.Path("rbac.authorization.k8s.io", "v1", "", "clusterrolebindings", crb)
	var cur struct {
		Metadata json.RawMessage `json:"metadata"`
		RoleRef  json.RawMessage `json:"roleRef"`
		Subjects []struct {
			Kind      string `json:"kind"`
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"subjects"`
	}
	if err := o.kc.Get(ctx, path, &cur); err != nil {
		return err
	}
	have := map[string]bool{}
	same := true
	for _, s := range cur.Subjects {
		k := s.Namespace + "/" + s.Name
		if s.Kind != "ServiceAccount" || want[k] == nil || have[k] {
			same = false
		}
		have[k] = true
	}
	if same && len(have) == len(want) {
		return nil
	}
	keys := slices.Sorted(maps.Keys(want))
	subjects := make([]obj, 0, len(keys))
	for _, k := range keys {
		subjects = append(subjects, want[k])
	}
	upd := obj{"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRoleBinding", "metadata": cur.Metadata, "roleRef": cur.RoleRef, "subjects": subjects}
	if err := o.kc.Request(ctx, http.MethodPut, path, nil, "", upd, nil); err != nil {
		return err
	}
	o.log.Info("node reader binding updated", "binding", crb, "subjects", len(subjects))
	return nil
}

func (o *Operator) enqueue(k string) {
	o.mu.Lock()
	if o.pending[k] {
		o.mu.Unlock()
		return
	}
	o.pending[k] = true
	o.mu.Unlock()
	select {
	case o.queue <- k:
	default:
		o.mu.Lock()
		delete(o.pending, k)
		o.mu.Unlock()
	}
}

func (o *Operator) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case k := <-o.queue:
			o.mu.Lock()
			delete(o.pending, k)
			if o.running[k] {
				o.mu.Unlock()
				time.AfterFunc(time.Second, func() {
					if ctx.Err() == nil {
						o.enqueue(k)
					}
				})
				continue
			}
			o.running[k] = true
			o.mu.Unlock()
			ns, name, _ := strings.Cut(k, "/")
			after, err := o.reconcile(ctx, ns, name)
			o.mu.Lock()
			delete(o.running, k)
			o.mu.Unlock()
			if err != nil {
				o.metrics.reconciles.WithLabelValues("error").Inc()
				if ctx.Err() == nil {
					o.log.Warn("reconcile failed", "egress", k, "error", err)
				}
				after = 5 * time.Second
			} else {
				o.metrics.reconciles.WithLabelValues("ok").Inc()
			}
			if after > 0 {
				time.AfterFunc(after, func() {
					if ctx.Err() == nil {
						o.enqueue(k)
					}
				})
			}
		}
	}
}

// watch lists and watches Egress objects of one scope (a namespace, or ""
// for all namespaces); every event queues the object and updates the cache.
func (o *Operator) watch(ctx context.Context, scope string) {
	coll := kube.Path(v1.Group, v1.Version, scope, v1.Plural, "")
	backoff := time.Second
	for ctx.Err() == nil {
		list, err := o.listEgresses(ctx, coll)
		if err != nil {
			o.log.Warn("listing Egress objects failed", "namespace", cmp.Or(scope, "*"), "error", err)
			sleep(ctx, backoff)
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		backoff = time.Second
		o.relisted(scope, list.Items)
		for _, e := range list.Items {
			o.st(names{ns: e.Metadata.Namespace, egress: e.Metadata.Name})
			o.enqueue(key(e.Metadata.Namespace, e.Metadata.Name))
		}
		rv := list.Metadata.ResourceVersion
		for ctx.Err() == nil {
			err := o.kc.Watch(ctx, coll, rv, 5*time.Minute, func(ev kube.Event) {
				var e v1.Egress
				if json.Unmarshal(ev.Object, &e) != nil {
					return
				}
				if e.Metadata.ResourceVersion != "" {
					rv = e.Metadata.ResourceVersion
				}
				if ev.Type == "BOOKMARK" {
					return
				}
				k := key(e.Metadata.Namespace, e.Metadata.Name)
				if ev.Type == "DELETED" {
					o.cached(k, nil)
				} else {
					o.cached(k, &e)
				}
				o.st(names{ns: e.Metadata.Namespace, egress: e.Metadata.Name})
				o.enqueue(k)
			})
			if err != nil {
				if !kube.IsGone(err) && ctx.Err() == nil {
					o.log.Warn("watching Egress objects interrupted", "namespace", cmp.Or(scope, "*"), "error", err)
					sleep(ctx, time.Second)
				}
				break // 410 and errors: list again
			}
		}
	}
}

// listPageSize is the limit of one page of the Egress list (limit and
// continue of the API server): a cluster with many objects is read in pages,
// not in one response (#121).
const listPageSize = 500

// listEgresses lists the Egress objects of a collection in pages. The pages
// are one consistent snapshot and its resourceVersion is where the watch
// starts. An expired continue token (410) restarts the list once without a
// limit, in one response, as client-go does.
func (o *Operator) listEgresses(ctx context.Context, coll string) (v1.EgressList, error) {
	var all v1.EgressList
	limit, cont := listPageSize, ""
	for {
		q := url.Values{}
		if limit > 0 {
			q.Set("limit", strconv.Itoa(limit))
		}
		if cont != "" {
			q.Set("continue", cont)
		}
		var page v1.EgressList
		if err := o.kc.Request(ctx, http.MethodGet, coll, q, "", nil, &page); err != nil {
			if cont != "" && limit > 0 && kube.IsGone(err) {
				all, limit, cont = v1.EgressList{}, 0, ""
				continue
			}
			return v1.EgressList{}, err
		}
		all.Items = append(all.Items, page.Items...)
		all.Metadata.ResourceVersion = page.Metadata.ResourceVersion
		if page.Metadata.Continue == "" || limit == 0 {
			return all, nil
		}
		cont = page.Metadata.Continue
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// Identity is the name of this operator replica (the pod name).
func Identity() string {
	if v := os.Getenv("POD_NAME"); v != "" {
		return v
	}
	h, _ := os.Hostname()
	return h
}
