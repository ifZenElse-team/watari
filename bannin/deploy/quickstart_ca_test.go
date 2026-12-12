package deploy

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/bannin/internal/config"
)

// The quick start with a client certificate from a CA (#31) switches the
// shipped example to tls.mode ca with one sed line. The test takes that line
// from both READMEs, runs it after the two lines of the pinned quick start
// on a copy of both examples, and checks that exactly the mode and the
// client_ca_file lines changed and that the result is a valid ca-mode
// config with the CA file that `bannin keygen -client-ca` installs.
func TestCAQuickStartSedEditsExample(t *testing.T) {
	if _, err := exec.LookPath("sed"); err != nil {
		t.Skip("no sed")
	}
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
	const caFile = "/etc/bannin/tls/client-ca.crt"
	for _, doc := range []string{"../README.md", "../README.ru.md"} {
		text := read(doc)
		var base, ca []string
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "sed -i ") || !strings.HasSuffix(line, " /etc/bannin/config.yaml") {
				continue
			}
			if strings.Contains(line, "client_ca_file") {
				ca = append(ca, line)
			} else {
				base = append(base, line)
			}
		}
		if len(base) != 2 || len(ca) != 1 {
			t.Fatalf("%s: sed lines: quick start %q, CA %q", doc, base, ca)
		}
		for _, want := range []string{"-client-ca /root/client-ca.crt", "bannin client add -name watari-watari-3fa9c1 -uri ", "bannin rejected"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: the CA quick start has no %q", doc, want)
			}
		}
		for _, example := range []string{"config.example.yaml", "config.example.ru.yaml"} {
			orig := read(example)
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(orig), 0o600); err != nil {
				t.Fatal(err)
			}
			script := "set -e\nNAME=vpn-7 HOST=vpn-7.example.net\n"
			for _, e := range append(base, ca...) {
				e = strings.Replace(e, "/etc/bannin/config.yaml", path, 1)
				script += inPlace + strings.TrimPrefix(e, "sed -i ") + "\n"
			}
			if out, err := exec.Command("sh", "-c", script).CombinedOutput(); err != nil { // #nosec G204 -- lines of the repository's README
				t.Fatalf("%s on %s: %v\n%s", doc, example, err, out)
			}
			got := read(path)
			c, err := config.Parse([]byte(got))
			if err != nil {
				t.Fatalf("%s on %s: %v", doc, example, err)
			}
			if c.TLS.Mode != config.ModeCA || c.TLS.ClientCAFile != caFile || c.TLS.CertFile != "/etc/bannin/tls/agent.crt" {
				t.Fatalf("%s on %s: tls %+v", doc, example, c.TLS)
			}
			a, b := strings.Split(orig, "\n"), strings.Split(got, "\n")
			if len(a) != len(b) {
				t.Fatalf("%s on %s: the number of lines changed", doc, example)
			}
			var changed []string
			for i := range a {
				if a[i] != b[i] {
					changed = append(changed, strings.Fields(b[i])[0])
				}
			}
			if strings.Join(changed, " ") != "name: endpoint: mode: client_ca_file: read_only:" &&
				strings.Join(changed, " ") != "name: endpoint: mode: client_ca_file:" {
				t.Fatalf("%s on %s: changed lines %q", doc, example, changed)
			}
		}
	}
	// install.sh names the choice and the README section.
	script := read("install.sh")
	for _, want := range []string{"Quick start: client certificate from a CA", "-client-ca", "-uri"} {
		if !strings.Contains(script, want) {
			t.Errorf("install.sh: the hint has no %q", want)
		}
	}
	if !strings.Contains(read("../README.md"), "### Quick start: client certificate from a CA") {
		t.Error("README.md: the section install.sh names is missing")
	}
}
