package notify

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

// A full queue and an event pushed during a delivery (#101): Ack and Nack
// remove the delivered events themselves, not the first n of the group, so
// the new event (e.g. "recovered") is not lost, and an event being
// delivered is not counted as skipped.
func TestMemorySettleByIdentity(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	ev := func(id string, at time.Time) Event {
		return Event{ID: id, Kind: KindUpstreamDown, Upstream: "a", Instance: "egress-0", At: at, Emitted: at}
	}
	t.Run("ack", func(t *testing.T) {
		m := newMemoryStore(time.Millisecond, 2, nil)
		_ = m.Push(ctx, ev("1", now))
		_ = m.Push(ctx, ev("2", now.Add(time.Millisecond)))
		b, _ := m.Claim(ctx, now.Add(time.Second))
		if b == nil || len(b.Events) != 2 {
			t.Fatalf("claim: %+v", b)
		}
		_ = m.Push(ctx, ev("3", now.Add(2*time.Millisecond))) // the queue is full
		if err := m.Ack(ctx, b, 2, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		b, _ = m.Claim(ctx, now.Add(time.Hour))
		if b == nil || len(b.Events) != 1 || b.Events[0].ID != "3" || b.Dropped != 0 || m.Len() != 1 {
			t.Fatalf("after the ack: %+v, len %d", b, m.Len())
		}
	})
	t.Run("nack", func(t *testing.T) {
		m := newMemoryStore(time.Millisecond, 2, nil)
		_ = m.Push(ctx, ev("1", now))
		_ = m.Push(ctx, ev("2", now.Add(time.Millisecond)))
		b, _ := m.Claim(ctx, now.Add(time.Second))
		_ = m.Push(ctx, ev("3", now.Add(2*time.Millisecond)))
		r := Retry{Base: time.Second, Cap: time.Minute, MaxAttempts: 1}
		res, _ := m.Nack(ctx, b, 1, now.Add(time.Second), r) // "1" went out, "2" did not: dropped
		if !res.Dropped {
			t.Fatalf("%+v", res)
		}
		b, _ = m.Claim(ctx, now.Add(time.Hour))
		if b == nil || len(b.Events) != 1 || b.Events[0].ID != "3" || b.Dropped != 0 {
			t.Fatalf("after the nack: %+v", b)
		}
	})
	t.Run("overflow outside the delivery", func(t *testing.T) {
		m := newMemoryStore(time.Millisecond, 2, nil)
		_ = m.Push(ctx, ev("1", now))
		_ = m.Push(ctx, ev("2", now.Add(time.Millisecond)))
		_ = m.Push(ctx, ev("3", now.Add(2*time.Millisecond)))
		b, _ := m.Claim(ctx, now.Add(time.Second))
		if b == nil || len(b.Events) != 2 || b.Events[0].ID != "2" || b.Dropped != 1 {
			t.Fatalf("claim: %+v", b)
		}
	})
}

func TestRedisSettleByIdentity(t *testing.T) {
	mr := miniredis.RunT(t)
	q := redisQueue(mr.Addr())
	q.Size = 2
	s, err := newRedisStore(q, "egress-0")
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	ctx := context.Background()
	now := time.Now()
	ev := func(id string) Event {
		return Event{ID: id, Kind: KindUpstreamDown, Upstream: "a", Instance: "egress-0", At: now, Emitted: now}
	}
	_ = s.Push(ctx, ev("1"))
	_ = s.Push(ctx, ev("2"))
	b, err := s.Claim(ctx, now.Add(time.Second))
	if err != nil || b == nil || len(b.Events) != 2 {
		t.Fatalf("claim: %+v %v", b, err)
	}
	_ = s.Push(ctx, ev("3")) // the list is trimmed to 2: "2", "3"
	if err := s.Ack(ctx, b, 2, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if l, _ := mr.List("test:notify:group:upstream:a"); len(l) != 1 {
		t.Fatalf("after the ack: %v", l)
	}

	// Nack: the delivered one goes, the rest of the batch is dropped when
	// the attempts are exhausted, an event pushed meanwhile stays.
	_ = s.Push(ctx, ev("4")) // "3", "4"
	b, _ = s.Claim(ctx, now.Add(time.Hour))
	if b == nil || len(b.Events) != 2 || b.Events[0].ID != "3" {
		t.Fatalf("claim: %+v", b)
	}
	_ = s.Push(ctx, ev("5")) // trimmed: "4", "5"
	res, err := s.Nack(ctx, b, 1, now.Add(time.Hour), Retry{Base: time.Second, Cap: time.Minute, MaxAttempts: 1})
	if err != nil || !res.Dropped {
		t.Fatalf("%+v %v", res, err)
	}
	b, err = s.Claim(ctx, now.Add(2*time.Hour))
	if err != nil || b == nil || len(b.Events) != 1 || b.Events[0].ID != "5" {
		t.Fatalf("after the nack: %+v %v", b, err)
	}
}
