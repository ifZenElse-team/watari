package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

// pagingAPI serves a list of n pods in pages: it honours limit and continue
// (the token is the offset), and with expireAt > 0 answers 410 to the first
// continue token from that offset on, as an API server whose snapshot has
// been compacted.
type pagingAPI struct {
	mu       sync.Mutex
	n        int
	expireAt int
	expired  bool
	queries  []string
}

func (a *pagingAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	q := r.URL.Query()
	a.queries = append(a.queries, r.URL.RawQuery)
	off, _ := strconv.Atoi(q.Get("continue"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	if q.Get("continue") != "" && a.expireAt > 0 && off >= a.expireAt && !a.expired {
		a.expired = true
		w.WriteHeader(http.StatusGone)
		_, _ = w.Write([]byte(`{"kind":"Status","code":410,"reason":"Expired","message":"continue token expired"}`))
		return
	}
	end := a.n
	if limit > 0 && off+limit < a.n {
		end = off + limit
	}
	var items []kPod
	for i := off; i < end; i++ {
		items = append(items, kPod{Metadata: kMeta{Name: fmt.Sprintf("p%04d", i), Namespace: "ns", ResourceVersion: strconv.Itoa(i + 1)}})
	}
	meta := map[string]string{"resourceVersion": "4242"}
	if end < a.n {
		meta["continue"] = strconv.Itoa(end)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"metadata": meta, "items": items})
}

func pagingReflector(t *testing.T, a *pagingAPI) *reflector[kPod] {
	t.Helper()
	srv := httptest.NewServer(a)
	t.Cleanup(srv.Close)
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	kc := &kubeClient{server: srv.URL, tokenFile: tok, timeout: 5 * time.Second, httpc: srv.Client()}
	q := map[string][]string{"labelSelector": {"app=x"}}
	return newReflector("pods", "/api/v1/namespaces/ns/pods", q, kc, time.Now,
		func(p *kPod) string { return p.Metadata.Name }, func(p *kPod) string { return p.Metadata.ResourceVersion })
}

// A large collection is listed in pages (limit/continue), the label selector
// stays on every page, and the watch starts from the list's resourceVersion
// (#121).
func TestReflectorListPages(t *testing.T) {
	a := &pagingAPI{n: 2*listPageSize + 7}
	r := pagingReflector(t, a)
	rv, err := r.list(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	items, st := r.snapshot()
	if len(items) != a.n || rv != "4242" || !st.synced {
		t.Fatalf("%d items (want %d), rv %q, synced %v", len(items), a.n, rv, st.synced)
	}
	if len(a.queries) != 3 {
		t.Fatalf("pages: %v", a.queries)
	}
	for i, q := range a.queries {
		v, _ := url.ParseQuery(q)
		if v.Get("labelSelector") != "app=x" || v.Get("limit") != strconv.Itoa(listPageSize) || (i > 0) != (v.Get("continue") != "") {
			t.Fatalf("page %d: %q", i, q)
		}
	}
}

// An expired continue token (410) restarts the list once, in one response
// without a limit; nothing of the broken snapshot is kept.
func TestReflectorListContinueExpired(t *testing.T) {
	a := &pagingAPI{n: 2*listPageSize + 7, expireAt: listPageSize}
	r := pagingReflector(t, a)
	if _, err := r.list(t.Context()); err != nil {
		t.Fatal(err)
	}
	items, _ := r.snapshot()
	if len(items) != a.n {
		t.Fatalf("%d items, want %d", len(items), a.n)
	}
	last, _ := url.ParseQuery(a.queries[len(a.queries)-1])
	if len(a.queries) != 3 || last.Get("limit") != "" || last.Get("continue") != "" {
		t.Fatalf("queries: %v", a.queries)
	}
}
