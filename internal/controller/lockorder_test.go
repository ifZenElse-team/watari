package controller

import (
	"sync"
	"testing"
	"time"
)

// Reports (the poll loop, /status, /healthz, metrics) and scaler evaluations
// run concurrently and must never wait for each other's lock in opposite
// order: a report used to take the controller lock and then the scaler's,
// an evaluation the scaler's and then the controller's.
func TestReportAndScalerStepDoNotDeadlock(t *testing.T) {
	e := newScaleEnv(t, 3, "  mode: fixed\n  count: 3\n", []string{"node-a", "node-b", "node-c"})
	e.waitSynced(t)
	e.tc.cycle(t.Context())

	const rounds = 300
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range rounds {
				_ = e.tc.Report()
			}
		})
	}
	wg.Go(func() {
		for range rounds {
			e.tc.scale.step(t.Context())
		}
	})
	wg.Go(func() {
		for range rounds / 10 {
			e.tc.cycle(t.Context())
		}
	})
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("reports and scaler evaluations deadlocked")
	}
}
