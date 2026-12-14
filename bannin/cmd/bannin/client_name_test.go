package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Round 3 of 1.9.0-rc.4: `bannin client remove -name X` failed with "flag
// provided but not defined: -name", and the usage did not say the name is
// the argument. -name is accepted now (as in client add), the usage shows
// the positional form, and client add takes the name as the argument too.
func TestClientNameAsFlagOrArgument(t *testing.T) {
	cfg := pinnedConfig(t, true)
	dir := filepath.Join(filepath.Dir(cfg), "clients.d")
	add := func(args ...string) {
		t.Helper()
		if code, _, errs := bannin(t, append([]string{"client", "add", "-config", cfg}, args...)...); code != 0 {
			t.Fatalf("add %v: %d %s", args, code, errs)
		}
	}
	add("-name", "east", "-key", testPin("B"), "-cluster", "east")
	add("west", "-key", testPin("C"), "-cluster", "west")
	add("-name", "north", "north", "-key", testPin("D"), "-cluster", "north") // the same name twice is one name
	for _, f := range []string{"east.yaml", "west.yaml", "north.yaml"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Fatalf("%s not written: %v", f, err)
		}
	}
	if code, _, errs := bannin(t, "client", "add", "-config", cfg, "-name", "south", "other", "-key", testPin("E"), "-cluster", "south"); code != 2 ||
		!strings.Contains(errs, "bannin client add") {
		t.Fatalf("two different names: %d %s", code, errs)
	}

	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"-name", "east", "west"}, 2, "the name of the client is the argument (or -name NAME)"},
		{[]string{"-name", "east", "east", "west"}, 2, "bannin client remove [-config F] [-delete-slots] [-yes] NAME"},
		{[]string{"-name", "east", "-delete-slots"}, 2, "add -yes"},
		{[]string{"-h"}, 2, "bannin client remove [-config F] [-delete-slots] [-yes] NAME"},
	} {
		code, _, errs := bannin(t, append([]string{"client", "remove", "-config", cfg}, tc.args...)...)
		if code != tc.code || !strings.Contains(errs, tc.want) {
			t.Errorf("%v: %d %s", tc.args, code, errs)
		}
	}
	if code, _, errs := bannin(t, "client", "remove", "-h"); !strings.Contains(errs, "-name") || code != 2 {
		t.Errorf("-h does not list -name: %d %s", code, errs)
	}
	if code, out, errs := bannin(t, "client", "remove", "-config", cfg, "-name", "east"); code != 0 || !strings.Contains(out, "removed") {
		t.Fatalf("remove -name: %d %s %s", code, out, errs)
	}
	if code, _, errs := bannin(t, "client", "remove", "-config", cfg, "-name", "west", "west"); code != 0 {
		t.Fatalf("remove -name X X: %d %s", code, errs)
	}
	if code, _, errs := bannin(t, "client", "remove", "-config", cfg, "north"); code != 0 {
		t.Fatalf("remove NAME: %d %s", code, errs)
	}
	if files := dirFiles(t, dir); len(files) != 0 {
		t.Fatalf("left: %v", files)
	}
	if _, _, errs := bannin(t, "client"); !strings.Contains(errs, "bannin client remove [-config F] [-delete-slots] [-yes] NAME") {
		t.Errorf("client usage: %s", errs)
	}
}

// Round 3 of 1.9.0-rc.4: `bannin client add -update` with the same content
// said that the service applies the change now ("config reloaded and
// applied"), while the service logged that nothing changed. The same
// content is now not written, the service is not told, and the command
// says that nothing changed; a real change is told as before.
func TestClientAddUpdateWithSameContent(t *testing.T) {
	saved := notifyService
	t.Cleanup(func() { notifyService = saved })
	told := 0
	notifyService = func(string) int { told++; return notifyAccepted }

	cfg := pinnedConfig(t, true)
	file := filepath.Join(filepath.Dir(cfg), "clients.d", "east.yaml")
	args := []string{"client", "add", "-config", cfg, "-update", "-name", "east", "-key", testPin("B"), "-cluster", "east"}
	if code, out, errs := bannin(t, args...); code != 0 || told != 1 || !strings.Contains(out, "written "+file) ||
		!strings.Contains(out, `its log: "config reloaded and applied"`) {
		t.Fatalf("first: %d told %d\n%s%s", code, told, out, errs)
	}
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}
	code, out, errs := bannin(t, args...)
	if code != 0 || told != 1 || !strings.Contains(out, file+" already has this content: nothing changed, nothing to apply") ||
		strings.Contains(out, "told") || !strings.Contains(out, "east") {
		t.Fatalf("the same again: %d told %d\n%s%s", code, told, out, errs)
	}
	if st, err := os.Stat(file); err != nil || !st.ModTime().Equal(old) {
		t.Fatalf("the file was written again: %v %v", st.ModTime(), err)
	}
	args = append(args, "-max-slots", "3")
	if code, out, _ := bannin(t, args...); code != 0 || told != 2 || !strings.Contains(out, "replaced "+file) {
		t.Fatalf("a change: %d told %d\n%s", code, told, out)
	}
}
