package controller

import (
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeKube is a fake Kubernetes API server (HTTPS, Bearer token) with the
// same paths the controller uses: list/watch of the StatefulSet
// (fieldSelector), pods (labelSelector) and nodes, the scale subresource
// (GET/PUT with resourceVersion). An event log with resourceVersion: watch
// returns the events after the given resourceVersion; after compact() an old
// resourceVersion gets ERROR 410 Gone. The Kubernetes StatefulSet controller
// is replaced by reconcile() (called by the test).
type fakeKube struct {
	t   *testing.T
	srv *httptest.Server
	now func() time.Time

	TokenFile, CAFile string

	mu        sync.Mutex
	token     string
	rv        int64
	compacted int64
	sts       *kStatefulSet
	pods      map[string]*kPod
	nodes     map[string]*kNode
	events    []fakeEvent
	notify    chan struct{} // closed on a new event
	breakCh   chan struct{} // closed: break all watches
	deny      map[string]bool
	down      bool // all requests get 503
	// hold: while not nil, every request waits until it is closed (the
	// lists of a controller whose network is not admitted yet).
	hold     chan struct{}
	calls    map[string]int
	puts     []int // replicas values in PUT scale
	managers []string
	podsSel  []string
	// graceful: extra pods are first "terminating" when scaling down
	// (deletionTimestamp); finalize deletes them (like kubelet after preStop).
	graceful bool
	// slowStart: new pods start not ready; makeReady makes them ready.
	slowStart bool

	// The instances' DaemonSet (fleet_test.go).
	ds       *kDaemonSet
	dsObj    map[string]any // the object as the controller sent it
	dsUID    int
	dsWrites []string          // create | update | delete: mutating DaemonSet calls
	evicts   []string          // evicted pods
	evict429 bool              // the PDB does not allow it: 429
	noCreate map[string]bool   // StatefulSet pods that are never created (admission or quota rejects them)
	revs     map[string]string // template hash -> StatefulSet revision
	// readyNow: new pods are ready since creation (not an hour ago): the
	// soak/pause hold is counted from it.
	readyNow bool
	// podHook is called for every new pod (the test replaces the container state).
	podHook func(p *kPod)
	// The controller's own ConfigMaps (configsource_test.go), by name.
	cms map[string]*kConfigMap
	// selectPods: a pod list or watch gets only the pods its labelSelector
	// (k=v,...) selects; otherwise every pod (the tests that predate it).
	selectPods bool
}

type fakeEvent struct {
	rv   int64
	kind string // statefulsets | pods | nodes
	typ  string
	obj  []byte
}

func newFakeKube(t *testing.T, now func() time.Time) *fakeKube {
	t.Helper()
	k := &fakeKube{t: t, now: now, token: "token-1", pods: map[string]*kPod{}, nodes: map[string]*kNode{},
		notify: make(chan struct{}), breakCh: make(chan struct{}), deny: map[string]bool{}, calls: map[string]int{}, rv: 100}
	k.srv = httptest.NewTLSServer(http.HandlerFunc(k.serve))
	k.srv.Config.ErrorLog = nil
	t.Cleanup(func() {
		k.breakWatches()
		k.srv.Close()
	})
	dir := t.TempDir()
	k.TokenFile, k.CAFile = filepath.Join(dir, "token"), filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(k.TokenFile, []byte(k.token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: k.srv.Certificate().Raw})
	if err := os.WriteFile(k.CAFile, ca, 0o600); err != nil {
		t.Fatal(err)
	}
	return k
}

func (k *fakeKube) URL() string { return k.srv.URL }

// scalingYAML is the scaling block for the controller configuration.
func (k *fakeKube) scalingYAML(extra string) string {
	return fmt.Sprintf(`scaling:
  statefulset: egress
  change_interval: 2m
  node_grace: 2m
  kubernetes: {server: %q, namespace: egress, token_file: %q, ca_file: %q, stale_after: 90s}
%s`, k.URL(), k.TokenFile, k.CAFile, extra)
}

// rotateToken: a new token; the previous one is no longer accepted (like kubelet).
func (k *fakeKube) rotateToken(tok string) {
	if err := os.WriteFile(k.TokenFile+".tmp", []byte(tok), 0o600); err != nil {
		k.t.Fatal(err)
	}
	if err := os.Rename(k.TokenFile+".tmp", k.TokenFile); err != nil {
		k.t.Fatal(err)
	}
	k.mu.Lock()
	k.token = tok
	k.mu.Unlock()
}

func (k *fakeKube) setDeny(res string, v bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.deny[res] = v
}

func (k *fakeKube) setDown(v bool) {
	k.mu.Lock()
	k.down = v
	k.mu.Unlock()
	if v {
		k.breakWatches()
	}
}

func (k *fakeKube) count(what string) int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.calls[what]
}

func (k *fakeKube) scalePuts() []int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.puts)
}

// breakWatches breaks all open watches (a connection drop).
func (k *fakeKube) breakWatches() {
	k.mu.Lock()
	defer k.mu.Unlock()
	close(k.breakCh)
	k.breakCh = make(chan struct{})
}

// compact forgets the event log: a watch with an old resourceVersion gets 410.
func (k *fakeKube) compact() {
	k.mu.Lock()
	k.rv++
	k.compacted = k.rv
	k.mu.Unlock()
	k.breakWatches()
}

// emitLocked records a new event (under k.mu).
func (k *fakeKube) emitLocked(kind, typ string, obj any) {
	raw, err := json.Marshal(obj)
	if err != nil {
		k.t.Error(err)
	}
	k.events = append(k.events, fakeEvent{rv: k.rv, kind: kind, typ: typ, obj: raw})
	close(k.notify)
	k.notify = make(chan struct{})
}

func (k *fakeKube) nextRV() string {
	k.rv++
	return strconv.FormatInt(k.rv, 10)
}

// createStatefulSet creates the egress StatefulSet (as deployed: Parallel,
// minReadySeconds 60, OnDelete).
func (k *fakeKube) createStatefulSet(replicas int32) {
	k.mu.Lock()
	defer k.mu.Unlock()
	s := &kStatefulSet{}
	s.Metadata = kMeta{Name: "egress", Namespace: "egress", UID: "uid-sts", Generation: 1}
	s.Spec.Replicas = &replicas
	s.Spec.Selector.MatchLabels = map[string]string{"app.kubernetes.io/name": "watari"}
	s.Spec.MinReadySeconds = 60
	s.Spec.PodManagementPolicy = "Parallel"
	s.Spec.UpdateStrategy.Type = "OnDelete"
	s.Status.CurrentRevision, s.Status.UpdateRevision = "egress-r1", "egress-r1"
	s.Status.ObservedGeneration = 1
	s.Metadata.ResourceVersion = k.nextRV()
	k.sts = s
	k.emitLocked("statefulsets", "ADDED", s)
}

// updateSTS changes the StatefulSet (MODIFIED event).
func (k *fakeKube) updateSTS(f func(s *kStatefulSet)) {
	k.mu.Lock()
	defer k.mu.Unlock()
	f(k.sts)
	k.sts.Metadata.ResourceVersion = k.nextRV()
	k.emitLocked("statefulsets", "MODIFIED", k.sts)
}

// setConfigMap creates or changes a ConfigMap of the egress namespace
// (ADDED or MODIFIED event).
func (k *fakeKube) setConfigMap(name string, data map[string]string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.cms == nil {
		k.cms = map[string]*kConfigMap{}
	}
	typ := "MODIFIED"
	cm := k.cms[name]
	if cm == nil {
		typ = "ADDED"
		cm = &kConfigMap{Metadata: kMeta{Name: name, Namespace: "egress"}}
		k.cms[name] = cm
	}
	cm.Data = data
	cm.Metadata.ResourceVersion = k.nextRV()
	k.emitLocked("configmaps", typ, cm)
}

func (k *fakeKube) replicas() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return int(*k.sts.Spec.Replicas)
}

// addNode adds a worker node (Ready).
func (k *fakeKube) addNode(name string, f func(n *kNode)) {
	k.mu.Lock()
	defer k.mu.Unlock()
	born := k.now()
	n := &kNode{Metadata: kMeta{Name: name, Labels: map[string]string{"kubernetes.io/hostname": name}, CreationTimestamp: &born}}
	n.Status.Conditions = []kCondition{{Type: "Ready", Status: "True"}}
	if f != nil {
		f(n)
	}
	n.Metadata.ResourceVersion = k.nextRV()
	k.nodes[name] = n
	k.emitLocked("nodes", "ADDED", n)
}

func (k *fakeKube) updateNode(name string, f func(n *kNode)) {
	k.mu.Lock()
	defer k.mu.Unlock()
	n := k.nodes[name]
	f(n)
	n.Metadata.ResourceVersion = k.nextRV()
	k.emitLocked("nodes", "MODIFIED", n)
}

func (k *fakeKube) deleteNode(name string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	n := k.nodes[name]
	delete(k.nodes, name)
	n.Metadata.ResourceVersion = k.nextRV()
	k.emitLocked("nodes", "DELETED", n)
}

func setReady(n *kNode, ready bool) {
	st := "True"
	if !ready {
		st = "Unknown"
	}
	n.Status.Conditions = []kCondition{{Type: "Ready", Status: st}}
}

func (k *fakeKube) updatePod(name string, f func(p *kPod)) {
	k.mu.Lock()
	defer k.mu.Unlock()
	p := k.pods[name]
	f(p)
	p.Metadata.ResourceVersion = k.nextRV()
	k.emitLocked("pods", "MODIFIED", p)
}

func (k *fakeKube) deletePodLocked(name string) {
	p := k.pods[name]
	delete(k.pods, name)
	p.Metadata.ResourceVersion = k.nextRV()
	k.emitLocked("pods", "DELETED", p)
}

// schedulableLocked picks a node for a new pod: Ready, not cordoned, no
// NoSchedule/NoExecute (the template in tests tolerates no taint), not taken
// by another instance (required anti-affinity, as deployed).
func (k *fakeKube) schedulableLocked() string {
	busy := map[string]bool{}
	for name, p := range k.pods {
		// The StatefulSet's anti-affinity applies to its own pods; to DaemonSet
		// pods only if its selector selects them (then the DaemonSet cannot go
		// there either).
		if ordinal("egress", name) >= 0 || k.stsAntiMatchesDSLocked() {
			busy[p.Spec.NodeName] = true
		}
	}
	for _, name := range sortedKeysOf(k.nodes) {
		n := k.nodes[name]
		if busy[name] || n.Spec.Unschedulable || n.Metadata.DeletionTimestamp != nil {
			continue
		}
		ok, _ := nodeEligibility(n, k.sts.Spec.Template.Spec, nil)
		if ok {
			return name
		}
	}
	return ""
}

// reconcile is the StatefulSet controller (Parallel): missing pods are
// created (on a free suitable node, ready for longer than minReadySeconds at
// once, or Pending Unschedulable), extra ones (ordinal >= replicas) are
// deleted, Pending ones are scheduled once there is room; the status is
// recomputed. Pods on lost nodes are deleted (like the garbage collector
// after a node is deleted).
func (k *fakeKube) reconcile() {
	k.mu.Lock()
	defer k.mu.Unlock()
	reps := int(*k.sts.Spec.Replicas)
	for _, name := range sortedKeysOf(k.pods) {
		p := k.pods[name]
		if ordinal("egress", name) < 0 {
			continue // a DaemonSet pod: dsReconcile runs it
		}
		if ordinal("egress", name) >= reps && p.Metadata.DeletionTimestamp == nil {
			if k.graceful {
				at := k.now()
				p.Metadata.DeletionTimestamp = &at
				p.Metadata.ResourceVersion = k.nextRV()
				k.emitLocked("pods", "MODIFIED", p)
			} else {
				k.deletePodLocked(name)
			}
			continue
		}
		if p.Spec.NodeName != "" && k.nodes[p.Spec.NodeName] == nil {
			k.deletePodLocked(name)
		}
	}
	readyAt := k.now().Add(-time.Hour)
	if k.readyNow {
		readyAt = k.now()
	}
	for i := range reps {
		name := fmt.Sprintf("egress-%d", i)
		p, ok := k.pods[name]
		if !ok && k.noCreate[name] {
			continue
		}
		if !ok {
			created := k.now()
			p = &kPod{Metadata: kMeta{Name: name, Namespace: "egress", Labels: map[string]string{
				"app.kubernetes.io/name": "watari", "controller-revision-hash": k.sts.Status.UpdateRevision},
				OwnerReferences: []kOwnerRef{{UID: "uid-sts", Kind: "StatefulSet", Name: "egress"}}, CreationTimestamp: &created, UID: "uid-" + name + "-" + k.nextRV()}}
			p.Status.Phase = "Pending"
			k.pods[name] = p
			if k.podHook != nil {
				defer func(p *kPod) { k.podHook(p) }(p)
			}
		}
		if p.Spec.NodeName == "" && p.Metadata.DeletionTimestamp == nil {
			if node := k.schedulableLocked(); node != "" {
				p.Spec.NodeName = node
				p.Status.Phase = "Running"
				p.Status.Conditions = []kCondition{{Type: "PodScheduled", Status: "True"}, {Type: "Ready", Status: "True", LastTransitionTime: &readyAt}}
				if k.slowStart {
					p.Status.Conditions[1] = kCondition{Type: "Ready", Status: "False", Reason: "ContainersNotReady"}
				}
			} else {
				p.Status.Conditions = []kCondition{{Type: "PodScheduled", Status: "False", Reason: "Unschedulable",
					Message: "0/3 nodes are available: didn't match pod anti-affinity rules"}}
			}
		}
		p.Metadata.ResourceVersion = k.nextRV()
		k.emitLocked("pods", map[bool]string{true: "MODIFIED", false: "ADDED"}[ok], p)
	}
	st := &k.sts.Status
	st.Replicas = 0
	st.ReadyReplicas, st.AvailableReplicas = 0, 0
	for name, p := range k.pods {
		if ordinal("egress", name) < 0 {
			continue
		}
		st.Replicas++
		if c := p.cond("Ready"); c != nil && c.Status == "True" {
			st.ReadyReplicas++
			st.AvailableReplicas++
		}
	}
	if st.CurrentRevision == st.UpdateRevision {
		st.UpdatedReplicas, st.CurrentReplicas = st.Replicas, st.Replicas
	} else {
		st.UpdatedReplicas = 0
		for name, p := range k.pods {
			if ordinal("egress", name) >= 0 && p.Metadata.Labels["controller-revision-hash"] == st.UpdateRevision {
				st.UpdatedReplicas++
			}
		}
	}
	st.ObservedGeneration = k.sts.Metadata.Generation
	k.sts.Metadata.ResourceVersion = k.nextRV()
	k.emitLocked("statefulsets", "MODIFIED", k.sts)
}

// finalize deletes a terminated pod (kubelet after preStop and stop).
func (k *fakeKube) finalize(name string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if _, ok := k.pods[name]; ok {
		k.deletePodLocked(name)
	}
}

// evict evicts a pod (drain): it is deleted, the StatefulSet recreates it in reconcile.
func (k *fakeKube) evict(name string) { k.finalize(name) }

// makeReady makes a pod ready (long ago: longer than minReadySeconds).
func (k *fakeKube) makeReady(name string) {
	at := k.now().Add(-time.Hour)
	k.updatePod(name, func(p *kPod) {
		p.Status.Conditions = []kCondition{{Type: "PodScheduled", Status: "True"}, {Type: "Ready", Status: "True", LastTransitionTime: &at}}
	})
}

// antiAffinity sets the template as deployed: labels and a required podAntiAffinity on hostname, terminationGracePeriodSeconds 35.
func (k *fakeKube) antiAffinity() {
	k.updateSTS(func(s *kStatefulSet) {
		s.Spec.Template.Metadata.Labels = map[string]string{"app.kubernetes.io/name": "watari"}
		s.Spec.Template.Spec.Affinity = &kAffinity{PodAntiAffinity: &struct {
			Required []kPodAffinityTerm `json:"requiredDuringSchedulingIgnoredDuringExecution,omitempty"`
		}{Required: []kPodAffinityTerm{{LabelSelector: &kLabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "watari"}},
			TopologyKey: "kubernetes.io/hostname"}}}}
		tgp := int64(35)
		s.Spec.Template.Spec.TerminationGracePeriodSeconds = &tgp
	})
}

// ---- HTTP ----

func (k *fakeKube) writeStatus(w http.ResponseWriter, code int, reason, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(kubeStatus{Kind: "Status", Code: code, Reason: reason, Message: msg})
}

// holdRequests makes every request wait until release is called.
func (k *fakeKube) holdRequests() (release func()) {
	ch := make(chan struct{})
	k.mu.Lock()
	k.hold = ch
	k.mu.Unlock()
	return func() {
		k.mu.Lock()
		if k.hold == ch {
			k.hold = nil
		}
		k.mu.Unlock()
		close(ch)
	}
}

func (k *fakeKube) serve(w http.ResponseWriter, r *http.Request) {
	k.mu.Lock()
	hold := k.hold
	k.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-r.Context().Done():
			return
		}
	}
	k.mu.Lock()
	tok, down := k.token, k.down
	k.mu.Unlock()
	if down {
		k.writeStatus(w, http.StatusServiceUnavailable, "ServiceUnavailable", "apiserver down")
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+tok {
		k.writeStatus(w, http.StatusUnauthorized, "Unauthorized", "Unauthorized")
		return
	}
	q := r.URL.Query()
	watch := q.Get("watch") == "1"
	var kind, res string
	switch {
	case r.URL.Path == "/apis/apps/v1/namespaces/egress/statefulsets" && r.Method == http.MethodGet:
		kind, res = "statefulsets", "statefulsets"
		if q.Get("fieldSelector") != "metadata.name=egress" {
			k.writeStatus(w, http.StatusForbidden, "Forbidden", "list statefulsets without fieldSelector metadata.name (resourceNames)")
			return
		}
	case r.URL.Path == "/apis/apps/v1/namespaces/egress/statefulsets/egress/scale":
		res = "scale"
	case r.URL.Path == "/api/v1/namespaces/egress/pods" && r.Method == http.MethodGet:
		kind, res = "pods", "pods"
		k.mu.Lock()
		k.podsSel = append(k.podsSel, q.Get("labelSelector"))
		k.mu.Unlock()
	case r.URL.Path == "/api/v1/namespaces/egress/configmaps" && r.Method == http.MethodGet:
		kind, res = "configmaps", "configmaps"
		if !strings.HasPrefix(q.Get("fieldSelector"), "metadata.name=") {
			k.writeStatus(w, http.StatusForbidden, "Forbidden", "list configmaps without fieldSelector metadata.name (resourceNames)")
			return
		}
	case r.URL.Path == "/api/v1/nodes" && r.Method == http.MethodGet:
		kind, res = "nodes", "nodes"
	case r.URL.Path == "/apis/apps/v1/namespaces/egress/daemonsets" && r.Method == http.MethodGet:
		kind, res = "daemonsets", "daemonsets"
		if q.Get("fieldSelector") != "metadata.name=egress-node" {
			k.writeStatus(w, http.StatusForbidden, "Forbidden", "list daemonsets without fieldSelector metadata.name (resourceNames)")
			return
		}
	case r.URL.Path == "/apis/apps/v1/namespaces/egress/daemonsets" && r.Method == http.MethodPost,
		strings.HasPrefix(r.URL.Path, "/apis/apps/v1/namespaces/egress/daemonsets/"):
		res = "daemonsets-write"
	case strings.HasPrefix(r.URL.Path, "/api/v1/namespaces/egress/pods/") && strings.HasSuffix(r.URL.Path, "/eviction") && r.Method == http.MethodPost:
		res = "eviction"
	default:
		k.writeStatus(w, http.StatusNotFound, "NotFound", r.Method+" "+r.URL.Path)
		return
	}
	k.mu.Lock()
	denied := k.deny[res]
	op := res + ":" + map[bool]string{true: "watch", false: strings.ToLower(r.Method)}[watch]
	k.calls[op]++
	k.mu.Unlock()
	if denied {
		k.writeStatus(w, http.StatusForbidden, "Forbidden", fmt.Sprintf("system:serviceaccount:egress:watari-controller cannot %s %s", r.Method, res))
		return
	}
	switch {
	case res == "daemonsets-write":
		k.serveDSWrite(w, r)
	case res == "eviction":
		k.serveEviction(w, r)
	case res == "scale":
		k.serveScale(w, r)
	case watch:
		k.serveWatch(w, r, kind)
	default:
		k.serveList(w, kind, q.Get("labelSelector"))
	}
}

func (k *fakeKube) itemsLocked(kind string) []any {
	var out []any
	switch kind {
	case "statefulsets":
		if k.sts != nil {
			out = append(out, k.sts)
		}
	case "pods":
		for _, n := range sortedKeysOf(k.pods) {
			out = append(out, k.pods[n])
		}
	case "nodes":
		for _, n := range sortedKeysOf(k.nodes) {
			out = append(out, k.nodes[n])
		}
	case "daemonsets":
		if k.ds != nil {
			out = append(out, k.ds)
		}
	case "configmaps":
		for _, n := range sortedKeysOf(k.cms) {
			out = append(out, k.cms[n])
		}
	}
	return out
}

func (k *fakeKube) serveList(w http.ResponseWriter, kind, sel string) {
	k.mu.Lock()
	items := k.itemsLocked(kind)
	if kind == "pods" {
		items = slices.DeleteFunc(items, func(o any) bool { return !k.podSelectedLocked(sel, o.(*kPod).Metadata.Labels) })
	}
	body, _ := json.Marshal(map[string]any{"metadata": map[string]string{"resourceVersion": strconv.FormatInt(k.rv, 10)},
		"items": nonNilAny(items)})
	k.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// podSelectedLocked: the pod with these labels is selected by the
// labelSelector sel (equality terms only), or selectPods is off.
func (k *fakeKube) podSelectedLocked(sel string, labels map[string]string) bool {
	if !k.selectPods || sel == "" {
		return true
	}
	for part := range strings.SplitSeq(sel, ",") {
		key, val, ok := strings.Cut(part, "=")
		if !ok || labels[key] != val {
			return false
		}
	}
	return true
}

func (k *fakeKube) podEventSelectedLocked(sel string, obj []byte) bool {
	var p kPod
	_ = json.Unmarshal(obj, &p)
	return k.podSelectedLocked(sel, p.Metadata.Labels)
}

// addPod adds a pod (ADDED event).
func (k *fakeKube) addPod(p *kPod) {
	k.mu.Lock()
	defer k.mu.Unlock()
	p.Metadata.ResourceVersion = k.nextRV()
	k.pods[p.Metadata.Name] = p
	k.emitLocked("pods", "ADDED", p)
}

func nonNilAny(a []any) []any {
	if a == nil {
		return []any{}
	}
	return a
}

func (k *fakeKube) serveWatch(w http.ResponseWriter, r *http.Request, kind string) {
	from, _ := strconv.ParseInt(r.URL.Query().Get("resourceVersion"), 10, 64)
	timeout, _ := strconv.Atoi(r.URL.Query().Get("timeoutSeconds"))
	if timeout <= 0 {
		timeout = 60
	}
	w.Header().Set("Content-Type", "application/json")
	fl := w.(http.Flusher)
	enc := json.NewEncoder(w)
	k.mu.Lock()
	if from < k.compacted {
		k.mu.Unlock()
		_ = enc.Encode(map[string]any{"type": "ERROR", "object": kubeStatus{Kind: "Status", Code: 410, Reason: "Expired",
			Message: "too old resource version"}})
		return
	}
	k.mu.Unlock()
	fl.Flush()
	deadline := time.After(time.Duration(timeout) * time.Second)
	for {
		k.mu.Lock()
		var send []fakeEvent
		for _, e := range k.events {
			if e.rv > from && e.kind == kind && (kind != "pods" || k.podEventSelectedLocked(r.URL.Query().Get("labelSelector"), e.obj)) {
				send = append(send, e)
			}
		}
		notify, brk := k.notify, k.breakCh
		k.mu.Unlock()
		// A break wins over new events: if breakWatches and a new event both
		// happened while the stream was not waiting in select, both channels
		// are already closed, and select would pick one at random: the event
		// would go over a "broken" connection (this is how
		// TestScalingWatchReconnect sometimes failed: after compact() the
		// change arrived without 410 and a new list).
		select {
		case <-brk:
			if hj, ok := w.(http.Hijacker); ok {
				if c, _, err := hj.Hijack(); err == nil {
					_ = c.Close()
				}
			}
			return
		default:
		}
		for _, e := range send {
			_ = enc.Encode(map[string]any{"type": e.typ, "object": json.RawMessage(e.obj)})
			from = e.rv
		}
		fl.Flush()
		select {
		case <-notify:
		case <-brk:
			// A connection drop: cut the stream without a normal end.
			if hj, ok := w.(http.Hijacker); ok {
				if c, _, err := hj.Hijack(); err == nil {
					_ = c.Close()
				}
			}
			return
		case <-deadline:
			return
		case <-r.Context().Done():
			return
		}
	}
}

func (k *fakeKube) scaleObjLocked() kScale {
	sc := kScale{APIVersion: "autoscaling/v1", Kind: "Scale",
		Metadata: kMeta{Name: "egress", Namespace: "egress", ResourceVersion: k.sts.Metadata.ResourceVersion}}
	sc.Spec.Replicas = *k.sts.Spec.Replicas
	sc.Status.Replicas = k.sts.Status.Replicas
	return sc
}

func (k *fakeKube) serveScale(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		k.mu.Lock()
		sc := k.scaleObjLocked()
		k.mu.Unlock()
		_ = json.NewEncoder(w).Encode(sc)
	case http.MethodPut:
		var in kScale
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			k.writeStatus(w, http.StatusBadRequest, "BadRequest", err.Error())
			return
		}
		k.mu.Lock()
		defer k.mu.Unlock()
		if in.Metadata.ResourceVersion != k.sts.Metadata.ResourceVersion {
			k.writeStatus(w, http.StatusConflict, "Conflict", "the object has been modified; please apply your changes to the latest version and try again")
			return
		}
		n := in.Spec.Replicas
		k.puts = append(k.puts, int(n))
		k.managers = append(k.managers, r.URL.Query().Get("fieldManager"))
		if *k.sts.Spec.Replicas != n {
			k.sts.Spec.Replicas = &n
			k.sts.Metadata.Generation++
			at := k.now()
			k.sts.Metadata.ManagedFields = slices.DeleteFunc(k.sts.Metadata.ManagedFields, func(m kManagedField) bool {
				return m.Manager == r.URL.Query().Get("fieldManager") && m.Subresource == "scale"
			})
			k.sts.Metadata.ManagedFields = append(k.sts.Metadata.ManagedFields, kManagedField{Manager: r.URL.Query().Get("fieldManager"),
				Operation: "Update", Subresource: "scale", Time: &at})
		}
		k.sts.Metadata.ResourceVersion = k.nextRV()
		k.emitLocked("statefulsets", "MODIFIED", k.sts)
		_ = json.NewEncoder(w).Encode(k.scaleObjLocked())
	default:
		k.writeStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed", r.Method)
	}
}

// ---- StatefulSet template and revisions ----

// setTemplate sets the whole StatefulSet pod template (JSON) as the API would
// return it: a new revision (the same template gives the same revision, as
// with ControllerRevision).
func (k *fakeKube) setTemplate(raw []byte) {
	k.updateSTS(func(s *kStatefulSet) {
		var t kPodTemplate
		if err := json.Unmarshal(raw, &t); err != nil {
			k.t.Fatal(err)
		}
		s.Spec.Template = t
		if k.revs == nil {
			k.revs = map[string]string{}
		}
		h := templateHash(t.Raw)
		rev, ok := k.revs[h]
		if !ok {
			rev = fmt.Sprintf("egress-r%d", len(k.revs)+1)
			k.revs[h] = rev
		}
		s.Status.UpdateRevision = rev
		if s.Spec.UpdateStrategy.Type == "OnDelete" && s.Status.CurrentRevision == "" {
			s.Status.CurrentRevision = rev
		}
		s.Metadata.Generation++
		s.Status.ObservedGeneration = s.Metadata.Generation
	})
}

// stsAntiMatchesDSLocked: the required anti-affinity of the StatefulSet
// template selects the DaemonSet pods (their labels are the template labels
// plus the set label).
func (k *fakeKube) stsAntiMatchesDSLocked() bool {
	if k.sts == nil {
		return false
	}
	labels := map[string]string{LabelCopies: CopiesDaemonSet}
	for kk, v := range k.sts.Spec.Template.Metadata.Labels {
		labels[kk] = v
	}
	a := k.sts.Spec.Template.Spec.Affinity
	if a == nil || a.PodAntiAffinity == nil {
		return false
	}
	for _, t := range a.PodAntiAffinity.Required {
		if t.LabelSelector != nil && t.TopologyKey == "kubernetes.io/hostname" && selectorMatches(*t.LabelSelector, labels) {
			return true
		}
	}
	return false
}

// ---- DaemonSet ----

func (k *fakeKube) serveDSWrite(w http.ResponseWriter, r *http.Request) {
	k.mu.Lock()
	defer k.mu.Unlock()
	name := strings.TrimPrefix(r.URL.Path, "/apis/apps/v1/namespaces/egress/daemonsets")
	name = strings.TrimPrefix(name, "/")
	var body map[string]any
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	switch r.Method {
	case http.MethodPost, http.MethodPut:
		raw, _ := json.Marshal(body)
		var d kDaemonSet
		_ = json.Unmarshal(raw, &d)
		if msg := dsInvalid(&d); msg != "" {
			k.writeStatus(w, http.StatusUnprocessableEntity, "Invalid", "DaemonSet.apps is invalid: spec.template.spec.affinity.nodeAffinity: "+msg)
			return
		}
	}
	switch r.Method {
	case http.MethodPost:
		if k.ds != nil {
			k.writeStatus(w, http.StatusConflict, "AlreadyExists", "daemonsets \"egress-node\" already exists")
			return
		}
		k.dsUID++
		k.dsWrites = append(k.dsWrites, "create")
		k.storeDSLocked(body, fmt.Sprintf("uid-ds-%d", k.dsUID), "ADDED")
	case http.MethodPut:
		if k.ds == nil || name != k.ds.Metadata.Name {
			k.writeStatus(w, http.StatusNotFound, "NotFound", "daemonset not found")
			return
		}
		meta, _ := body["metadata"].(map[string]any)
		if meta["resourceVersion"] != k.ds.Metadata.ResourceVersion {
			k.writeStatus(w, http.StatusConflict, "Conflict", "the object has been modified")
			return
		}
		k.dsWrites = append(k.dsWrites, "update")
		k.storeDSLocked(body, k.ds.Metadata.UID, "MODIFIED")
	case http.MethodDelete:
		if k.ds == nil || name != k.ds.Metadata.Name {
			k.writeStatus(w, http.StatusNotFound, "NotFound", "daemonset not found")
			return
		}
		if pre, _ := body["preconditions"].(map[string]any); pre != nil && pre["uid"] != k.ds.Metadata.UID {
			k.writeStatus(w, http.StatusConflict, "Conflict", "precondition failed: uid")
			return
		}
		k.dsWrites = append(k.dsWrites, "delete")
		old := k.ds
		k.ds, k.dsObj = nil, nil
		old.Metadata.ResourceVersion = k.nextRV()
		k.emitLocked("daemonsets", "DELETED", old)
		// Garbage collector: the DaemonSet pods go away.
		for _, pn := range sortedKeysOf(k.pods) {
			if ownedBy(k.pods[pn], "DaemonSet", old.Metadata.Name, old.Metadata.UID) {
				k.deletePodLocked(pn)
			}
		}
	default:
		k.writeStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed", r.Method)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte("{}"))
}

// dsInvalid mimics the API validation: matchFields on metadata.name takes
// exactly one value in In/NotIn.
func dsInvalid(d *kDaemonSet) string {
	a := d.Spec.Template.Spec.Affinity
	if a == nil || a.NodeAffinity == nil || a.NodeAffinity.Required == nil {
		return ""
	}
	for _, t := range a.NodeAffinity.Required.NodeSelectorTerms {
		for _, f := range t.MatchFields {
			if f.Key == "metadata.name" && (f.Operator == "In" || f.Operator == "NotIn") && len(f.Values) != 1 {
				return "matchFields[0].values: must be only one value when operator is In or NotIn for node field selector"
			}
		}
	}
	return ""
}

func (k *fakeKube) storeDSLocked(body map[string]any, uid, typ string) {
	raw, _ := json.Marshal(body)
	var d kDaemonSet
	if err := json.Unmarshal(raw, &d); err != nil {
		k.t.Error(err)
		return
	}
	d.Metadata.UID = uid
	d.Metadata.Namespace = "egress"
	if k.ds != nil {
		d.Metadata.CreationTimestamp = k.ds.Metadata.CreationTimestamp
		d.Metadata.Generation = k.ds.Metadata.Generation + 1
		d.Status = k.ds.Status
	} else {
		at := k.now()
		d.Metadata.CreationTimestamp = &at
		d.Metadata.Generation = 1
	}
	d.Metadata.ResourceVersion = k.nextRV()
	k.ds, k.dsObj = &d, body
	k.emitLocked("daemonsets", typ, k.ds)
}

// foreignDS creates a DaemonSet with the same name, not created by the controller.
func (k *fakeKube) foreignDS() {
	k.mu.Lock()
	defer k.mu.Unlock()
	d := &kDaemonSet{}
	at := k.now()
	d.Metadata = kMeta{Name: "egress-node", Namespace: "egress", UID: "uid-foreign", CreationTimestamp: &at, ResourceVersion: k.nextRV()}
	k.ds = d
	k.emitLocked("daemonsets", "ADDED", d)
}

// deleteDSByHand: the DaemonSet is deleted by a person (the pods by the garbage collector).
func (k *fakeKube) deleteDSByHand() {
	k.mu.Lock()
	defer k.mu.Unlock()
	old := k.ds
	k.ds, k.dsObj = nil, nil
	old.Metadata.ResourceVersion = k.nextRV()
	k.emitLocked("daemonsets", "DELETED", old)
	for _, pn := range sortedKeysOf(k.pods) {
		if ownedBy(k.pods[pn], "DaemonSet", old.Metadata.Name, old.Metadata.UID) {
			k.deletePodLocked(pn)
		}
	}
}

func (k *fakeKube) dsWriteLog() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.dsWrites)
}

func (k *fakeKube) evictLog() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.evicts)
}

// fakeDSShouldRun is the DaemonSet controller's placement: nodeSelector,
// required nodeAffinity (with the matchFields exclusions) and the template's
// taints (plus those a DaemonSet tolerates by itself). keep: a running pod
// stays (NoSchedule).
func fakeDSShouldRun(n *kNode, t kPodSpecLite) (place, keep bool) {
	place, keep = true, true
	for kk, v := range t.NodeSelector {
		if n.Metadata.Labels[kk] != v {
			return false, false
		}
	}
	if a := t.Affinity; a != nil && a.NodeAffinity != nil && a.NodeAffinity.Required != nil {
		if !slices.ContainsFunc(a.NodeAffinity.Required.NodeSelectorTerms, func(tm kNodeSelectorTerm) bool { return termMatches(tm, n) }) {
			return false, false
		}
	}
	for _, tn := range n.Spec.Taints {
		if tn.Effect != "NoSchedule" && tn.Effect != "NoExecute" {
			continue
		}
		if _, ok := dsAutoTolerated[tn.Key]; ok {
			continue
		}
		if slices.ContainsFunc(t.Tolerations, func(tl kToleration) bool { return tolerates(tl, tn) }) {
			continue
		}
		place = false
		if tn.Effect == "NoExecute" {
			keep = false
		}
	}
	return place, keep
}

// dsReconcile is the DaemonSet controller (OnDelete): a pod on every
// suitable node from the current template, pods on unsuitable ones are
// deleted; the status.
func (k *fakeKube) dsReconcile() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.ds == nil {
		return
	}
	d := k.ds
	tmpl := d.Spec.Template
	byNode := map[string]string{}
	for _, pn := range sortedKeysOf(k.pods) {
		p := k.pods[pn]
		if ownedBy(p, "DaemonSet", d.Metadata.Name, d.Metadata.UID) {
			byNode[podNodeIntent(p)] = pn
		}
	}
	readyAt := k.now().Add(-time.Hour)
	if k.readyNow {
		readyAt = k.now()
	}
	stsBusy := map[string]bool{}
	if k.stsAntiMatchesDSLocked() {
		for pn, p := range k.pods {
			if ordinal("egress", pn) >= 0 {
				stsBusy[p.Spec.NodeName] = true
			}
		}
	}
	var desired, ready, updated int32
	for node, pn := range byNode {
		if k.nodes[node] == nil {
			k.deletePodLocked(pn) // the node is deleted: the pod goes away (pod garbage collector)
			delete(byNode, node)
		}
	}
	for _, nn := range sortedKeysOf(k.nodes) {
		n := k.nodes[nn]
		place, keep := fakeDSShouldRun(n, tmpl.Spec)
		pn, has := byNode[nn]
		if has && !keep || has && !place && k.pods[pn].Metadata.DeletionTimestamp != nil {
			k.deletePodLocked(pn)
			continue
		}
		if !place && !has {
			continue
		}
		desired++
		if !has {
			created := k.now()
			pn = "egress-node-" + nn
			labels := map[string]string{}
			for kk, v := range tmpl.Metadata.Labels {
				labels[kk] = v
			}
			ann := map[string]string{}
			for kk, v := range tmpl.Metadata.Annotations {
				ann[kk] = v
			}
			ctrl := true
			p := &kPod{Metadata: kMeta{Name: pn, Namespace: "egress", Labels: labels, Annotations: ann, UID: "uid-" + pn + "-" + k.nextRV(),
				OwnerReferences: []kOwnerRef{{UID: d.Metadata.UID, Kind: "DaemonSet", Name: d.Metadata.Name, Controller: &ctrl}}, CreationTimestamp: &created}}
			p.Spec.Affinity = &kAffinity{NodeAffinity: &struct {
				Required *struct {
					NodeSelectorTerms []kNodeSelectorTerm `json:"nodeSelectorTerms"`
				} `json:"requiredDuringSchedulingIgnoredDuringExecution,omitempty"`
			}{Required: &struct {
				NodeSelectorTerms []kNodeSelectorTerm `json:"nodeSelectorTerms"`
			}{NodeSelectorTerms: []kNodeSelectorTerm{{MatchFields: []kNodeSelectorRequirement{{Key: "metadata.name", Operator: "In", Values: []string{nn}}}}}}}}
			if stsBusy[nn] {
				p.Status.Phase = "Pending"
				p.Status.Conditions = []kCondition{{Type: "PodScheduled", Status: "False", Reason: "Unschedulable",
					Message: "0/1 nodes are available: 1 node(s) didn't satisfy existing pods anti-affinity rules"}}
			} else {
				p.Spec.NodeName = nn
				p.Status.Phase = "Running"
				p.Status.Conditions = []kCondition{{Type: "PodScheduled", Status: "True"}, {Type: "Ready", Status: "True", LastTransitionTime: &readyAt}}
				if k.slowStart {
					p.Status.Conditions[1] = kCondition{Type: "Ready", Status: "False", Reason: "ContainersNotReady"}
				}
			}
			if k.podHook != nil {
				k.podHook(p)
			}
			k.pods[pn] = p
			p.Metadata.ResourceVersion = k.nextRV()
			k.emitLocked("pods", "ADDED", p)
		}
		p := k.pods[pn]
		if c := p.cond("Ready"); c != nil && c.Status == "True" {
			ready++
		}
		if p.Metadata.Annotations[AnnTemplateHash] == tmpl.Metadata.Annotations[AnnTemplateHash] {
			updated++
		}
	}
	d.Status.DesiredNumberScheduled, d.Status.CurrentNumberScheduled, d.Status.NumberReady = desired, desired, ready
	d.Status.NumberAvailable, d.Status.UpdatedNumberScheduled = ready, updated
	d.Status.ObservedGeneration = d.Metadata.Generation
	d.Metadata.ResourceVersion = k.nextRV()
	k.emitLocked("daemonsets", "MODIFIED", d)
}

// serveEviction evicts a pod (the PDB is not modelled, except evict429).
func (k *fakeKube) serveEviction(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/egress/pods/"), "/eviction")
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.evict429 {
		k.writeStatus(w, http.StatusTooManyRequests, "TooManyRequests", "Cannot evict pod as it would violate the pod's disruption budget.")
		return
	}
	if _, ok := k.pods[name]; !ok {
		k.writeStatus(w, http.StatusNotFound, "NotFound", "pod not found")
		return
	}
	var body struct {
		DeleteOptions *struct {
			Preconditions *struct {
				UID *string `json:"uid"`
			} `json:"preconditions"`
		} `json:"deleteOptions"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if d := body.DeleteOptions; d != nil && d.Preconditions != nil && d.Preconditions.UID != nil && *d.Preconditions.UID != k.pods[name].Metadata.UID {
		k.writeStatus(w, http.StatusConflict, "Conflict", "Precondition failed: UID in precondition: "+*d.Preconditions.UID+
			", UID in object meta: "+k.pods[name].Metadata.UID)
		return
	}
	k.evicts = append(k.evicts, name)
	if k.graceful {
		at := k.now()
		p := k.pods[name]
		p.Metadata.DeletionTimestamp = &at
		p.Metadata.ResourceVersion = k.nextRV()
		k.emitLocked("pods", "MODIFIED", p)
	} else {
		k.deletePodLocked(name)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"kind":"Status","status":"Success"}`))
}
