// Package metricnames lists the metric names a component registers, taken
// from the same constructors that build its registry (not from a hand-kept
// list): the dashboard and alert tests check every expression against them.
package metricnames

import (
	"regexp"
	"slices"

	"github.com/prometheus/client_golang/prometheus"
)

// Recorder is a prometheus.Registerer that keeps the collectors registered
// with it, without collecting anything.
type Recorder struct{ cs []prometheus.Collector }

// Register implements prometheus.Registerer.
func (r *Recorder) Register(c prometheus.Collector) error { r.cs = append(r.cs, c); return nil }

// MustRegister implements prometheus.Registerer.
func (r *Recorder) MustRegister(cs ...prometheus.Collector) { r.cs = append(r.cs, cs...) }

// Unregister implements prometheus.Registerer.
func (r *Recorder) Unregister(c prometheus.Collector) bool {
	i := slices.Index(r.cs, c)
	if i < 0 {
		return false
	}
	r.cs = slices.Delete(r.cs, i, i+1)
	return true
}

var fqName = regexp.MustCompile(`fqName: "([^"]+)"`)

// Names returns the sorted metric names the recorded collectors describe.
// An unchecked collector (one that describes nothing) contributes none.
func (r *Recorder) Names() []string {
	ch := make(chan *prometheus.Desc)
	go func() {
		for _, c := range r.cs {
			c.Describe(ch)
		}
		close(ch)
	}()
	set := map[string]bool{}
	for d := range ch {
		if m := fqName.FindStringSubmatch(d.String()); m != nil {
			set[m[1]] = true
		}
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}
