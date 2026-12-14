package operator

import (
	"strings"
	"testing"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
)

// putOwned puts an object owned by the Egress name/uid into the fake API
// (meta: extra metadata, such as a deletionTimestamp).
func putOwned(e *startEnv, p, name, owner, uid string, meta map[string]any) {
	md := map[string]any{"name": name, "namespace": "egress",
		"ownerReferences": []any{map[string]any{"apiVersion": v1.APIVersion, "kind": v1.Kind, "name": owner, "uid": uid, "controller": true}}}
	for k, v := range meta {
		md[k] = v
	}
	e.api.mu.Lock()
	e.api.put(p, map[string]any{"metadata": md,
		"spec": map[string]any{"selector": map[string]any{"matchLabels": map[string]any{"app": "old"}}}})
	e.api.mu.Unlock()
}

func ownerUID(e *startEnv, p string) string {
	o := e.api.get(p)
	if o == nil {
		return ""
	}
	refs, _ := o["metadata"].(map[string]any)["ownerReferences"].([]any)
	if len(refs) == 0 {
		return "-"
	}
	uid, _ := refs[0].(map[string]any)["uid"].(string)
	return uid
}

func (e *startEnv) warnings() []string {
	var out []string
	for _, ev := range e.events() {
		if strings.HasPrefix(ev, "Warning/") {
			out = append(out, ev)
		}
	}
	return out
}

// TestRecreatedWaitsForPreviousObjects — round 4 of 1.9.0-rc.5: an object
// deleted and applied again at once found the RoleBinding of the deleted
// one (same name, the old UID) not collected yet, and said "RoleBinding
// egress-controller already belongs to another object (Egress/egress)" as a
// Warning. An object of an Egress of the same name with another UID is the
// deleted previous object's: the operator waits for the garbage collector
// quietly (WaitingForPrevious, Normal), does not take it over, and creates
// its own once it is gone. The same for every kind it creates and may read
// (the generated Secrets it may only create: TestChartRBACSecrets).
func TestRecreatedWaitsForPreviousObjects(t *testing.T) {
	n := names{ns: "egress", egress: "egress"}
	for _, it := range []struct{ kind, path, name string }{
		{"StatefulSet", path("apps", "statefulsets", n.copies()), n.copies()},
		{"Deployment", path("apps", "deployments", n.controller()), n.controller()},
		{"ServiceAccount", path("", "serviceaccounts", n.controllerSA()), n.controllerSA()},
		{"RoleBinding", path("rbac.authorization.k8s.io", "rolebindings", n.controllerSA()), n.controllerSA()},
		{"Service", path("", "services", n.headless()), n.headless()},
		{"ConfigMap", path("", "configmaps", cmName(n.copiesConfig())), cmName(n.copiesConfig())},
	} {
		t.Run(it.kind, func(t *testing.T) {
			e := newStartEnv(t)
			putOwned(e, it.path, it.name, "egress", "uid-old", nil)
			st := e.step("")
			c := condition(st, v1.CondReconciled)
			if c == nil || c.Status != "False" || c.Reason != ReasonWaitingForPrevious ||
				!strings.Contains(c.Message, it.kind+" "+it.name+" still belongs to the deleted previous Egress") {
				t.Fatalf("Reconciled: %+v", c)
			}
			if w := e.warnings(); len(w) > 0 {
				t.Fatalf("warnings while the previous object's %s is there: %v", it.kind, w)
			}
			if uid := ownerUID(e, it.path); uid != "uid-old" {
				t.Fatalf("the previous object's %s was touched: owner %q", it.kind, uid)
			}
			if d, _ := e.op.reconcile(t.Context(), "egress", "egress"); d != previousRetry {
				t.Fatalf("retry in %v, want %v", d, previousRetry)
			}
			// The garbage collector removes it.
			e.add(3 * time.Second)
			e.api.mu.Lock()
			delete(e.api.objs, it.path)
			e.api.mu.Unlock()
			st = e.step("")
			if c := condition(st, v1.CondReconciled); c == nil || c.Status != "True" {
				t.Fatalf("after the removal: %+v", c)
			}
			if uid := ownerUID(e, it.path); uid != "uid-1" {
				t.Fatalf("%s after the removal: owner %q, want this object's", it.kind, uid)
			}
			if w := e.warnings(); len(w) > 0 {
				t.Fatalf("warnings: %v", w)
			}
		})
	}
}

// An object being deleted (deletionTimestamp) is waited for too, whoever
// owns it.
func TestWaitsForObjectBeingDeleted(t *testing.T) {
	e := newStartEnv(t)
	p := path("", "services", "egress-headless")
	putOwned(e, p, "egress-headless", "other", "uid-other", map[string]any{"deletionTimestamp": "2026-12-10T11:59:59Z"})
	st := e.step("")
	if c := condition(st, v1.CondReconciled); c == nil || c.Reason != ReasonWaitingForPrevious {
		t.Fatalf("Reconciled: %+v", c)
	}
	if w := e.warnings(); len(w) > 0 {
		t.Fatalf("warnings: %v", w)
	}
}

// A previous object's dependent that is not removed within previousWaitMax
// is a problem: OwnedByOther, a Warning event, still not taken over. An
// object of a live Egress of another name stays OwnedByOther at once
// (TestReconcileOwnedByOther).
func TestPreviousObjectNotRemoved(t *testing.T) {
	e := newStartEnv(t)
	p := path("rbac.authorization.k8s.io", "rolebindings", "egress-controller")
	putOwned(e, p, "egress-controller", "egress", "uid-old", nil)
	e.step("")
	e.add(previousWaitMax - time.Second)
	if c := condition(e.step(""), v1.CondReconciled); c == nil || c.Reason != ReasonWaitingForPrevious {
		t.Fatalf("within the wait: %+v", c)
	}
	e.add(time.Second)
	c := condition(e.step(""), v1.CondReconciled)
	if c == nil || c.Reason != ReasonOwnedByOther || !strings.Contains(c.Message, "after 2m") {
		t.Fatalf("after the wait: %+v", c)
	}
	if w := e.warnings(); len(w) != 1 || w[0] != "Warning/"+ReasonOwnedByOther {
		t.Fatalf("warnings: %v", w)
	}
	if uid := ownerUID(e, p); uid != "uid-old" {
		t.Fatalf("taken over: %q", uid)
	}
}
