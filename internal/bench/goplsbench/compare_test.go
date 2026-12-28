package main

import (
	"errors"
	"path/filepath"
	"slices"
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

func TestDiffMethod_OnlySuccessfulPairs(t *testing.T) {
	base, cand := new(Run), new(Run)
	for pos, pair := range [][2]outcome{
		{outcomeOK, outcomeOK},
		{outcomeError, outcomeError},
		{outcomeError, outcomeOK},
		{outcomeOK, outcomeError},
		{outcomeTimeout, outcomeOK},
	} {
		base.Answers = append(base.Answers, Answer{Pos: pos, Method: mImplementation, Outcome: pair[0]})
		cand.Answers = append(cand.Answers, Answer{Pos: pos, Method: mImplementation, Outcome: pair[1]})
	}
	cand.Answers = append(cand.Answers, Answer{Pos: 5, Method: mImplementation, Outcome: outcomeOK})
	d := diffMethod(mImplementation, keyedAnswers(base), keyedAnswers(cand))
	if d.Compared != 1 || d.Exact != 1 {
		t.Errorf("got %d/%d equal, want 1/1", d.Exact, d.Compared)
	}
	if d.Errors != 3 || d.Timeouts != 1 || d.Unpaired != 1 {
		t.Errorf("excluded positions: %+v, want 3 errors, 1 timeout, 1 unpaired", d)
	}
}

func TestRegressions_Thresholds(t *testing.T) {
	tests := []struct {
		name        string
		correctness float64
		change      func(*Run)
		want        []string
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
		{name: "one of two locations tolerated", correctness: 0.5, change: func(r *Run) { r.Answers[1].Locations = []string{"a:1:1"} }},
		{name: "a timed out answer is not compared", change: func(r *Run) { r.Answers[1] = Answer{Pos: 0, Method: mDefinition, Outcome: outcomeTimeout} }},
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
			th := testThresholds()
			th.Correctness = tt.correctness
			got, err := regressions(testReport(testRun("gopls"), cand), "gopls", "golance", th)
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

func TestRegressions_MissingServer(t *testing.T) {
	report := testReport(testRun("gopls"), testRun("other"))
	got, err := regressions(report, "gopls", "golance", testThresholds())
	if err == nil || len(got) != 1 {
		t.Errorf("regressions() = %v, %v; want a violation and an error", got, err)
	}
}

func TestLoadReports_Merge(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.json"), filepath.Join(dir, "b.json")
	base := testReport(testRun("gopls"), testRun("unused"))
	base.Runs = base.Runs[:1]
	cand := testReport(testRun("golance"), testRun("unused"))
	cand.Runs = cand.Runs[:1]
	for path, r := range map[string]*Report{a: base, b: cand} {
		if err := writeReport(path, r); err != nil {
			t.Fatal(err)
		}
	}
	merged, err := loadReports([]string{a, b})
	if err != nil {
		t.Fatal(err)
	}
	if len(merged.Runs) != 2 || findRun(merged, "gopls", modeCold) == nil || findRun(merged, "golance", modeCold) == nil {
		t.Errorf("merged runs = %+v, want the cold run of each server", merged.Runs)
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
