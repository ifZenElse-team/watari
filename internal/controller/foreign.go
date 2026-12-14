package controller

import (
	"context"
	"net"
	"time"
)

// Instances of another object of the same name.
//
// An Egress deleted and created again under the same name gets objects with
// the same names: the StatefulSet, the headless Service of the instances, the
// pods watari-0, watari-1… The pods of the deleted object terminate for up
// to their grace period after it is gone, and the headless Service
// (publishNotReadyAddresses) keeps them in DNS meanwhile. Polled as this
// object's instances they would make the new controller report the old
// object's state (ok, then the tunnels lost when its slots were released)
// and remember a healthy tunnel that this object never had (tunnelsStarting
// would then never apply). With the object's UID in the configuration
// (object_uid, written by the operator) and the pods list of the scaling
// block, an instance pod whose controlling owner is a StatefulSet (or the
// instances' DaemonSet) of that name other than this object's is not polled.

// ownedByOther reports whether the object's controlling owner is known and
// is not uid ("" — nothing to compare with: not another).
func ownedByOther(m kMeta, uid string) bool {
	if uid == "" {
		return false
	}
	for _, o := range m.OwnerReferences {
		if o.Controller != nil && *o.Controller {
			return o.UID != uid
		}
	}
	return false
}

// foreignWait bounds how long the first poll cycle waits for the lists that
// tell which instance pods belong to another object (foreignIPs): a list is
// taken within a second; an API that does not answer does not hold the
// cycle up for longer (the instances are not polled meanwhile, see
// Controller.foreignIPs).
const foreignWait = 3 * time.Second

// foreignIPs returns the pod addresses of instances of another object of the
// same name, and whether that is known: false while the lists it needs are
// being taken (the first seconds after the start). Without object_uid, a
// scaling block or API access nothing is foreign (known), as before.
func (s *scaler) foreignIPs(cfg *Config) (map[string]bool, bool) {
	sc := cfg.Scaling
	if sc == nil || cfg.ObjectUID == "" {
		return nil, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.kc == nil || s.sts == nil {
		return nil, s.kcErr != nil
	}
	stsItems, stsSt := s.sts.snapshot()
	if !stsSt.synced {
		return nil, stsSt.err != nil
	}
	ours := ""
	for _, x := range stsItems {
		if x.Metadata.Name == sc.StatefulSet && !ownedByOther(x.Metadata, cfg.ObjectUID) {
			ours = x.Metadata.UID
		}
	}
	dsKnown, dsOurs := false, ""
	if s.ds != nil {
		items, st := s.ds.snapshot()
		dsKnown = st.synced
		for _, x := range items {
			if x.Metadata.Name == s.dsName && !ownedByOther(x.Metadata, cfg.ObjectUID) {
				dsOurs = x.Metadata.UID
			}
		}
	}
	if s.pods == nil {
		// The pods are listed by the StatefulSet's selector once it is
		// listed (ensure): not yet, or there is no StatefulSet of the name
		// at all (the operator creates it before the controller). Not
		// known: the pods of a deleted object of the same name may still
		// answer (round 4 of 1.9.0-rc.5).
		return nil, false
	}
	pods, pst := s.pods.snapshot()
	if !pst.synced {
		return nil, pst.err != nil
	}
	out := map[string]bool{}
	for i := range pods {
		p := &pods[i]
		if p.Status.PodIP == "" {
			continue
		}
		for _, o := range p.Metadata.OwnerReferences {
			if o.Controller == nil || !*o.Controller {
				continue
			}
			switch {
			case o.Kind == "StatefulSet" && o.Name == sc.StatefulSet && o.UID != ours,
				o.Kind == "DaemonSet" && o.Name == s.dsName && dsKnown && o.UID != dsOurs:
				out[p.Status.PodIP] = true
			}
		}
	}
	return out, true
}

// dropForeign removes from found the addresses of pods of another object
// (foreign: pod IPs) and the targets already known at them (under c.mu).
func (c *Controller) dropForeign(found []discovered, foreign map[string]bool) []discovered {
	if len(foreign) == 0 {
		return found
	}
	isForeign := func(addr string) bool {
		h, _, err := net.SplitHostPort(addr)
		if err != nil {
			h = addr
		}
		return foreign[h]
	}
	out := found[:0:0]
	for _, d := range found {
		if !isForeign(d.addr) {
			out = append(out, d)
			continue
		}
		if !c.foreignSeen[d.addr] {
			c.foreignSeen[d.addr] = true
			c.log.Info("instance address of another object of the same name (still terminating); not polled", "address", d.addr, "dns_name", d.name)
		}
	}
	for a := range c.targets {
		if isForeign(a) {
			delete(c.targets, a)
		}
	}
	for a := range c.foreignSeen {
		if !isForeign(a) {
			delete(c.foreignSeen, a)
		}
	}
	return out
}

// startedOurs reports whether the answer r may be taken while the pod lists
// are not taken yet, by the object's creation time (object_created, under
// c.mu): an instance that started at or after it is this object's — no pod
// of a previous object of the same name starts after that object is gone
// (the operator creates the new object's StatefulSet only once the
// previous one is gone). One that started before it is a previous object's
// pod: it is dropped from the targets (logged once per address). A failed
// poll, or an answer without a start time, says nothing yet: not taken,
// as while the instances are not polled.
func (c *Controller) startedOurs(r pollResult, created time.Time) bool {
	if r.err != nil || r.st == nil || r.st.StartedAt.IsZero() {
		return false
	}
	if !r.st.StartedAt.Before(created) {
		return true
	}
	delete(c.targets, r.addr)
	if !c.foreignSeen[r.addr] {
		c.foreignSeen[r.addr] = true
		c.log.Info("instance started before this object was created: another object of the same name (still terminating); its answer is not taken",
			"address", r.addr, "instance", r.st.Instance, "started_at", r.st.StartedAt, "object_created", created)
	}
	return false
}

// foreignIPs is the scaler's foreignIPs for the poll cycle, and whether the
// cycle may poll the instances. Before the first cycle it waits for them to
// be known (at most foreignWait), so that the first answers the controller
// reports are its own instances'. While they are not known — the lists are
// being taken, which may take longer than that when the network admits a
// new controller pod late — the cycle polls nothing (round 4 of
// 1.9.0-rc.5: the first cycles of a recreated object polled the previous
// object's terminating pods, whose tunnels had been healthy, and the new
// object went critical); at most for the startup window (startupGrace), then
// every instance found is polled, as without the lists.
func (c *Controller) foreignIPs(ctx context.Context, cfg *Config) (map[string]bool, bool) {
	ips, known := c.scale.foreignIPs(cfg)
	if known {
		return ips, true
	}
	c.mu.Lock()
	first := c.cycles == 0
	c.mu.Unlock()
	verified := func() bool { return c.now().Sub(c.started) > startupGrace(cfg) }
	if !first || !cfg.ObjectCreated.IsZero() {
		// With the object's creation time the cycle needs no lists to
		// take its own instances' answers (startedOurs): no wait.
		return nil, verified()
	}
	deadline := time.NewTimer(c.foreignWait)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, verified()
		case <-deadline.C:
			return nil, verified()
		case <-tick.C:
			if ips, known = c.scale.foreignIPs(cfg); known {
				return ips, true
			}
		}
	}
}
