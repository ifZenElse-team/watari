package webui

import (
	"time"

	"github.com/ifZenElse-team/watari/internal/controller"
)

// States of scaling, controller replicas and agent verification for the
// templates and the stand (they extend the anonymized example status-ok.json,
// which does not have these blocks yet).

func ip(n int) *int { return &n }

const (
	demoHashA = "sha256:5c1f0a9e2b7d4c3a8f6e1d0b9a8c7e6f5d4c3b2a1f0e9d8c7b6a5f4e3d2c1b0a"
	demoHashB = "sha256:9e8d7c6b5a4f3e2d1c0b9a8f7e6d5c4b3a2f1e0d9c8b7a6f5e4d3c2b1a0f9e8d"
	demoPin1  = "sha256:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU="
	demoPin2  = "sha256:Vb4bWl2qW3G6WqZ0yQx1m9m4yPZc2H8f3m8w1QFQ1yE="
	demoCtl   = "sha256:qjY2VGO3UTRD9xJYwmYWq9YwqlWGXR4D2UpEmbWmS5o="
)

// withControllerReplicas: two controller replicas, this one is the leader, one configuration.
func withControllerReplicas(rep *controller.Report) {
	now := rep.GeneratedAt
	c := &rep.Controller
	c.Replica, c.Role, c.Leader = "egress-controller-7d9f-x2k4q", controller.RoleLeader, true
	c.LeaderNote = "this replica has the lowest address among those answering"
	c.ConfigHash, c.ConfigLoadedAt, c.ConfigConsistent = demoHashA, now.Add(-3*time.Hour), true
	c.LeaderState = controller.LeaderState{Source: controller.SourceSelf, Fields: []string{}}
	c.Replicas = []controller.ReplicaInfo{
		{Replica: c.Replica, Self: true, Leader: true, Version: c.Version, ConfigHash: demoHashA, OK: true, FetchedAt: tp(now), AgeSeconds: fp(0)},
		{Replica: "egress-controller-7d9f-m8p2z", Address: "10.42.2.31:9090", Version: c.Version, ConfigHash: demoHashA, OK: true, FetchedAt: tp(now.Add(-2 * time.Second)), AgeSeconds: fp(2)},
	}
	rep.Accounts.ClientKeyFingerprint, rep.Accounts.AgentsCA = demoCtl, true
	rep.Accounts.ClientCertNotAfter = tp(now.Add(20 * time.Hour))
	rep.Accounts.ServerPinsFile = &controller.PinsFileInfo{Path: "/etc/egress-controller/peers-pins.yaml", OK: true, Loaded: true,
		LoadedAt: tp(now.Add(-time.Hour)), Upstreams: []string{"vpn-1", "vpn-2"}}
	for i := range rep.Upstreams {
		a := rep.Upstreams[i].Agent
		if a == nil {
			continue
		}
		a.Version, a.LeaseTTLSeconds, a.RenewIntervalSeconds, a.ServerInfoAt = "v0.2.0", fp(86400), fp(3600), tp(now.Add(-time.Minute))
		a.RenewSource, a.VerifiedAt, a.LiveAt = controller.SourceSelf, tp(now.Add(-4*time.Minute)), tp(now.Add(-3*time.Minute))
		switch rep.Upstreams[i].Name {
		case "vpn-1":
			a.TrustMode, a.Pins, a.VerifiedBy, a.KeyFingerprint = controller.TrustPin, []string{demoPin1}, controller.VerifiedPin, demoPin1
		case "vpn-2":
			a.TrustMode, a.Pins, a.VerifiedBy, a.KeyFingerprint = controller.TrustCAPin, []string{demoPin2}, controller.VerifiedCA, "sha256:Zm9vYmFyYmF6cXV4cXV1eHF1dXhxdXV4cXV1eHF1dXg="
		default:
			a.TrustMode, a.Pins, a.VerifiedBy, a.KeyFingerprint = controller.TrustCA, []string{}, controller.VerifiedCA, "sha256:YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXphYmNkZWY="
		}
	}
	for i := range rep.Tunnels {
		if a := rep.Tunnels[i].Account; a != nil && a.KeySource == "managed" {
			a.LastErrorSource = controller.SourceSelf
		}
	}
}

// withScaling: the scaling block — fixed, scaling enabled, 3 of 3, nothing to do.
func withScaling(rep *controller.Report) {
	now := rep.GeneratedAt
	s := &rep.Scaling
	*s = controller.ScalingInfo{Enabled: true, Mode: controller.ScaleFixed, Manage: true, StatefulSet: "egress", Namespace: "egress",
		Leader: true, LeaderNote: "this replica has the lowest address among those answering",
		Desired: ip(3), DesiredSource: "count", DesiredText: "scaling.count 3", Min: 1, EligibleNodes: []string{},
		ExpectedInstances: 3, ExpectedSource: "statefulset",
		Actual: &controller.ScalingReplicas{Spec: 3, Current: 3, Ready: 3, Available: 3, Updated: 3, CurrentRevision: "egress-6b8f9c7d4",
			UpdateRevision: "egress-6b8f9c7d4", Generation: 7, ObservedGeneration: 7, MinReadySeconds: 60, PodManagementPolicy: "Parallel"},
		Nodes:   []controller.ScalingNode{},
		Plan:    controller.ScalingPlan{Action: controller.ScaleNone, Reason: "the number of instances matches the desired one (3)", LastChange: tp(now.Add(-26 * time.Hour))},
		Actions: []controller.ScalingAction{}, PlanSource: controller.SourceSelf, ActionsSource: controller.SourceSelf,
		EvalAt: tp(now.Add(-2 * time.Second)),
	}
	for i, n := range []string{"node-a", "node-b", "node-c"} {
		s.Pods = append(s.Pods, controller.ScalingPod{Name: "egress-" + string(rune('0'+i)), Ordinal: i, Node: n, Phase: "Running",
			State: controller.PodReady, StatusText: "ready", Ready: true, Available: true, Revision: "egress-6b8f9c7d4"})
	}
	list := controller.ScalingList{Used: true, Synced: true, Fresh: true, Watching: true, LastOKAt: tp(now.Add(-time.Second))}
	s.API = controller.ScalingAPI{OK: true, StatefulSet: list, Pods: list, Nodes: controller.ScalingList{}}
	act := controller.ScalingAction{At: now.Add(-26 * time.Hour), Action: controller.ScaleUp, From: 2, To: 3, Reason: "scale up 2 → 3 (desired 3: scaling.count 3)",
		By: "egress-controller-7d9f-x2k4q", Result: "ok"}
	s.Actions, s.LastAction = []controller.ScalingAction{act}, &act
}

// scalingDry: dry run — would scale down, does not.
func scalingDry(rep *controller.Report) {
	withScaling(rep)
	s := &rep.Scaling
	s.Manage, s.Desired, s.DesiredText = false, ip(2), "scaling.count 2"
	s.Plan = controller.ScalingPlan{Action: controller.ScaleDown, From: ip(3), To: ip(2), Reason: "scale down 3 → 2 (desired 2: scaling.count 2)",
		Blocked: true, BlockedBy: controller.BlockDryRun, BlockedText: "dry run (scaling.manage: false): not changing the number of instances, only showing",
		LastChange: s.Plan.LastChange}
	rep.Issues = append(rep.Issues, controller.Issue{Severity: "note", Kind: controller.IssueScalingPending, Instances: []string{}, Upstreams: []string{},
		Text: "scaling: scale down 3 → 2 (desired 2: scaling.count 2) — not done: dry run"})
	rep.Notes = append(rep.Notes, rep.Issues[len(rep.Issues)-1].Text)
}

// scalingPerNode: per-node — a master with a taint and a cordoned node with a running instance.
func scalingPerNode(rep *controller.Report) {
	withScaling(rep)
	now := rep.GeneratedAt
	s := &rep.Scaling
	s.Mode, s.Desired, s.DesiredSource, s.DesiredText = controller.ScalePerNode, ip(2), "nodes", "eligible nodes 2: node-a, node-c"
	s.EligibleNodes = []string{"node-a", "node-c"}
	s.Nodes = []controller.ScalingNode{
		{Name: "master-1", Present: true, Ready: true, Schedulable: true, Instances: []string{},
			Reasons: []string{"taint node-role.kubernetes.io/control-plane:NoSchedule (not tolerated by the pod template)"}},
		{Name: "node-a", Eligible: true, EligibleNow: true, Present: true, Ready: true, Schedulable: true, Instances: []string{"egress-0"}, Reasons: []string{}},
		{Name: "node-b", Present: true, Ready: true, Schedulable: false, Instances: []string{"egress-1"}, Reasons: []string{"cordon (unschedulable)"}},
		{Name: "node-c", Eligible: true, EligibleNow: true, Present: true, Ready: true, Schedulable: true, Instances: []string{"egress-2"}, Reasons: []string{}},
		{Name: "node-d", Eligible: true, EligibleNow: false, ChangeAt: tp(now.Add(90 * time.Second)), Present: true, Ready: false, Schedulable: true,
			Instances: []string{}, Reasons: []string{"NotReady"}},
	}
	s.API.Nodes = s.API.Pods
	s.Plan = controller.ScalingPlan{Action: controller.ScaleDown, From: ip(3), To: ip(2), Reason: "scale down 3 → 2 (desired 2: eligible nodes 2: node-a, node-c)",
		Blocked: true, BlockedBy: controller.BlockNoGain,
		BlockedText: "egress-1 (node node-b) still runs on an ineligible node; scaling down would remove the healthy egress-2 on an eligible one — a replacement with no gain. Will scale down when the instance leaves the node (drain) and waits for a place",
		LastChange:  s.Plan.LastChange}
}

// scalingRollout: a rolling update is in progress (canary): scaling up waits for deploy-all.
func scalingRollout(rep *controller.Report) {
	withScaling(rep)
	s := &rep.Scaling
	s.Desired, s.DesiredText = ip(4), "scaling.count 4"
	s.Actual.UpdateRevision, s.Actual.Updated, s.Actual.Partition = "egress-7c9a1e2f5", 1, 2
	s.Pods[2].Revision = "egress-7c9a1e2f5"
	s.Rollout = controller.ScalingRollout{InProgress: true, Text: "updated 1 of 3 (partition 2): canary until deploy-all"}
	s.Plan = controller.ScalingPlan{Action: controller.ScaleUp, From: ip(3), To: ip(4), Reason: "scale up 3 → 4 (desired 4: scaling.count 4)",
		Blocked: true, BlockedBy: controller.BlockRollout, BlockedText: "rolling update in progress (canary): not changing the number of instances until deploy-all or a rollback",
		LastChange: s.Plan.LastChange}
}

// followerView: the answer of a follower — actions and errors come from the
// leader; the replicas have different configurations (the ConfigMap has not
// reached all of them).
func followerView(rep *controller.Report, leaderKnown bool) {
	withScaling(rep)
	c := &rep.Controller
	c.Replica, c.Role, c.Leader = "egress-controller-7d9f-m8p2z", controller.RoleFollower, false
	c.LeaderNote = "the leader is replica 10.42.1.30 (lower address, answering); this one only reads"
	c.Replicas[0], c.Replicas[1] = c.Replicas[1], c.Replicas[0]
	c.Replicas[0].Self, c.Replicas[0].Leader, c.Replicas[0].Address = true, false, ""
	c.Replicas[1].Self, c.Replicas[1].Leader, c.Replicas[1].Address = false, true, "10.42.1.30:9090"
	c.ConfigHash, c.Replicas[0].ConfigHash = demoHashB, demoHashB
	c.ConfigConsistent = false
	c.ConfigNote = "controller replicas have different configurations: this one (egress-controller-7d9f-m8p2z) sha256:9e8d7c6b5a4f, egress-controller-7d9f-x2k4q sha256:5c1f0a9e2b7d — a new configuration reaches the replicas at different times"
	rep.Issues = append(rep.Issues, controller.Issue{Severity: "note", Kind: controller.IssueControllerConfigSplit, Instances: []string{}, Upstreams: []string{}, Text: c.ConfigNote})
	rep.Notes = append(rep.Notes, c.ConfigNote)
	rep.Accounts.Leader = false
	rep.Scaling.Leader, rep.Scaling.LeaderNote = false, c.LeaderNote
	src := controller.SourceLeader
	if leaderKnown {
		c.LeaderState = controller.LeaderState{Source: src, Replica: "egress-controller-7d9f-x2k4q", Address: "10.42.1.30:9090",
			FetchedAt: tp(rep.GeneratedAt.Add(-3 * time.Second)), AgeSeconds: fp(3), Fields: []string{"scaling.actions"}}
		rep.Scaling.PlanSource = src
	} else {
		src = controller.SourceUnknown
		c.LeaderState = controller.LeaderState{Source: src, Address: "10.42.1.30:9090", Error: "replica of an older version: no /v1/replica", Fields: []string{}}
		c.Replicas[1].OK, c.Replicas[1].Error, c.Replicas[1].Replica = false, "replica of an older version: no /v1/replica", ""
		rep.Scaling.Actions, rep.Scaling.LastAction = []controller.ScalingAction{}, nil
	}
	rep.Scaling.ActionsSource = src
	for i := range rep.Upstreams {
		if a := rep.Upstreams[i].Agent; a != nil {
			a.RenewSource = src
		}
	}
	for i := range rep.Tunnels {
		if a := rep.Tunnels[i].Account; a != nil && a.KeySource == "managed" {
			a.LastErrorSource = src
		}
	}
}
