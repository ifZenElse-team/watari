package deploy

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/bannin/internal/config"
)

// The quick start of the README edits the shipped example with `sed -i`
// (step 3: server.name and server.endpoint; step 6: read_only). The test
// takes those lines from both READMEs, runs them on a copy of both examples
// with other values, and checks that exactly the intended lines changed and
// that the result is a valid config with those values.
func TestQuickStartSedEditsExample(t *testing.T) {
	if _, err := exec.LookPath("sed"); err != nil {
		t.Skip("no sed")
	}
	// The README is for Linux (GNU sed). BSD sed (macOS) takes the same
	// expressions but needs an explicit empty suffix after -i.
	inPlace := "sed -i "
	if exec.Command("sed", "--version").Run() != nil {
		inPlace = "sed -i '' "
	}
	read := func(p string) string {
		b, err := os.ReadFile(p) // #nosec G304 -- files of the repository
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for _, doc := range []string{"../README.md", "../README.ru.md"} {
		var edits []string
		for _, line := range strings.Split(read(doc), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "sed -i ") && strings.HasSuffix(line, " /etc/bannin/config.yaml") {
				edits = append(edits, line)
			}
		}
		if len(edits) != 2 || !strings.Contains(edits[0], "$NAME") || !strings.Contains(edits[1], "read_only") {
			t.Fatalf("%s: the two sed lines of the quick start not found: %q", doc, edits)
		}
		if !strings.Contains(read(doc), "NAME=vpn1 HOST=vpn1.example.com\n") {
			t.Fatalf("%s: no line that sets NAME and HOST", doc)
		}
		for _, example := range []string{"config.example.yaml", "config.example.ru.yaml"} {
			for _, host := range []string{"vpn-7.example.net", "203.0.113.9", "[2001:db8::7]", "vpn-7.example.net:51820"} {
				orig := read(example)
				path := filepath.Join(t.TempDir(), "config.yaml")
				if err := os.WriteFile(path, []byte(orig), 0o600); err != nil {
					t.Fatal(err)
				}
				script := "set -e\nNAME=vpn-7 HOST='" + host + "'\n"
				for _, e := range edits {
					e = strings.Replace(e, "/etc/bannin/config.yaml", path, 1)
					script += inPlace + strings.TrimPrefix(e, "sed -i ") + "\n"
				}
				if out, err := exec.Command("sh", "-c", script).CombinedOutput(); err != nil { // #nosec G204 -- lines of the repository's README
					t.Fatalf("%s on %s: %v\n%s", doc, example, err, out)
				}
				got := read(path)
				c, err := config.Parse([]byte(got))
				if err != nil {
					t.Fatalf("%s on %s, host %s: %v", doc, example, host, err)
				}
				if c.Server.Name != "vpn-7" || c.Server.Endpoint != host || c.ReadOnly {
					t.Fatalf("%s on %s: name %q endpoint %q read_only %v", doc, example, c.Server.Name, c.Server.Endpoint, c.ReadOnly)
				}
				// Exactly three lines differ: name and endpoint read exactly
				// "key: value" (no comment of their own, nothing shifted;
				// the endpoint quoted, an IPv6 address needs it), read_only
				// keeps its comment.
				a, b := strings.Split(orig, "\n"), strings.Split(got, "\n")
				if len(a) != len(b) {
					t.Fatalf("%s on %s: the number of lines changed", doc, example)
				}
				var changed []string
				for i := range a {
					if a[i] != b[i] {
						changed = append(changed, strings.Fields(b[i])[0])
						want := map[string]string{"name:": "  name: vpn-7", "endpoint:": "  endpoint: '" + host + "'"}[strings.Fields(b[i])[0]]
						switch {
						case want != "" && b[i] != want:
							t.Errorf("%s on %s: %q, want %q", doc, example, b[i], want)
						case want == "" && !strings.Contains(b[i], "#"):
							t.Errorf("%s on %s: the comment is gone: %q", doc, example, b[i])
						}
					}
				}
				if strings.Join(changed, " ") != "name: endpoint: read_only:" {
					t.Fatalf("%s on %s: changed lines %q", doc, example, changed)
				}
			}
		}
	}
}
