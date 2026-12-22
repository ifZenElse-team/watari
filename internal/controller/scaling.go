package controller

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Scaling: managing the number of instances (the scaling block,
// docs/reference.md, "Scaling").
//
// The controller keeps the instances' StatefulSet at the desired size: fixed
// means exactly count (daemonset: the DaemonSet, fleet.go). It only changes
// spec.replicas through the scale subresource; instances are created and
// deleted, as always, by the Kubernetes StatefulSet controller (PDB,
// preStop: unchanged; the rollout is the controller's own, rollout.go).
// Observation: list + watch of the StatefulSet, its pods and the nodes.
//
// Safety rules: only the leader controller replica changes anything (and only
// if it is sure it is the leader: a DNS error on the replicas means no
// changes); scaling up at once; scaling down one instance at a time and only
// when all remaining instances have been ready longer than minReadySeconds,
// the verdict is not critical/unknown and the API data is fresh; at most once
// per change_interval (the time of the last change is also taken from the
// StatefulSet's managedFields: shared by both replicas and survives a
// restart); not during a rolling update and not until the previous change has
// converged. No block, no API access, manage: false: the number does not
// change, the instances keep working.
//
// change_interval damps changes that nobody asked for one by one: the
// capacity of the nodes (fixed with respect_capacity) and the steps of a
// scale-down. A person who edits the count in fixed mode
// has asked for exactly that change: its first step does not wait for the
// interval (the remaining steps of a scale-down do).

// Plan actions.
const (
	ScaleNone = "none"
	ScaleUp   = "scale_up"
	ScaleDown = "scale_down"
)

// Why the plan is not carried out (scaling.plan.blocked_by).
const (
	BlockDryRun        = "dry_run"               // manage: false
	BlockFollower      = "follower"              // this controller replica is a follower
	BlockLeaderUnknown = "leader_unknown"        // controller replicas not found (DNS): no changes
	BlockAPI           = "api_unavailable"       // the Kubernetes API is unavailable or the data is stale
	BlockForbidden     = "forbidden"             // no permission (401/403)
	BlockNoStatefulSet = "statefulset_not_found" // StatefulSet not found
	BlockRollout       = "rollout"               // the controller's rollout is in progress (instances not on updateRevision)
	BlockConverging    = "converging"            // the previous change has not converged yet
	BlockInterval      = "interval"              // change_interval has not passed
	BlockVerdict       = "verdict"               // verdict critical/unknown: no scaling down
	BlockNotReady      = "not_ready"             // the remaining instances are not ready
	BlockConfigWait    = "config_wait"           // the new configuration has not reached all controller replicas: waiting
)

// Who initiated a change (scaling.plan.initiator, actions[].initiator,
// planned.changes[].initiator).
const (
	InitConfig     = "config"     // a setting in the controller configuration (git)
	InitNode       = "node"       // a node: maintenance, gone, back
	InitRollout    = "rollout"    // a rollout
	InitManual     = "manual"     // spec.replicas changed by someone else than the controller
	InitController = "controller" // the controller itself (reshuffle)
)

// Node states for people (scaling.nodes[].state).
const (
	NodeEligible    = "eligible"
	NodeMaintenance = "maintenance"
	NodeNotReady    = "not_ready"
	NodeIneligible  = "ineligible"
	NodeAbsent      = "absent"
)

// Instance states by the API data (scaling.pods[].state).
const (
	PodReady         = "ready"         // ready (available: longer than minReadySeconds)
	PodStarting      = "starting"      // running, not ready yet
	PodUnschedulable = "unschedulable" // Pending: no suitable node
	PodPending       = "pending"       // Pending for another reason (image, volume...)
	PodTerminating   = "terminating"   // being deleted
	PodStuck         = "stuck"         // being deleted while its node is unavailable: the StatefulSet will not recreate it by itself
	PodFailed        = "failed"
	PodMissing       = "missing" // should exist by spec.replicas, no pod
)

const (
	maxScaleEvents = 20
)

type scaleMetrics struct {
	actions   *prometheus.CounterVec
	apiErrors *prometheus.CounterVec
}

type scaler struct {
	c *Controller
	m scaleMetrics

	base   context.Context
	stopFn context.CancelFunc
	kick   chan struct{}

	mu      sync.Mutex
	enabled bool
	key     string // the access settings the lists were started for
	ns      string
	kc      *kubeClient
	kcErr   error
	// kcBackoff and kcRetryAt: the pause after a failed attempt to create the
	// API client and when the next one is due.
	kcBackoff time.Duration
	kcRetryAt time.Time
	// listsSince: when the lists were started for the current access
	// settings (zero: not started); until they are read the state is not
	// known yet (listsStarting).
	listsSince time.Time
	listStop   context.CancelFunc
	sts        *reflector[kStatefulSet]
	pods       *reflector[kPod]
	podsSel    string
	podsStop   context.CancelFunc
	nodes      *reflector[kNode]
	nodeStop   context.CancelFunc
	ds         *reflector[kDaemonSet]
	dsName     string
	tracks     map[string]*nodeTrack
	tracked    bool // node grace tracking has started (the first list is taken without grace)
	// ctlPods: the controller's own pods (scaling.controller_selector), for
	// the ConfigMaps they mount (configMounts).
	ctlPods *reflector[kPod]

	lead       leadership
	leadAt     time.Time
	plan       scalePlan
	evalAt     time.Time
	actions    []ScalingAction // newest first
	ownChange  time.Time
	lastLogged string // the last reason for inaction written to the log

	// countSeen, countKnown, countAt: the fixed count of the configuration
	// and when this replica saw it change (a person edited it).
	countSeen  int
	countKnown bool
	countAt    time.Time

	pl plannedTracker // planned operations (planned.go)

	health healthSnap // instance health by the last report
	// healthyPods: pod UIDs whose instance has been ready since the pod
	// was created (noteHealthyLocked).
	healthyPods map[string]bool
	dsChangeAt  time.Time // the last DaemonSet change by this replica
	dsErrAt     time.Time // the last failed attempt to change the DaemonSet (backoff)
	dsErr       error
	ro          rolloutMemory // rollout: phases and history (the leader's memory)
	switchSince time.Time     // a mode switch has been in progress since then
	switchKey   string
}

func newScaler(c *Controller) *scaler {
	ctx, cancel := context.WithCancel(context.Background())
	return &scaler{c: c, base: ctx, stopFn: cancel, kick: make(chan struct{}, 1),
		tracks: map[string]*nodeTrack{}, pl: newPlannedTracker(), ro: newRolloutMemory(),
		m: scaleMetrics{
			actions: prometheus.NewCounterVec(prometheus.CounterOpts{
				Name: "watari_controller_scaling_actions_total",
				Help: "Changes of the number of instances: action=scale_up|scale_down, result=ok|error.",
			}, []string{"action", "result"}),
			apiErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
				Name: "watari_controller_scaling_api_errors_total",
				Help: "Kubernetes API errors by list: resource=statefulset|pods|nodes|scale.",
			}, []string{"resource"}),
		}}
}

func (s *scaler) registerMetrics(reg prometheus.Registerer) {
	reg.MustRegister(s.m.actions, s.m.apiErrors)
}

// stop stops the lists (Shutdown).
func (s *scaler) stop() { s.stopFn() }

// run evaluates after changes in the API (at most once a second) and once
// per poll.interval.
func (s *scaler) run(ctx context.Context) {
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			s.stop()
			return
		case <-t.C:
		case <-s.kick:
			select {
			case <-ctx.Done():
				s.stop()
				return
			case <-time.After(time.Second):
			}
		}
		s.step(ctx)
		cfg := s.c.cfg.Load()
		next := cfg.Poll.Interval.D()
		if cfg.Scaling == nil {
			next = cfg.Reload.Interval.D()
		}
		t.Reset(next)
	}
}

func (s *scaler) poke() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// namespaceOf is the StatefulSet's namespace: from the settings, else the
// ServiceAccount's, else watari.
func namespaceOf(k KubeAPI) string {
	if k.Namespace != "" {
		return k.Namespace
	}
	if b, err := os.ReadFile(saNamespaceFile); err == nil {
		if ns := strings.TrimSpace(string(b)); nameRe.MatchString(ns) {
			return ns
		}
	}
	return "watari"
}

func accessKey(sc *Scaling) string {
	k := sc.Kubernetes
	return strings.Join([]string{k.Server, namespaceOf(k), k.tokenFile(), k.caFile(), k.RequestTimeout.D().String(), sc.StatefulSet, sc.DaemonSet,
		watchLife(k.StaleAfter.D()).String(), selectorString(kLabelSelector{MatchLabels: sc.ControllerSelector})}, "|")
}

// ensure makes sure the lists run for the current settings (under s.mu).
func (s *scaler) ensure(sc *Scaling) {
	key := accessKey(sc)
	// A client that could not be made (the CA file not there yet, for
	// example) is tried again with a growing pause, not only when the
	// settings change.
	retry := s.kc == nil && s.kcErr != nil && !s.c.now().Before(s.kcRetryAt)
	if key != s.key || retry {
		if key != s.key {
			s.kcBackoff = 0
		}
		s.stopListsLocked()
		s.key, s.ns = key, namespaceOf(sc.Kubernetes)
		kc, err := newKubeClient(sc.Kubernetes)
		if err != nil {
			if s.kcBackoff == 0 {
				s.c.log.Warn("scaling: Kubernetes API unavailable, will retry", "error", err)
			}
			s.kcErr = err
			s.kcBackoff = min(max(2*s.kcBackoff, kubeClientRetryMin), kubeClientRetryMax)
			s.kcRetryAt = s.c.now().Add(s.kcBackoff)
			return
		}
		if s.kcBackoff > 0 {
			s.c.log.Info("scaling: Kubernetes API client created")
		}
		s.kc, s.kcErr, s.kcBackoff = kc, nil, 0
		s.listsSince = s.c.now()
		life := watchLife(sc.Kubernetes.StaleAfter.D())
		ctx, cancel := context.WithCancel(s.base)
		s.listStop = cancel
		q := url.Values{"fieldSelector": {"metadata.name=" + sc.StatefulSet}}
		s.sts = newReflector[kStatefulSet]("statefulset", "/apis/apps/v1/namespaces/"+s.ns+"/statefulsets", q, kc, s.c.now,
			func(o *kStatefulSet) string { return o.Metadata.Name }, func(o *kStatefulSet) string { return o.Metadata.ResourceVersion })
		s.sts.watchFor = life
		hookOf(s, s.sts)
		go s.sts.run(ctx)
		// The instances' DaemonSet, in both modes: in daemonset the controller
		// runs it, in fixed it removes one left over after a switch. Without
		// the list daemonsets permission fixed mode works as before.
		s.dsName = sc.DaemonSet
		dq := url.Values{"fieldSelector": {"metadata.name=" + sc.DaemonSet}}
		s.ds = newReflector[kDaemonSet]("daemonset", "/apis/apps/v1/namespaces/"+s.ns+"/daemonsets", dq, kc, s.c.now,
			func(o *kDaemonSet) string { return o.Metadata.Name }, func(o *kDaemonSet) string { return o.Metadata.ResourceVersion })
		s.ds.watchFor = life
		hookOf(s, s.ds)
		go s.ds.run(ctx)
		// The controller's own pods: which ConfigMaps they mount.
		if sel := selectorString(kLabelSelector{MatchLabels: sc.ControllerSelector}); sel != "" {
			s.ctlPods = newReflector[kPod]("controller-pods", "/api/v1/namespaces/"+s.ns+"/pods", url.Values{"labelSelector": {sel}}, kc, s.c.now,
				func(o *kPod) string { return o.Metadata.Name }, func(o *kPod) string { return o.Metadata.ResourceVersion })
			s.ctlPods.watchFor = life
			hookOf(s, s.ctlPods)
			go s.ctlPods.run(ctx)
		}
	}
	if s.kc == nil {
		return
	}
	// Pods: by the StatefulSet's selector (known after its list).
	if items, st := s.sts.snapshot(); st.synced && len(items) == 1 {
		sel := selectorString(items[0].Spec.Selector)
		if sel != "" && sel != s.podsSel {
			if s.podsStop != nil {
				s.podsStop()
			}
			ctx, cancel := context.WithCancel(s.base)
			s.podsStop, s.podsSel = cancel, sel
			s.pods = newReflector[kPod]("pods", "/api/v1/namespaces/"+s.ns+"/pods", url.Values{"labelSelector": {sel}}, s.kc, s.c.now,
				func(o *kPod) string { return o.Metadata.Name }, func(o *kPod) string { return o.Metadata.ResourceVersion })
			s.pods.watchFor = watchLife(sc.Kubernetes.StaleAfter.D())
			hookOf(s, s.pods)
			go s.pods.run(ctx)
		}
	}
	// Nodes, in all modes: daemonset places the instances on them, fixed
	// computes the capacity (respect_capacity) and the nodes under
	// maintenance.
	// In fixed without the list nodes permission everything works as before:
	// capacity and maintenance are unknown.
	if s.nodes == nil {
		ctx, cancel := context.WithCancel(s.base)
		s.nodeStop = cancel
		s.nodes = newReflector[kNode]("nodes", "/api/v1/nodes", nil, s.kc, s.c.now,
			func(o *kNode) string { return o.Metadata.Name }, func(o *kNode) string { return o.Metadata.ResourceVersion })
		s.nodes.watchFor = watchLife(sc.Kubernetes.StaleAfter.D())
		hookOf(s, s.nodes)
		go s.nodes.run(ctx)
	}
}

func hookOf[T any](s *scaler, r *reflector[T]) {
	r.onChange = s.poke
	r.onOK = func(name string) {
		s.c.log.Info("scaling: Kubernetes API responds again", "resource", name)
	}
	r.onErr = func(name string, err error, first bool) {
		s.m.apiErrors.WithLabelValues(name).Inc()
		if first {
			s.c.log.Warn("scaling: Kubernetes API error", "resource", name, "error", err, "forbidden", isForbidden(err))
		}
	}
}

// Pauses between attempts to create the Kubernetes API client.
const (
	kubeClientRetryMin = 2 * time.Second
	kubeClientRetryMax = time.Minute
)

func (s *scaler) stopListsLocked() {
	for _, f := range []context.CancelFunc{s.listStop, s.podsStop, s.nodeStop} {
		if f != nil {
			f()
		}
	}
	s.listStop, s.podsStop, s.nodeStop = nil, nil, nil
	s.sts, s.pods, s.ctlPods, s.nodes, s.ds, s.kc, s.kcErr, s.key, s.podsSel = nil, nil, nil, nil, nil, nil, nil, "", ""
	s.tracks, s.tracked = map[string]*nodeTrack{}, false
}

// scaleInput is the snapshot the plan is computed from.
type scaleInput struct {
	now     time.Time
	sc      *Scaling
	kcErr   error
	stsList []kStatefulSet
	stsSt   refState
	pods    []kPod
	podsSt  refState
	podsOn  bool // the pod list is running
	nodes   []kNode
	nodesSt refState
	tracks  map[string]nodeTrack
	verdict string
	own     time.Time // the last change by this replica
	ns      string
	// countAt: when this replica saw the fixed count change (zero: not since
	// it started).
	countAt time.Time

	dsList     []kDaemonSet
	dsSt       refState
	dsOn       bool      // the DaemonSet list is running
	dsChangeAt time.Time // the last DaemonSet change by this replica (shrinking one at a time)
	dsErrAt    time.Time // the last failed attempt to change the DaemonSet
	dsErr      error
	health     healthSnap // instance health by the last report
	ro         Rollout
	roMem      rolloutMemView
}

// scalePlan is the evaluation: desired, actual, what to do and why it is not
// done. Human-readable texts are Messages: the report renders them in the
// reader's language.
type scalePlan struct {
	Desired int
	// DesiredKnown: the plan has been evaluated (the zero plan has not).
	DesiredKnown  bool
	DesiredSource string // count | daemonset
	// DesiredMsg — how the desired count was obtained. Set it with
	// setDesired, read it with desired().
	DesiredMsg i18n.Message
	Eligible   []string
	// eligibleN — the nodes that could take an instance now, in every mode
	// (fixed mode does not use Eligible); eligibleKnown — the nodes are
	// known. The slot limit of the registration counts them (RegisterSlots).
	eligibleN     int
	eligibleKnown bool

	// Capacity (fixed, respect_capacity): count is requested, but fewer nodes
	// can take an instance under "one instance per node".
	Requested     int
	CapacityKnown bool
	Capacity      int
	CapacityNodes []string
	CapacityMsg   i18n.Message // why capacity is not taken into account (no nodes, no anti-affinity...)
	OnePerNode    bool         // pod template: required podAntiAffinity on hostname

	// Cause, Initiator: why the change is needed and who initiated it.
	Cause     i18n.Message
	Initiator string
	// ByCount: the change is what the fixed count asks for (not the capacity
	// of the nodes, not a mode switch).
	ByCount bool
	// Manual: ByCount, and the count was edited after the previous change:
	// change_interval does not apply.
	Manual bool
	// ConfigWait: waiting for the other controller replica (or the wait has
	// expired).
	ConfigWait i18n.Message

	StatefulSet *kStatefulSet
	Current     int
	Rollout     bool
	RolloutMsg  i18n.Message // the rolling update in progress, in words

	Action      string
	From, To    int
	Reason      i18n.Message
	Replacement bool
	Blocked     string
	BlockedText i18n.Message
	NextAllowed time.Time
	LastChange  time.Time

	Pods          []ScalingPod
	Nodes         []ScalingNode
	Unschedulable []string
	Stuck         []string

	APIError  error
	Forbidden bool
	NodesOK   bool

	// DaemonSet and mode switch (fleet.go), rollout (rollout.go).
	DS            dsView
	DSAction      dsAction
	Switch        switchPlan
	TargetVersion string // version of the StatefulSet template (image tag)
	TargetImage   string
	TargetHash    string
	TargetBuild   string // the build of the template's image (AnnVersion; "" not known)
	RO            rolloutPlan
}

// setDesired, setCapacity and setRollout set the texts of the plan;
// desired, capacity and rolloutText read them (the zero Message: not set).
func (p *scalePlan) setDesired(m i18n.Message)  { p.DesiredMsg = m }
func (p *scalePlan) setCapacity(m i18n.Message) { p.CapacityMsg = m }
func (p *scalePlan) setRollout(m i18n.Message)  { p.RolloutMsg = m }

func (p *scalePlan) desired() i18n.Message     { return p.DesiredMsg }
func (p *scalePlan) capacity() i18n.Message    { return p.CapacityMsg }
func (p *scalePlan) rolloutText() i18n.Message { return p.RolloutMsg }

// block records why the plan is not carried out; the first reason wins.
func (p *scalePlan) block(code string, text i18n.Message) {
	if p.Blocked == "" {
		p.Blocked, p.BlockedText = code, text
	}
}

// errSuffixMsg is ": <error>" rendered in the reader's language; the zero
// Message (renders as "") for nil.
func errSuffixMsg(err error) i18n.Message {
	if err == nil {
		return i18n.Message{}
	}
	return i18n.M("scaling.err_suffix", "error", err)
}

// msgList renders messages joined by sep in the reader's language (a
// parameter value).
type msgList struct {
	sep   string
	items []i18n.Message
}

func (m msgList) Localize(l i18n.Lang) string { return i18n.Join(l, m.items, m.sep) }

func (m msgList) String() string { return m.Localize(i18n.Default) }

// ordinal is the instance number from the pod name (<statefulset>-N); -1:
// not an instance.
func ordinal(prefix, name string) int {
	rest, ok := strings.CutPrefix(name, prefix+"-")
	if !ok || rest == "" || (len(rest) > 1 && rest[0] == '0') {
		return -1
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n < 0 {
		return -1
	}
	return n
}

// decide is the pure evaluation of the plan from a snapshot (tested
// separately).
func decide(in scaleInput) (p scalePlan) {
	sc := in.sc
	stale := sc.Kubernetes.StaleAfter.D()
	p = scalePlan{Action: ScaleNone, Pods: []ScalingPod{}, Nodes: []ScalingNode{}, Eligible: []string{}}
	// DaemonSet, mode switch and rollout: after the StatefulSet's number of
	// instances is computed, whatever its outcome.
	defer func() {
		decideDS(&p, in)
		p.Switch = switchOf(&p, in)
		p.RO = decideRollout(in, &p)
		if p.Action == ScaleUp && p.StatefulSet != nil && p.Current == 0 && p.DS.Ours && sc.Mode != ScaleDaemonSet {
			if len(p.DS.Outdated) > 0 {
				p.block(BlockRollout, i18n.M("scaling.block.ds_rollout_first"))
			}
			if c := antiAffinityConflict(p.StatefulSet); !c.IsZero() && len(p.DS.Pods) > 0 {
				p.block(BlockAffinity, c)
			}
		}
	}()

	// API access and the StatefulSet.
	// The first error of the lists, but a refusal (401/403) of any of them
	// wins over a passing error of another: a StatefulSet watch that is
	// reconnecting must not hide that pods may not be read (the plan would
	// go ahead and the refusal would not be shown).
	lists := []refState{in.stsSt, in.podsSt}
	if in.kcErr != nil {
		p.APIError = in.kcErr
	} else {
		for _, st := range lists {
			if st.err != nil && (p.APIError == nil || st.forbidden && !p.Forbidden) {
				p.APIError, p.Forbidden = st.err, st.forbidden
			}
		}
	}
	var sts *kStatefulSet
	if in.stsSt.synced && len(in.stsList) == 1 {
		sts = &in.stsList[0]
		p.StatefulSet = sts
		p.Current = sts.replicas()
		p.TargetHash = templateHash(sts.Spec.Template.Raw)
		if c, ok := mainContainer(sts.Spec.Template.Spec.Containers); ok {
			p.TargetImage = c.Image
		}
		p.TargetBuild = sts.Spec.Template.Metadata.Annotations[AnnVersion]
		p.TargetVersion = targetVersion(p.TargetImage, p.TargetHash, p.TargetBuild)
	}

	// Desired.
	switch sc.Mode {
	case ScaleFixed:
		p.Desired, p.DesiredKnown, p.DesiredSource = sc.Count, true, "count"
		p.setDesired(i18n.M("scaling.desired.count", "setting", sc.setting("count"), "count", sc.Count))
		p.Requested = sc.Count
		if in.nodesSt.synced {
			var el []string
			p.Nodes, el = nodesView(in)
			p.eligibleN, p.eligibleKnown = len(el), true
		}
		fixedCapacity(&p, in, sts)
	case ScaleDaemonSet:
		p.Desired, p.DesiredKnown, p.DesiredSource = 0, true, "daemonset"
		p.setDesired(i18n.M("scaling.desired.daemonset", "daemonset", sc.DaemonSet))
		p.NodesOK = in.nodesSt.synced
		if in.nodesSt.synced {
			p.Nodes, _ = nodesView(in)
		}
	}

	// Instances by the API data.
	podsFresh := in.podsOn && in.podsSt.fresh(in.now, stale)
	if sts != nil {
		p.Pods, p.Unschedulable, p.Stuck = podsView(in, sts, p.Nodes)
		for i := range p.Pods {
			pd := &p.Pods[i]
			pd.OnTarget = pd.State != PodMissing && pd.Revision == sts.Status.UpdateRevision && sts.Status.UpdateRevision != ""
			if pd.OnTarget {
				pd.Version = p.TargetVersion
			} else if pd.Revision != "" {
				pd.Version = labelRevision + pd.Revision
			}
		}
		p.DS = buildDSView(in, sts, &p)
		if sc.Mode == ScaleDaemonSet {
			dsNodesView(&p)
		}
		if p.Nodes != nil {
			for i := range p.Nodes {
				for _, pd := range p.Pods {
					if pd.Node == p.Nodes[i].Name && pd.State != PodMissing {
						p.Nodes[i].Instances = append(p.Nodes[i].Instances, pd.Name)
					}
				}
				for _, pd := range p.DS.Copies {
					if pd.Node == p.Nodes[i].Name && pd.State != PodMissing {
						p.Nodes[i].Instances = append(p.Nodes[i].Instances, pd.Instance)
					}
				}
			}
		}
		var rt i18n.Message
		p.Rollout, rt = rolloutOf(sts, p.Pods)
		p.setRollout(rt)
		for _, mf := range sts.Metadata.ManagedFields {
			if mf.Manager == fieldManager && mf.Subresource == "scale" && mf.Time != nil && mf.Time.After(p.LastChange) {
				p.LastChange = *mf.Time
			}
		}
	}
	if in.own.After(p.LastChange) {
		p.LastChange = in.own
	}

	// What to do.
	switch {
	case p.APIError != nil && p.Forbidden:
		p.block(BlockForbidden, i18n.M("scaling.block.forbidden", "error", p.APIError))
	case in.kcErr != nil:
		p.block(BlockAPI, i18n.M("scaling.block.api_unavailable", "error", in.kcErr))
	case !in.stsSt.synced:
		p.block(BlockAPI, i18n.M("scaling.block.sts_not_read", "err", errSuffixMsg(in.stsSt.err)))
	case sts == nil:
		p.block(BlockNoStatefulSet, i18n.M("scaling.block.sts_not_found", "name", sc.StatefulSet))
	case !in.stsSt.fresh(in.now, stale):
		p.block(BlockAPI, i18n.M("scaling.block.sts_stale", "err", errSuffixMsg(in.stsSt.err)))
	}
	if sts == nil {
		p.Reason = i18n.M("scaling.reason.current_unknown")
		return p
	}
	p.From = p.Current
	if sc.Mode == ScaleDaemonSet {
		decideDaemonSetTarget(&p, in, sts, podsFresh)
		if p.Action != ScaleNone && !sc.Manage {
			p.block(BlockDryRun, i18n.M("scaling.block.dry_run", "setting", sc.setting("manage")))
		}
		if p.Action == ScaleNone {
			p.Blocked, p.BlockedText = "", i18n.Message{}
		}
		return p
	}
	switch {
	case p.Desired == p.Current:
		p.Reason = i18n.M("scaling.reason.matches", "n", p.Current)
		p.Blocked, p.BlockedText = "", i18n.Message{} // nothing to do, and nothing in the way
		return p
	case p.Desired > p.Current:
		p.Action, p.To = ScaleUp, p.Desired
		p.Reason = i18n.M("scaling.reason.up", "from", p.Current, "to", p.Desired, "desired", p.desired())
	default:
		// Scaling down one instance at a time: each next one after the
		// interval and a readiness check of the remaining ones.
		p.Action, p.To = ScaleDown, p.Current-1
		p.Reason = i18n.M("scaling.reason.down", "from", p.Current, "to", p.To, "desired", p.Desired, "desired_text", p.desired())
	}
	p.Cause, p.Initiator = causeOf(in, &p)

	gen := sts.Metadata.Generation != 0 && sts.Status.ObservedGeneration < sts.Metadata.Generation
	extra := []string{}
	for _, pd := range p.Pods {
		if pd.Ordinal >= p.Current && pd.State != PodMissing {
			extra = append(extra, pd.Name)
		}
	}
	switch {
	case p.Rollout:
		p.block(BlockRollout, i18n.M("scaling.block.rollout", "rollout", p.rolloutText()))
	case gen:
		p.block(BlockConverging, convergingGen(sts))
	case int(sts.Status.Replicas) != p.Current || len(extra) > 0:
		p.block(BlockConverging, notConverged(p.Current, int(sts.Status.Replicas), extra))
	}
	// A count edited by a person after the previous change is acted on
	// without change_interval (see the top of the file).
	p.Manual = p.ByCount && !p.LastChange.IsZero() && in.countAt.After(p.LastChange)
	if !p.LastChange.IsZero() && !p.Manual {
		p.NextAllowed = p.LastChange.Add(sc.ChangeInterval.D())
		if in.now.Before(p.NextAllowed) {
			p.block(BlockInterval, intervalText(in.now.Sub(p.LastChange), p.NextAllowed.Sub(in.now), sc.ChangeInterval.D()))
		}
	}
	if p.Action == ScaleDown {
		decideDown(&p, in, podsFresh)
	}
	if !sc.Manage {
		p.block(BlockDryRun, i18n.M("scaling.block.dry_run", "setting", sc.setting("manage")))
	}
	return p
}

// convergingGen: the StatefulSet controller has not processed the change yet.
func convergingGen(sts *kStatefulSet) i18n.Message {
	return i18n.M("scaling.block.generation", "generation", sts.Metadata.Generation, "observed", sts.Status.ObservedGeneration)
}

// notConverged: the previous change has not converged (spec vs pods, pods
// beyond spec not deleted yet).
func notConverged(spec, pods int, extra []string) i18n.Message {
	if len(extra) > 0 {
		return i18n.M("scaling.block.not_converged_extra", "spec", spec, "pods", pods, "extra", strings.Join(extra, ", "))
	}
	return i18n.M("scaling.block.not_converged", "spec", spec, "pods", pods)
}

// intervalText: change_interval has not passed since the previous change.
func intervalText(ago, next, interval time.Duration) i18n.Message {
	return i18n.M("scaling.block.interval", "ago", i18n.Age(ago), "next", i18n.Age(next), "interval", i18n.Age(interval))
}

// decideDown checks the conditions for scaling down: verdict, data
// freshness, readiness of the remaining instances.
func decideDown(p *scalePlan, in scaleInput, podsFresh bool) {
	sc := in.sc
	switch {
	case in.verdict == VerdictCritical || in.verdict == VerdictUnknown || in.verdict == "":
		p.block(BlockVerdict, i18n.M("scaling.block.verdict_down", "verdict", cmp.Or(in.verdict, VerdictUnknown)))
	case !podsFresh:
		p.block(BlockAPI, i18n.M("scaling.block.pods_stale_down", "err", errSuffixMsg(in.podsSt.err)))
	}
	var bad []i18n.Message
	var waiting []string
	readyLeft := 0
	byOrd := map[int]ScalingPod{}
	for _, pd := range p.Pods {
		byOrd[pd.Ordinal] = pd
	}
	for i := range p.To {
		pd, ok := byOrd[i]
		name := fmt.Sprintf("%s-%d", sc.StatefulSet, i)
		switch {
		case !ok || pd.State == PodMissing:
			bad = append(bad, i18n.M("scaling.remaining.missing", "name", name))
		case pd.State == PodReady && pd.Available:
			readyLeft++
		case pd.State == PodUnschedulable:
			waiting = append(waiting, name)
		default:
			bad = append(bad, i18n.M("scaling.remaining.status", "name", name, "status", pd.status))
		}
	}
	removed := byOrd[p.To]
	removedUseful := removed.State == PodReady
	switch {
	case len(bad) > 0:
		p.block(BlockNotReady, i18n.M("scaling.block.not_ready", "list", msgList{"; ", bad}))
	case readyLeft == 0:
		p.block(BlockNotReady, i18n.M("scaling.block.none_ready_left"))
	case len(waiting) > 0:
		p.Replacement = removedUseful
		if removedUseful {
			p.Reason = i18n.M("scaling.reason.with_replacement", "reason", p.Reason, "removed", removed.Name, "node", removed.Node,
				"waiting", strings.Join(waiting, ", "))
		}
	}
}

// rolloutOf tells whether the controller's rollout of the StatefulSet is in
// progress: there are instances not on updateRevision (Kubernetes does not
// advance currentRevision with OnDelete). Only with OnDelete: the
// controller does not run rollouts with any other update strategy (the
// previous scheme with RollingUpdate and partition was removed; that is a
// configuration problem, rollout.go), so nothing waits for one.
func rolloutOf(s *kStatefulSet, pods []ScalingPod) (bool, i18n.Message) {
	st := s.Status
	if s.Spec.UpdateStrategy.Type != "OnDelete" || st.UpdateRevision == "" {
		return false, i18n.Message{}
	}
	old, n := 0, 0
	for _, pd := range pods {
		if pd.State == PodMissing {
			continue
		}
		n++
		if pd.Revision != st.UpdateRevision {
			old++
		}
	}
	if old == 0 {
		return false, i18n.Message{}
	}
	return true, i18n.M("scaling.rollout.updated", "updated", n-old, "total", n)
}

// nodesView returns the nodes with the eligibility taken into account (after
// the grace period) and the reasons.
func nodesView(in scaleInput) ([]ScalingNode, []string) {
	out := []ScalingNode{}
	eligible := []string{}
	present := map[string]*kNode{}
	for i := range in.nodes {
		present[in.nodes[i].Metadata.Name] = &in.nodes[i]
	}
	for _, name := range sortedKeysOf(in.tracks) {
		tr := in.tracks[name]
		n := ScalingNode{Name: name, Eligible: tr.effective, EligibleNow: tr.raw, reasons: slices.Clone(tr.reasons),
			Present: tr.present, Instances: []string{}}
		if at := tr.changeAt(in.sc.NodeGrace.D()); at != nil {
			n.ChangeAt = ptrTime(*at)
		}
		if kn := present[name]; kn != nil {
			for _, c := range kn.Status.Conditions {
				if c.Type == "Ready" {
					n.Ready = c.Status == "True"
				}
			}
			n.Schedulable = !kn.Spec.Unschedulable
		}
		n.Capable = tr.capable && tr.present
		switch {
		case !tr.present:
			n.State, n.status = NodeAbsent, i18n.M("scaling.node.absent")
		case tr.maint && tr.closed:
			n.State, n.status, n.closed = NodeMaintenance, i18n.M("scaling.node.state.closed"), true
		case tr.maint:
			n.State, n.status = NodeMaintenance, i18n.M("scaling.node.state.maintenance")
		case tr.raw:
			n.State, n.status = NodeEligible, i18n.M("scaling.node.state.eligible")
		case !tr.ready && tr.capable:
			n.State, n.status = NodeNotReady, i18n.M("scaling.node.state.not_ready")
		default:
			n.State, n.status = NodeIneligible, i18n.M("scaling.node.state.ineligible")
		}
		if tr.raw != tr.effective && n.ChangeAt != nil {
			n.status = i18n.M("scaling.node.state.grace", "state", n.status, "at", fmtUTC(*n.ChangeAt))
		}
		if tr.effective {
			eligible = append(eligible, name)
		}
		out = append(out, n)
	}
	return out, eligible
}

// podsView returns the StatefulSet's instances by the API data (and the
// missing ones by spec.replicas).
func podsView(in scaleInput, sts *kStatefulSet, nodes []ScalingNode) ([]ScalingPod, []string, []string) {
	prefix := in.sc.StatefulSet
	out := []ScalingPod{}
	var unsched, stuck []string
	have := map[int]bool{}
	nk := nodeKnowledge(nodes)
	for i := range in.pods {
		pod := &in.pods[i]
		ord := ordinal(prefix, pod.Metadata.Name)
		if ord < 0 {
			continue
		}
		if len(pod.Metadata.OwnerReferences) > 0 && sts.Metadata.UID != "" &&
			!slices.ContainsFunc(pod.Metadata.OwnerReferences, func(o kOwnerRef) bool { return o.UID == sts.Metadata.UID }) {
			continue
		}
		have[ord] = true
		sp := podStateOf(in, pod, pod.Metadata.Name, int(sts.Spec.MinReadySeconds), nk, nodes, ord >= sts.replicas())
		sp.Ordinal, sp.Set, sp.Revision = ord, SetStatefulSet, pod.Metadata.Labels["controller-revision-hash"]
		switch sp.State {
		case PodUnschedulable:
			unsched = append(unsched, sp.Name)
		case PodStuck:
			stuck = append(stuck, sp.Name)
		}
		out = append(out, sp)
	}
	for i := range sts.replicas() {
		if !have[i] {
			out = append(out, ScalingPod{Name: fmt.Sprintf("%s-%d", prefix, i), Ordinal: i, State: PodMissing, status: i18n.M("scaling.pod.missing"),
				Set: SetStatefulSet, Instance: fmt.Sprintf("%s-%d", prefix, i)})
		}
	}
	slices.SortFunc(out, func(a, b ScalingPod) int { return cmp.Compare(a.Ordinal, b.Ordinal) })
	return out, unsched, stuck
}

// nodeKnow is what is known about the nodes for a pod's state.
type nodeKnow struct {
	known, ready map[string]bool
	any          bool
}

func nodeKnowledge(nodes []ScalingNode) nodeKnow {
	nk := nodeKnow{known: map[string]bool{}, ready: map[string]bool{}, any: len(nodes) > 0}
	for _, n := range nodes {
		nk.known[n.Name] = n.Present
		nk.ready[n.Name] = n.Ready
	}
	return nk
}

// podStateOf is an instance's state by its pod (for both sets). extra: the
// instance is extra (outside the desired set): if it hangs on a lost node,
// the garbage collector removes it.
func podStateOf(in scaleInput, pod *kPod, instance string, minReadySec int, nk nodeKnow, nodes []ScalingNode, extra bool) ScalingPod {
	sp := ScalingPod{Name: pod.Metadata.Name, Instance: instance, Node: pod.Spec.NodeName, Phase: pod.Status.Phase}
	rc := pod.cond("Ready")
	sp.Ready = rc != nil && rc.Status == "True"
	if sp.Ready {
		minReady := time.Duration(minReadySec) * time.Second
		sp.Available = minReady == 0 || rc.LastTransitionTime == nil || in.now.Sub(*rc.LastTransitionTime) >= minReady
	}
	switch {
	case pod.Metadata.DeletionTimestamp != nil:
		sp.State, sp.status = PodTerminating, i18n.M("scaling.pod.terminating")
		nodeLost := sp.Node != "" && (nk.known[sp.Node] && !nk.ready[sp.Node] || nk.any && !nk.known[sp.Node])
		switch {
		case nodeLost && extra:
			// An extra instance on a lost node: the pod garbage collector
			// removes it, and it is not needed anyway.
			sp.status = i18n.M("scaling.pod.terminating_extra", "node", sp.Node)
		case nodeLost:
			sp.State = PodStuck
			sp.status = i18n.M("scaling.pod.stuck", "node", sp.Node)
		}
	case pod.Status.Phase == "Pending" && sp.Node == "":
		sc := pod.cond("PodScheduled")
		if sc != nil && sc.Status == "False" && sc.Reason == "Unschedulable" {
			sp.State, sp.status = PodUnschedulable, waitingText(in, nodes)
			sp.SchedulerMessage = truncate(sc.Message, 500)
		} else {
			sp.State, sp.status = PodPending, i18n.M("scaling.pod.pending")
		}
	case pod.Status.Phase == "Pending":
		sp.State, sp.status = PodPending, i18n.M("scaling.pod.starting_on", "node", sp.Node)
		if prob := podProblemMsg(pod); !prob.IsZero() {
			sp.status = withDetail(sp.status, prob)
		}
	case pod.Status.Phase == "Failed" || pod.Status.Phase == "Succeeded":
		sp.State, sp.status = PodFailed, i18n.M("scaling.pod.failed", "phase", pod.Status.Phase)
	case sp.Ready && sp.Available:
		sp.State, sp.status = PodReady, i18n.M("scaling.pod.ready")
	case sp.Ready:
		sp.State, sp.status = PodReady, i18n.M("scaling.pod.ready_min", "seconds", minReadySec)
	default:
		sp.State, sp.status = PodStarting, i18n.M("scaling.pod.running")
		if rc != nil && rc.Reason != "" {
			sp.status = i18n.M("scaling.pod.running_reason", "reason", rc.Reason)
		}
		if prob := podProblemMsg(pod); !prob.IsZero() {
			sp.status = withDetail(sp.status, prob)
		}
	}
	if sp.Node != "" && nk.known[sp.Node] && !nk.ready[sp.Node] && sp.State != PodStuck {
		sp.status = i18n.M("scaling.pod.node_not_ready", "status", sp.status, "node", sp.Node)
	}
	if tr, ok := in.tracks[sp.Node]; ok && tr.maint && pod.Metadata.DeletionTimestamp == nil && sp.State != PodPending {
		switch in.sc.Mode {
		case ScaleFixed:
			sp.status = i18n.M("scaling.pod.maint_fixed", "status", sp.status, "node", sp.Node)
		case ScaleDaemonSet:
			sp.status = i18n.M("scaling.pod.maint_ds", "status", sp.status, "node", sp.Node)
		default:
			sp.status = i18n.M("scaling.pod.maint", "status", sp.status, "node", sp.Node)
		}
	}
	return sp
}

// step is one evaluation: snapshot, plan and, if needed, a change.
func (s *scaler) step(ctx context.Context) {
	cfg := s.c.cfg.Load()
	sc := cfg.Scaling
	// Read from the controller before taking s.mu: the two locks are never
	// held together (a report takes them one after the other as well).
	s.c.mu.Lock()
	verdict := s.c.verdict
	s.c.mu.Unlock()
	s.mu.Lock()
	if sc == nil {
		if s.enabled || s.key != "" {
			s.stopListsLocked()
		}
		s.enabled = false
		s.mu.Unlock()
		return
	}
	s.enabled = true
	s.ensure(sc)
	s.trackCountLocked(sc)
	in := s.inputLocked(cfg)
	s.mu.Unlock()
	in.verdict = verdict

	plan := decide(in)
	lead := s.c.leader(ctx)
	now := s.c.now()
	s.configWait(cfg, &plan, now)
	li := leaderInputOf(s.c.replicas.view(), cfg, now)
	s.mu.Lock()
	if lead.leader != s.lead.leader || s.leadAt.IsZero() {
		s.c.log.Info("scaling: controller replica role", "leader", lead.leader, "note", scaleLeaderNote(lead).String())
	}
	prevPhase := s.plan.RO.Phase
	s.lead, s.leadAt, s.plan, s.evalAt = lead, now, plan, now
	// The causes of planned changes come from the leader's actions (a
	// follower takes them from the leader).
	actions := s.actions
	if li.source == SourceLeader {
		actions = li.state.Scaling.Actions
	}
	cv := copiesVersion(plan.RO, s.health)
	s.ro.update(&plan.RO, cv, now)
	s.plan.RO = plan.RO
	if plan.Switch.Active {
		key := plan.Switch.From + ">" + plan.Switch.To
		if s.switchKey != key || s.switchSince.IsZero() {
			s.switchKey, s.switchSince = key, switchStart(plan, now)
		}
	} else {
		s.switchKey, s.switchSince = "", time.Time{}
	}
	stopped := s.pl.update(in, plan, actions, s.switchSince)
	canAct := sc.Manage && lead.leader && lead.dnsErr == ""
	dsAct := canAct && plan.DSAction.Kind != "" && plan.DSAction.Blocked == ""
	act := canAct && !dsAct && plan.Action != ScaleNone && plan.Blocked == ""
	evict := canAct && !dsAct && !act && plan.RO.Evict != "" && plan.RO.Blocked == ""
	why := plan.Blocked + "|" + plan.Action + "|" + strconv.Itoa(plan.To)
	logIt := plan.Action != ScaleNone && !act && !dsAct && why != s.lastLogged
	if logIt {
		s.lastLogged = why
	}
	if plan.Action == ScaleNone {
		s.lastLogged = ""
	}
	s.mu.Unlock()
	if ro := plan.RO; ro.Phase != prevPhase {
		// Every replica evaluates the rollout: a phase that lasts less
		// than a poll of the operator is in the log as well.
		s.c.log.Info("rollout phase changed", "from", prevPhase, "to", ro.Phase, "target", ro.Version,
			"blocked_by", ro.Blocked, "text", ro.PhaseText.String())
	}
	if stopped {
		s.c.acc.poke() // an instance stopped gracefully: remove its slots now, not after accounts.interval
	}
	if logIt {
		why := plan.BlockedText
		if why.IsZero() {
			why = scaleLeaderNote(lead)
		}
		s.c.log.Info("scaling: change postponed", "action", plan.Action, "from", plan.From, "to", plan.To,
			"blocked_by", cmp.Or(plan.Blocked, followerCode(lead)), "why", why.String(), "reason", plan.Reason.String())
	}
	switch {
	case dsAct:
		s.applyDS(ctx, cfg, plan)
	case act:
		s.apply(ctx, cfg, plan)
	case evict:
		s.applyEvict(ctx, cfg, plan)
	}
}

// switchStart is since when the mode switch has been in progress (to
// daemonset: as a fact, the DaemonSet's creation; back: since the controller
// saw it).
func switchStart(p scalePlan, now time.Time) time.Time {
	if p.Switch.To == SetDaemonSet && p.DS.Obj != nil && p.DS.Obj.Metadata.CreationTimestamp != nil {
		return *p.DS.Obj.Metadata.CreationTimestamp
	}
	// Back to the StatefulSet: the start is when the controller saw the
	// transition (the time of the previous change of the number of instances
	// may be long ago). After a controller restart the deadline is counted
	// anew, erring on the side of caution.
	return now
}

func followerCode(l leadership) string {
	if l.dnsErr != "" {
		return BlockLeaderUnknown
	}
	return BlockFollower
}

// scaleLeaderNote explains the role of this controller replica for scaling.
func scaleLeaderNote(l leadership) i18n.Message {
	switch {
	case l.single:
		return i18n.M("scaling.leader.single")
	case l.dnsErr != "":
		return i18n.M("scaling.leader.dns_error", "error", l.dnsErr)
	case !l.leader:
		return i18n.M("scaling.leader.follower", "leader", l.other)
	}
	return i18n.M("scaling.leader.leader")
}

// trackCountLocked remembers when the fixed count changed (under s.mu). The
// first count seen after a start, or after another mode, is not a change:
// a restart does not know whether the count was just edited, and keeps
// change_interval.
func (s *scaler) trackCountLocked(sc *Scaling) {
	if sc.Mode != ScaleFixed {
		s.countKnown, s.countAt = false, time.Time{}
		return
	}
	if s.countKnown && s.countSeen != sc.Count {
		s.countAt = s.c.now()
	}
	s.countSeen, s.countKnown = sc.Count, true
}

// inputLocked is the snapshot for decide (under s.mu); it keeps the node
// grace periods.
func (s *scaler) inputLocked(cfg *Config) scaleInput {
	sc := cfg.Scaling
	in := scaleInput{now: s.c.now(), sc: sc, kcErr: s.kcErr, own: s.ownChange, countAt: s.countAt, tracks: map[string]nodeTrack{}, ns: s.ns,
		health: s.health, ro: cfg.rollout(), roMem: s.ro.view(), dsChangeAt: s.dsChangeAt, dsErrAt: s.dsErrAt, dsErr: s.dsErr}
	if s.sts != nil {
		in.stsList, in.stsSt = s.sts.snapshot()
		// The StatefulSet of a deleted object of the same name, until the
		// garbage collector removes it, is not this one's (foreign.go).
		in.stsList = slices.DeleteFunc(in.stsList, func(x kStatefulSet) bool { return ownedByOther(x.Metadata, cfg.ObjectUID) })
	}
	if s.ds != nil {
		in.dsList, in.dsSt = s.ds.snapshot()
		in.dsOn = true
	}
	if s.pods != nil {
		in.pods, in.podsSt = s.pods.snapshot()
		in.podsOn = true
	}
	if s.nodes != nil {
		in.nodes, in.nodesSt = s.nodes.snapshot()
		if in.nodesSt.synced {
			var tmpl kPodSpecLite
			if len(in.stsList) == 1 {
				tmpl = in.stsList[0].Spec.Template.Spec
			}
			// A stale list does not move the grace periods (it is a broken
			// watch, not lost nodes).
			if in.nodesSt.fresh(in.now, sc.Kubernetes.StaleAfter.D()) || !s.tracked {
				trackNodes(s.tracks, in.nodes, tmpl, sc.NodeSelector, in.now, sc.NodeGrace.D(), !s.tracked)
				s.tracked = true
			}
		}
		for k, v := range s.tracks {
			in.tracks[k] = *v
		}
	}
	return in
}

func (s *scaler) scalePath(sc *Scaling) string {
	return "/apis/apps/v1/namespaces/" + s.ns + "/statefulsets/" + sc.StatefulSet + "/scale"
}

// apply changes spec.replicas through the scale subresource (leader only).
// Optimistic locking: resourceVersion from the scale just read; if the
// number changed since the evaluation, do nothing (the next evaluation will).
func (s *scaler) apply(ctx context.Context, cfg *Config, plan scalePlan) {
	sc := cfg.Scaling
	s.mu.Lock()
	kc := s.kc
	s.mu.Unlock()
	if kc == nil {
		return
	}
	path := s.scalePath(sc)
	var cur kScale
	err := kc.do(ctx, http.MethodGet, path, nil, &cur)
	if err == nil && int(cur.Spec.Replicas) != plan.From {
		s.c.log.Info("scaling: number of instances changed since evaluation, re-evaluating", "planned_from", plan.From, "now", cur.Spec.Replicas)
		return
	}
	if err == nil {
		body := kScale{APIVersion: "autoscaling/v1", Kind: "Scale",
			Metadata: kMeta{Name: sc.StatefulSet, Namespace: s.ns, ResourceVersion: cur.Metadata.ResourceVersion}}
		body.Spec.Replicas = int32(plan.To) //nolint:gosec // the number of instances is small
		err = kc.do(ctx, http.MethodPut, path+"?fieldManager="+fieldManager, body, &cur)
	}
	now := s.c.now()
	a := newScalingAction(now, plan.Action, plan.From, plan.To, plan.Reason, plan.Cause, plan.Initiator, s.c.acc.identity)
	a.Replacement = plan.Replacement
	if err != nil {
		if isConflict(err) {
			s.c.log.Info("scaling: StatefulSet changed concurrently (409), re-evaluating", "error", err)
			return
		}
		s.m.apiErrors.WithLabelValues("scale").Inc()
		a.setError(err)
		s.c.log.Warn("scaling: number of instances not changed", "action", plan.Action, "from", plan.From, "to", plan.To, "error", err)
	} else {
		s.c.log.Info("scaling: number of instances changed", "action", plan.Action, "from", plan.From, "to", plan.To,
			"reason", plan.Reason.String(), "cause", plan.Cause.String(), "initiator", plan.Initiator, "mode", sc.Mode, "replacement", plan.Replacement)
	}
	s.m.actions.WithLabelValues(plan.Action, a.Result).Inc()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.actions = append([]ScalingAction{a}, s.actions...)
	if len(s.actions) > maxScaleEvents {
		s.actions = s.actions[:maxScaleEvents]
	}
	if err == nil {
		s.ownChange = now
	}
}

// plannedGone: instance name was stopped as planned and its pod is gone. For
// the StatefulSet: the ordinal is beyond the desired set (max(spec.replicas,
// desired)) and by fresh API data there is no pod with that name (deleted,
// not just terminating). For the DaemonSet (the name is a node): the node is
// outside the expected set (excluded during a mode switch, deleted, no
// longer eligible), there is no DaemonSet pod on it, and the DaemonSet and
// pod data are fresh. Then its slots on the VPN servers are removed at once,
// without orphan_after and without waiting for the handshake to go stale:
// there is certainly no live process with this key.
func (s *scaler) plannedGone(name string) bool {
	cfg := s.c.cfg.Load()
	if cfg.Scaling == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pods == nil || s.sts == nil {
		return false
	}
	stale := cfg.Scaling.Kubernetes.StaleAfter.D()
	now := s.c.now()
	sts, sst := s.sts.snapshot()
	pods, pst := s.pods.snapshot()
	if !sst.fresh(now, stale) || !pst.fresh(now, stale) || len(sts) != 1 {
		return false
	}
	ord := ordinal(cfg.Scaling.StatefulSet, name)
	if ord < 0 {
		return s.dsGoneLocked(cfg, name, pods, now)
	}
	limit := sts[0].replicas()
	if s.plan.DesiredKnown && s.plan.Desired > limit {
		limit = s.plan.Desired
	}
	if ord < limit {
		return false
	}
	return !slices.ContainsFunc(pods, func(p kPod) bool { return p.Metadata.Name == name })
}

// dsGoneLocked: DaemonSet instance name (a node) left gracefully: outside the
// expected set of the last evaluation, no instance pod on that node.
func (s *scaler) dsGoneLocked(cfg *Config, name string, pods []kPod, now time.Time) bool {
	if s.ds == nil || s.nodes == nil {
		return false
	}
	stale := cfg.Scaling.Kubernetes.StaleAfter.D()
	_, dst := s.ds.snapshot()
	_, nst := s.nodes.snapshot()
	if !dst.fresh(now, stale) || !nst.fresh(now, stale) || s.evalAt.IsZero() || !s.plan.DS.NodesKnown && s.plan.DS.Obj != nil {
		return false
	}
	if slices.Contains(s.plan.DS.Expected, name) {
		return false
	}
	// Only former DaemonSet instances: the node is in the cluster (but there
	// should be no instance on it) or the instance left within the
	// controller's memory. An unknown name goes, as before, through
	// orphan_after.
	nodes, _ := s.nodes.snapshot()
	isNode := slices.ContainsFunc(nodes, func(n kNode) bool { return n.Metadata.Name == name })
	if r := s.pl.depart[name]; !isNode && (r == nil || !r.ds) {
		return false
	}
	for i := range pods {
		if podNodeIntent(&pods[i]) == name && ordinal(cfg.Scaling.StatefulSet, pods[i].Metadata.Name) < 0 {
			return false
		}
	}
	return true
}

// specReplicas is the last known spec.replicas (even from stale data).
func (s *scaler) specReplicas() (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sts == nil {
		return 0, false
	}
	items, st := s.sts.snapshot()
	if !st.synced || len(items) != 1 {
		return 0, false
	}
	return items[0].replicas(), true
}

// expected is the expected number of instances for the verdict and where it
// comes from: without a scaling block, expected_instances; with the block,
// the StatefulSet's spec.replicas (what Kubernetes must keep right now; with
// manage: true it follows the desired number, and in dry run the verdict is
// not spoiled by "wishes"); until it is known, the desired number, else
// count / min.
func (c *Controller) expected(cfg *Config) (int, string) {
	sc := cfg.Scaling
	if sc == nil {
		return cfg.ExpectedInstances, "config"
	}
	c.scale.mu.Lock()
	p := c.scale.plan
	exists, ours, excluded := c.scale.dsLiveLocked()
	c.scale.mu.Unlock()
	dsN := p.DS.expectedCount()
	switch {
	case p.DS.Obj != nil && (!exists || !ours):
		dsN = 0 // the DaemonSet is already deleted (the plan lags a step behind)
	case dsN > 0 && p.DS.NodesKnown && len(excluded) > 0:
		dsN = 0
		for _, n := range p.DS.Expected {
			if !slices.Contains(excluded, n) {
				dsN++
			}
		}
	}
	if n, ok := c.scale.specReplicas(); ok {
		if dsN > 0 {
			return n + dsN, "statefulset+daemonset"
		}
		return n, "statefulset"
	}
	if p.DesiredKnown {
		return p.Desired + dsN, "desired"
	}
	if sc.Mode == ScaleFixed {
		return sc.Count, "desired"
	}
	return sc.Min, "min"
}

// expectedForAccounts is how many first StatefulSet instance names are
// protected from slot cleanup: the larger of expected and desired (in dry run
// the desired number may be larger: slots of future instances are not
// touched).
func (c *Controller) expectedForAccounts(cfg *Config) int {
	n := 0
	if cfg.Scaling == nil {
		n, _ = c.expected(cfg)
		return n
	}
	if sp, ok := c.scale.specReplicas(); ok {
		n = sp
	}
	c.scale.mu.Lock()
	p := c.scale.plan
	c.scale.mu.Unlock()
	if p.DesiredKnown && p.Desired > n {
		n = p.Desired
	}
	if _, ok := c.scale.specReplicas(); !ok && !p.DesiredKnown {
		n, _ = c.expected(cfg)
	}
	return n
}

// dsLiveLocked is the DaemonSet by the last list snapshot (under s.mu):
// whether it exists, whether it is ours, which nodes are excluded now. The
// plan is computed once per step and lags behind after a change: the expected
// number and the departing instances use the live exclusions.
func (s *scaler) dsLiveLocked() (exists, ours bool, excluded []string) {
	if s.ds == nil {
		return false, false, nil
	}
	items, st := s.ds.snapshot()
	if !st.synced || len(items) != 1 {
		return false, false, nil
	}
	return true, items[0].ours(), items[0].excluded()
}

// expectedDSNames are the DaemonSet instances whose slots are protected from
// cleanup.
func (c *Controller) expectedDSNames() []string {
	c.scale.mu.Lock()
	defer c.scale.mu.Unlock()
	return c.scale.plan.expectedDSNames()
}

// planConfigHash is a hash of the settings that decide what is written to the
// DaemonSet and which instance the rollout evicts. Two replicas with equal
// hashes plan the same writes, whatever else differs in their
// configurations. Settings that only change texts or time limits of the
// report are left out: an edit of those does not make the leader wait.
// "" without a scaling block: such a replica writes nothing.
func planConfigHash(cfg *Config) string {
	sc := cfg.Scaling
	if sc == nil {
		return ""
	}
	ro := cfg.rollout()
	b, err := json.Marshal(struct {
		Mode, StatefulSet, DaemonSet string
		NodeSelector                 map[string]string `json:",omitempty"`
		Manage                       bool
		Promote, Canary              string
		Soak, Pause, VerifyTimeout   time.Duration
		MinAvailable                 int
	}{sc.Mode, sc.StatefulSet, sc.DaemonSet, sc.NodeSelector, sc.Manage,
		ro.Promote, ro.Canary, ro.Soak.D(), ro.Pause.D(), ro.VerifyTimeout.D(), ro.MinAvailable})
	if err != nil {
		return "" // cannot happen: strings, numbers and a string map
	}
	return hashText(sha256.Sum256(b))
}

// configWait: a new configuration does not reach the controller replicas at
// the same time (a ConfigMap takes up to a minute). While they have different
// configurations, the leader holds the writes the two would decide
// differently until the other responding replica gets the same configuration
// or scaling.config_wait expires: otherwise a change of leader at that moment
// would revert the change, and the next one would make it again.
//
//   - The desired numbers of instances differ: every write of the step is
//     held — spec.replicas, the DaemonSet (create, template update, exclusion
//     of a node, deletion) and the eviction of the rollout. A mode switch
//     always changes the desired number (daemonset: 0, fixed: count >= 1),
//     and a leader that still has the old mode would otherwise undo the
//     switch on the DaemonSet (#99).
//   - Only the settings of the DaemonSet and of the rollout differ
//     (planConfigHash; in daemonset mode the desired number is 0 whatever
//     node_selector says): the DaemonSet and the eviction are held (#126). A
//     replica of a version without the hash counts as different: it cannot
//     be told.
//
// Any other difference holds nothing.
func (s *scaler) configWait(cfg *Config, p *scalePlan, now time.Time) {
	sc := cfg.Scaling
	since, peers := s.c.replicas.splitInfo(cfg, now)
	if since.IsZero() {
		return
	}
	byNumber := slices.IndexFunc(peers, func(x splitPeer) bool {
		return p.DesiredKnown && x.scaling.Desired != nil && *x.scaling.Desired != p.Desired
	})
	own := planConfigHash(cfg)
	byPlan := slices.IndexFunc(peers, func(x splitPeer) bool { return x.scaling.Enabled && x.scaling.PlanConfigHash != own })
	el, wait := now.Sub(since), sc.ConfigWait.D()
	expired := el >= wait
	switch {
	case byNumber >= 0 && expired:
		p.ConfigWait = i18n.M("scaling.config_wait.expired", "peer", peers[byNumber].name, "wait", i18n.Age(wait))
		return
	case byNumber >= 0:
		p.ConfigWait = i18n.M("scaling.config_wait.waiting", "peer", peers[byNumber].name, "peer_desired", *peers[byNumber].scaling.Desired,
			"desired", p.Desired, "elapsed", i18n.Age(el), "wait", i18n.Age(wait))
	case byPlan >= 0 && expired:
		p.ConfigWait = i18n.M("scaling.config_wait.expired_plan", "peer", peers[byPlan].name, "wait", i18n.Age(wait))
		return
	case byPlan >= 0:
		p.ConfigWait = i18n.M("scaling.config_wait.waiting_plan", "peer", peers[byPlan].name, "elapsed", i18n.Age(el), "wait", i18n.Age(wait))
	default:
		return
	}
	if byNumber >= 0 && p.Action != ScaleNone {
		p.Blocked, p.BlockedText = BlockConfigWait, p.ConfigWait
	}
	if a := &p.DSAction; a.Kind != "" && a.Blocked == "" {
		a.Blocked, a.BlockedText = BlockConfigWait, p.ConfigWait
	}
	if r := &p.RO; r.Evict != "" && r.Blocked == "" {
		r.Blocked, r.BlockedText = BlockConfigWait, p.ConfigWait
		r.Evict, r.EvictUID, r.EvictCopy = "", "", ""
		r.PhaseText = i18n.M("rollout.phase.with_wait", "phase", r.PhaseText, "why", r.BlockedText)
	}
}

// slotsRemoved: the leader removed the slot of a gracefully stopped instance
// (for the recent list).
func (s *scaler) slotsRemoved(name, upstream string) {
	now := s.c.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pl.slotsRemoved(name, upstream, now)
}

// waitingText tells why an instance waits for a node, in one clear line (the
// scheduler's raw text goes to scheduler_message).
func waitingText(in scaleInput, nodes []ScalingNode) i18n.Message {
	busy := map[string]bool{}
	for i := range in.pods {
		busy[in.pods[i].Spec.NodeName] = true
	}
	var maint, free []string
	for _, n := range nodes {
		switch {
		case n.State == NodeMaintenance:
			maint = append(maint, n.Name)
		case n.State == NodeEligible && !busy[n.Name]:
			free = append(free, n.Name)
		}
	}
	switch {
	case len(nodes) == 0:
		return i18n.M("scaling.wait.no_nodes")
	case len(maint) > 0 && len(free) == 0:
		return i18n.M("scaling.wait.maintenance", "nodes", strings.Join(maint, ", "))
	case len(free) == 0:
		return i18n.M("scaling.wait.busy")
	}
	return i18n.M("scaling.wait.free", "nodes", strings.Join(free, ", "))
}
