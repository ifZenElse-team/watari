package deploy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Round 3 of 1.9.0-rc.4: an update replaced /etc/systemd/system/bannin.service
// and printed only "installed …" between the binary line and "not touched":
// an edited unit was lost without a word. Now the same unit is left alone
// silently; a different one is replaced with a backup (.bak), a daemon-reload
// and a plain message that names the drop-in for own changes; a missing one
// is installed (first installation).
func TestInstallUnit(t *testing.T) {
	shells(t, func(t *testing.T, shell string) {
		e := newShEnv(t, shell, false)
		// root-only install(1) and systemctl are stand-ins: copy, log.
		e.write("bin/install", "#!/bin/sh\nwhile [ $# -gt 2 ]; do shift; done\ncp \"$1\" \"$2\"\n", 0o755)
		e.write("bin/systemctl", "#!/bin/sh\necho \"$*\" >> \"$PWD/systemctl.log\"\n", 0o755)
		e.write("new.service", "[Service]\nExecStart=/usr/local/bin/bannin serve\n", 0o644)
		run := func() string {
			t.Helper()
			_ = os.Remove(filepath.Join(e.dir, "systemctl.log"))
			out, code := e.run(`install_unit new.service unit.service; echo "changed=$UNIT_CHANGED"`)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, out)
			}
			return out
		}

		// First installation.
		if out := run(); out != "installed unit.service\nchanged=1\n" ||
			e.read("systemctl.log") != "daemon-reload\n" || e.read("unit.service") != e.read("new.service") {
			t.Fatalf("first: %q, systemctl %q", out, e.read("systemctl.log"))
		}
		// The same unit: nothing done, nothing said.
		if out := run(); out != "changed=0\n" || e.read("systemctl.log") != "" {
			t.Fatalf("the same: %q, systemctl %q", out, e.read("systemctl.log"))
		}
		if _, err := os.Stat(filepath.Join(e.dir, "unit.service.bak")); err == nil {
			t.Fatal("a backup of an identical unit")
		}
		// An edited (or older) unit: replaced, kept as .bak, said plainly.
		e.write("unit.service", "[Service]\nExecStart=/usr/local/bin/bannin serve\nEnvironment=MINE=1\n", 0o644)
		out := run()
		for _, want := range []string{"replaced the systemd unit unit.service",
			"the previous one saved as unit.service.bak", "systemctl edit bannin", "changed=1"} {
			if !strings.Contains(out, want) {
				t.Errorf("replaced: no %q in %q", want, out)
			}
		}
		if e.read("unit.service.bak") != "[Service]\nExecStart=/usr/local/bin/bannin serve\nEnvironment=MINE=1\n" ||
			e.read("unit.service") != e.read("new.service") || e.read("systemctl.log") != "daemon-reload\n" {
			t.Fatalf("replaced: bak %q, unit %q, systemctl %q", e.read("unit.service.bak"), e.read("unit.service"), e.read("systemctl.log"))
		}
	})
	// The installation uses it for the unit, and a written unit restarts the service.
	b, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `install_unit "$TMP/bannin.service" /etc/systemd/system/bannin.service`+"\n"+`[ "$UNIT_CHANGED" = 0 ] || CHANGED=1`) {
		t.Error("install.sh does not install the unit with install_unit")
	}
}
