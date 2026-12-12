package managed

import (
	"errors"
	"testing"
	"time"
)

// TestAwaitingHoldsTheAlert — while the controller says the cluster awaits
// its registration, the waiting notification is not sent; the wait then
// counts from the controller's last word, so a wait that still lasts
// alert_after after the word stopped is notified once. A word for another
// key is refused; the status shows the word while it holds.
func TestAwaitingHoldsTheAlert(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	s := New(Options{Now: func() time.Time { return now }})
	_ = s.Ensure("vpn-1")
	pub := s.PublicKey("vpn-1")
	after := 10 * time.Minute

	var oe *OfferError
	if err := s.Awaiting("vpn-1", "other-key", time.Minute, "c"); !errors.As(err, &oe) || oe.Code != CodeKeyMismatch {
		t.Fatalf("another key: %v", err)
	}
	// The controller repeats the word every few minutes for an hour.
	for range 12 {
		if err := s.Awaiting("vpn-1", pub, 7*time.Minute, "c"); err != nil {
			t.Fatal(err)
		}
		if st := s.Status("vpn-1", "en"); st.AwaitingRegistrationUntil == nil || !st.AwaitingRegistrationUntil.Equal(now.Add(7*time.Minute)) {
			t.Fatalf("status: %+v", st.AwaitingRegistrationUntil)
		}
		now = now.Add(5 * time.Minute)
		if a := s.DueAlerts([]string{"vpn-1"}, after); len(a) != 0 {
			t.Fatalf("notified while awaiting the registration: %+v", a)
		}
	}
	// The word stops (the cluster is registered): no notification at once…
	last := now.Add(-5 * time.Minute)
	now = last.Add(8 * time.Minute)
	if a := s.DueAlerts([]string{"vpn-1"}, after); len(a) != 0 {
		t.Fatalf("notified right after the word stopped: %+v", a)
	}
	if st := s.Status("vpn-1", "en"); st.AwaitingRegistrationUntil != nil {
		t.Fatalf("the word is shown after it ended: %v", st.AwaitingRegistrationUntil)
	}
	// …but a wait that lasts alert_after from the last word is notified once.
	now = last.Add(after)
	if a := s.DueAlerts([]string{"vpn-1"}, after); len(a) != 1 {
		t.Fatalf("no notification after the word stopped: %+v", a)
	}
	// A word is bounded.
	_ = s.Ensure("vpn-2")
	_ = s.Awaiting("vpn-2", s.PublicKey("vpn-2"), 48*time.Hour, "c")
	if st := s.Status("vpn-2", "en"); st.AwaitingRegistrationUntil == nil || st.AwaitingRegistrationUntil.After(now.Add(MaxAwaiting)) {
		t.Fatalf("unbounded: %v", st.AwaitingRegistrationUntil)
	}
}
