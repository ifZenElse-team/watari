package operator

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The samples examples/*.yaml pass the schema of the generated CRD
// (deploy/crd/egresses.yaml), the way the API server checks an applied
// object: types, required fields, unknown fields, enum, pattern, lengths and
// limits. TestExamplesRender decodes the samples into the Go types, which
// knows nothing of patterns and enums: an empty string in a field with a
// pattern passed it and was rejected by a cluster. CEL rules
// (x-kubernetes-validations) are not evaluated here.
func TestExamplesMatchCRDSchema(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/crd/egresses.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var crd map[string]any
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	version := crd["spec"].(map[string]any)["versions"].([]any)[0].(map[string]any)
	schema := version["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)
	files, _ := filepath.Glob("../../examples/*.yaml")
	if len(files) < 2 {
		t.Fatalf("samples: %v", files)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := yaml.Unmarshal(raw, &m); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		// The API server checks apiVersion, kind and metadata itself.
		for _, k := range []string{"apiVersion", "kind", "metadata"} {
			delete(m, k)
		}
		for _, e := range schemaErrors(t, schema, m, "") {
			t.Errorf("%s: %s", f, e)
		}
	}

	// The check itself rejects what the API server rejects.
	bad := map[string]any{"spec": map[string]any{
		"image":         map[string]any{"tag": ""},
		"notifications": map[string]any{"language": ""},
		"copies":        map[string]any{"count": "two"},
		"noSuchField":   true,
	}}
	got := strings.Join(schemaErrors(t, schema, bad, ""), "\n")
	for _, want := range []string{".spec.image.tag: ", ".spec.notifications.language: ", ".spec.copies.count: ",
		".spec.noSuchField: unknown field", ".spec: required field servers"} {
		if !strings.Contains(got, want) {
			t.Errorf("no error %q in:\n%s", want, got)
		}
	}
}

// schemaErrors checks a value against a structural OpenAPI v3 schema of a
// CRD. It knows the keywords the generator (hack/gen) emits and fails the
// test on any other one, so that a new keyword is not silently skipped.
func schemaErrors(t *testing.T, schema map[string]any, v any, path string) []string {
	t.Helper()
	var errs []string
	bad := func(format string, a ...any) { errs = append(errs, cmp.Or(path, ".")+": "+fmt.Sprintf(format, a...)) }
	num := func(k string) (float64, bool) {
		switch n := schema[k].(type) {
		case int:
			return float64(n), true
		case float64:
			return n, true
		}
		return 0, false
	}
	for k := range schema {
		switch k {
		case "type", "properties", "required", "additionalProperties", "items", "enum", "pattern", "minLength", "maxLength",
			"minimum", "maximum", "maxItems", "minItems", "x-kubernetes-preserve-unknown-fields",
			"description", "default", "format", "x-kubernetes-validations", "x-kubernetes-list-type", "x-kubernetes-list-map-keys":
		default:
			t.Fatalf("%s: schema keyword %q is not known to this test", path, k)
		}
	}
	if enum, ok := schema["enum"].([]any); ok && !slices.Contains(enum, v) {
		bad("%v is not one of %v", v, enum)
	}
	switch schema["type"] {
	case "object":
		m, ok := v.(map[string]any)
		if !ok {
			bad("must be an object, got %T", v)
			break
		}
		props, _ := schema["properties"].(map[string]any)
		extra, _ := schema["additionalProperties"].(map[string]any)
		preserve, _ := schema["x-kubernetes-preserve-unknown-fields"].(bool)
		required, _ := schema["required"].([]any)
		for _, r := range required {
			if m[r.(string)] == nil {
				bad("required field %s is not set", r)
			}
		}
		for _, k := range slices.Sorted(maps.Keys(m)) {
			// A null in a field that is not nullable is dropped by the API server.
			if m[k] == nil {
				continue
			}
			switch p, known := props[k].(map[string]any); {
			case known:
				errs = append(errs, schemaErrors(t, p, m[k], path+"."+k)...)
			case extra != nil:
				errs = append(errs, schemaErrors(t, extra, m[k], path+"."+k)...)
			case !preserve:
				errs = append(errs, path+"."+k+": unknown field")
			}
		}
	case "array":
		l, ok := v.([]any)
		if !ok {
			bad("must be an array, got %T", v)
			break
		}
		if n, ok := num("maxItems"); ok && float64(len(l)) > n {
			bad("more than %v items", n)
		}
		if n, ok := num("minItems"); ok && float64(len(l)) < n {
			bad("fewer than %v items", n)
		}
		if items, ok := schema["items"].(map[string]any); ok {
			for i, e := range l {
				errs = append(errs, schemaErrors(t, items, e, fmt.Sprintf("%s[%d]", path, i))...)
			}
		}
	case "string":
		s, ok := v.(string)
		if !ok {
			bad("must be a string, got %T", v)
			break
		}
		if p, ok := schema["pattern"].(string); ok && !regexp.MustCompile(p).MatchString(s) {
			bad("%q does not match %s", s, p)
		}
		if n, ok := num("minLength"); ok && float64(len(s)) < n {
			bad("%q is shorter than %v", s, n)
		}
		if n, ok := num("maxLength"); ok && float64(len(s)) > n {
			bad("longer than %v", n)
		}
	case "integer", "number":
		var n float64
		switch x := v.(type) {
		case int:
			n = float64(x)
		case float64:
			n = x
			if schema["type"] == "integer" && x != float64(int64(x)) {
				bad("must be an integer, got %v", x)
			}
		default:
			bad("must be a number, got %T", v)
			return errs
		}
		if lo, ok := num("minimum"); ok && n < lo {
			bad("%v is less than %v", n, lo)
		}
		if hi, ok := num("maximum"); ok && n > hi {
			bad("%v is greater than %v", n, hi)
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			bad("must be a boolean, got %T", v)
		}
	default:
		t.Fatalf("%s: schema type %v is not known to this test", path, schema["type"])
	}
	return errs
}
