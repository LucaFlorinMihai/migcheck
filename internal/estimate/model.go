// Package estimate turns the measurements of a migration on small tables into an
// estimate for production and a verdict.
package estimate

import (
	"math"
	"slices"
	"time"
)

// Sizes are the row counts of one table.
type Sizes struct {
	Small, Large, Prod int64
	Assumed            bool // Prod was not given by the user
}

// SampleSizes returns the row counts to measure a table of prod rows at: a
// quarter of large and large, or less if production is smaller than that. An
// empty table is measured empty.
func SampleSizes(prod, large int64) Sizes {
	top := min(prod, large)
	return Sizes{Small: min(max(top/4, 1), top), Large: top, Prod: prod}
}

// Model is how long something takes at a number of rows.
type Model struct {
	Base   time.Duration
	PerRow float64 // nanoseconds
	Grows  bool    // false: always Base
}

// Fit builds a model from the durations measured at two row counts. It grows
// only if the difference between the medians is larger than the variation
// between runs; otherwise it is the larger median. A volume without durations
// leaves the median of the other one.
func Fit(smallRows, largeRows int64, small, large []time.Duration) Model {
	smallMedian, largeMedian := median(small), median(large)
	noise := max(deviation(small), deviation(large))
	if len(small) == 0 || len(large) == 0 || largeRows <= smallRows || largeMedian-smallMedian <= noise {
		return Model{Base: max(smallMedian, largeMedian)}
	}
	perRow := float64(largeMedian-smallMedian) / float64(largeRows-smallRows)
	return Model{
		Base:   smallMedian - time.Duration(math.Round(perRow*float64(smallRows))),
		PerRow: perRow,
		Grows:  true,
	}
}

// At returns the estimate for a table of rows rows.
func (m Model) At(rows int64) time.Duration {
	if !m.Grows {
		return m.Base
	}
	return max(m.Base+time.Duration(math.Round(m.PerRow*float64(rows))), 0)
}

// median returns the median of durations, or 0 if there are none.
func median(durations []time.Duration) time.Duration {
	n := len(durations)
	if n == 0 {
		return 0
	}
	sorted := slices.Sorted(slices.Values(durations))
	return (sorted[(n-1)/2] + sorted[n/2]) / 2
}

// deviation returns the median absolute deviation of durations, which one slow
// run does not inflate.
func deviation(durations []time.Duration) time.Duration {
	m := median(durations)
	deviations := make([]time.Duration, len(durations))
	for i, d := range durations {
		deviations[i] = (d - m).Abs()
	}
	return median(deviations)
}
