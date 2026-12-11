package api

import (
	"fmt"
	"testing"
	"time"
)

// A full limiter evicts the bucket used longest ago; it does not forget
// everybody (which handed every key a fresh burst).
func TestLimiterEvictsOldest(t *testing.T) {
	l := newLimiter(6, 1)
	now := time.Unix(1_700_000_000, 0)
	l.now = func() time.Time { return now }
	for i := range maxBuckets {
		if !l.allow(fmt.Sprintf("k%d", i)) {
			t.Fatalf("k%d: the first request refused", i)
		}
		now = now.Add(time.Millisecond)
	}
	// One more key: only the oldest bucket goes.
	if !l.allow("new") {
		t.Fatal("a new key refused")
	}
	if len(l.buckets) != maxBuckets {
		t.Fatalf("buckets: %d", len(l.buckets))
	}
	if _, ok := l.buckets["k0"]; ok {
		t.Fatal("the oldest bucket stayed")
	}
	for _, k := range []string{"k1", "k500", fmt.Sprintf("k%d", maxBuckets-1), "new"} {
		if l.allow(k) {
			t.Fatalf("%s got a fresh burst after the limiter filled up", k)
		}
	}
	// Many more new keys never grow the map.
	for i := range 3 * maxBuckets {
		now = now.Add(time.Millisecond)
		l.allow(fmt.Sprintf("x%d", i))
	}
	if len(l.buckets) != maxBuckets {
		t.Fatalf("buckets after a flood: %d", len(l.buckets))
	}
}
