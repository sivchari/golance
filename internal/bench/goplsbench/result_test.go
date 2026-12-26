package main

import (
	"slices"
	"testing"
	"time"
)

func TestPercentile_NearestRank(t *testing.T) {
	hundred := make([]float64, 100)
	for i := range hundred {
		hundred[i] = float64(100 - i)
	}
	tests := []struct {
		name    string
		samples []float64
		q       float64
		want    float64
	}{
		{name: "none", q: 0.5, want: 0},
		{name: "one", samples: []float64{7}, q: 0.95, want: 7},
		{name: "p50 of even count", samples: []float64{4, 1, 3, 2}, q: 0.5, want: 2},
		{name: "p50 of odd count", samples: []float64{5, 1, 3}, q: 0.5, want: 3},
		{name: "p95 of a hundred", samples: hundred, q: 0.95, want: 95},
		{name: "p95 of five is the max", samples: []float64{1, 2, 3, 4, 50}, q: 0.95, want: 50},
		{name: "max", samples: []float64{9, 2}, q: 1, want: 9},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := slices.Clone(tt.samples)
			if got := percentile(tt.samples, tt.q); got != tt.want {
				t.Errorf("percentile(%v) = %v, want %v", tt.q, got, tt.want)
			}
			if !slices.Equal(before, tt.samples) {
				t.Error("percentile reordered its argument")
			}
		})
	}
}

func TestSeriesAdd_TimeoutsAndErrorsAreNotSamples(t *testing.T) {
	var s Series
	s.add(outcomeOK, 1500*time.Microsecond)
	s.add(outcomeTimeout, time.Hour)
	s.add(outcomeError, time.Microsecond)
	if !slices.Equal(s.Samples, []float64{1.5}) || s.Timeouts != 1 || s.Errors != 1 {
		t.Errorf("series = %+v", s)
	}
}

func TestRunLookup_FirstInPackageMergesMethods(t *testing.T) {
	var r Run
	if r.lookup(sFirstInPackage) != nil {
		t.Fatal("lookup of an unmeasured series is not nil")
	}
	r.series(firstPrefix+mHover).add(outcomeOK, time.Millisecond)
	r.series(firstPrefix+mDefinition).add(outcomeTimeout, 0)
	r.series(mHover).add(outcomeOK, time.Second)
	got := r.lookup(sFirstInPackage)
	if got == nil || !slices.Equal(got.Samples, []float64{1}) || got.Timeouts != 1 {
		t.Errorf("lookup() = %+v", got)
	}
}
