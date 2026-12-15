// Command dashboard writes the Grafana dashboard of watari
// (charts/watari/dashboards/watari.json) from its source in
// internal/dashboard. Run it with `go generate ./internal/dashboard` (or
// `go run ./hack/dashboard` from the repository root); a test checks that
// the file in the repository is up to date.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ifZenElse-team/watari/internal/dashboard"
)

func main() {
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		fmt.Fprintln(os.Stderr, "dashboard: not in a git checkout:", err)
		os.Exit(1)
	}
	b, err := dashboard.JSON()
	if err != nil {
		fmt.Fprintln(os.Stderr, "dashboard:", err)
		os.Exit(1)
	}
	path := filepath.Join(strings.TrimSpace(string(out)), dashboard.File)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "dashboard:", err)
		os.Exit(1)
	}
}
