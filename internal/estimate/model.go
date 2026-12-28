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
// A real growth is taken for noise if the fastest runs differ by no more than
// this, and they differ by less than the growth if every small run is late. So
// minGrowth does not bound what a Model misses. For that, Evaluate warns about an
// OK from the large runs alone: see worstCase.
const minGrowth = 10 * time.Millisecond

// How many times its estimate a statement may take in production. The accuracy
// test of package check measured three migrations with 10 million rows: scans
// took up to 1.23 times their estimate, and a table rewrite up to 2.9 times. That
// is rounded up here, but it was on one machine, so it is no bound either.
const (
	scanMargin    = 1.5
	rewriteMargin = 3.0
)

// Model is how long something takes at a number of rows.
type Model struct {
	Base   time.Duration
	PerRow float64 // nanoseconds
	Grows  bool    // false: always Base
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

// worstCase returns the longest that something can take in production if it took
// at most atLarge at the large volume and grows at most in proportion to the
// rows. It is 0 without a table to scale by. Work that grows faster can exceed
// it: see withMargin.
func worstCase(atLarge time.Duration, sizes Sizes) time.Duration {
	if sizes.Large == 0 {
		return 0
	}
	return time.Duration(math.Round(float64(atLarge) * float64(sizes.Prod) / float64(sizes.Large)))
}

// At returns the estimate for a table of rows rows.
func (m Model) At(rows int64) time.Duration {
	if !m.Grows {
		return m.Base
	}
	return max(m.Base+time.Duration(math.Round(m.PerRow*float64(rows))), 0)
}

// withMargin returns the longest that something can take in production if its
// estimate is too low by the usual margin, which depends on whether a table is
// rewritten. A constant gets none, so that a harmless ADD COLUMN does not look
// uncertain sooner. Nor does a size that was measured and not extrapolated.
func (m Model) withMargin(sizes Sizes, rewrites bool) time.Duration {
	estimate := m.At(sizes.Prod)
	if !m.Grows || sizes.Prod <= sizes.Large {
		return estimate
	}
	margin := scanMargin
	if rewrites {
		margin = rewriteMargin
	}
	return time.Duration(math.Round(margin * float64(estimate)))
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
