package controller

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ifZenElse-team/watari/internal/filestamp"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// A minimal Kubernetes API client: plain HTTPS, the ServiceAccount token
// (re-read on every request: kubelet rotates it), the CA from a file
// (re-read when the file changes), list + watch with reconnection by
// resourceVersion and a new list after 410 Gone. client-go is not used: we
// need three lists and one subresource, and client-go means tens of
// megabytes of dependencies and hundreds of packages in the image for that.

// fieldManager is the name under which the controller changes spec.replicas
// (visible in the StatefulSet's managedFields; the time of this entry is also
// what the interval between changes is counted from, shared by both
// controller replicas).
const fieldManager = "watari-controller"

// apiError is an API response with an error (Status). Message is
// Kubernetes' own text and is kept as received.
type apiError struct {
	Code    int
	Reason  string
	Message string
}

func (e *apiError) Error() string { return e.Localize(i18n.Default) }

// Localize implements i18n.Localizer.
func (e *apiError) Localize(l i18n.Lang) string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.Code)
	}
	if e.Reason != "" {
		return i18n.T(l, "kubeapi.http_error_reason", "code", e.Code, "reason", e.Reason, "message", msg)
	}
	return i18n.T(l, "kubeapi.http_error", "code", e.Code, "message", msg)
}

// isForbidden: no permission (403) or the token was not accepted (401).
func isForbidden(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && (ae.Code == http.StatusForbidden || ae.Code == http.StatusUnauthorized)
}

func isGone(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Code == http.StatusGone
}

func isConflict(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Code == http.StatusConflict
}

type kubeStatus struct {
	Kind    string `json:"kind"`
	Code    int    `json:"code"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// kubeClient makes requests to the API server.
type kubeClient struct {
	server    string
	tokenFile string
	caFile    string
	timeout   time.Duration

	mu      sync.Mutex
	caStamp string
	httpc   *http.Client
}

// newKubeClient is a client for the settings; server "" means from inside
// the cluster.
func newKubeClient(k KubeAPI) (*kubeClient, error) {
	server := strings.TrimSuffix(k.Server, "/")
	if server == "" {
		host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
		if host == "" || port == "" {
			return nil, i18n.Errorf("kubeapi.no_server")
		}
		server = "https://" + net.JoinHostPort(host, port)
	}
	kc := &kubeClient{server: server, tokenFile: k.tokenFile(), caFile: k.caFile(), timeout: k.RequestTimeout.D()}
	if _, err := kc.client(); err != nil {
		return nil, err
	}
	return kc, nil
}

// client is the HTTP client with the CA from the file; it is recreated when
// the file changes.
func (k *kubeClient) client() (*http.Client, error) {
	stamp := filestamp.Of(k.caFile)
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.httpc != nil && stamp == k.caStamp {
		return k.httpc, nil
	}
	pem, err := os.ReadFile(k.caFile)
	if err != nil {
		if k.httpc != nil {
			return k.httpc, nil // the previous CA keeps working until the file is back
		}
		return nil, i18n.Wrap(err, "kubeapi.ca", "file", k.caFile)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, i18n.Errorf("kubeapi.ca_no_pem", "file", k.caFile)
	}
	k.httpc = &http.Client{Transport: &http.Transport{
		Proxy:               nil, // the API server is inside the cluster: no HTTP_PROXY
		TLSClientConfig:     &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     time.Minute,
	}}
	k.caStamp = stamp
	return k.httpc, nil
}

// request is a request with the token (read from the file every time).
func (k *kubeClient) request(ctx context.Context, method, path string, body any) (*http.Response, error) {
	hc, err := k.client()
	if err != nil {
		return nil, err
	}
	tok, err := os.ReadFile(k.tokenFile)
	if err != nil {
		return nil, i18n.Wrap(err, "kubeapi.token", "file", k.tokenFile)
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, k.server+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "watari-controller")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, shortErr(err)
	}
	if resp.StatusCode >= 300 {
		defer func() { _ = resp.Body.Close() }()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var st kubeStatus
		_ = json.Unmarshal(raw, &st)
		return nil, &apiError{Code: resp.StatusCode, Reason: st.Reason, Message: truncate(st.Message, 300)}
	}
	return resp, nil
}

// do is a request with a JSON response into out (deadline: request_timeout).
func (k *kubeClient) do(ctx context.Context, method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, k.timeout)
	defer cancel()
	resp, err := k.request(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out); err != nil {
		return i18n.Wrap(err, "kubeapi.decode")
	}
	return nil
}

// ---- API objects (only the fields we need) ----

type kMeta struct {
	Name              string            `json:"name"`
	Namespace         string            `json:"namespace,omitempty"`
	UID               string            `json:"uid,omitempty"`
	ResourceVersion   string            `json:"resourceVersion,omitempty"`
	Generation        int64             `json:"generation,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
	Annotations       map[string]string `json:"annotations,omitempty"`
	CreationTimestamp *time.Time        `json:"creationTimestamp,omitempty"`
	DeletionTimestamp *time.Time        `json:"deletionTimestamp,omitempty"`
	OwnerReferences   []kOwnerRef       `json:"ownerReferences,omitempty"`
	ManagedFields     []kManagedField   `json:"managedFields,omitempty"`
}

type kOwnerRef struct {
	APIVersion string `json:"apiVersion,omitempty"`
	UID        string `json:"uid"`
	Kind       string `json:"kind,omitempty"`
	Name       string `json:"name,omitempty"`
	Controller *bool  `json:"controller,omitempty"`
}

type kManagedField struct {
	Manager     string     `json:"manager"`
	Operation   string     `json:"operation"`
	Subresource string     `json:"subresource,omitempty"`
	Time        *time.Time `json:"time,omitempty"`
}

type kLabelSelector struct {
	MatchLabels      map[string]string `json:"matchLabels,omitempty"`
	MatchExpressions []struct {
		Key      string   `json:"key"`
		Operator string   `json:"operator"`
		Values   []string `json:"values,omitempty"`
	} `json:"matchExpressions,omitempty"`
}

type kToleration struct {
	Key      string `json:"key,omitempty"`
	Operator string `json:"operator,omitempty"`
	Value    string `json:"value,omitempty"`
	Effect   string `json:"effect,omitempty"`
}

type kTaint struct {
	Key    string `json:"key"`
	Value  string `json:"value,omitempty"`
	Effect string `json:"effect"`
}

type kNodeSelectorRequirement struct {
	Key      string   `json:"key"`
	Operator string   `json:"operator"`
	Values   []string `json:"values,omitempty"`
}

type kNodeSelectorTerm struct {
	MatchExpressions []kNodeSelectorRequirement `json:"matchExpressions,omitempty"`
	MatchFields      []kNodeSelectorRequirement `json:"matchFields,omitempty"`
}

type kAffinity struct {
	NodeAffinity *struct {
		Required *struct {
			NodeSelectorTerms []kNodeSelectorTerm `json:"nodeSelectorTerms"`
		} `json:"requiredDuringSchedulingIgnoredDuringExecution,omitempty"`
	} `json:"nodeAffinity,omitempty"`
	PodAntiAffinity *struct {
		Required []kPodAffinityTerm `json:"requiredDuringSchedulingIgnoredDuringExecution,omitempty"`
	} `json:"podAntiAffinity,omitempty"`
}

// kPodAffinityTerm is a term of the required podAntiAffinity (we need the
// selector and topologyKey).
type kPodAffinityTerm struct {
	LabelSelector *kLabelSelector `json:"labelSelector,omitempty"`
	Namespaces    []string        `json:"namespaces,omitempty"`
	TopologyKey   string          `json:"topologyKey"`
}

type kPodSpecLite struct {
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`
	Affinity     *kAffinity        `json:"affinity,omitempty"`
	Tolerations  []kToleration     `json:"tolerations,omitempty"`
	// TerminationGracePeriodSeconds is the graceful stop period of an
	// instance (Kubernetes default: 30s); the planned stop deadline is
	// counted from it.
	TerminationGracePeriodSeconds *int64 `json:"terminationGracePeriodSeconds,omitempty"`
	// Containers: name and image (the instance version for people: image
	// tag and digest).
	Containers []kContainerLite `json:"containers,omitempty"`
}

type kContainerLite struct {
	Name  string `json:"name"`
	Image string `json:"image,omitempty"`
}

type kStatefulSet struct {
	Metadata kMeta `json:"metadata"`
	Spec     struct {
		Replicas            *int32         `json:"replicas,omitempty"`
		Selector            kLabelSelector `json:"selector"`
		MinReadySeconds     int32          `json:"minReadySeconds,omitempty"`
		PodManagementPolicy string         `json:"podManagementPolicy,omitempty"`
		UpdateStrategy      struct {
			Type          string `json:"type,omitempty"`
			RollingUpdate *struct {
				Partition *int32 `json:"partition,omitempty"`
			} `json:"rollingUpdate,omitempty"`
		} `json:"updateStrategy"`
		Template kPodTemplate `json:"template"`
	} `json:"spec"`
	Status struct {
		ObservedGeneration int64  `json:"observedGeneration,omitempty"`
		Replicas           int32  `json:"replicas"`
		ReadyReplicas      int32  `json:"readyReplicas,omitempty"`
		AvailableReplicas  int32  `json:"availableReplicas,omitempty"`
		CurrentReplicas    int32  `json:"currentReplicas,omitempty"`
		UpdatedReplicas    int32  `json:"updatedReplicas,omitempty"`
		CurrentRevision    string `json:"currentRevision,omitempty"`
		UpdateRevision     string `json:"updateRevision,omitempty"`
	} `json:"status"`
}

// replicas is spec.replicas (Kubernetes default: 1).
func (s *kStatefulSet) replicas() int {
	if s.Spec.Replicas == nil {
		return 1
	}
	return int(*s.Spec.Replicas)
}

func (s *kStatefulSet) partition() int {
	if ru := s.Spec.UpdateStrategy.RollingUpdate; ru != nil && ru.Partition != nil {
		return int(*ru.Partition)
	}
	return 0
}

type kCondition struct {
	Type               string     `json:"type"`
	Status             string     `json:"status"`
	Reason             string     `json:"reason,omitempty"`
	Message            string     `json:"message,omitempty"`
	LastTransitionTime *time.Time `json:"lastTransitionTime,omitempty"`
}

type kPod struct {
	Metadata kMeta `json:"metadata"`
	Spec     struct {
		NodeName string `json:"nodeName,omitempty"`
		// Affinity: before a DaemonSet pod is scheduled, its node is visible
		// only here (matchFields metadata.name In [node], set by the
		// DaemonSet controller).
		Affinity *kAffinity `json:"affinity,omitempty"`
		// Volumes: only the ConfigMaps they name (configMounts).
		Volumes []kVolume `json:"volumes,omitempty"`
	} `json:"spec"`
	Status struct {
		Phase             string             `json:"phase,omitempty"`
		PodIP             string             `json:"podIP,omitempty"`
		Conditions        []kCondition       `json:"conditions,omitempty"`
		ContainerStatuses []kContainerStatus `json:"containerStatuses,omitempty"`
	} `json:"status"`
}

// kVolume is a pod volume, as far as the ConfigMaps it mounts go.
type kVolume struct {
	Name      string     `json:"name"`
	ConfigMap *kNameRef  `json:"configMap,omitempty"`
	Projected *kProjects `json:"projected,omitempty"`
}

type kNameRef struct {
	Name string `json:"name"`
}

type kProjects struct {
	Sources []struct {
		ConfigMap *kNameRef `json:"configMap,omitempty"`
	} `json:"sources"`
}

// configMaps returns the ConfigMaps the pod's volumes mount (configMap and
// projected volumes), sorted, without repeats.
func (p *kPod) configMaps() []string {
	var out []string
	add := func(r *kNameRef) {
		if r != nil && r.Name != "" && !slices.Contains(out, r.Name) {
			out = append(out, r.Name)
		}
	}
	for _, v := range p.Spec.Volumes {
		add(v.ConfigMap)
		if v.Projected != nil {
			for _, s := range v.Projected.Sources {
				add(s.ConfigMap)
			}
		}
	}
	slices.Sort(out)
	return out
}

// kContainerStatus tells why an instance does not start (the image is not
// pulled, it crashes on start): for the failure reason of a rollout.
type kContainerStatus struct {
	Name         string `json:"name"`
	Ready        bool   `json:"ready"`
	RestartCount int32  `json:"restartCount"`
	Image        string `json:"image,omitempty"`
	State        struct {
		Waiting *struct {
			Reason  string `json:"reason,omitempty"`
			Message string `json:"message,omitempty"`
		} `json:"waiting,omitempty"`
		Terminated *struct {
			Reason   string `json:"reason,omitempty"`
			ExitCode int32  `json:"exitCode"`
		} `json:"terminated,omitempty"`
	} `json:"state"`
	LastState struct {
		Terminated *struct {
			Reason   string `json:"reason,omitempty"`
			ExitCode int32  `json:"exitCode"`
		} `json:"terminated,omitempty"`
	} `json:"lastState"`
}

func (p *kPod) cond(t string) *kCondition {
	for i := range p.Status.Conditions {
		if p.Status.Conditions[i].Type == t {
			return &p.Status.Conditions[i]
		}
	}
	return nil
}

type kNode struct {
	Metadata kMeta `json:"metadata"`
	Spec     struct {
		Unschedulable bool     `json:"unschedulable,omitempty"`
		Taints        []kTaint `json:"taints,omitempty"`
	} `json:"spec"`
	Status struct {
		Conditions []kCondition `json:"conditions,omitempty"`
	} `json:"status"`
}

type kScale struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   kMeta  `json:"metadata"`
	Spec       struct {
		Replicas int32 `json:"replicas"`
	} `json:"spec"`
	Status struct {
		Replicas int32 `json:"replicas"`
	} `json:"status"`
}

// selectorString is the labelSelector for the pod list request.
func selectorString(s kLabelSelector) string {
	var parts []string
	for k, v := range s.MatchLabels {
		parts = append(parts, k+"="+v)
	}
	for _, e := range s.MatchExpressions {
		switch e.Operator {
		case "In":
			parts = append(parts, e.Key+" in ("+strings.Join(e.Values, ",")+")")
		case "NotIn":
			parts = append(parts, e.Key+" notin ("+strings.Join(e.Values, ",")+")")
		case "Exists":
			parts = append(parts, e.Key)
		case "DoesNotExist":
			parts = append(parts, "!"+e.Key)
		}
	}
	slices.Sort(parts)
	return strings.Join(parts, ",")
}

// ---- list + watch ----

// refState is the state of one list from the API.
type refState struct {
	synced    bool      // at least one list succeeded
	connected bool      // the watch is open
	lastGood  time.Time // last confirmation that the data is current (list, event, watch opened or ended normally)
	err       error     // last error (nil: none); rendered in the reader's language
	errAt     time.Time
	forbidden bool
	lists     uint64
	relists   uint64 // lists after 410 Gone
}

// reflector holds the objects of one kind from list + watch.
type reflector[T any] struct {
	name     string // statefulset | pods | nodes: for the log and the state
	path     string // list path without parameters
	query    url.Values
	kc       *kubeClient
	now      func() time.Time
	key      func(*T) string
	rv       func(*T) string
	watchFor time.Duration // watch timeoutSeconds (the stream is reopened normally)
	onChange func()
	onErr    func(name string, err error, first bool)
	onOK     func(name string) // the error is gone

	mu    sync.Mutex
	items map[string]T
	st    refState
}

func newReflector[T any](name, path string, q url.Values, kc *kubeClient, now func() time.Time,
	key, rv func(*T) string) *reflector[T] {
	return &reflector[T]{name: name, path: path, query: q, kc: kc, now: now, key: key, rv: rv,
		watchFor: 60 * time.Second, items: map[string]T{}}
}

// snapshot is a copy of the objects and the state.
func (r *reflector[T]) snapshot() ([]T, refState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]T, 0, len(r.items))
	for _, k := range sortedKeysOf(r.items) {
		out = append(out, r.items[k])
	}
	return out, r.st
}

func (r *reflector[T]) fail(err error) {
	now := r.now()
	r.mu.Lock()
	first := r.st.err == nil || r.st.err.Error() != err.Error()
	r.st.err, r.st.errAt, r.st.forbidden, r.st.connected = err, now, isForbidden(err), false
	r.mu.Unlock()
	if r.onErr != nil {
		r.onErr(r.name, err, first)
	}
}

func (r *reflector[T]) good(connected bool) {
	r.mu.Lock()
	recovered := r.st.err != nil
	r.st.lastGood, r.st.connected, r.st.err, r.st.forbidden = r.now(), connected, nil, false
	r.mu.Unlock()
	if recovered && r.onOK != nil {
		r.onOK(r.name)
	}
}

func (r *reflector[T]) changed() {
	if r.onChange != nil {
		r.onChange()
	}
}

// run lists, then watches with reconnection, until ctx is cancelled.
func (r *reflector[T]) run(ctx context.Context) {
	backoff := time.Duration(0)
	sleep := func() bool {
		backoff = min(max(backoff*2, 500*time.Millisecond), 15*time.Second)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(backoff):
			return true
		}
	}
	rv := ""
	for ctx.Err() == nil {
		if rv == "" {
			var err error
			rv, err = r.list(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				r.fail(err)
				if !sleep() {
					return
				}
				continue
			}
		}
		started := time.Now()
		next, events, err := r.watch(ctx, rv)
		switch {
		case ctx.Err() != nil:
			return
		case isGone(err):
			// The resourceVersion is too old (the API server's event log has
			// moved on): a full list again.
			r.mu.Lock()
			r.st.relists++
			r.st.connected = false
			r.mu.Unlock()
			rv = ""
			continue
		case err != nil:
			r.fail(err)
			rv = next
			if !sleep() {
				return
			}
			continue
		}
		rv = next
		if events == 0 && time.Since(started) < time.Second {
			// The stream closed at once and empty: do not hammer the API server.
			if !sleep() {
				return
			}
			continue
		}
		backoff = 0
	}
}

// listPageSize is the limit of one page of a list (the API server's
// limit/continue): a large namespace or cluster is read in pages, not in one
// response (#121).
const listPageSize = 500

// list reads the whole collection in pages of listPageSize. The pages of one
// list are one consistent snapshot; the resourceVersion the watch starts
// from is the list's (the same on every page). A continue token that has
// expired (410) restarts the list once without a limit, in one response, as
// client-go does: the snapshot cannot be continued, and paging again could
// expire again.
func (r *reflector[T]) list(ctx context.Context) (string, error) {
	type page struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
			Continue        string `json:"continue"`
		} `json:"metadata"`
		Items []T `json:"items"`
	}
	items := map[string]T{}
	limit := listPageSize
	cont := ""
	var rv string
	for {
		q := url.Values{}
		for k, v := range r.query {
			q[k] = v
		}
		if limit > 0 {
			q.Set("limit", strconv.Itoa(limit))
		}
		if cont != "" {
			q.Set("continue", cont)
		}
		var resp page
		if err := r.kc.do(ctx, http.MethodGet, r.path+"?"+q.Encode(), nil, &resp); err != nil {
			if cont != "" && isGone(err) && limit > 0 {
				items, limit, cont = map[string]T{}, 0, ""
				continue
			}
			return "", err
		}
		for i := range resp.Items {
			items[r.key(&resp.Items[i])] = resp.Items[i]
		}
		rv = resp.Metadata.ResourceVersion
		if resp.Metadata.Continue == "" || limit == 0 {
			break
		}
		cont = resp.Metadata.Continue
	}
	r.mu.Lock()
	r.items = items
	r.st.synced = true
	r.st.lists++
	r.mu.Unlock()
	r.good(false)
	r.changed()
	return rv, nil
}

// watch is one event stream from resourceVersion rv. It returns the last
// resourceVersion and the number of events; the end of the stream by
// timeoutSeconds is not an error.
func (r *reflector[T]) watch(ctx context.Context, rv string) (string, int, error) {
	q := url.Values{}
	for k, v := range r.query {
		q[k] = v
	}
	q.Set("watch", "1")
	q.Set("resourceVersion", rv)
	q.Set("allowWatchBookmarks", "true")
	q.Set("timeoutSeconds", fmt.Sprint(int(r.watchFor.Seconds())))
	// A deadline for the whole stream: the API server closes it after
	// timeoutSeconds; a hung connection is cut here.
	wctx, cancel := context.WithTimeout(ctx, r.watchFor+30*time.Second)
	defer cancel()
	resp, err := r.kc.request(wctx, http.MethodGet, r.path+"?"+q.Encode(), nil)
	if err != nil {
		return rv, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	r.good(true)
	dec := json.NewDecoder(bufio.NewReader(resp.Body))
	n := 0
	for {
		var ev struct {
			Type   string          `json:"type"`
			Object json.RawMessage `json:"object"`
		}
		if err := dec.Decode(&ev); err != nil {
			if errors.Is(err, io.EOF) {
				r.good(false) // normal end of the stream: the data is current at this moment
				return rv, n, nil
			}
			if ctx.Err() == nil && wctx.Err() != nil {
				return rv, n, i18n.Errorf("kubeapi.watch_hung", "resource", r.name)
			}
			return rv, n, fmt.Errorf("watch %s: %w", r.name, err)
		}
		n++
		switch ev.Type {
		case "ADDED", "MODIFIED", "DELETED":
			var obj T
			if err := json.Unmarshal(ev.Object, &obj); err != nil {
				return rv, n, i18n.Wrap(err, "kubeapi.watch_decode", "resource", r.name)
			}
			r.mu.Lock()
			if ev.Type == "DELETED" {
				delete(r.items, r.key(&obj))
			} else {
				r.items[r.key(&obj)] = obj
			}
			r.mu.Unlock()
			rv = r.rv(&obj)
			r.good(true)
			r.changed()
		case "BOOKMARK":
			var obj struct {
				Metadata kMeta `json:"metadata"`
			}
			_ = json.Unmarshal(ev.Object, &obj)
			if obj.Metadata.ResourceVersion != "" {
				rv = obj.Metadata.ResourceVersion
			}
			r.good(true)
		case "ERROR":
			var st kubeStatus
			_ = json.Unmarshal(ev.Object, &st)
			return rv, n, &apiError{Code: st.Code, Reason: st.Reason, Message: st.Message}
		}
	}
}

// fresh: the data may be considered current: it was confirmed (a list, an
// event, a bookmark, a watch opened or ended normally) at most staleAfter
// ago. An open watch alone is not a confirmation: a connection that died
// silently stays "open" until its deadline. A healthy watch on a quiet
// cluster confirms itself by ending and reopening (watchLife).
func (s refState) fresh(now time.Time, staleAfter time.Duration) bool {
	return s.synced && now.Sub(s.lastGood) <= staleAfter
}

// watchLife is the watch timeoutSeconds for a given stale_after: at most
// half of it (and at most a minute), so that a healthy stream without events
// is confirmed twice within stale_after.
func watchLife(staleAfter time.Duration) time.Duration {
	return min(max(staleAfter/2, 5*time.Second), 60*time.Second)
}
