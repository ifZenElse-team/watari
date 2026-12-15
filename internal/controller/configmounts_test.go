package controller

import (
	"slices"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/testwait"
)

// #63: /status scaling.config_mounts tells which ConfigMaps the pods of the
// object mount, from the controller's own pod lists: the instances' pods
// (by the StatefulSet's selector) and the controller's pods
// (scaling.controller_selector), a terminating pod included. While a list is
// not read it is not known (the operator then deletes nothing); a pod that
// is gone is gone from the list.
func TestConfigMountsReported(t *testing.T) {
	e := newScaleEnv(t, 0, "  mode: fixed\n  count: 2\n  manage: false\n  controller_selector: {app.kubernetes.io/name: watari-controller}\n",
		[]string{"node-a", "node-b"})
	k := e.kube
	k.mu.Lock()
	k.selectPods = true
	k.mu.Unlock()
	cmVol := func(name string) kVolume { return kVolume{Name: "config", ConfigMap: &kNameRef{Name: name}} }
	pod := func(name, app string, terminating bool, vols ...kVolume) *kPod {
		p := &kPod{Metadata: kMeta{Name: name, Namespace: "egress", UID: "uid-" + name,
			Labels: map[string]string{"app.kubernetes.io/name": app}}}
		p.Spec.Volumes = vols
		p.Status.Phase = "Running"
		if terminating {
			at := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
			p.Metadata.DeletionTimestamp = &at
		}
		return p
	}
	// An instance of the previous generation (terminating) and one of the
	// current, whose configuration comes through a projected volume; a
	// DaemonSet pod; the controller replicas: an old one terminating and a
	// new one. A pod of another app is listed by neither.
	k.addPod(pod("egress-0", "watari", true, cmVol("egress-config-old"), kVolume{Name: "tunnels"}))
	proj := kVolume{Name: "config", Projected: &kProjects{}}
	proj.Projected.Sources = append(proj.Projected.Sources, struct {
		ConfigMap *kNameRef `json:"configMap,omitempty"`
	}{ConfigMap: &kNameRef{Name: "egress-config-new"}})
	k.addPod(pod("egress-1", "watari", false, proj))
	k.addPod(pod("egress-node-x1", "watari", false, cmVol("egress-config-new")))
	k.addPod(pod("egress-controller-a", "watari-controller", true, cmVol("egress-controller-config-old")))
	k.addPod(pod("egress-controller-b", "watari-controller", false, cmVol("egress-controller-config-new")))
	k.addPod(pod("other", "other", false, cmVol("other-config")))

	mounts := func() ScalingConfigMounts {
		s := e.tc.scale
		s.mu.Lock()
		if sc := e.tc.cfg.Load().Scaling; sc != nil {
			s.enabled = true
			s.ensure(sc) // the pod list starts after the StatefulSet list (as on a kick in run)
		}
		s.mu.Unlock()
		r := e.tc.Report()
		if r.Scaling.ConfigMounts == nil {
			t.Fatal("no scaling.config_mounts in /status")
		}
		return *r.Scaling.ConfigMounts
	}

	// The pods cannot be read: nothing is known.
	k.setDeny("pods", true)
	waitUntil(t, "the StatefulSet listed, the pod lists started", func() bool {
		mounts()
		s := e.tc.scale
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.pods != nil && s.ctlPods != nil
	})
	if m := mounts(); m.InstancesKnown || m.ControllersKnown || len(m.Instances) != 0 || len(m.Controllers) != 0 {
		t.Fatalf("pods not read: %+v", m)
	}

	// Read: every pod, the terminating ones included.
	k.setDeny("pods", false)
	want := func(what string, inst, ctl []string) {
		t.Helper()
		var m ScalingConfigMounts
		if !testwait.Poll(t, testwait.Default, func() bool {
			m = mounts()
			return m.InstancesKnown && m.ControllersKnown && slices.Equal(m.Instances, inst) && slices.Equal(m.Controllers, ctl)
		}) {
			t.Fatalf("%s: %+v, want instances %v, controllers %v", what, m, inst, ctl)
		}
	}
	want("all pods", []string{"egress-config-new", "egress-config-old"}, []string{"egress-controller-config-new", "egress-controller-config-old"})

	// The terminating pods are gone (the kubelet has stopped them).
	k.finalize("egress-0")
	k.finalize("egress-controller-a")
	want("old pods gone", []string{"egress-config-new"}, []string{"egress-controller-config-new"})
}

// Without controller_selector (a configuration written by hand or by an
// operator older than 1.9.2) the controller pods are never known.
func TestConfigMountsWithoutControllerSelector(t *testing.T) {
	e := newScaleEnv(t, 0, "  mode: fixed\n  count: 2\n  manage: false\n", []string{"node-a"})
	e.step(t)
	waitUntil(t, "the instances' pod list read", func() bool {
		e.step(t)
		return e.tc.Report().Scaling.API.Pods.Synced
	})
	m := e.tc.Report().Scaling.ConfigMounts
	e.tc.scale.mu.Lock()
	ctlList := e.tc.scale.ctlPods != nil
	e.tc.scale.mu.Unlock()
	if m == nil || !m.InstancesKnown || m.ControllersKnown || ctlList {
		t.Fatalf("config_mounts %+v", m)
	}
}

func TestConfigControllerSelectorValidated(t *testing.T) {
	k := newFakeKube(t, time.Now)
	_, err := ParseConfig([]byte(scaleCtlConfig(k, "  mode: fixed\n  count: 2\n  controller_selector: {\"bad key!\": x}\n")))
	if err == nil {
		t.Fatal("an invalid controller_selector label was accepted")
	}
}
