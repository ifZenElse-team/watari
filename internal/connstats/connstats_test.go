package connstats

import (
	"encoding/json"
	"testing"
	"time"
)

func TestRecorderAndVec(t *testing.T) {
	var r Recorder
	r.Established(50 * time.Millisecond) // first bucket
	r.Established(3 * time.Second)       // le 4
	r.FirstByte(100 * time.Millisecond)  // exactly on a bound: that bucket
	r.FirstByte(9 * time.Second)         // le 16: slow
	r.FirstByte(time.Minute)             // overflow: slow
	r.ResponseHeader(-time.Second)       // negative: zero
	r.Ended(CauseReset)
	r.Ended(CauseNoData)
	r.Ended(CauseNoData)
	r.Ended("unknown")

	s := r.Stats()
	if s.Established != 2 || s.Abnormal[CauseReset] != 1 || s.Abnormal[CauseNoData] != 2 || s.Abnormal[CauseIdle] != 0 || len(s.Abnormal) != len(Causes) {
		t.Fatalf("stats: %+v", s)
	}
	if s.Connect.Counts[0] != 1 || s.Connect.Counts[5] != 1 || s.Connect.Count != 2 || s.FirstByte.Counts[0] != 1 ||
		s.FirstByte.Counts[7] != 1 || s.FirstByte.Counts[9] != 1 || s.ResponseHeader.Counts[0] != 1 {
		t.Fatalf("histograms: %+v %+v %+v", s.Connect, s.FirstByte, s.ResponseHeader)
	}
	// Through JSON, as the controller reads it.
	b, _ := json.Marshal(s)
	var back Stats
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	v, ok := back.Vec()
	if !ok {
		t.Fatal("Vec refused our own buckets")
	}
	if v.Established() != 2 || v.AbnormalTotal() != 3 || v.Abnormal(CauseIndex(CauseNoData)) != 2 ||
		v.Count(HistFirstByte) != 3 || v.Slow(HistFirstByte) != 2 || v.Slow(HistConnect) != 0 {
		t.Fatalf("vec: %v", v)
	}
	if _, sum := v.Buckets(HistFirstByte); sum < 69 || sum > 69.2 {
		t.Errorf("sum %v", sum)
	}

	// Differences, restarts.
	var p Vec
	p[0] = 1
	if v.Less(&p) {
		t.Error("Less: v is not below p")
	}
	d := v.Sub(&p)
	if d.Established() != 1 {
		t.Errorf("Sub: %v", d)
	}
	p[0] = 5
	if !v.Less(&p) {
		t.Error("Less: a counter went down")
	}
	d.Add(&d)
	if d.Established() != 2 || d.IsZero() || !(&Vec{}).IsZero() {
		t.Errorf("Add/IsZero: %v", d)
	}

	// Other buckets (another version): refused, not mixed.
	back.FirstByte.Buckets = []float64{1, 2}
	if _, ok := back.Vec(); ok {
		t.Error("other buckets accepted")
	}
}

func TestQuantile(t *testing.T) {
	var r Recorder
	if v := r.Stats(); func() bool { vv, _ := v.Vec(); _, ok := vv.Quantile(HistFirstByte, .95); return ok }() {
		t.Error("a quantile of nothing")
	}
	for range 90 {
		r.FirstByte(200 * time.Millisecond) // (0.1, 0.25]
	}
	for range 10 {
		r.FirstByte(20 * time.Second) // (16, 30]
	}
	s := r.Stats()
	v, _ := s.Vec()
	if q, _ := v.Quantile(HistFirstByte, .5); q <= 0.1 || q > 0.25 {
		t.Errorf("p50 %v", q)
	}
	if q, _ := v.Quantile(HistFirstByte, .95); q <= 16 || q > 30 {
		t.Errorf("p95 %v", q)
	}
	r.FirstByte(time.Hour)
	for range 1000 {
		r.FirstByte(time.Hour)
	}
	s = r.Stats()
	v, _ = s.Vec()
	if q, _ := v.Quantile(HistFirstByte, .95); q != 30 {
		t.Errorf("overflow p95 %v, want the last bound", q)
	}
}
