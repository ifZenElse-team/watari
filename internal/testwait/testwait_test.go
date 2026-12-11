package testwait

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestBudgetScale(t *testing.T) {
	t.Setenv("WATARI_TEST_TIMEOUT_SCALE", "")
	if got := Budget(time.Second); got != time.Second {
		t.Errorf("no scale: %v", got)
	}
	t.Setenv("WATARI_TEST_TIMEOUT_SCALE", "2.5")
	if got := Budget(time.Second); got != 2500*time.Millisecond {
		t.Errorf("scale 2.5: %v", got)
	}
	for _, bad := range []string{"0", "-1", "fast"} {
		t.Setenv("WATARI_TEST_TIMEOUT_SCALE", bad)
		if got := Budget(time.Second); got != time.Second {
			t.Errorf("scale %q: %v, want it ignored", bad, got)
		}
	}
}

func TestPoll(t *testing.T) {
	var n atomic.Int32
	if !Poll(t, Default, func() bool { return n.Add(1) >= 3 }) {
		t.Fatal("a condition that comes was not seen")
	}
	start := time.Now()
	if Poll(t, 30*time.Millisecond, func() bool { return false }) {
		t.Fatal("a condition that never comes was reported")
	}
	if d := time.Since(start); d < 30*time.Millisecond {
		t.Errorf("gave up after %v, before the budget", d)
	}
}

type deadlineTB struct {
	testing.TB
	at time.Time
}

func (d deadlineTB) Deadline() (time.Time, bool) { return d.at, true }

// A wait never runs past the deadline of the test binary.
func TestDeadlineBoundedByBinary(t *testing.T) {
	at := time.Now().Add(10 * time.Second)
	if got := Deadline(deadlineTB{t, at}, time.Hour); !got.Equal(at.Add(-2 * time.Second)) {
		t.Errorf("deadline %v, want %v", got, at.Add(-2*time.Second))
	}
}
