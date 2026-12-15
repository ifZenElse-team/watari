package operator

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/kube"
)

// fakeAPI is a fake API server: objects by path, GET/POST/PUT/DELETE,
// server-side apply and merge patch (simplified: a map merge), and a log of
// the field managers used for apply.
type fakeAPI struct {
	mu      sync.Mutex
	objs    map[string]map[string]any
	rv      int
	applyBy map[string][]string // path -> apply managers
	events  []map[string]any
	forbid  map[string]bool // "method path" -> 403
	fail    map[string]int  // "method path" -> this HTTP status
	// rbac: when set, the verbs allowed per "group/resource" (chartRBAC);
	// a request outside them gets 403, as from the API server. Resources
	// it does not list are not checked.
	rbac map[string]map[string]bool
	srv  *httptest.Server
}

func newFakeAPI(t *testing.T) *fakeAPI {
	f := &fakeAPI{objs: map[string]map[string]any{}, applyBy: map[string][]string{}, forbid: map[string]bool{}, fail: map[string]int{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPI) client(t *testing.T) *kube.Client {
	kc, err := kube.New(kube.Config{Server: f.srv.URL, HTTPClient: f.srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return kc
}

func merge(dst, src map[string]any) {
	for k, v := range src {
		if v == nil {
			delete(dst, k)
			continue
		}
		if sm, ok := v.(map[string]any); ok {
			if dm, ok := dst[k].(map[string]any); ok {
				merge(dm, sm)
				continue
			}
		}
		dst[k] = v
	}
}

func (f *fakeAPI) put(path string, obj map[string]any) {
	f.rv++
	md, _ := obj["metadata"].(map[string]any)
	if md == nil {
		md = map[string]any{}
		obj["metadata"] = md
	}
	md["resourceVersion"] = fmt.Sprint(f.rv)
	if md["uid"] == nil {
		md["uid"] = fmt.Sprintf("uid-%d", f.rv)
	}
	f.objs[path] = obj
}

func (f *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := r.URL.Path
	if f.forbid[r.Method+" "+path] {
		w.WriteHeader(403)
		_, _ = w.Write([]byte(`{"reason":"Forbidden","message":"forbidden"}`))
		return
	}
	if !f.allowed(r.Method, path) {
		w.WriteHeader(403)
		_, _ = w.Write([]byte(`{"reason":"Forbidden","message":"forbidden by the chart's RBAC"}`))
		return
	}
	if code := f.fail[r.Method+" "+path]; code != 0 {
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"reason":"Failure","message":"failure"}`))
		return
	}
	body, _ := io.ReadAll(r.Body)
	var in map[string]any
	_ = json.Unmarshal(body, &in)
	reply := func(code int, v any) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	notFound := func() { reply(404, map[string]any{"reason": "NotFound", "message": path}) }
	switch r.Method {
	case http.MethodGet:
		if o, ok := f.objs[path]; ok {
			reply(200, o)
			return
		}
		var items []any
		for p, o := range f.objs {
			if strings.HasPrefix(p, path+"/") && !strings.Contains(strings.TrimPrefix(p, path+"/"), "/") {
				items = append(items, o)
			}
		}
		if isCollection(path) {
			reply(200, map[string]any{"metadata": map[string]any{"resourceVersion": fmt.Sprint(f.rv)}, "items": items})
			return
		}
		notFound()
	case http.MethodPost:
		md, _ := in["metadata"].(map[string]any)
		name, _ := md["name"].(string)
		if name == "" {
			if gn, _ := md["generateName"].(string); gn != "" {
				name = fmt.Sprintf("%s%d", gn, f.rv+1)
				md["name"] = name
			}
		}
		if strings.HasSuffix(path, "/events") {
			f.events = append(f.events, in)
		}
		if _, ok := f.objs[path+"/"+name]; ok {
			reply(409, map[string]any{"reason": "AlreadyExists", "message": "already exists"})
			return
		}
		f.put(path+"/"+name, in)
		reply(201, in)
	case http.MethodPatch:
		cur, ok := f.objs[path]
		if r.Header.Get("Content-Type") == "application/apply-patch+yaml" {
			f.applyBy[path] = append(f.applyBy[path], r.URL.Query().Get("fieldManager"))
			if !ok {
				f.put(path, in)
				reply(201, in)
				return
			}
		} else if !ok {
			notFound()
			return
		}
		if md, _ := in["metadata"].(map[string]any); md != nil {
			if rv, _ := md["resourceVersion"].(string); rv != "" && rv != cur["metadata"].(map[string]any)["resourceVersion"] {
				reply(409, map[string]any{"reason": "Conflict", "message": "rv"})
				return
			}
			delete(md, "resourceVersion")
		}
		// Like the API server: metadata.generation counts the changes of spec
		// (status.observedGeneration is the workload controller's, see settle).
		before, _ := json.Marshal(cur["spec"])
		merge(cur, in)
		if after, _ := json.Marshal(cur["spec"]); string(after) != string(before) {
			md := cur["metadata"].(map[string]any)
			g, _ := md["generation"].(float64)
			md["generation"] = g + 1
		}
		f.put(path, cur)
		reply(200, cur)
	case http.MethodPut:
		target := strings.TrimSuffix(path, "/status")
		cur, ok := f.objs[target]
		if !ok {
			notFound()
			return
		}
		if strings.HasSuffix(path, "/status") {
			cur["status"] = in["status"]
		} else {
			in["metadata"].(map[string]any)["uid"] = cur["metadata"].(map[string]any)["uid"]
			cur = in
		}
		f.put(target, cur)
		reply(200, cur)
	case http.MethodDelete:
		if _, ok := f.objs[path]; !ok {
			notFound()
			return
		}
		delete(f.objs, path)
		reply(200, map[string]any{})
	}
}

// kubeSystemPath is the namespace the operator reads the cluster identifier
// from. A fake API has none until setKubeSystem (404: the operator works
// without the identifier, as it does when the read is forbidden).
var kubeSystemPath = kube.Path("", "v1", "", "namespaces", kubeIDNamespace)

// setKubeSystem creates the kube-system namespace with this UID.
func (f *fakeAPI) setKubeSystem(uid string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.put(kubeSystemPath, map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": kubeIDNamespace, "uid": uid}})
}

func (f *fakeAPI) get(path string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if o, ok := f.objs[path]; ok {
		return clone(o)
	}
	return nil
}

// names are the paths of the objects under prefix, sorted.
func (f *fakeAPI) names(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for p := range f.objs {
		if strings.HasPrefix(p, prefix) {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

func (f *fakeAPI) setEgress(t *testing.T, eg *v1.Egress) {
	b, _ := json.Marshal(eg)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	f.mu.Lock()
	f.put(egressPath(eg.Metadata.Namespace, eg.Metadata.Name), m)
	f.mu.Unlock()
}

func (f *fakeAPI) egress(t *testing.T, ns, name string) *v1.Egress {
	m := f.get(egressPath(ns, name))
	if m == nil {
		return nil
	}
	b, _ := json.Marshal(m)
	var eg v1.Egress
	if err := json.Unmarshal(b, &eg); err != nil {
		t.Fatal(err)
	}
	return &eg
}

// fakeEngine is a fake /status of the controller. It records the language
// the operator asked for (?lang=).
type fakeEngine struct {
	mu   sync.Mutex
	body string
	lang string // ?lang= of the last request
	srv  *httptest.Server
}

func newFakeEngine(t *testing.T) *fakeEngine {
	e := &fakeEngine{}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.lang = r.URL.Query().Get("lang")
		if e.body == "" {
			w.WriteHeader(503)
			return
		}
		_, _ = w.Write([]byte(e.body))
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *fakeEngine) set(body string) {
	e.mu.Lock()
	e.body = body
	e.mu.Unlock()
}

// testImage is the image of the test operators; cmName is the name of a
// ConfigMap of their configuration generation.
const testImage = "example.com/watari:v1.6.0"

func cmName(base string) string { return generationName(base, configGeneration(testImage, "")) }

func newTestOperator(t *testing.T, api *fakeAPI, eng *fakeEngine) *Operator {
	clk := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	op := New(api.client(t), Options{OperatorNamespace: "watari-system", Image: testImage,
		ControllerRole: "watari-operator-controller", Identity: "op-0",
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		StatusURL: func(string, string) string { return eng.srv.URL + "/status" },
		Now:       func() time.Time { return clk }})
	// The tests reconcile by hand: the watch scope counts as listed (the
	// cache is filled with cached/relisted where a test needs it).
	op.synced[""] = true
	return op
}

// isCollection reports whether the path is a collection (.../<resource>)
// rather than an object (.../<resource>/<name>).
func isCollection(p string) bool {
	segs := strings.Split(strings.Trim(p, "/"), "/")
	rest := segs[2:] // api/v1/…
	if segs[0] == "apis" {
		rest = segs[3:]
	}
	if len(rest) >= 2 && rest[0] == "namespaces" {
		rest = rest[2:]
	}
	return len(rest) == 1
}

// allowed checks a request against f.rbac.
func (f *fakeAPI) allowed(method, path string) bool {
	if f.rbac == nil {
		return true
	}
	segs := strings.Split(strings.Trim(path, "/"), "/")
	group, rest := "", segs[2:] // api/v1/...
	if segs[0] == "apis" {
		group, rest = segs[1], segs[3:]
	}
	if len(rest) >= 2 && rest[0] == "namespaces" {
		rest = rest[2:]
	}
	if len(rest) == 0 {
		return true
	}
	res := rest[0]
	if len(rest) >= 3 {
		res += "/" + rest[2] // subresource
	}
	verbs, listed := f.rbac[group+"/"+res]
	if !listed {
		return true
	}
	verb := map[string]string{http.MethodGet: "get", http.MethodPost: "create", http.MethodPatch: "patch",
		http.MethodPut: "update", http.MethodDelete: "delete"}[method]
	if method == http.MethodGet && len(rest) == 1 {
		verb = "list"
	}
	return verbs[verb]
}

// chartRBAC reads the operator's namespaced rules from the chart
// (charts/watari/templates/rbac.yaml, watari.operatorRules): "group/resource"
// -> verbs. Rules with a templated group or with resourceNames are left out.
func chartRBAC(t *testing.T) map[string]map[string]bool {
	t.Helper()
	b, err := os.ReadFile("../../charts/watari/templates/rbac.yaml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	start := strings.Index(text, `define "watari.operatorRules"`)
	end := strings.Index(text[start:], "{{- end }}")
	if start < 0 || end < 0 {
		t.Fatal("watari.operatorRules not found in the chart")
	}
	list := func(line string) []string {
		_, v, _ := strings.Cut(line, ":")
		v = strings.Trim(strings.TrimSpace(v), "[]")
		var out []string
		for _, x := range strings.Split(v, ",") {
			out = append(out, strings.Trim(strings.TrimSpace(x), `"`))
		}
		return out
	}
	out := map[string]map[string]bool{}
	var groups, resources []string
	for _, line := range strings.Split(text[start:start+end], "\n") {
		l := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(l, "- apiGroups:"):
			groups, resources = list(l), nil
		case strings.HasPrefix(l, "resources:"):
			resources = list(l)
		case strings.HasPrefix(l, "verbs:"):
			for _, g := range groups {
				for _, r := range resources {
					if strings.Contains(g, "{{") || strings.Contains(r, "{{") {
						continue
					}
					m := out[g+"/"+r]
					if m == nil {
						m = map[string]bool{}
						out[g+"/"+r] = m
					}
					for _, v := range list(l) {
						m[v] = true
					}
				}
			}
		case strings.HasPrefix(l, "resourceNames:"):
			for _, g := range groups {
				for _, r := range resources {
					delete(out, g+"/"+r)
				}
			}
		}
	}
	if len(out["/secrets"]) == 0 {
		t.Fatalf("no rule for secrets read from the chart: %v", out)
	}
	return out
}
