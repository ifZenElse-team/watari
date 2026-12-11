package operator

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"go.yaml.in/yaml/v3"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
)

// The samples examples/*.yaml (including the *.ru.yaml ones) are valid Egress
// objects (no unknown fields), and they render into configs that the
// instance and the controller accept.
func TestExamplesRender(t *testing.T) {
	files, _ := filepath.Glob("../../examples/*.yaml")
	if len(files) < 2 {
		t.Fatalf("samples: %v", files)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var m any
		if err := yaml.Unmarshal(raw, &m); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		j, _ := json.Marshal(m)
		dec := json.NewDecoder(bytes.NewReader(j))
		dec.DisallowUnknownFields()
		var eg v1.Egress
		if err := dec.Decode(&eg); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if eg.APIVersion != v1.APIVersion || eg.Kind != v1.Kind {
			t.Fatalf("%s: %s %s", f, eg.APIVersion, eg.Kind)
		}
		if eg.Metadata.Namespace == "" {
			eg.Metadata.Namespace = "default"
		}
		// As the operator does: defaults, then the peers cluster (spec or default).
		eg = withDefaults(&eg)
		if eg.Spec.Peers != nil {
			eg.Spec.Peers.Cluster = (&Operator{}).peersCluster(&eg)
		}
		eg.Metadata.UID = "u"
		if err := validateSpec(&eg.Spec); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if _, err := render(sampleInput(&eg)); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
}
