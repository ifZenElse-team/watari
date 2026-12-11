package notify

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"
)

// failoverStore is Redis with a fallback to memory. A Redis error or
// slowness (short timeouts) moves the queue to memory; every redisRecheck the
// store checks whether Redis is back, and if so, the events from memory are
// forwarded to it. The proxy and the tunnel probes are not affected: only
// the notifier uses the store, in its own goroutines.
type failoverStore struct {
	mem       *memoryStore
	rds       *redisStore // nil — memory mode
	up        atomic.Bool
	nextCheck time.Time // the sender goroutine only
	log       *slog.Logger
	onState   func(redisUp bool)
}

const redisRecheck = 5 * time.Second

func (f *failoverStore) redisUp() bool { return f.rds != nil && f.up.Load() }

func (f *failoverStore) markDown(err error) {
	if f.up.Swap(false) {
		f.log.Warn("Redis unavailable, the notification queue is in memory", "error", err)
		if f.onState != nil {
			f.onState(false)
		}
	}
}

func (f *failoverStore) Push(ctx context.Context, e Event) error {
	if f.redisUp() {
		err := f.rds.Push(ctx, e)
		if err == nil {
			return nil
		}
		f.markDown(err)
	}
	return f.mem.Push(ctx, e)
}

func (f *failoverStore) Claim(ctx context.Context, now time.Time) (*Batch, error) {
	if f.redisUp() {
		b, err := f.rds.Claim(ctx, now)
		if err != nil {
			f.markDown(err)
		} else if b != nil {
			return b, nil
		}
	}
	return f.mem.Claim(ctx, now)
}

func (f *failoverStore) Ack(ctx context.Context, b *Batch, n int, now time.Time) error {
	if b.src == "redis" {
		err := f.rds.Ack(ctx, b, n, now)
		if err != nil && err != errLeaseLost {
			f.markDown(err)
		}
		return err
	}
	return f.mem.Ack(ctx, b, n, now)
}

func (f *failoverStore) Nack(ctx context.Context, b *Batch, n int, now time.Time, r Retry) (NackResult, error) {
	if b.src == "redis" {
		res, err := f.rds.Nack(ctx, b, n, now, r)
		if err != nil && err != errLeaseLost {
			f.markDown(err)
		}
		return res, err
	}
	return f.mem.Nack(ctx, b, n, now, r)
}

func (f *failoverStore) Len() int { return f.mem.Len() }

// maintain checks Redis and forwards the events from memory. The sender calls
// it on every step.
func (f *failoverStore) maintain(ctx context.Context, now time.Time) {
	if f.rds == nil {
		return
	}
	if !f.up.Load() {
		if now.Before(f.nextCheck) {
			return
		}
		f.nextCheck = now.Add(redisRecheck)
		if err := f.rds.ping(ctx); err != nil {
			return
		}
	}
	if f.mem.Len() > 0 {
		ev := f.mem.drain()
		for i, e := range ev {
			if err := f.rds.Push(ctx, e); err != nil {
				f.mem.restore(ev[i:])
				f.markDown(err)
				return
			}
		}
	}
	if !f.up.Swap(true) {
		f.log.Info("Redis available, the notification queue is shared")
		if f.onState != nil {
			f.onState(true)
		}
	}
}
