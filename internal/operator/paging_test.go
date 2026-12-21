package operator

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/kube"
)

// The Egress list is read in pages (limit/continue) and the watch starts
// from the list's resourceVersion; an expired continue token restarts the
// list once without a limit (#121).
func TestListEgressesPages(t *testing.T) {
	const n = 2*listPageSize + 3
	for _, expire := range []bool{false, true} {
		t.Run(fmt.Sprintf("expire=%v", expire), func(t *testing.T) {
			var mu sync.Mutex
			var queries []string
			expired := false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				q := r.URL.Query()
				queries = append(queries, r.URL.RawQuery)
				off, _ := strconv.Atoi(q.Get("continue"))
				if expire && q.Get("continue") != "" && !expired {
					expired = true
					w.WriteHeader(http.StatusGone)
					_, _ = w.Write([]byte(`{"kind":"Status","code":410,"reason":"Expired"}`))
					return
				}
				limit, _ := strconv.Atoi(q.Get("limit"))
				end := n
				if limit > 0 && off+limit < n {
					end = off + limit
				}
				var page v1.EgressList
				page.Metadata.ResourceVersion = "77"
				for i := off; i < end; i++ {
					var e v1.Egress
					e.Metadata.Namespace, e.Metadata.Name = "ns", fmt.Sprintf("e%04d", i)
					page.Items = append(page.Items, e)
				}
				if end < n {
					page.Metadata.Continue = strconv.Itoa(end)
				}
				_ = json.NewEncoder(w).Encode(page)
			}))
			t.Cleanup(srv.Close)
			kc, err := kube.New(kube.Config{Server: srv.URL, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			o := &Operator{kc: kc}
			list, err := o.listEgresses(t.Context(), kube.Path(v1.Group, v1.Version, "", v1.Plural, ""))
			if err != nil {
				t.Fatal(err)
			}
			seen := map[string]bool{}
			for _, e := range list.Items {
				seen[e.Metadata.Name] = true
			}
			if len(list.Items) != n || len(seen) != n || list.Metadata.ResourceVersion != "77" {
				t.Fatalf("%d items (%d distinct), rv %q; queries %v", len(list.Items), len(seen), list.Metadata.ResourceVersion, queries)
			}
			// Three pages; with an expired token: the first page, the
			// refused continue, the full list without a limit.
			last := queries[len(queries)-1]
			if len(queries) != 3 || expire != (last == "") {
				t.Fatalf("queries: %v", queries)
			}
		})
	}
}
