package kube

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"
)

// Elector elects the leader replica of the operator with a Lease
// (coordination.k8s.io/v1), like client-go leaderelection: the holder renews
// renewTime every RetryPeriod; if it did not renew within LeaseDuration,
// another replica takes the lease (an update with resourceVersion: two
// cannot take it at once). A leader that failed to renew within
// RenewDeadline stops considering itself the leader before another one can
// take the lease.
type Elector struct {
	Client        *Client
	Namespace     string
	Name          string
	Identity      string
	LeaseDuration time.Duration // 15 s
	RenewDeadline time.Duration // 10 s
	RetryPeriod   time.Duration // 2 s
	Log           *slog.Logger
	Now           func() time.Time

	leader   atomic.Bool
	observed atomic.Value // string: the current holder

	// seenRecord is the lease record (holder and its times) as last read and
	// seenAt the local time it was first seen in this form; only Run's
	// goroutine uses them.
	seenRecord string
	seenAt     time.Time
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

type lease struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name            string `json:"name"`
		Namespace       string `json:"namespace"`
		ResourceVersion string `json:"resourceVersion,omitempty"`
	} `json:"metadata"`
	Spec struct {
		HolderIdentity       *string `json:"holderIdentity,omitempty"`
		LeaseDurationSeconds *int32  `json:"leaseDurationSeconds,omitempty"`
		AcquireTime          *string `json:"acquireTime,omitempty"`
		RenewTime            *string `json:"renewTime,omitempty"`
		LeaseTransitions     *int32  `json:"leaseTransitions,omitempty"`
	} `json:"spec"`
}

const microTime = "2006-01-02T15:04:05.000000Z07:00"

// IsLeader reports whether this replica is the leader now.
func (e *Elector) IsLeader() bool { return e.leader.Load() }

// Holder is the lease holder as of the last read.
func (e *Elector) Holder() string {
	s, _ := e.observed.Load().(string)
	return s
}

// Run works until ctx is cancelled; onStart is called when the lease is
// acquired (with a context that is cancelled when the lease is lost). Only
// one onStart runs at a time: after the lease is lost Run waits for it to
// return before it competes for the lease again, and on a stop it waits for
// it before the lease is given up.
func (e *Elector) Run(ctx context.Context, onStart func(context.Context)) {
	if e.LeaseDuration == 0 {
		e.LeaseDuration = 15 * time.Second
	}
	if e.RenewDeadline == 0 {
		e.RenewDeadline = 10 * time.Second
	}
	if e.RetryPeriod == 0 {
		e.RetryPeriod = 2 * time.Second
	}
	if e.Now == nil {
		e.Now = time.Now
	}
	path := Path("coordination.k8s.io", "v1", e.Namespace, "leases", e.Name)
	var (
		cancelLead context.CancelFunc
		leadDone   chan struct{}
		lastRenew  time.Time
	)
	// stopLead cancels the leader's work and waits for it to end.
	stopLead := func() {
		if cancelLead == nil {
			return
		}
		cancelLead()
		<-leadDone
		cancelLead, leadDone = nil, nil
	}
	defer stopLead()
	t := time.NewTicker(e.RetryPeriod)
	defer t.Stop()
	for {
		// One attempt never outlives the renew deadline: an API that hangs
		// (the client timeout is longer than the deadline) must not keep a
		// leader that cannot renew.
		started := e.Now()
		limit := e.RenewDeadline
		if e.leader.Load() {
			limit = max(e.RenewDeadline-started.Sub(lastRenew), time.Millisecond)
		}
		actx, cancel := context.WithTimeout(ctx, limit)
		ok := e.tryAcquireOrRenew(actx, path)
		cancel()
		if ctx.Err() == nil {
			if ok {
				// Counted from before the request: the others see the renewal
				// no earlier than that.
				lastRenew = started
				if !e.leader.Load() {
					e.leader.Store(true)
					e.Log.Info("operator replica became the leader", "lease", e.Namespace+"/"+e.Name, "identity", e.Identity)
					lctx, cancel := context.WithCancel(ctx)
					done := make(chan struct{})
					cancelLead, leadDone = cancel, done
					go func() {
						defer close(done)
						onStart(lctx)
					}()
				}
			} else if e.leader.Load() && e.Now().Sub(lastRenew) >= e.RenewDeadline {
				e.leader.Store(false)
				e.Log.Warn("operator replica is no longer the leader: lease not renewed", "lease", e.Namespace+"/"+e.Name)
				stopLead()
			}
		}
		select {
		case <-ctx.Done():
			// The work first, the lease after it: the next leader must not
			// start while this one still writes.
			was := e.leader.Swap(false)
			stopLead()
			if was {
				e.release(path)
			}
			return
		case <-t.C:
		}
	}
}

func (e *Elector) tryAcquireOrRenew(ctx context.Context, path string) bool {
	now := e.Now().UTC()
	ts := now.Format(microTime)
	dur := max(int32(e.LeaseDuration.Seconds()), 1)
	var l lease
	err := e.Client.Get(ctx, path, &l)
	if IsNotFound(err) {
		l.APIVersion, l.Kind = "coordination.k8s.io/v1", "Lease"
		l.Metadata.Name, l.Metadata.Namespace = e.Name, e.Namespace
		l.Spec.HolderIdentity, l.Spec.LeaseDurationSeconds = &e.Identity, &dur
		l.Spec.AcquireTime, l.Spec.RenewTime = &ts, &ts
		zero := int32(0)
		l.Spec.LeaseTransitions = &zero
		err := e.Client.Create(ctx, Path("coordination.k8s.io", "v1", e.Namespace, "leases", ""), l, nil)
		if err == nil {
			e.observed.Store(e.Identity)
		}
		return err == nil
	}
	if err != nil {
		e.Log.Warn("leader lease not read", "error", err)
		return false
	}
	holder := ""
	if l.Spec.HolderIdentity != nil {
		holder = *l.Spec.HolderIdentity
	}
	e.observed.Store(holder)
	// The holder's clock is not compared with the local one (a skew larger
	// than the lease duration would take a live lease away): the lease is
	// alive for its duration after this replica last saw its record change.
	rec := holder + "|" + deref(l.Spec.AcquireTime) + "|" + deref(l.Spec.RenewTime)
	if rec != e.seenRecord || e.seenAt.IsZero() {
		e.seenRecord, e.seenAt = rec, now
	}
	if holder != e.Identity && holder != "" {
		d := e.LeaseDuration
		if l.Spec.LeaseDurationSeconds != nil {
			d = time.Duration(*l.Spec.LeaseDurationSeconds) * time.Second
		}
		if now.Before(e.seenAt.Add(d)) {
			return false // held by another replica, and the lease is alive
		}
	}
	if holder != e.Identity {
		tr := int32(0)
		if l.Spec.LeaseTransitions != nil {
			tr = *l.Spec.LeaseTransitions
		}
		tr++
		l.Spec.LeaseTransitions = &tr
		l.Spec.AcquireTime = &ts
	}
	l.Spec.HolderIdentity, l.Spec.LeaseDurationSeconds, l.Spec.RenewTime = &e.Identity, &dur, &ts
	if err := e.Client.Request(ctx, "PUT", path, nil, "", l, nil); err != nil {
		if !IsConflict(err) {
			e.Log.Warn("leader lease not updated", "error", err)
		}
		return false
	}
	e.observed.Store(e.Identity)
	return true
}

// release: on a normal stop the leader gives the lease up at once (the next
// replica does not wait for LeaseDuration).
func (e *Elector) release(path string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var l lease
	if err := e.Client.Get(ctx, path, &l); err != nil || l.Spec.HolderIdentity == nil || *l.Spec.HolderIdentity != e.Identity {
		return
	}
	empty := ""
	one := int32(1)
	l.Spec.HolderIdentity, l.Spec.LeaseDurationSeconds = &empty, &one
	_ = e.Client.Request(ctx, "PUT", path, nil, "", l, nil)
}
