package webui

import (
	"html"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// The connection statistics: the matrix cell marks abnormal ends and slow
// first bytes of the last hour, the server card has the summary and what
// stands out; without data (an older instance) the card says so and the
// cell has no marks.
func TestRenderConnStats(t *testing.T) {
	tm := parseTemplates(func() time.Time { return time.Date(2026, 12, 9, 22, 35, 0, 0, time.UTC) })
	for _, l := range i18n.Supported {
		rep := scenario(t, "ok")
		plain := html.UnescapeString(renderPage(t, tm, l, rep))
		if !strings.Contains(plain, i18n.T(l, "connstats.ui.no_data")) || strings.Contains(plain, `class="cell-conn`) {
			t.Fatalf("%s: without data", l)
		}
		p95 := 0.4
		ratio := 0.05
		hour := &controller.ConnCounts{Established: 200, Abnormal: 10, AbnormalRatio: &ratio,
			AbnormalByCause: map[string]uint64{"reset": 4, "no_data": 6}, SlowFirstByte: 3, FirstByteP95Seconds: &p95}
		up := rep.Upstreams[0].Name
		rep.Upstreams[0].ConnStats = &controller.ConnStats{Total: *hour, Last60m: hour, Instances: []string{"egress-0"},
			InstancesWithoutData: []string{"egress-9"},
			StandsOut:            []controller.ConnOutlier{{Kind: controller.ConnOutlierAbnormal, Basis: controller.ConnBasisOthers, Text: "it stands out"}}}
		for inst, row := range rep.Matrix {
			c := row[up]
			c.Conn = &controller.CellConn{Established: 200, Abnormal: 10, SlowFirstByte: 3}
			row[up] = c
			rep.Matrix[inst] = row
		}
		all := html.UnescapeString(renderPage(t, tm, l, rep))
		for _, want := range []string{
			i18n.T(l, "connstats.ui.last_hour"), controller.ConnSummary(l, hour), "it stands out",
			i18n.T(l, "connstats.ui.no_data_from", "instances", "egress-9"),
			i18n.T(l, "connstats.ui.cell_abnormal", "n", 10), i18n.T(l, "connstats.ui.cell_slow", "n", 3),
		} {
			if !strings.Contains(all, want) {
				t.Errorf("%s: missing %q", l, want)
			}
		}
	}
}
