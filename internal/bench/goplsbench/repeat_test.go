package main

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRun_RepeatMeasuresEachKindAndDumpsItsResults(t *testing.T) {
	root := writeCorpus(t)
	dump := t.TempDir()
	args := []string{
		"-corpus", root, "-modes", "warm", "-repeat", "2", "-only", "^(hover|references)$", "-dump", dump,
		"-baseline", "golance", "-candidate", "golance",
	}

	code, report, stdout := runBench(t, append(args, fakeSpec("golance", fakeGood)...)...)

	if code != 0 {
		t.Fatalf("exit %d\n%s", code, stdout)
	}
	run := &report.Runs[0]
	if len(run.Costs) != 2 {
		t.Fatalf("Costs = %v, want those of hover and references only", run.Costs)
	}
	for _, name := range []string{mHover, mReferences} {
		series := run.lookup(repeatPrefix + name)
		if series == nil || len(series.Samples) != run.Costs[name].Requests || run.Costs[name].Requests != 2*len(report.Plan.Positions) {
			t.Errorf("%s: %d requests and series %v, want two rounds of %d positions", name, run.Costs[name].Requests, series, len(report.Plan.Positions))
		}
		got, err := os.ReadFile(filepath.Clean(filepath.Join(dump, "golance-"+name+".jsonl")))
		if err != nil {
			t.Fatal(err)
		}
		if lines := strings.Count(string(got), "\n"); lines != len(report.Plan.Positions) || strings.Contains(string(got), root) {
			t.Errorf("%s dump has %d lines naming the corpus %v, want one per position without its path", name, lines, strings.Contains(string(got), root))
		}
	}
	if !strings.Contains(stdout, repeatPrefix+mHover) {
		t.Errorf("report lacks the repeated requests:\n%s", stdout)
	}
}

func TestParseCPUTime(t *testing.T) {
	for in, want := range map[string]float64{"0:01.50": 1.5, "2:03.25": 123.25, "1:02:03": 3723} {
		got, err := parseCPUTime(in)
		if err != nil || math.Abs(got-want) > 1e-9 {
			t.Errorf("parseCPUTime(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	if _, err := parseCPUTime("x"); err == nil {
		t.Error("parseCPUTime(x): no error")
	}
}

func TestGCAllocated_SumsTheGrowthBetweenCollections(t *testing.T) {
	log := []byte("gc 1 @0.1s 0%: 1+1+1 ms clock, 1+1 ms cpu, 4->6->2 MB, 5 MB goal\n" +
		"server: a line of the server's own log\n" +
		"gc 2 @0.2s 0%: 1+1+1 ms clock, 1+1 ms cpu, 9->10->3 MB, 5 MB goal\n")

	// 6 MB from nothing, then 2 MB left alive grew to 10.
	if got := gcAllocated(log); got != 14 {
		t.Errorf("gcAllocated = %v, want 14", got)
	}
}
