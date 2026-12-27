package main

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func testThresholds() Thresholds {
	return Thresholds{Latency: 0.2, SlackMS: 5, Memory: 0.2, SlackMB: 50}
}

func testRun(server string) *Run {
	return &Run{
		Server: server, Mode: modeCold,
		Series: map[string]*Series{
			mHover:            {Samples: []float64{100, 100}},
			firstPrefix + "x": {Samples: []float64{100}},
			sEditDiag:         {Samples: []float64{1}},
		},
		Memory: Memory{Ready: 1000, End: 1000, Peak: 1000},
		Answers: []Answer{
			{Pos: 0, Method: mHover, Outcome: outcomeOK, Present: true},
			{Pos: 0, Method: mDefinition, Outcome: outcomeOK, Locations: []string{"a:1:1", "b:1:1"}},
			{Pos: 0, Method: mCompletion, Outcome: outcomeOK, Rank: 0},
			{Pos: 1, Method: mCompletion, Outcome: outcomeOK, Rank: -1},
			{Pos: -1, Method: mReferences, Outcome: outcomeOK, Locations: []string{"a:1:1"}},
			{Pos: -1, Method: sComplTyped, Outcome: outcomeOK, Present: true},
			{Pos: -1, Method: mDocumentSymbol, Outcome: outcomeOK, Count: 3},
		},
	}
}

func testReport(base, cand *Run) *Report {
	return &Report{
		Schema: schemaVersion,
		Plan:   Plan{Positions: []Position{{Name: "one"}, {Name: "two", Decl: true}}},
		Runs:   []Run{*base, *cand},
	}
}

func TestCheckReport_Thresholds(t *testing.T) {
	tests := []struct {
		name   string
		change func(*Run)
		want   []string
	}{
		{name: "equal", change: func(*Run) {}},
		{name: "faster and smaller", change: func(r *Run) {
			r.Series[mHover].Samples = []float64{1, 1}
			r.Memory = Memory{Ready: 1, End: 1, Peak: 1}
		}},
		{name: "latency at the limit", change: func(r *Run) { r.Series[mHover].Samples = []float64{125, 125} }},
		{name: "latency over the limit", change: func(r *Run) { r.Series[mHover].Samples = []float64{100, 126} }, want: []string{"hover"}},
		{name: "slack covers tiny values", change: func(r *Run) { r.Series[sEditDiag].Samples = []float64{6} }},
		{name: "first in package is judged", change: func(r *Run) { r.Series[firstPrefix+"x"].Samples = []float64{900} }, want: []string{sFirstInPackage, sFirstInPackage}},
		{name: "timeout", change: func(r *Run) { r.Series[mHover].Timeouts = 1 }, want: []string{"hover"}},
		{name: "errors", change: func(r *Run) { r.Series[mHover].Errors = 1 }, want: []string{"hover"}},
		{name: "no sample left", change: func(r *Run) { r.Series[mHover] = &Series{Errors: 0} }, want: []string{"hover"}},
		{name: "not measured", change: func(r *Run) { delete(r.Series, mHover) }, want: []string{"hover"}},
		{name: "memory", change: func(r *Run) { r.Memory.Peak = 1251 }, want: []string{"rss_peak"}},
		{name: "incomplete", change: func(r *Run) { r.Failure = "boom" }, want: []string{runMetric}},
		{name: "hover lost", change: func(r *Run) { r.Answers[0].Present = false }, want: []string{mHover}},
		{name: "locations differ", change: func(r *Run) { r.Answers[1].Locations = []string{"a:1:1", "c:1:1"} }, want: []string{mDefinition, mDefinition}},
		{name: "first references differ", change: func(r *Run) { r.Answers[4].Locations = nil }, want: []string{sFirstRefs}},
		{name: "completion rank", change: func(r *Run) { r.Answers[2].Rank = 7 }, want: []string{"completion_top1", "completion_top5"}},
		{name: "completion at a declaration is ignored", change: func(r *Run) { r.Answers[3].Rank = 0 }},
		{name: "stale completion", change: func(r *Run) { r.Answers[5].Present = false }, want: []string{"completion_fresh"}},
		{name: "empty symbols", change: func(r *Run) { r.Answers[6].Count = 0 }, want: []string{mDocumentSymbol + "_results"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cand := testRun("golance")
			tt.change(cand)
			got, err := checkReport(testReport(testRun("gopls"), cand), "gopls", "golance", testThresholds())
			if err != nil {
				t.Fatal(err)
			}
			var metrics []string
			for _, v := range got {
				metrics = append(metrics, v.Metric)
			}
			if !slices.Equal(metrics, tt.want) {
				t.Errorf("violations = %v, want metrics %v", got, tt.want)
			}
		})
	}
}

func TestCheckReport_CorrectnessTolerance(t *testing.T) {
	cand := testRun("golance")
	cand.Answers[1].Locations = []string{"a:1:1"}
	th := testThresholds()
	th.Correctness = 0.5
	got, err := checkReport(testReport(testRun("gopls"), cand), "gopls", "golance", th)
	if err != nil || len(got) != 0 {
		t.Errorf("checkReport() = %v, %v; want one of two locations to be tolerated", got, err)
	}
}

func TestCheckReport_MissingServer(t *testing.T) {
	report := testReport(testRun("gopls"), testRun("other"))
	got, err := checkReport(report, "gopls", "golance", testThresholds())
	if err == nil || len(got) != 1 {
		t.Errorf("checkReport() = %v, %v; want a violation and an error", got, err)
	}
}

func TestDiffMethod_TimeoutsAreNotCompared(t *testing.T) {
	base, cand := testRun("gopls"), testRun("golance")
	cand.Answers[1] = Answer{Pos: 0, Method: mDefinition, Outcome: outcomeTimeout}
	d := diffMethod(mDefinition, keyedAnswers(base), keyedAnswers(cand))
	if d.Skipped != 1 || d.Compared != 0 || d.Missing != 0 {
		t.Errorf("diff = %+v", d)
	}
}

func TestLoadReports_MergeAndPrint(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.json"), filepath.Join(dir, "b.json")
	base := testReport(testRun("gopls"), testRun("unused"))
	base.Runs = base.Runs[:1]
	cand := testReport(testRun("golance"), testRun("unused"))
	cand.Runs = cand.Runs[:1]
	cand.Runs[0].Answers[1].Locations = []string{"a:1:1"}
	for path, r := range map[string]*Report{a: base, b: cand} {
		if err := writeReport(path, r); err != nil {
			t.Fatal(err)
		}
	}
	merged, err := loadReports([]string{a, b})
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := printReport(&out, merged, "gopls", "golance", 5); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"gopls cold", "golance cold", "hover", "rss ready/end/peak MB", "1 missing of 2", "missing 1 (b:1:1)", "top1 1"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}

	if _, err := loadReports([]string{a, a}); !errors.Is(err, errMerge) {
		t.Errorf("merging a file with itself: %v", err)
	}
	cand.Plan.Positions[0].Name = "elsewhere"
	if err := writeReport(b, cand); err != nil {
		t.Fatal(err)
	}
	if _, err := loadReports([]string{a, b}); !errors.Is(err, errMerge) {
		t.Errorf("merging different plans: %v", err)
	}
}

func TestSeriesCell_Formats(t *testing.T) {
	tests := []struct {
		series *Series
		want   string
	}{
		{series: nil, want: "-"},
		{series: &Series{}, want: "-"},
		{series: &Series{Samples: []float64{12.4}}, want: "12"},
		{series: &Series{Samples: []float64{1, 20}, Timeouts: 2, Errors: 1}, want: "1.0/20/20 T2 E1"},
		{series: &Series{Timeouts: 1}, want: "T1"},
	}
	for _, tt := range tests {
		if got := seriesCell(tt.series); got != tt.want {
			t.Errorf("seriesCell(%+v) = %q, want %q", tt.series, got, tt.want)
		}
	}
}
