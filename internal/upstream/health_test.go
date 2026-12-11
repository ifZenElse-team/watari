package upstream

import "testing"

func TestHealthHysteresis(t *testing.T) {
	type step struct {
		ok      bool
		changed bool
		healthy bool
	}
	cases := map[string]struct {
		rise, fall int
		steps      []step
	}{
		"first success: healthy at once":   {2, 2, []step{{true, true, true}}},
		"first failure: unhealthy at once": {2, 2, []step{{false, true, false}}},
		"one failure does not drop": {2, 2, []step{
			{true, true, true}, {false, false, true}, {true, false, true}, {false, false, true},
		}},
		"fall consecutive failures drop": {2, 2, []step{
			{true, true, true}, {false, false, true}, {false, true, false},
		}},
		"rise consecutive successes raise": {3, 1, []step{
			{false, true, false}, {true, false, false}, {true, false, false}, {true, true, true},
		}},
		"an interrupted success streak does not raise": {2, 1, []step{
			{false, true, false}, {true, false, false}, {false, false, false}, {true, false, false}, {true, true, true},
		}},
		"fall=1 drops on the first failure": {1, 1, []step{
			{true, true, true}, {false, true, false}, {true, true, true},
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var h healthState
			for i, s := range tc.steps {
				if ch := h.observe(s.ok, tc.rise, tc.fall); ch != s.changed || h.healthy != s.healthy {
					t.Fatalf("step %d (ok=%v): changed=%v healthy=%v, want %v %v", i, s.ok, ch, h.healthy, s.changed, s.healthy)
				}
			}
		})
	}
}
