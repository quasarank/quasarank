package ga4

import (
	"strconv"
	"strings"
)

// ComparisonRow is one key of a period-over-period comparison (Spec 3.2 guard
// 1). Current or Previous is nil when the key is missing from that period, so
// the side marshals as JSON null, never 0. PercentChange carries every compared
// metric, nil wherever PercentChange gives nil.
type ComparisonRow struct {
	Key           map[string]string   `json:"key"`
	Current       map[string]*float64 `json:"current"`
	Previous      map[string]*float64 `json:"previous"`
	PercentChange map[string]*float64 `json:"percent_change"`
}

// BuildComparison joins current and previous rows on their dims values. Keys
// come in current order first, then previous-only keys in previous order. Only
// the listed metrics are compared; a key that repeats within one period keeps
// its first row. The result is never nil.
func BuildComparison(current, previous []Row, dims, metrics []string) []ComparisonRow {
	out := make([]ComparisonRow, 0, len(current)+len(previous))
	index := make(map[string]int, len(current)+len(previous))
	for _, r := range current {
		k := comparisonKey(r, dims)
		if _, seen := index[k]; seen {
			continue
		}
		index[k] = len(out)
		out = append(out, ComparisonRow{Key: keyDims(r, dims), Current: pickMetrics(r, metrics)})
	}
	prevSeen := make(map[string]bool, len(previous))
	for _, r := range previous {
		k := comparisonKey(r, dims)
		if prevSeen[k] {
			continue
		}
		prevSeen[k] = true
		if i, ok := index[k]; ok {
			out[i].Previous = pickMetrics(r, metrics)
			continue
		}
		index[k] = len(out)
		out = append(out, ComparisonRow{Key: keyDims(r, dims), Previous: pickMetrics(r, metrics)})
	}
	for i := range out {
		pc := make(map[string]*float64, len(metrics))
		for _, m := range metrics {
			pc[m] = PercentChange(out[i].Current[m], out[i].Previous[m])
		}
		out[i].PercentChange = pc
	}
	return out
}

// PercentChange returns the fraction (cur-prev)/prev, or nil when cur or prev
// is nil or prev is 0.
func PercentChange(cur, prev *float64) *float64 {
	if cur == nil || prev == nil || *prev == 0 {
		return nil
	}
	v := (*cur - *prev) / *prev
	return &v
}

// comparisonKey is an unambiguous join key over the dims values: each value is
// length-prefixed, so no value can forge a separator.
func comparisonKey(r Row, dims []string) string {
	var b strings.Builder
	for _, d := range dims {
		v := r.Dimensions[d]
		b.WriteString(strconv.Itoa(len(v)))
		b.WriteByte(':')
		b.WriteString(v)
	}
	return b.String()
}

func keyDims(r Row, dims []string) map[string]string {
	k := make(map[string]string, len(dims))
	for _, d := range dims {
		k[d] = r.Dimensions[d]
	}
	return k
}

// pickMetrics copies the listed metrics of r; a metric absent from r is nil.
func pickMetrics(r Row, metrics []string) map[string]*float64 {
	out := make(map[string]*float64, len(metrics))
	for _, m := range metrics {
		if v := r.Metrics[m]; v != nil {
			cp := *v
			out[m] = &cp
		} else {
			out[m] = nil
		}
	}
	return out
}
