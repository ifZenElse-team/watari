package dashboard

import (
	"fmt"
	"regexp"
	"strings"
)

// PromQL words that are not metric names: functions, aggregations and
// keywords this project's expressions may use.
var promqlWords = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`
		sum min max avg count stddev stdvar topk bottomk quantile count_values group
		rate irate increase delta idelta deriv predict_linear resets changes
		histogram_quantile label_replace label_join absent absent_over_time present_over_time
		avg_over_time min_over_time max_over_time sum_over_time count_over_time last_over_time quantile_over_time
		abs ceil floor round clamp clamp_min clamp_max exp ln log2 log10 sqrt sgn
		time timestamp vector scalar sort sort_desc day_of_month day_of_week hour minute month year days_in_month
		by without on ignoring group_left group_right bool and or unless offset
		inf nan Inf NaN`) {
		promqlWords[w] = true
	}
}

var (
	reString   = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	reMatchers = regexp.MustCompile(`\{[^{}]*\}`)
	reRange    = regexp.MustCompile(`\[[^\[\]]*\]`)
	reLabels   = regexp.MustCompile(`\b(by|without|on|ignoring|group_left|group_right)\s*\([^()]*\)`)
	reIdent    = regexp.MustCompile(`[A-Za-z_:][A-Za-z0-9_:]*`)
	reNumber   = regexp.MustCompile(`\b[0-9][0-9.eE+-]*\b`)
)

// MetricNames returns the metric names an expression refers to, and an
// error for a word that is neither a known PromQL word nor a possible
// metric name (a typo of a function). Template placeholders must have been
// replaced (Selector, or the chart's {{ ... }}).
func MetricNames(expr string) ([]string, error) {
	s := reString.ReplaceAllString(expr, `""`)
	s = reMatchers.ReplaceAllString(s, " ")
	s = reRange.ReplaceAllString(s, " ")
	s = reLabels.ReplaceAllString(s, " ")
	s = reNumber.ReplaceAllString(s, " ")
	var out []string
	for _, loc := range reIdent.FindAllStringIndex(s, -1) {
		w := s[loc[0]:loc[1]]
		rest := strings.TrimLeft(s[loc[1]:], " \t\n")
		if promqlWords[w] {
			continue
		}
		if strings.HasPrefix(rest, "(") {
			return nil, fmt.Errorf("unknown function %q in %s", w, expr)
		}
		out = append(out, w)
	}
	return out, nil
}

// Known reports whether a metric name is one of names: a name itself, or
// a histogram's _bucket, _sum or _count series.
func Known(name string, names map[string]bool) bool {
	if names[name] {
		return true
	}
	for _, suf := range []string{"_bucket", "_sum", "_count"} {
		if base, ok := strings.CutSuffix(name, suf); ok && names[base] {
			return true
		}
	}
	return false
}

var (
	reExprLine = regexp.MustCompile(`(?m)^\s*expr:\s*(.+)$`)
	reTemplate = regexp.MustCompile(`\{\{-?.*?-?\}\}`)
)

// AlertExprs returns the alert expressions of the chart's PrometheusRule
// template (one-line expr: values), with every template action replaced by
// the number 1.
func AlertExprs(tpl []byte) []string {
	var out []string
	for _, m := range reExprLine.FindAllSubmatch(tpl, -1) {
		out = append(out, reTemplate.ReplaceAllString(string(m[1]), "1"))
	}
	return out
}
