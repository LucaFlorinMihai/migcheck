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

// minGrowth is the largest difference between the fastest runs at the two volumes
// that counts as noise. A run is often late by tens of milliseconds and never
// early, so it is the fastest ones that are compared: in 20 measurements of ADD
// COLUMN, which does not depend on the rows, they differed by at most 4ms while
// the medians differed by up to 30ms.
//
// A growth of up to minGrowth between the volumes is therefore missed, for each
// statement that a lock is held during. Between 250k and 1M rows that is 0.7s at
// 50 million rows in production and 13s at 1 billion. Evaluate warns about an OK
// if what a lock can miss is more than the limit.
const minGrowth = 10 * time.Millisecond

// Model is how long something takes at a number of rows.
type Model struct {
	Base   time.Duration
	PerRow float64 // nanoseconds
	Grows  bool    // false: always Base
	noise  bool    // a difference between the volumes was taken for noise
}

// Fit builds a model from the durations measured at two row counts. It grows
// only if the fastest run at the large volume takes more than minGrowth longer
// than the fastest at the small one; otherwise it is the larger median. The
// slope is that between the medians, or between the fastest runs if that is
// steeper. A volume without durations leaves the median of the other one.
func Fit(smallRows, largeRows int64, small, large []time.Duration) Model {
	smallMedian, largeMedian := median(small), median(large)
	constant := Model{Base: max(smallMedian, largeMedian)}
	if len(small) == 0 || len(large) == 0 || largeRows <= smallRows {
		return constant
	}
	fastest := slices.Min(large) - slices.Min(small)
	if fastest <= minGrowth {
		constant.noise = true
		return constant
	}
	// Slow runs at the small volume can bring the medians close together.
	perRow := float64(max(largeMedian-smallMedian, fastest)) / float64(largeRows-smallRows)
	return Model{
		Base:   smallMedian - time.Duration(math.Round(perRow*float64(smallRows))),
		PerRow: perRow,
		Grows:  true,
	}
}

// unseen returns how much the estimate for the production rows of sizes can lack
// because m, built from durations at the other two sizes, takes a growth of up to
// minGrowth between them for noise.
func (m Model) unseen(sizes Sizes) time.Duration {
	if !m.noise {
		return 0
	}
	// Fit compares nothing unless Large is more than Small.
	return time.Duration(math.Round(float64(minGrowth) * float64(sizes.Prod) / float64(sizes.Large-sizes.Small)))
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
