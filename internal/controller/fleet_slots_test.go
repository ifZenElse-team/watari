package controller

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"

	"github.com/ifZenElse-team/watari/internal/peerstest"
)

func randKey(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.StdEncoding.EncodeToString(b)
}

// Slots on the VPN servers in daemonset mode: the DaemonSet instances' slots
// are named by node (cluster-a/<node>) and protected; the slots of the old
// StatefulSet instances (egress-N, no pod) and of a departed node are removed
// at once, without orphan_after and despite a fresh handshake; an unknown
// extra slot goes, as before, through orphan_after.
func TestDaemonSetSlotsCleanup(t *testing.T) {
	agent := peerstest.New(t)
	agent.SetServer(func(s *client.ServerInfo) { s.Endpoint = "127.0.0.1" })
	acc := fmt.Sprintf(`accounts:
  cluster: cluster-a
  instance_prefix: egress
  tls: {cert_file: %q, key_file: %q, ca_file: %q}
  servers:
    - {upstream: vpn-1, agent: %q}
`, agent.CertFile, agent.KeyFile, agent.CAFile, agent.URL())
	e := newFleetEnv(t, 0, dsMode+acc, []string{"n1", "n2", "n3", "n4"}, fleetNames)
	e.tc.realTime()
	e.run(20, 10*time.Second, nil, func(r Report) bool { return len(healthyCopies(r)) == 4 })
	hs := e.tc.clk.Now().Add(-10 * time.Second)
	for _, s := range []string{"egress-0", "egress-1", "egress-2", "n1", "n2", "n3", "n4", "stray"} {
		agent.AddPlace("cluster-a/"+s, randKey(t))
		agent.SetHandshake("cluster-a/"+s, &hs) // a fresh handshake everywhere
	}
	e.step() // the controller saw instance n4 (an unknown instance leaving goes through orphan_after)
	e.kube.deleteNode("n4")
	e.run(10, 5*time.Second, nil, func(r Report) bool { return r.Summary.InstancesExpected == 3 })
	e.step()
	r := e.tc.round(t)
	got := sortedKeysOf(agent.Places())
	want := []string{"cluster-a/n1", "cluster-a/n2", "cluster-a/n3", "cluster-a/stray"}
	if !slices.Equal(got, want) {
		t.Fatalf("slots after cleanup: %v, want %v; orphan %+v", got, want, findUpstream(r, "vpn-1").Agent.OrphanSlots)
	}
	if agent.Calls("DELETE") != 4 {
		t.Fatalf("DELETE: %d", agent.Calls("DELETE"))
	}
	// An unknown extra slot: cleaned up through orphan_after, not at once.
	sl := findUpstream(r, "vpn-1").Agent.OrphanSlots
	if len(sl) != 1 || !strings.HasSuffix(sl[0].Slot, "/stray") || sl[0].Planned {
		t.Fatalf("extra slot: %+v", sl)
	}
}

// /check: rollout=canary and rollout=done with a version.
func TestCheckRolloutParams(t *testing.T) {
	e := newRolloutEnv(t, "")
	h := e.tc.Handler()
	get := func(q string) (int, string) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/check?"+q, nil))
		return rec.Code, rec.Body.String()
	}
	if code, body := get("rollout=done&release=v1"); code != 200 {
		t.Fatalf("all on v1: %d %s", code, body)
	}
	if code, _ := get("rollout=bad"); code != 400 {
		t.Fatalf("invalid parameter: %d", code)
	}
	e.setVersion("v2", fixAntiAffinity)
	e.step()
	if code, body := get("rollout=canary&release=v2"); code != 503 || !slices.ContainsFunc(decodeCheck(t, body).Unmet, func(u string) bool {
		return strings.HasPrefix(u, "the canary has not passed its checks yet: ")
	}) {
		t.Fatalf("canary not ready yet: %d %s", code, body)
	}
	e.run(40, 20*time.Second, nil, func(r Report) bool { return r.Rollout.Phase == RolloutWaiting })
	if code, body := get("rollout=canary&release=v2"); code != 200 || !strings.Contains(body, `"rollout_phase": "waiting_promotion"`) {
		t.Fatalf("canary passed verification: %d %s", code, body)
	}
	if code, body := get("rollout=canary&release=v1"); code != 503 || !slices.ContainsFunc(decodeCheck(t, body).Unmet, func(u string) bool {
		return u == "git has version v2, v1 required"
	}) {
		t.Fatalf("another version: %d %s", code, body)
	}
	if code, _ := get("rollout=done&release=v2"); code != 503 {
		t.Fatal("rollout not finished: 503")
	}
	e.reload(fixed3 + "rollout: {promote: v2}\n")
	e.run(60, 20*time.Second, nil, func(r Report) bool { return r.Rollout.Phase == RolloutDone })
	if code, body := get("rollout=done&release=v2&level=ok"); code != 200 {
		t.Fatalf("rollout finished: %d %s", code, body)
	}
}

// A follower shows the leader's rollout (the history is in the leader's memory).
func TestRolloutFollowerShowsLeader(t *testing.T) {
	e := newRolloutEnv(t, "")
	e.setVersion("v2", fixAntiAffinity)
	e.run(40, 20*time.Second, nil, func(r Report) bool { return r.Rollout.Phase == RolloutWaiting })
	st := e.tc.ownReplicaState()
	stp := &st
	if st.Scaling.Rollout == nil || st.Scaling.Rollout.Phase != RolloutWaiting || st.Scaling.Rollout.Canary != "egress-2" {
		t.Fatalf("state for the follower: %+v", st.Scaling.Rollout)
	}
	cfg := e.tc.cfg.Load()
	rep := Report{}
	in := buildInput{cfg: cfg, now: e.tc.clk.Now(), scale: e.tc.scale.view(cfg),
		lead: leaderInput{source: SourceLeader, state: stp}}
	applyRollout(&rep, in)
	if rep.Rollout.Source != SourceLeader || rep.Rollout.Phase != RolloutWaiting {
		t.Fatalf("on the follower: %+v", rep.Rollout)
	}
}
