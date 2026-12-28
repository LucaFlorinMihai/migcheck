package estimate

import (
	"testing"
	"time"
)

func ms(values ...int) []time.Duration {
	durations := make([]time.Duration, len(values))
	for i, v := range values {
		durations[i] = time.Duration(v) * time.Millisecond
	}
	return durations
}

func TestFitGrowth(t *testing.T) {
	m := Fit(250_000, 1_000_000, ms(400, 400, 400), ms(1600, 1600, 1600))
	if !m.Grows {
		t.Fatalf("Grows = false, want true")
	}
	if got := m.At(50_000_000); got != 80*time.Second {
		t.Errorf("At(50M) = %v, want 80s", got)
	}
}

func TestFitNoiseIsNotExtrapolated(t *testing.T) {
	m := Fit(250_000, 1_000_000, ms(10, 14, 12), ms(13, 11, 15))
	if m.Grows {
		t.Fatalf("Grows = true, want false")
	}
	if got := m.At(50_000_000); got != 13*time.Millisecond {
		t.Errorf("At(50M) = %v, want 13ms", got)
	}
}

func TestFitOneSlowRunDoesNotHideGrowth(t *testing.T) {
	m := Fit(250_000, 1_000_000, ms(25, 25, 26), ms(100, 130, 900))
	if !m.Grows {
		t.Fatalf("Grows = false, want true")
	}
	if got := m.At(50_000_000); got <= 6*time.Second {
		t.Errorf("At(50M) = %v, want more than 6s", got)
	}
}

func TestFitMissingVolumeIsConstant(t *testing.T) {
	for name, m := range map[string]Model{
		"no small": Fit(250_000, 1_000_000, nil, ms(5, 7, 9)),
		"no large": Fit(250_000, 1_000_000, ms(5, 7, 9), nil),
	} {
		if m.Grows || m.At(50_000_000) != 7*time.Millisecond {
			t.Errorf("%s: model = %+v, want a constant 7ms", name, m)
		}
	}
}

func TestModelIsNeverNegative(t *testing.T) {
	m := Fit(250_000, 1_000_000, ms(25), ms(130))
	if got := m.At(0); got != 0 {
		t.Errorf("At(0) = %v, want 0", got)
	}
}

func TestSampleSizes(t *testing.T) {
	tests := []struct {
		prod, large int64
		want        Sizes
	}{
		{50_000_000, 1_000_000, Sizes{Small: 250_000, Large: 1_000_000, Prod: 50_000_000}},
		{200, 1_000_000, Sizes{Small: 50, Large: 200, Prod: 200}},
		{1, 1_000_000, Sizes{Small: 1, Large: 1, Prod: 1}},
		{0, 1_000_000, Sizes{}},
	}
	for _, tt := range tests {
		if got := SampleSizes(tt.prod, tt.large); got != tt.want {
			t.Errorf("SampleSizes(%d, %d) = %+v, want %+v", tt.prod, tt.large, got, tt.want)
		}
	}
}

func TestFitEqualVolumesDoNotGrow(t *testing.T) {
	s := SampleSizes(1, 1_000_000)
	if m := Fit(s.Small, s.Large, ms(1), ms(100)); m.Grows {
		t.Errorf("Grows = true, want false")
	}
}

// us returns durations of so many microseconds.
func us(values ...int) []time.Duration {
	durations := make([]time.Duration, len(values))
	for i, v := range values {
		durations[i] = time.Duration(v) * time.Microsecond
	}
	return durations
}

// ADD COLUMN changes only the catalog, yet some of its runs take ten times
// longer than the others. These were measured, and each gave a growth.
func TestFitSlowRunsAreNotGrowth(t *testing.T) {
	tests := []struct{ small, large []time.Duration }{
		{us(4818, 4275, 8602), us(24972, 36252, 3747)},
		{us(3231, 7761, 3931), us(56153, 20675, 5782)},
		{us(5950, 3828, 3804), us(4840, 33976, 35113)},
		{us(6531, 36715, 5480), us(8854, 34315, 10276)},
		{us(3215, 3788, 2126), us(5680, 4677, 4234)},
		{us(5371, 9245, 3876), us(7961, 4389, 6980)},
	}
	for _, tt := range tests {
		if m := Fit(250_000, 1_000_000, tt.small, tt.large); m.Grows {
			t.Errorf("Fit(%v, %v) = %+v, want a constant", tt.small, tt.large, m)
		}
	}
}

// With slow runs at the small volume the medians differ by less than the fastest
// runs do, or even the other way round.
func TestFitSlowSmallRunsDoNotHideGrowth(t *testing.T) {
	m := Fit(250_000, 1_000_000, ms(5, 40, 40), ms(20, 21, 22))
	if !m.Grows {
		t.Fatalf("Grows = false, want true")
	}
	if got := m.At(50_000_000); got <= 900*time.Millisecond {
		t.Errorf("At(50M) = %v, want more than 900ms", got)
	}
}

func TestFitSmallestGrowth(t *testing.T) {
	if m := Fit(250_000, 1_000_000, ms(5, 5, 5), ms(15, 15, 15)); m.Grows {
		t.Errorf("10ms more: Grows = true, want false")
	}
	if m := Fit(250_000, 1_000_000, ms(5, 5, 5), ms(16, 16, 16)); !m.Grows {
		t.Errorf("11ms more: Grows = false, want true")
	}
}
