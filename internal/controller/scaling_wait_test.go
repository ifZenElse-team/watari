package controller

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// The case seen on a cluster: spec.copies.count 3 → 2 (done at once), 50 s
// later 2 → 3. A count a person edits after the previous change is acted on
// without change_interval: the interval damps changes nobody asked for one
// by one (nodes, capacity, the steps of a scale-down), not an explicit
// request. A controller that restarts does not know whether the count was
// just edited and keeps the interval.
func TestScalingManualCountSkipsInterval(t *testing.T) {
	e := newScaleEnv(t, 3, "  mode: fixed\n  count: 3\n  manage: true\n", []string{"n1", "n2", "n3"})
	e.kube.reconcile()
	wantPlan(t, e.step(t), ScaleNone, 0, "")
	e.tc.clk.Add(time.Minute)
	e.reload(t, "  mode: fixed\n  count: 2\n  manage: true\n")
	e.step(t)
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{2}) {
		t.Fatalf("PUT scale: %v", got)
	}
	e.kube.reconcile()
	e.tc.clk.Add(50 * time.Second)
	e.reload(t, "  mode: fixed\n  count: 3\n  manage: true\n")
	r := e.step(t)
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{2, 3}) {
		t.Fatalf("the second edit waited: PUT scale %v, plan %+v", got, r.Scaling.Plan)
	}
	if p := r.Scaling.Plan; !p.Manual || p.NextAllowed != nil || p.Blocked {
		t.Errorf("plan of the edit: %+v", p)
	}
	e.kube.reconcile()
	wantPlan(t, e.step(t), ScaleNone, 0, "")

	// A new controller (a restart, or the other replica taking over after
	// a restart) does not know when the count was edited: the interval.
	e.tc.clk.Add(10 * time.Second)
	e.reload(t, "  mode: fixed\n  count: 2\n  manage: true\n")
	e.step(t)
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{2, 3, 2}) {
		t.Fatalf("PUT scale: %v", got)
	}
	e.kube.reconcile()
	var addrs []string
	for _, f := range e.inst {
		addrs = append(addrs, f.addr())
	}
	e2 := &scaleEnv{kube: e.kube, inst: e.inst}
	e2.tc = newCtlOpts(t, scaleCtlConfig(e.kube, "  mode: fixed\n  count: 3\n  manage: true\n", addrs...), Options{})
	e2.tc.clk.Add(e.tc.clk.Now().Add(20 * time.Second).Sub(e2.tc.clk.Now()))
	r = e2.step(t)
	wantPlan(t, r, ScaleUp, 3, BlockInterval)
	last := *r.Scaling.Plan.LastChange
	p := r.Scaling.Plan
	if p.NotBefore == nil || !p.NotBefore.Equal(last.Add(2*time.Minute)) {
		t.Fatalf("not_before %v, last change %v", p.NotBefore, last)
	}
	if want := "at least 2m between changes (scaling.change_interval)"; p.Waiting != want {
		t.Errorf("waiting %q, want %q", p.Waiting, want)
	}
	if len(r.Planned.Waiting) != 1 {
		t.Fatalf("planned.waiting: %+v", r.Planned.Waiting)
	}
	w := r.Planned.Waiting[0]
	want := "instance count 2 → 3: waiting, not earlier than " + p.NotBefore.UTC().Format("15:04:05") + " UTC — at least 2m between changes (scaling.change_interval)"
	if w.Text != want || w.BlockedBy != BlockInterval || w.Kind != ScaleUp || *w.From != 2 || *w.To != 3 || w.NotBefore == nil {
		t.Errorf("planned.waiting: %+v\nwant text %q", w, want)
	}
	if r.Changing {
		t.Error("a waiting change is not a change in progress")
	}
	if txt := RenderText(r); !strings.Contains(txt, "⏸ "+want) {
		t.Errorf("text view:\n%s", txt)
	}
	ru := e2.tc.ReportIn(i18n.RU)
	ruWhy := waitingWhy(e2.tc.cfg.Load().Scaling, BlockInterval).In(i18n.RU)
	if len(ru.Planned.Waiting) != 1 || !strings.HasSuffix(ru.Planned.Waiting[0].Text, ruWhy) || ru.Scaling.Plan.Waiting != ruWhy || ruWhy == p.Waiting {
		t.Errorf("Russian: %+v / %q", ru.Planned.Waiting, ru.Scaling.Plan.Waiting)
	}
	e2.tc.clk.Add(2 * time.Minute)
	e2.step(t)
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{2, 3, 2, 3}) {
		t.Fatalf("PUT scale after the interval: %v", got)
	}
}

// The steps of a scale-down after the first one wait for change_interval
// (they are not what the person edited, they are the way there), and the
// waiting change says where it goes.
func TestScalingManualCountLaterStepsKeepInterval(t *testing.T) {
	e := newScaleEnv(t, 3, "  mode: fixed\n  count: 3\n  manage: true\n", []string{"n1", "n2", "n3"})
	e.kube.reconcile()
	wantPlan(t, e.step(t), ScaleNone, 0, "")
	e.tc.clk.Add(time.Minute)
	e.reload(t, "  mode: fixed\n  count: 2\n  manage: true\n")
	e.step(t)
	e.kube.reconcile()
	e.tc.clk.Add(time.Minute)
	e.reload(t, "  mode: fixed\n  count: 1\n  manage: true\n") // edited 1 min after the change: at once
	e.step(t)
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{2, 1}) {
		t.Fatalf("PUT scale: %v", got)
	}
	e.kube.reconcile()
	e.tc.clk.Add(10 * time.Second)
	e.reload(t, "  mode: fixed\n  count: 3\n  manage: true\n")
	e.step(t) // up to 3 at once
	e.kube.reconcile()
	e.tc.clk.Add(10 * time.Second)
	e.reload(t, "  mode: fixed\n  count: 1\n  manage: true\n")
	e.step(t) // 3 → 2 at once
	e.kube.reconcile()
	r := e.step(t)
	wantPlan(t, r, ScaleDown, 1, BlockInterval)
	if w := r.Planned.Waiting; len(w) != 1 || !strings.HasPrefix(w[0].Text, "instance count 2 → 1: waiting, not earlier than") {
		t.Fatalf("planned.waiting: %+v", w)
	}
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{2, 1, 3, 2}) {
		t.Fatalf("PUT scale: %v", got)
	}
}

// Every blocked_by code the controller has gets a sentence for people in
// both languages (no fallback, no unrendered parameter), and the dry run
// reads "not done" rather than "waiting".
func TestWaitingTextForEveryBlockedBy(t *testing.T) {
	re := regexp.MustCompile(`(?m)^\s*(?:const\s+)?(Block\w+)\s*=\s*"(\w+)"`)
	var codes []string
	for _, f := range []string{"scaling.go", "fleet.go", "rollout.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllStringSubmatch(string(b), -1) {
			codes = append(codes, m[2])
		}
	}
	if len(codes) < 21 || !slices.Contains(codes, BlockPDB) || !slices.Contains(codes, BlockAffinity) {
		t.Fatalf("blocked_by codes found: %v", codes)
	}
	for _, egress := range []bool{false, true} {
		sc := &Scaling{StatefulSet: "egress", DaemonSet: "egress-node", ChangeInterval: Duration(2 * time.Minute), ConfigWait: Duration(time.Minute)}
		if egress {
			sc.SettingNames = SettingNamesEgress
		}
		for _, code := range codes {
			m := waitingWhy(sc, code)
			if m.Key == "" || m.Key == "scaling.waiting.other" {
				t.Errorf("%s: no text of its own (%q)", code, m.Key)
			}
			for _, l := range []i18n.Lang{i18n.EN, i18n.RU} {
				if s := m.In(l); s == "" || strings.ContainsAny(s, "{}") || strings.HasPrefix(s, "scaling.waiting") {
					t.Errorf("%s (%s): %q", code, l, s)
				}
			}
		}
		if got := waitingWhy(sc, BlockInterval).In(i18n.EN); egress && got != "at least 2m between changes (spec.copies.changeInterval)" {
			t.Errorf("under the operator: %q", got)
		}
	}
	from, to, desired := 3, 2, 1
	pl := ScalingPlan{Action: ScaleDown, From: &from, To: &to, Blocked: true, BlockedBy: BlockDryRun, Waiting: "spec.copies.manage is false"}
	ch, ok := waitingChange(i18n.EN, pl, &desired)
	if !ok || ch.Text != "instance count 3 → 2 (on the way to 1): not done — spec.copies.manage is false" {
		t.Errorf("dry run: %q", ch.Text)
	}
	if _, ok := waitingChange(i18n.EN, ScalingPlan{Action: ScaleNone}, nil); ok {
		t.Error("nothing to do is not a waiting change")
	}
}

// A follower shows the leader's plan: its waiting text is rebuilt from the
// code in the reader's language.
func TestWaitingTextRelayed(t *testing.T) {
	sc := &Scaling{StatefulSet: "egress", ChangeInterval: Duration(2 * time.Minute), SettingNames: SettingNamesEgress}
	var pl ScalingPlan
	pl.Waiting, pl.WaitingCode, pl.WaitingParams = wireText(i18n.EN, waitingWhy(sc, BlockInterval))
	ru := pl.localized(i18n.RU)
	if want := waitingWhy(sc, BlockInterval).In(i18n.RU); ru.Waiting != want || want == pl.Waiting {
		t.Errorf("relayed: %q, want %q", ru.Waiting, want)
	}
}
