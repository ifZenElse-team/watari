package webui

import (
	"time"

	"github.com/ifZenElse-team/watari/internal/controller"
)

// Planned operations for the templates and the stand: texts as the
// controller writes them (planned.go), states as in the scenarios of
// controller/planned_test.go.

func note(rep *controller.Report, sev, kind, text string, insts ...string) {
	if insts == nil {
		insts = []string{}
	}
	rep.Issues = append(rep.Issues, controller.Issue{Severity: sev, Kind: kind, Instances: insts, Upstreams: []string{}, Text: text})
	switch sev {
	case controller.SeverityNote:
		rep.Notes = append(rep.Notes, text)
	case controller.SeverityWarning:
		rep.Warnings = append(rep.Warnings, text)
	default:
		rep.Problems = append(rep.Problems, text)
	}
}

// dropInstance removes an instance from the report (stopped gracefully).
func dropInstance(rep *controller.Report, name string) {
	var ins []controller.InstanceReport
	for _, in := range rep.Instances {
		if in.Name != name {
			ins = append(ins, in)
		}
	}
	rep.Instances = ins
	var ts []controller.TunnelReport
	for _, t := range rep.Tunnels {
		if t.Instance != name {
			ts = append(ts, t)
		}
	}
	rep.Tunnels = ts
	delete(rep.Matrix, name)
}

func plannedBase(rep *controller.Report) {
	withScaling(rep)
	g := rep.GeneratedAt
	rep.Planned = controller.PlannedInfo{Enabled: true, Changes: []controller.PlannedChange{}, Recent: []controller.PlannedEvent{},
		RecentSource: controller.SourceSelf, StartGraceSeconds: fp(180), StopGraceSeconds: fp(65), RecentKeepSeconds: fp(900)}
	s := &rep.Scaling
	s.Nodes = []controller.ScalingNode{
		{Name: "cp-1", Present: true, Ready: true, Schedulable: true, Instances: []string{}, State: controller.NodeIneligible, StatusText: "not for instances",
			Reasons: []string{"taint node-role.kubernetes.io/control-plane:NoSchedule (not tolerated by the pod template)"}},
		{Name: "node-a", Eligible: true, EligibleNow: true, Present: true, Ready: true, Schedulable: true, Capable: true, Instances: []string{"egress-0"}, Reasons: []string{}, State: controller.NodeEligible, StatusText: "eligible"},
		{Name: "node-b", Eligible: true, EligibleNow: true, Present: true, Ready: true, Schedulable: true, Capable: true, Instances: []string{"egress-1"}, Reasons: []string{}, State: controller.NodeEligible, StatusText: "eligible"},
		{Name: "node-c", Eligible: true, EligibleNow: true, Present: true, Ready: true, Schedulable: true, Capable: true, Instances: []string{"egress-2"}, Reasons: []string{}, State: controller.NodeEligible, StatusText: "eligible"},
	}
	s.EligibleNodes, s.MaintenanceNodes = []string{"node-a", "node-b", "node-c"}, []string{}
	s.Requested, s.Capacity, s.CapacityNodes, s.OnePerNode = ip(3), ip(3), []string{"node-a", "node-b", "node-c"}, true
	s.API.Nodes = s.API.Pods
	_ = g
}

func plannedScenario(rep *controller.Report, name string) {
	plannedBase(rep)
	g := rep.GeneratedAt
	s := &rep.Scaling
	p := &rep.Planned
	act := func(from, to int, cause, init string, ago time.Duration) {
		kind := controller.ScaleDown
		if to > from {
			kind = controller.ScaleUp
		}
		a := controller.ScalingAction{At: g.Add(-ago), Action: kind, From: from, To: to, Reason: "", Cause: cause, Initiator: init,
			By: "egress-controller-7d9f-x2k4q", Result: "ok"}
		s.Actions = append([]controller.ScalingAction{a}, s.Actions...)
		s.LastAction = &s.Actions[0]
	}
	switch name {
	case "planned-down":
		// 3 → 2 by configuration: egress-2 is stopping; egress-3 was stopped earlier.
		cause := "setting scaling.count: 2 (controller configuration)"
		act(3, 2, cause, controller.InitConfig, 8*time.Second)
		s.Desired, s.DesiredText, s.Requested = ip(2), "scaling.count 2", ip(2)
		s.Actual.Spec, s.ExpectedInstances, rep.Summary.InstancesExpected = 2, 2, 2
		s.Pods[2].State, s.Pods[2].StatusText = controller.PodTerminating, "terminating"
		dropInstance(rep, "egress-2")
		rep.Summary.InstancesVisible, rep.Summary.InstancesReachable, rep.Summary.InstancesReady = 2, 2, 2
		rep.Summary.TunnelsTotal, rep.Summary.TunnelsHealthy = 6, 6
		ch := controller.PlannedChange{Kind: controller.PlanKindScaleDown, Initiator: controller.InitConfig, Cause: cause, Instances: []string{"egress-2"},
			Upstreams: []string{}, From: ip(3), To: ip(2), Since: tp(g.Add(-8 * time.Second)), Deadline: tp(g.Add(57 * time.Second)),
			ElapsedSeconds: fp(8), ElapsedText: "8s", Suppressed: []string{}, Text: "instances 3 → 2 (" + cause + "): egress-2 is stopping gracefully, 8s"}
		p.Changes = append(p.Changes, ch)
		p.Recent = append(p.Recent,
			controller.PlannedEvent{At: g.Add(-4 * time.Minute), Kind: controller.EventSlotsRemoved, Instance: "egress-3", Upstreams: []string{"vpn-1", "vpn-2", "vpn-3"},
				Initiator: controller.InitConfig, Text: "connections of egress-3 removed from vpn-1, vpn-2, vpn-3"},
			controller.PlannedEvent{At: g.Add(-4*time.Minute - 2*time.Second), Kind: controller.EventInstanceStopped, Instance: "egress-3", Upstreams: []string{},
				Initiator: controller.InitConfig, Text: "egress-3 stopped gracefully: instances 4 → 3 (setting scaling.count: 3 (controller configuration)), stopping took 12s"})
		note(rep, controller.SeverityNote, controller.IssuePlannedChange, "planned change — "+ch.Text, "egress-2")
	case "planned-up":
		cause := "setting scaling.count: 3 (controller configuration)"
		act(2, 3, cause, controller.InitConfig, 25*time.Second)
		s.Pods[2].State, s.Pods[2].StatusText, s.Pods[2].Ready, s.Pods[2].Available, s.Pods[2].Planned = controller.PodStarting, "running, not ready (ContainersNotReady)", false, false, controller.PlanKindScaleUp
		for i := range rep.Instances {
			in := &rep.Instances[i]
			if in.Name == "egress-2" {
				in.Planned = controller.PlanKindScaleUp
				in.PlannedText = "instances: starting (" + cause + "), 25s of 3m"
				in.State, in.Ready, in.TunnelsHealthy = controller.InstanceNotReady, false, 0
				in.StatusText = "planned change — " + in.PlannedText + "; now: not ready: no healthy tunnels"
			}
		}
		for up, c := range rep.Matrix["egress-2"] {
			c.State, c.Healthy, c.LatencyMs = "unknown", false, nil
			rep.Matrix["egress-2"][up] = c
		}
		for i := range rep.Tunnels {
			if rep.Tunnels[i].Instance == "egress-2" {
				rep.Tunnels[i].State, rep.Tunnels[i].Healthy, rep.Tunnels[i].StatusText = "unknown", false, "the first probe has not passed yet"
			}
		}
		rep.Summary.InstancesReady, rep.Summary.InstancesChanging = 2, 1
		ch := controller.PlannedChange{Kind: controller.PlanKindScaleUp, Initiator: controller.InitConfig, Cause: cause, Instances: []string{"egress-2"},
			Upstreams: []string{}, From: ip(2), To: ip(3), Since: tp(g.Add(-25 * time.Second)), Deadline: tp(g.Add(155 * time.Second)),
			ElapsedSeconds: fp(25), ElapsedText: "25s", Suppressed: []string{controller.IssueInstanceNotReady},
			Text: "instances 2 → 3 (" + cause + "): egress-2 is starting, 25s of 3m"}
		p.Changes = append(p.Changes, ch)
		note(rep, controller.SeverityNote, controller.IssuePlannedChange, "planned change — "+ch.Text, "egress-2")
	case "capacity":
		s.Requested, s.Desired = ip(5), ip(3)
		s.DesiredText = "5 requested, 3 can be placed: eligible nodes 3 (node-a, node-b, node-c)"
		note(rep, controller.SeverityWarning, controller.IssueScalingCapacity, "scaling: "+s.DesiredText+" — lower scaling.count to 3 or add a worker node")
	case "maint-fixed", "maint-wait":
		n := &s.Nodes[3]
		n.Eligible, n.EligibleNow, n.Schedulable, n.State, n.StatusText = false, false, false, controller.NodeMaintenance, "under maintenance"
		n.Reasons = []string{"cordon (unschedulable)"}
		s.MaintenanceNodes, s.EligibleNodes = []string{"node-c"}, []string{"node-a", "node-b"}
		if name == "maint-fixed" {
			s.Pods[2].StatusText = "ready; runs on node node-c, which is under maintenance (stays until evicted)"
			note(rep, controller.SeverityNote, controller.IssueNodeMaintenance, "node node-c under maintenance (cordon (unschedulable)): egress-2 runs on it until eviction (drain); after eviction it will wait for the node to return — no free eligible nodes", "egress-2")
			break
		}
		n.Instances = []string{}
		s.Pods[2] = controller.ScalingPod{Name: "egress-2", Ordinal: 2, Phase: "Pending", State: controller.PodUnschedulable, Planned: controller.PlanKindMaintenance,
			StatusText:       "waiting for a node: node-c under maintenance, no free eligible nodes",
			SchedulerMessage: "0/4 nodes are available: 1 node(s) had untolerated taint {node-role.kubernetes.io/control-plane: }, 1 node(s) were unschedulable, 2 node(s) didn't match pod anti-affinity rules. preemption: 0/4 nodes are available: 4 Preemption is not helpful for scheduling.",
			Revision:         s.Pods[2].Revision}
		dropInstance(rep, "egress-2")
		rep.Summary.InstancesVisible, rep.Summary.InstancesReachable, rep.Summary.InstancesReady = 2, 2, 2
		ch := controller.PlannedChange{Kind: controller.PlanKindMaintenance, Initiator: controller.InitNode, Cause: "node node-c under maintenance", Instances: []string{"egress-2"},
			Upstreams: []string{}, Since: tp(g.Add(-4 * time.Minute)), Deadline: tp(g.Add(26 * time.Minute)), ElapsedSeconds: fp(240), ElapsedText: "4m",
			Suppressed: []string{"instances_missing"}, Text: "node node-c under maintenance: egress-2 is waiting for a node: node-c under maintenance, no free eligible nodes, 4m of 30m"}
		p.Changes = append(p.Changes, ch)
		note(rep, controller.SeverityNote, controller.IssuePlannedChange, "planned change — "+ch.Text, "egress-2")
		note(rep, controller.SeverityNote, controller.IssueInstanceUnschedulable, "egress-2 is waiting for a node: node-c under maintenance, no free eligible nodes", "egress-2")
		note(rep, controller.SeverityNote, controller.IssueNodeMaintenance, "node node-c under maintenance (cordon (unschedulable)): no instances on it")
	case "config-wait":
		c := &rep.Controller
		c.ConfigConsistent = false
		c.Replicas[1].ConfigHash = demoHashB
		c.ConfigNote = "controller replicas have different configurations: this one (egress-controller-7d9f-x2k4q) sha256:5c1f0a9e2b7d, egress-controller-7d9f-m8p2z sha256:9e8d7c6b5a4f — a new configuration reaches the replicas at different times"
		s.Desired, s.DesiredText, s.Requested = ip(2), "scaling.count 2", ip(2)
		wait := "a new configuration is being applied: waiting for the second controller replica (egress-controller-7d9f-m8p2z — desired 3, this one 2), 25s of 2m"
		s.Plan = controller.ScalingPlan{Action: controller.ScaleDown, From: ip(3), To: ip(2), Reason: "scale down 3 → 2 (desired 2: scaling.count 2)",
			Blocked: true, BlockedBy: controller.BlockConfigWait, BlockedText: wait, ConfigWait: wait,
			Cause: "setting scaling.count: 2 (controller configuration)", Initiator: controller.InitConfig, LastChange: s.Plan.LastChange}
		ch := controller.PlannedChange{Kind: controller.PlanKindConfig, Initiator: controller.InitConfig, Cause: "controller configuration changed",
			Instances: []string{}, Upstreams: []string{}, Suppressed: []string{}, Since: tp(g.Add(-25 * time.Second)), Deadline: tp(g.Add(95 * time.Second)),
			ElapsedSeconds: fp(25), ElapsedText: "25s", Text: "a new configuration is being applied: waiting for the second controller replica, 25s of 2m"}
		p.Changes = append(p.Changes, ch)
		note(rep, controller.SeverityNote, controller.IssueControllerConfigSplit,
			"a new controller configuration is being applied: the replicas get it at different times (egress-controller-7d9f-m8p2z sha256:9e8d7c6b5a4f), waiting for the second replica 25s of 2m")
	case "planned-pernode":
		s.Mode, s.DesiredSource = controller.ScalePerNode, "nodes"
		n := &s.Nodes[3]
		n.Eligible, n.EligibleNow, n.Schedulable, n.State, n.StatusText = false, false, false, controller.NodeMaintenance, "under maintenance"
		n.Reasons = []string{"cordon (unschedulable)"}
		s.Desired, s.DesiredText, s.EligibleNodes, s.MaintenanceNodes = ip(2), "eligible nodes 2: node-a, node-b", []string{"node-a", "node-b"}, []string{"node-c"}
		cause := "node node-c under maintenance"
		act(3, 2, cause, controller.InitNode, 6*time.Second)
		s.Actual.Spec, s.ExpectedInstances, rep.Summary.InstancesExpected = 2, 2, 2
		s.Pods[2].State, s.Pods[2].StatusText = controller.PodTerminating, "terminating"
		dropInstance(rep, "egress-2")
		rep.Summary.InstancesVisible, rep.Summary.InstancesReachable, rep.Summary.InstancesReady = 2, 2, 2
		ch := controller.PlannedChange{Kind: controller.PlanKindScaleDown, Initiator: controller.InitNode, Cause: cause, Instances: []string{"egress-2"},
			Upstreams: []string{}, From: ip(3), To: ip(2), Since: tp(g.Add(-6 * time.Second)), Deadline: tp(g.Add(59 * time.Second)),
			ElapsedSeconds: fp(6), ElapsedText: "6s", Suppressed: []string{}, Text: "instances 3 → 2 (" + cause + "): egress-2 is stopping gracefully, 6s"}
		p.Changes = append(p.Changes, ch)
		note(rep, controller.SeverityNote, controller.IssuePlannedChange, "planned change — "+ch.Text, "egress-2")
		note(rep, controller.SeverityNote, controller.IssueNodeMaintenance, "node node-c under maintenance (cordon (unschedulable)): egress-2 is on it", "egress-2")
	}
	for _, ch := range p.Changes {
		if !ch.Overdue {
			p.Changing = true
		}
	}
	rep.Changing = p.Changing
	if rep.Changing {
		rep.Reason += "; a planned change is in progress"
	}
}
