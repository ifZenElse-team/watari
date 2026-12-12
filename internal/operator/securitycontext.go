package operator

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// AllowUnsafeSecurityContextOption is the name of the chart value (and of
// the operator flag in words) that lifts the security context checks; the
// refusal text names it.
const AllowUnsafeSecurityContextOption = "allowUnsafeSecurityContext"

// unsafeSecurityContexts checks the security contexts an Egress passes
// through to the instance pods (spec.copies.securityContext and
// spec.copies.podSecurityContext). The CRD keeps them schemaless, so the API
// server accepts anything a pod accepts; whoever may write an Egress could
// otherwise ask for a privileged pod. Refused: privileged,
// allowPrivilegeEscalation, added capabilities, a procMount other than
// Default, the Unconfined seccomp and AppArmor profiles and Windows
// hostProcess (the host namespaces of a security context). The cluster
// administrator lifts the check with Options.AllowUnsafeSecurityContext.
//
// The CRD cannot express this as CEL rules: the fields are schemaless (CEL
// does not see them), and a rule in the CRD could not be lifted by the
// operator option.
func unsafeSecurityContexts(s *v1.EgressSpec) []error {
	var errs []error
	bad := func(field string, value any) {
		errs = append(errs, i18n.Errorf("op.spec.unsafe_security_context", "field", field,
			"value", fmt.Sprint(value), "option", AllowUnsafeSecurityContextOption))
	}
	for _, c := range []struct {
		field     string
		raw       v1.Object
		container bool
	}{
		{"spec.copies.securityContext", s.Copies.SecurityContext, true},
		{"spec.copies.podSecurityContext", s.Copies.PodSecurityContext, false},
	} {
		if len(c.raw) == 0 || string(c.raw) == "null" {
			continue
		}
		var sc map[string]any
		if err := json.Unmarshal(c.raw, &sc); err != nil {
			errs = append(errs, i18n.Errorf("op.spec.security_context_object", "field", c.field))
			continue
		}
		if c.container {
			for _, k := range []string{"privileged", "allowPrivilegeEscalation"} {
				if v, _ := sc[k].(bool); v {
					bad(c.field+"."+k, true)
				}
			}
			if caps, _ := sc["capabilities"].(map[string]any); caps != nil {
				if add, _ := caps["add"].([]any); len(add) > 0 {
					names := make([]string, 0, len(add))
					for _, a := range add {
						names = append(names, fmt.Sprint(a))
					}
					bad(c.field+".capabilities.add", strings.Join(names, ","))
				}
			}
			if v, ok := sc["procMount"]; ok && v != nil && v != "Default" {
				bad(c.field+".procMount", v)
			}
		}
		for _, k := range []string{"seccompProfile", "appArmorProfile"} {
			if p, _ := sc[k].(map[string]any); p != nil && p["type"] == "Unconfined" {
				bad(c.field+"."+k+".type", "Unconfined")
			}
		}
		if w, _ := sc["windowsOptions"].(map[string]any); w != nil {
			if v, _ := w["hostProcess"].(bool); v {
				bad(c.field+".windowsOptions.hostProcess", true)
			}
		}
	}
	// The beta AppArmor annotation does what appArmorProfile does; the
	// admission policy of the chart refuses it too.
	for _, k := range slices.Sorted(maps.Keys(s.Copies.PodAnnotations)) {
		if strings.HasPrefix(k, appArmorAnnotationPrefix) && s.Copies.PodAnnotations[k] == "unconfined" {
			bad("spec.copies.podAnnotations["+k+"]", "unconfined")
		}
	}
	return errs
}

// appArmorAnnotationPrefix is the beta per-container AppArmor annotation.
const appArmorAnnotationPrefix = "container.apparmor.security.beta.kubernetes.io/"
