package operator

import (
	"strings"
	"testing"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
)

// TestChartRBACSecrets — acceptance of 1.9.0-rc.6 (e2e upgrade from 1.8.0):
// the ownership check of rc.6 read the generated client key Secret, which
// the chart's RBAC does not allow (Secrets: create only), so an object with
// a generated Secret failed with ApplyFailed (403) on every reconciliation
// and its rollout never started. The operator runs here with the chart's
// operator rules enforced by the fake API (403 outside them): a new object
// in either mode, an object created by an earlier operator (its Secret
// already there), and one recreated while the previous object's Secret is
// still there all reconcile, with no Warning event.
func TestChartRBACSecrets(t *testing.T) {
	rbac := chartRBAC(t)
	if rbac["/secrets"]["get"] {
		t.Fatalf("the chart lets the operator read Secrets: %v", rbac["/secrets"])
	}
	n := names{ns: "egress", egress: "egress"}
	secret := path("", "secrets", n.peersClient())
	for _, c := range []struct {
		name    string
		mode    string
		prepare func(e *startEnv)
	}{
		{"fixed", "fixed", nil},
		{"daemonset", "daemonset", nil},
		{"created by an earlier operator", "daemonset", func(e *startEnv) {
			putOwned(e, secret, n.peersClient(), "egress", "uid-1", nil)
		}},
		// Only the Secret is left of the previous object: whose it is cannot
		// be read, so it is used (the limit of create-only rights).
		{"recreated, only the Secret left", "fixed", func(e *startEnv) {
			putOwned(e, secret, n.peersClient(), "egress", "uid-old", nil)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newStartEnv(t)
			eg := sampleEgress()
			eg.Spec.Copies.Mode = c.mode
			if c.mode == "daemonset" {
				eg.Spec.Copies.Count = 0
			}
			e.api.setEgress(t, eg)
			if c.prepare != nil {
				c.prepare(e)
			}
			e.api.mu.Lock()
			e.api.rbac = rbac
			e.api.mu.Unlock()
			st := e.step("")
			e.add(secretRecheck)
			st = e.step("")
			if r := condition(st, v1.CondReconciled); r == nil || r.Status != "True" {
				t.Fatalf("Reconciled %+v", r)
			}
			if w := e.warnings(); len(w) > 0 {
				t.Fatalf("warnings %v", w)
			}
			for _, ev := range e.api.events {
				if m, _ := ev["message"].(string); strings.Contains(m, "forbidden") {
					t.Fatalf("event %v", ev)
				}
			}
			if e.api.get(secret) == nil {
				t.Fatal("no client key Secret")
			}
		})
	}
}

// TestRecreatedSecretWaitWithinRBAC — recreated at once with the chart's
// RBAC enforced: the previous object's RoleBinding and client key Secret
// are still there. The RoleBinding tells that the Secret is most likely the
// previous object's too (it cannot be read): the operator waits quietly
// for both, then creates this object's own Secret (a new key). Without
// any previous dependent seen, an existing Secret is used, as before
// (TestChartRBACSecrets); a wait that outlasts previousWaitMax uses it too.
func TestRecreatedSecretWaitWithinRBAC(t *testing.T) {
	n := names{ns: "egress", egress: "egress"}
	secret := path("", "secrets", n.peersClient())
	rb := path("rbac.authorization.k8s.io", "rolebindings", n.controllerSA())
	for _, stuck := range []bool{false, true} {
		e := newStartEnv(t)
		putOwned(e, rb, n.controllerSA(), "egress", "uid-old", nil)
		putOwned(e, secret, n.peersClient(), "egress", "uid-old", nil)
		e.api.mu.Lock()
		e.api.rbac = chartRBAC(t)
		e.api.mu.Unlock()
		wantReason := func(when, reason, msg string) {
			t.Helper()
			c := condition(e.step(""), v1.CondReconciled)
			if c == nil || c.Reason != reason || !strings.Contains(c.Message, msg) {
				t.Fatalf("stuck=%v, %s: Reconciled %+v", stuck, when, c)
			}
		}
		wantReason("RoleBinding there", ReasonWaitingForPrevious, "RoleBinding "+n.controllerSA())
		e.api.mu.Lock()
		delete(e.api.objs, rb)
		e.api.mu.Unlock()
		e.add(2 * time.Second)
		wantReason("Secret there", ReasonWaitingForPrevious, "Secret "+n.peersClient())
		if stuck {
			e.add(previousWaitMax)
			wantReason("after the wait", ReasonReconciled, "")
			if uid := ownerUID(e, secret); uid != "uid-old" {
				t.Fatalf("the Secret was replaced: %q", uid)
			}
		} else {
			e.api.mu.Lock()
			delete(e.api.objs, secret)
			e.api.mu.Unlock()
			e.add(2 * time.Second)
			wantReason("collected", ReasonReconciled, "")
			if uid := ownerUID(e, secret); uid != "uid-1" {
				t.Fatalf("Secret owner %q, want this object's", uid)
			}
			// Its own Secret found by the next check is not waited for.
			e.add(secretRecheck)
			wantReason("own Secret rechecked", ReasonReconciled, "")
		}
		if w := e.warnings(); len(w) > 0 {
			t.Fatalf("stuck=%v: warnings %v", stuck, w)
		}
	}
}
