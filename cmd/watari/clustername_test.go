package main

import (
	"bytes"
	"strings"
	"testing"
)

// -cluster-name / WATARI_CLUSTER_NAME is optional and must fit the peers
// cluster format: [a-z0-9-]{1,20}.
func TestRunOperatorClusterName(t *testing.T) {
	t.Setenv("WATARI_IMAGE", "example.com/watari:v1")
	t.Setenv("WATARI_LANG", "en")
	t.Setenv("WATARI_CONTROLLER_ROLE", "r")
	t.Setenv("WATARI_CLUSTER_NAME", "")
	t.Setenv("KUBERNETES_SERVICE_HOST", "") // a valid start stops at the API client
	for _, v := range []string{"East", "a_b", "a.b", strings.Repeat("a", 21)} {
		var out bytes.Buffer
		if code := runOperator([]string{"-cluster-name", v}, &out); code != 2 || !strings.Contains(out.String(), "-cluster-name (WATARI_CLUSTER_NAME)") || !strings.Contains(out.String(), v) {
			t.Errorf("-cluster-name %q: %d %q", v, code, out.String())
		}
	}
	var out bytes.Buffer
	t.Setenv("WATARI_CLUSTER_NAME", "Not Valid")
	if code := runOperator(nil, &out); code != 2 || !strings.Contains(out.String(), "-cluster-name (WATARI_CLUSTER_NAME)") {
		t.Fatalf("WATARI_CLUSTER_NAME: %d %q", code, out.String())
	}
	// the flag wins over the variable; a valid or empty name passes the check
	for _, args := range [][]string{{"-cluster-name", "east-1"}, {"-cluster-name", ""}} {
		out.Reset()
		if code := runOperator(args, &out); code != 1 || strings.Contains(out.String(), "-cluster-name") {
			t.Fatalf("%q: %d %q", args, code, out.String())
		}
	}
	t.Setenv("WATARI_CLUSTER_NAME", strings.Repeat("a", 20))
	out.Reset()
	if code := runOperator(nil, &out); code != 1 || strings.Contains(out.String(), "-cluster-name") {
		t.Fatalf("a valid WATARI_CLUSTER_NAME: %d %q", code, out.String())
	}
}
