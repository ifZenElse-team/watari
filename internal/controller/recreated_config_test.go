package controller

import (
	"bytes"
	"strings"
	"testing"
)

// An object deleted and applied again at once: the new object's ConfigMap
// has the same name, and reached a controller pod of the deleted object
// while it terminated (through the API watch and the mounted file). That
// pod took it — the new object_uid, the decommission lifted — and, with
// the previous object's client key still mounted, answered as the new
// object's controller (the operator showed the previous key in
// registerCommand) and registered a slot under that key. A configuration of
// another object is now refused: the pod stays its own object's. A
// configuration without object_uid, or with the same one, is applied as
// before.
func TestConfigOfAnotherObjectRefused(t *testing.T) {
	f := newFake(t, "egress-0", "v1", allUp)
	var log bytes.Buffer
	tc := newCtlOpts(t, "object_uid: uid-old\n"+staticConfig(1, f.addr()), Options{LogOutput: &log})
	if uid := tc.cfg.Load().ObjectUID; uid != "uid-old" {
		t.Fatalf("object_uid %q", uid)
	}

	// The re-created object's configuration, by both sources.
	next := "object_uid: uid-new\n" + staticConfig(2, f.addr())
	writeConfig(t, tc.path, next)
	tc.reloadOnce()
	tc.applyFromAPI([]byte(next))
	if c := tc.cfg.Load(); c.ObjectUID != "uid-old" || c.ExpectedInstances != 1 {
		t.Fatalf("another object's configuration applied: object_uid %q, expected %d", c.ObjectUID, c.ExpectedInstances)
	}
	if n := strings.Count(log.String(), "configuration of another object of the same name"); n != 1 {
		t.Fatalf("logged %d times:\n%s", n, log.String())
	}
	if r := tc.cycleNow(t); r.Controller.ConfigError != "" {
		t.Fatalf("a refused foreign configuration is no configuration error: %+v", r.Controller)
	}

	// Its own object's change is applied.
	writeConfig(t, tc.path, "object_uid: uid-old\n"+staticConfig(2, f.addr()))
	tc.reloadOnce()
	if c := tc.cfg.Load(); c.ObjectUID != "uid-old" || c.ExpectedInstances != 2 {
		t.Fatalf("own change not applied: %q %d", c.ObjectUID, c.ExpectedInstances)
	}
}
