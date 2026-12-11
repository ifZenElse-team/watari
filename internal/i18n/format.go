package i18n

import (
	"math"
	"strconv"
	"strings"
	"time"
)

// pluralForm picks a word form for the number v: English one|other, Russian
// one|few|many (forms for 1, 2-4 and 5+, by the last digits). A missing form falls back to the
// last one given; a non-integer number takes the last form.
func pluralForm(l Lang, v any, forms []string) string {
	if len(forms) == 0 {
		return ""
	}
	n, ok := toInt(v)
	idx := len(forms) - 1
	if ok {
		idx = pluralIndex(l, n)
	}
	if idx >= len(forms) {
		idx = len(forms) - 1
	}
	return forms[idx]
}

func pluralIndex(l Lang, n int64) int {
	if n < 0 {
		n = -n
	}
	switch l {
	case RU:
		switch m10, m100 := n%10, n%100; {
		case m10 == 1 && m100 != 11:
			return 0
		case m10 >= 2 && m10 <= 4 && (m100 < 12 || m100 > 14):
			return 1
		default:
			return 2
		}
	default:
		if n == 1 {
			return 0
		}
		return 1
	}
}

func toInt(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int8:
		return int64(x), true
	case int16:
		return int64(x), true
	case int32:
		return int64(x), true
	case int64:
		return x, true
	case uint:
		return int64(x), true
	case uint8:
		return int64(x), true
	case uint16:
		return int64(x), true
	case uint32:
		return int64(x), true
	case uint64:
		if x > math.MaxInt64 {
			return 0, false
		}
		return int64(x), true
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1<<53 {
			return int64(x), true
		}
	case float32:
		if f := float64(x); f == math.Trunc(f) {
			return int64(f), true
		}
	case string:
		if n, err := strconv.ParseInt(x, 10, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}

// DurationStyle selects how a Duration is shortened.
type DurationStyle int

const (
	// StyleAge: "45s", "3m", "3m 5s", "2h 0m", "3d 4h" (ages and elapsed
	// times in reports).
	StyleAge DurationStyle = iota
	// StyleCompact: like StyleAge, but seconds are dropped from 10 minutes
	// on, and zero minor units are omitted: "12m", "2h", "3d" (web UI).
	StyleCompact
	// StyleHM: like StyleAge, but never uses days: "26h 5m" (planned
	// operations).
	StyleHM
)

// Duration is a parameter value that renders a time span in the reader's
// language ("3m 5s" in English).
type Duration struct {
	D     time.Duration
	Style DurationStyle
}

// Age is a Duration in StyleAge.
func Age(d time.Duration) Duration { return Duration{D: d} }

// Compact is a Duration in StyleCompact.
func Compact(d time.Duration) Duration { return Duration{D: d, Style: StyleCompact} }

// HM is a Duration in StyleHM.
func HM(d time.Duration) Duration { return Duration{D: d, Style: StyleHM} }

// Localize implements Localizer.
func (d Duration) Localize(l Lang) string { return FormatDuration(l, d.D, d.Style) }

// String renders the duration in English.
func (d Duration) String() string { return d.Localize(Default) }

// FormatDuration renders d in language l and style s. Negative durations
// render as zero; durations are rounded to whole seconds.
func FormatDuration(l Lang, d time.Duration, s DurationStyle) string {
	if d < 0 {
		d = 0
	}
	sec := int64(d.Round(time.Second) / time.Second)
	if s == StyleCompact {
		sec = int64(d / time.Second)
	}
	u := func(key string, n int64) string { return T(l, key, "n", n) }
	two := func(k1 string, n1 int64, k2 string, n2 int64) string { return u(k1, n1) + " " + u(k2, n2) }
	switch {
	case sec < 60:
		return u("dur.s", sec)
	case sec < 3600:
		m, r := sec/60, sec%60
		if r == 0 || (s == StyleCompact && sec >= 600) {
			return u("dur.m", m)
		}
		return two("dur.m", m, "dur.s", r)
	case sec < 86400 || s == StyleHM:
		h, m := sec/3600, sec%3600/60
		if s == StyleCompact && m == 0 {
			return u("dur.h", h)
		}
		return two("dur.h", h, "dur.m", m)
	default:
		d, h := sec/86400, sec%86400/3600
		if s == StyleCompact && h == 0 {
			return u("dur.d", d)
		}
		return two("dur.d", d, "dur.h", h)
	}
}

// FormatFloat formats v with prec decimals using the language's decimal
// separator ("1.5" / "1,5").
func FormatFloat(l Lang, v float64, prec int) string {
	s := strconv.FormatFloat(v, 'f', prec, 64)
	if l == RU {
		s = strings.Replace(s, ".", ",", 1)
	}
	return s
}

// FormatInt formats n with the language's digit grouping: "12,345" in
// English, "12 345" (narrow no-break space) in Russian.
func FormatInt(l Lang, n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	sep := ","
	if l == RU {
		sep = " "
	}
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteString(sep)
		}
		b.WriteRune(r)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// Number is a parameter value that renders an integer with the language's
// digit grouping.
type Number int64

// Localize implements Localizer.
func (n Number) Localize(l Lang) string { return FormatInt(l, int64(n)) }

// List is a parameter value that renders a list of values, each localized,
// joined with ", ".
type List []any

// Localize implements Localizer.
func (ls List) Localize(l Lang) string {
	out := make([]string, 0, len(ls))
	for _, v := range ls {
		out = append(out, renderValue(l, v))
	}
	return strings.Join(out, ", ")
}

// String renders the list in English.
func (ls List) String() string { return ls.Localize(Default) }
