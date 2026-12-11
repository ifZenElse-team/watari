package netstack_test

// Guard of the copy: the source package tun/netstack in the library (the
// version in go.mod) and our copy must match the recorded fingerprints. If the
// library was updated and the package in it changed, the test fails and asks
// to check the copy against UPSTREAM.md; if the copy was edited, the test
// asks to update the fingerprint (and the description of the differences in
// UPSTREAM.md).

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	upstreamModule = "github.com/amnezia-vpn/amneziawg-go/v3"
	upstreamPkg    = "tun/netstack"
	// Fingerprints: see UPSTREAM.md ("The guard").
	upstreamVersion = "v3.1.20261116"
	upstreamHash    = "eac72c777ef215cbf526977311e8e67d108bdd850210807cbfa82dca90d810e8"
	copyHash        = "f8580016b406ab2bccef235ecc0699e08d3b45d9c0bd46f3d0507e23c9654414"
)

// packageHash is the fingerprint of the package sources: sha256 over lines
// "name\x00sha256(content)\n" for all *.go files (except _test.go) of the
// directory, in alphabetical order. Subdirectories (examples) are not included.
func packageHash(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") && !strings.HasSuffix(e.Name(), "_test.go") {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	h := sha256.New()
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(dir, n)) //nolint:gosec // module directory from go list
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(b)
		h.Write([]byte(n + "\x00" + hex.EncodeToString(sum[:]) + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func fileHash(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // a repository file
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// unavailable: the source is missing. In CI this is an error (modules are
// downloaded there); locally the test is skipped with a warning.
func unavailable(t *testing.T, why string) {
	t.Helper()
	msg := "source package " + upstreamModule + "/" + upstreamPkg + " is unavailable (" + why + "), nothing to check the copy against"
	if os.Getenv("CI") != "" {
		t.Fatal(msg)
	}
	t.Skip("WARNING: " + msg + "; run go mod download")
}

func TestUpstreamPackageUnchanged(t *testing.T) {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Version}}\t{{.Dir}}", upstreamModule).Output() //nolint:gosec // constant arguments
	if err != nil {
		unavailable(t, "go list: "+err.Error())
	}
	version, dir, _ := strings.Cut(strings.TrimSpace(string(out)), "\t")
	if dir == "" {
		unavailable(t, "module not downloaded")
	}
	src := filepath.Join(dir, filepath.FromSlash(upstreamPkg))
	if _, err := os.Stat(filepath.Join(src, "tun.go")); err != nil {
		unavailable(t, err.Error())
	}
	got := packageHash(t, src)
	if version == upstreamVersion && got == upstreamHash {
		return
	}
	hint := ""
	if b, err := os.ReadFile(filepath.Join(src, "tun.go")); err == nil && //nolint:gosec // module directory
		!strings.Contains(string(b), "close(tun.incomingPacket)") {
		hint = "\nIt looks like the race was fixed in the library (Close no longer closes incomingPacket): " +
			"check the sign in UPSTREAM.md; perhaps the copy can be deleted and the library package used again."
	}
	t.Fatalf("package %s/%s changed in the library, check the copy: internal/netstack/UPSTREAM.md\n"+
		"  in go.mod: %s, fingerprint %s\n  recorded: %s, fingerprint %s%s",
		upstreamModule, upstreamPkg, version, got, upstreamVersion, upstreamHash, hint)
}

func TestCopyMatchesRecordedDiff(t *testing.T) {
	if got := fileHash(t, "tun.go"); got != copyHash {
		t.Fatalf("internal/netstack/tun.go changed (fingerprint %s, recorded %s): differences from the original "+
			"must be described in UPSTREAM.md; update the diff there and copyHash in this test", got, copyHash)
	}
}
