package controller

import (
	"net"
	"time"
)

// Instances that are not expected to answer (#72): an instance that a
// rollout replaces, or whose pod is terminating or gone, stops answering
// its status; a failed poll of it is expected and logged at info level with
// why, not as a warning. Both controller replicas see it by their pod list
// (a follower does not evict, but sees the pod terminating).

// stoppingView tells, by the fresh pod list, which instance addresses are
// not expected to answer.
type stoppingView struct {
	// known: the pod list is fresh, so an address without a pod has none.
	known bool
	// ips: pod address → why it is not expected to answer ("": it is).
	ips map[string]string
}

// stopping is the view of the current pod list and rollout (under s.mu
// taken here; the caller does not hold c.mu).
func (s *scaler) stopping(cfg *Config, now time.Time) stoppingView {
	if cfg.Scaling == nil {
		return stoppingView{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pods == nil {
		return stoppingView{}
	}
	pods, st := s.pods.snapshot()
	if !st.fresh(now, cfg.Scaling.Kubernetes.StaleAfter.D()) {
		return stoppingView{}
	}
	ro := s.plan.RO
	rollout := ""
	if ro.Mode == "controller" && ro.active() && ro.Version != "" {
		rollout = "the rollout of " + ro.Version
	}
	v := stoppingView{known: true, ips: map[string]string{}}
	for i := range pods {
		p := &pods[i]
		ip := p.Status.PodIP
		if ip == "" {
			continue
		}
		why := ""
		switch {
		case p.Metadata.DeletionTimestamp != nil && rollout != "":
			why = "its pod is terminating, replaced by " + rollout
		case p.Metadata.DeletionTimestamp != nil:
			why = "its pod is terminating"
		case rollout != "" && p.Metadata.Name == ro.Evict:
			why = "it is being replaced by " + rollout
		}
		if prev, ok := v.ips[ip]; !ok || prev != "" && why == "" {
			v.ips[ip] = why // a running pod with the address wins
		}
	}
	return v
}

// why the instance at addr is not expected to answer ("": it is).
func (v stoppingView) why(addr string) string {
	if !v.known {
		return ""
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	why, ok := v.ips[host]
	if !ok {
		return "no pod has its address any more"
	}
	return why
}
