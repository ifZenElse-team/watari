package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"testing"
	"time"
)

// #64: at the start of the production update 1.9.0 → 1.9.1 the rollout
// showed the previous version as its target for a few seconds. Flux applied
// the new image digest with the previous chart's tag before it had fetched
// the new chart, so the instances' template named
// "watari:v1.9.0@sha256:<1.9.1>": the new build under the old tag, and the
// target was the tag. The operator now writes the build of its image into
// the template (AnnVersion); with a digest whose tag names another version,
// the build is the version, from the canary to the end.
func TestRolloutTargetIsTheBuildNotTheTag(t *testing.T) {
	e := newFleetEnv(t, 0, dsMode+"rollout: {promote: auto, soak: 1m, pause: 20s}\n", []string{"n1", "n2", "n3"}, fleetNames)
	e.kube.readyNow = true
	e.run(20, 10*time.Second, nil, func(r Report) bool { return slices.Equal(healthyCopies(r), []string{"n1", "n2", "n3"}) })
	// The new build v2.0.0 under the previous release tag v1.0.0.
	sum := sha256.Sum256([]byte("v2"))
	e.setVersion("v2", func(m map[string]any) {
		fixAntiAffinity(m)
		c := m["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
		c["image"] = "registry.example.com/infrastructure/watari:v1.0.0@sha256:" + hex.EncodeToString(sum[:])
		md, _ := m["metadata"].(map[string]any)
		if md == nil {
			md = map[string]any{}
			m["metadata"] = md
		}
		md["annotations"] = map[string]any{AnnVersion: "v2.0.0"}
	})
	active := 0
	r := e.run(80, 20*time.Second, func(r Report) {
		t.Helper()
		if r.Rollout.Phase == RolloutIdle || r.Rollout.Phase == RolloutUnknown {
			return
		}
		active++
		if r.Rollout.Target.Version != "v2.0.0" || strings.Contains(r.Rollout.PhaseText, "v1.0.0") {
			t.Fatalf("%s: target %q, %q", r.Rollout.Phase, r.Rollout.Target.Version, r.Rollout.PhaseText)
		}
	}, func(r Report) bool { return r.Rollout.Phase == RolloutDone })
	if active == 0 || len(r.Rollout.History) == 0 || r.Rollout.History[0].Version != "v2.0.0" {
		t.Fatalf("rollout reports %d, history %+v", active, r.Rollout.History)
	}
}

// The same with the manual gate: the hint names the build, and promoting
// the build (the target the person sees) opens the gate.
func TestRolloutPromoteTheBuild(t *testing.T) {
	const extra = dsMode + "rollout: {soak: 1m, pause: 20s}\n"
	e := newFleetEnv(t, 0, extra, []string{"n1", "n2", "n3"}, fleetNames)
	e.kube.readyNow = true
	e.run(20, 10*time.Second, nil, func(r Report) bool { return slices.Equal(healthyCopies(r), []string{"n1", "n2", "n3"}) })
	sum := sha256.Sum256([]byte("v2"))
	e.setVersion("v2", func(m map[string]any) {
		fixAntiAffinity(m)
		c := m["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
		c["image"] = "registry.example.com/infrastructure/watari:v1.0.0@sha256:" + hex.EncodeToString(sum[:])
		m["metadata"].(map[string]any)["annotations"] = map[string]any{AnnVersion: "v2.0.0"}
	})
	r := e.run(40, 20*time.Second, nil, func(r Report) bool { return r.Rollout.Phase == RolloutWaiting })
	if r.Rollout.Target.Version != "v2.0.0" || !strings.Contains(r.Rollout.PromoteHint, "v2.0.0") || strings.Contains(r.Rollout.PromoteHint, "v1.0.0") {
		t.Fatalf("awaiting promotion: target %q, hint %q", r.Rollout.Target.Version, r.Rollout.PromoteHint)
	}
	e.reload(dsMode + "rollout: {promote: v2.0.0, soak: 1m, pause: 20s}\n")
	e.run(60, 20*time.Second, nil, func(r Report) bool { return r.Rollout.Phase == RolloutDone })
}

func TestTargetVersion(t *testing.T) {
	const d = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for _, c := range []struct{ image, build, want string }{
		{"example.com/watari:v1.9.0" + d, "v1.9.1", "v1.9.1"}, // the new build under the old tag
		{"example.com/watari:v1.9.1" + d, "v1.9.1", "v1.9.1"},
		{"example.com/watari" + d, "v1.9.1", "v1.9.1"},        // no tag: the build, not the digest
		{"example.com/watari:v1.9.0", "v1.9.1", "v1.9.0"},     // no digest: the tag is what runs
		{"example.com/watari:v1.9.0" + d, "", "v1.9.0"},       // no build in the template (an older operator, spec.image)
		{"example.com/watari" + d, "", "sha256:0123456789ab"}, // as before
		{"example.com/watari:main" + d, "0123abc", "main"},    // a CI build: its commit is no name
		{"example.com/watari:main" + d, "v1.9.1", "main"},     // a branch tag stays the name
		{"example.com/watari:v1.9.0" + d, "v1.9.1-rc.1", "v1.9.1-rc.1"},
	} {
		if got := targetVersion(c.image, "fedcba9876543210", c.build); got != c.want {
			t.Errorf("targetVersion(%q, %q) = %q, want %q", c.image, c.build, got, c.want)
		}
	}
}
