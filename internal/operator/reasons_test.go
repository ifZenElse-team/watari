package operator

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/internal/controller"
)

// progressingOnly are the reasons of the Progressing condition alone: that
// condition writes no event (transitionEvents), so they are not in the
// events table of the documentation.
var progressingOnly = []string{ReasonRolloutInProgress, ReasonRolloutWaiting, ReasonChangeInProgress, ReasonStable}

// operatorSources is the non-test Go source of the package, by file.
func operatorSources(t *testing.T) map[string]string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		out[f] = string(b)
	}
	return out
}

// reasonConsts are the Reason* constants of reasons.go: name → value.
func reasonConsts(t *testing.T) map[string]string {
	t.Helper()
	b, err := os.ReadFile("reasons.go")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^\s*(Reason\w+)\s*=\s*"(\w+)"`).FindAllStringSubmatch(string(b), -1) {
		out[m[1]] = m[2]
	}
	if len(out) < 20 || out["ReasonSlotsReleased"] != ReasonSlotsReleased {
		t.Fatalf("reasons found: %v", out)
	}
	return out
}

// TestEventReasonsDocumented — every event reason the operator can write is
// in the events table of docs/operator.md and docs/operator.ru.md: its own
// reasons (reasons.go; those of Progressing only are said to write none),
// and the limit warnings of the controller it relays. Every call that
// writes an event passes a reason constant or one of the relayed reasons
// (a condition reason, a limit warning), never a literal.
func TestEventReasonsDocumented(t *testing.T) {
	consts := reasonConsts(t)
	src := operatorSources(t)

	// Calls that write an event: the reason argument.
	call := regexp.MustCompile(`o\.event(?:Text)?\(ctx,\s*\w+,\s*[^,]+,\s*([^,]+),`)
	relayed := []string{"now.Reason", "c.Reason", "w.Reason", "reason"}
	calls := 0
	for f, s := range src {
		for _, m := range call.FindAllStringSubmatch(s, -1) {
			arg := strings.TrimSpace(m[1])
			calls++
			if _, ok := consts[arg]; ok || slices.Contains(relayed, arg) {
				continue
			}
			t.Errorf("%s: an event with the reason %s: use a constant of reasons.go", f, arg)
		}
	}
	if calls < 10 {
		t.Fatalf("event calls found: %d", calls)
	}
	// A Progressing-only reason must not reach an event: it is set only on
	// the Progressing condition (and the status reason), never passed to an
	// event or another condition.
	for _, r := range progressingOnly {
		name := ""
		for n, v := range consts {
			if v == r {
				name = n
			}
		}
		for f, s := range src {
			for line := range strings.SplitSeq(s, "\n") {
				if f == "reasons.go" || !regexp.MustCompile(`\b`+name+`\b`).MatchString(line) {
					continue
				}
				if !strings.Contains(line, "v1.CondProgressing") {
					t.Errorf("%s: %s outside the Progressing condition: %s", f, name, strings.TrimSpace(line))
				}
			}
		}
	}

	want := []string{camel(controller.IssueAgentSlotLimitLow), camel(controller.IssueAgentServerSlotsLow)}
	for _, v := range consts {
		if !slices.Contains(progressingOnly, v) {
			want = append(want, v)
		}
	}
	for _, doc := range []string{"../../docs/operator.md", "../../docs/operator.ru.md"} {
		b, err := os.ReadFile(doc)
		if err != nil {
			t.Fatal(err)
		}
		table := eventsTable(string(b))
		if table == "" {
			t.Fatalf("%s: no events table", doc)
		}
		for _, r := range want {
			if !strings.Contains(table, "`"+r+"`") {
				t.Errorf("%s: the event reason %s is not in the events table", doc, r)
			}
		}
		for _, r := range progressingOnly {
			if !strings.Contains(string(b), "`"+r+"`") {
				t.Errorf("%s: the Progressing reason %s is not mentioned", doc, r)
			}
		}
	}
}

// eventsTable is the table that follows the line naming
// `--field-selector` and `reason=<…>` (the events table), "" if none.
func eventsTable(doc string) string {
	i := strings.Index(doc, "--field-selector\nreason=<")
	if i < 0 {
		return ""
	}
	rest := doc[i:]
	start := strings.Index(rest, "\n|")
	if start < 0 {
		return ""
	}
	rest = rest[start+1:]
	if end := strings.Index(rest, "\n\n"); end >= 0 {
		rest = rest[:end]
	}
	return rest
}
