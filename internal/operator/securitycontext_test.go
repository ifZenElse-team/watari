package operator

import (
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// What the check refuses in the passed-through security contexts, and what
// it leaves alone.
func TestUnsafeSecurityContexts(t *testing.T) {
	cases := []struct {
		name           string
		container, pod string
		want           []string // fields named in the errors
	}{
		{name: "not set"},
		{name: "strict", container: `{"allowPrivilegeEscalation":false,"privileged":false,"readOnlyRootFilesystem":true,"capabilities":{"drop":["ALL"]},"procMount":"Default","seccompProfile":{"type":"RuntimeDefault"}}`,
			pod: `{"runAsNonRoot":true,"runAsUser":65534,"seccompProfile":{"type":"RuntimeDefault"},"appArmorProfile":{"type":"Localhost","localhostProfile":"example"}}`},
		{name: "root user is the namespace's business (Pod Security Admission)", pod: `{"runAsUser":0}`},
		{name: "empty add list", container: `{"capabilities":{"add":[],"drop":["ALL"]}}`},
		{name: "privileged", container: `{"privileged":true}`, want: []string{"spec.copies.securityContext.privileged"}},
		{name: "escalation", container: `{"allowPrivilegeEscalation":true}`, want: []string{"spec.copies.securityContext.allowPrivilegeEscalation"}},
		{name: "capabilities", container: `{"capabilities":{"add":["NET_ADMIN","SYS_ADMIN"]}}`, want: []string{"spec.copies.securityContext.capabilities.add: NET_ADMIN,SYS_ADMIN"}},
		{name: "procMount", container: `{"procMount":"Unmasked"}`, want: []string{"spec.copies.securityContext.procMount: Unmasked"}},
		{name: "container profiles", container: `{"seccompProfile":{"type":"Unconfined"},"appArmorProfile":{"type":"Unconfined"}}`,
			want: []string{"spec.copies.securityContext.seccompProfile.type", "spec.copies.securityContext.appArmorProfile.type"}},
		{name: "pod profiles", pod: `{"seccompProfile":{"type":"Unconfined"},"appArmorProfile":{"type":"Unconfined"}}`,
			want: []string{"spec.copies.podSecurityContext.seccompProfile.type", "spec.copies.podSecurityContext.appArmorProfile.type"}},
		{name: "hostProcess", container: `{"windowsOptions":{"hostProcess":true}}`, pod: `{"windowsOptions":{"hostProcess":true}}`,
			want: []string{"spec.copies.securityContext.windowsOptions.hostProcess", "spec.copies.podSecurityContext.windowsOptions.hostProcess"}},
		{name: "not an object", container: `[1]`, want: []string{"spec.copies.securityContext: must be an object"}},
		{name: "everything at once", container: `{"privileged":true,"allowPrivilegeEscalation":true,"capabilities":{"add":["ALL"]}}`,
			want: []string{".privileged", ".allowPrivilegeEscalation", ".capabilities.add"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var s v1.EgressSpec
			s.Copies.SecurityContext, s.Copies.PodSecurityContext = json.RawMessage(c.container), json.RawMessage(c.pod)
			errs := unsafeSecurityContexts(&s)
			if len(errs) != len(c.want) {
				t.Fatalf("%d errors, want %d: %v", len(errs), len(c.want), errs)
			}
			text := i18n.Text(i18n.EN, specErrors(errs))
			for _, w := range c.want {
				if !strings.Contains(text, w) {
					t.Errorf("no %q in:\n%s", w, text)
				}
			}
			if len(errs) > 0 && !strings.Contains(text, AllowUnsafeSecurityContextOption) && !strings.Contains(text, "must be an object") {
				t.Errorf("the refusal does not name the operator option:\n%s", text)
			}
			if ru := i18n.Text(i18n.RU, specErrors(errs)); len(errs) > 0 && ru == text {
				t.Errorf("no Russian text: %s", ru)
			}
		})
	}
}

// An Egress asking for a privileged instance container is not applied: the
// condition says InvalidSpec with the field, a Warning event is written, no
// workload appears. With the operator option the same object is applied as
// written.
func TestReconcileRejectsUnsafeSecurityContext(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	eg := sampleEgress()
	eg.Spec.Copies.SecurityContext = json.RawMessage(`{"privileged":true,"capabilities":{"add":["NET_ADMIN"]}}`)
	api.setEgress(t, eg)
	if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
		t.Fatal(err)
	}
	c := condition(api.egress(t, "egress", "egress").Status, v1.CondReconciled)
	if c == nil || c.Status != "False" || c.Reason != ReasonInvalidSpec ||
		!strings.Contains(c.Message, "spec.copies.securityContext.privileged") ||
		!strings.Contains(c.Message, "spec.copies.securityContext.capabilities.add") ||
		!strings.Contains(c.Message, AllowUnsafeSecurityContextOption) {
		t.Fatalf("condition: %+v", c)
	}
	if api.get(path("apps", "statefulsets", "egress")) != nil || api.get(path("apps", "deployments", "egress-controller")) != nil ||
		api.get(path("", "configmaps", cmName("egress-config"))) != nil {
		t.Fatal("objects of a rejected Egress were applied")
	}
	warned := false
	for _, e := range api.events {
		if e["type"] == "Warning" && e["reason"] == ReasonInvalidSpec {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("no Warning event InvalidSpec: %v", api.events)
	}

	clk := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	allow := New(api.client(t), Options{OperatorNamespace: "watari-system", Image: testImage,
		ControllerRole: "watari-operator-controller", Identity: "op-0", AllowUnsafeSecurityContext: true,
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		StatusURL: func(string, string) string { return eng.srv.URL + "/status" },
		Now:       func() time.Time { return clk }})
	allow.synced[""] = true // reconciled by hand: the watch scope counts as listed
	if _, err := allow.reconcile(t.Context(), "egress", "egress"); err != nil {
		t.Fatal(err)
	}
	sts := api.get(path("apps", "statefulsets", "egress"))
	if sts == nil {
		t.Fatal("with the option the object must be applied")
	}
	if b, _ := json.Marshal(sts); !strings.Contains(string(b), `"privileged":true`) {
		t.Fatalf("the security context was not passed through: %s", b)
	}
}

// The beta AppArmor annotation "unconfined" in spec.copies.podAnnotations is
// refused like an Unconfined appArmorProfile (the chart's admission policy
// refuses it too), with the same InvalidSpec text; other profiles and other
// annotations are left alone.
func TestUnsafeAppArmorAnnotation(t *testing.T) {
	var s v1.EgressSpec
	s.Copies.PodAnnotations = map[string]string{
		"container.apparmor.security.beta.kubernetes.io/watari": "unconfined",
		"container.apparmor.security.beta.kubernetes.io/other":  "runtime/default",
		"example.com/note": "unconfined",
	}
	errs := unsafeSecurityContexts(&s)
	if len(errs) != 1 {
		t.Fatalf("%d errors, want 1: %v", len(errs), errs)
	}
	text := i18n.Text(i18n.EN, specErrors(errs))
	if !strings.Contains(text, "spec.copies.podAnnotations[container.apparmor.security.beta.kubernetes.io/watari]") ||
		!strings.Contains(text, AllowUnsafeSecurityContextOption) {
		t.Fatalf("text: %s", text)
	}

	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	eg := sampleEgress()
	eg.Spec.Copies.PodAnnotations = map[string]string{"container.apparmor.security.beta.kubernetes.io/watari": "unconfined"}
	api.setEgress(t, eg)
	if _, err := op.reconcile(t.Context(), "egress", "egress"); err != nil {
		t.Fatal(err)
	}
	c := condition(api.egress(t, "egress", "egress").Status, v1.CondReconciled)
	if c == nil || c.Status != "False" || c.Reason != ReasonInvalidSpec || !strings.Contains(c.Message, "podAnnotations") {
		t.Fatalf("condition: %+v", c)
	}
	if api.get(path("apps", "statefulsets", "egress")) != nil {
		t.Fatal("objects of a rejected Egress were applied")
	}
}
