package main

import (
	"fmt"
	"slices"
)

// locationMethods are the requests whose answers are compared location by location.
var locationMethods = []string{sFirstRefs, mDefinition, mReferences, mImplementation, mHighlight}

// Mismatch is a position where two servers answered differently.
type Mismatch struct {
	Pos     int
	Missing []string
	Extra   []string
}

// Diff compares the answers of a candidate with those of a baseline for one method.
type Diff struct {
	Method string
	// Compared counts the positions both servers answered successfully, and Exact
	// those with equal answers.
	Compared, Exact int
	// Each excluded position is counted once, in priority order.
	Unpaired, Timeouts, Errors int
	// Total counts the baseline's locations, or its non-empty hovers.
	Total          int
	Missing, Extra int
	Mismatches     []Mismatch
}

// Ranking counts how often the real identifier was offered by completion.
type Ranking struct {
	N, Top1, Top5, Found int
}

type answerKey struct {
	pos    int
	method string
}

// keyedAnswers indexes the answers that belong to a position. The startup
// references query is indexed under sFirstRefs.
func keyedAnswers(run *Run) map[answerKey]*Answer {
	out := map[answerKey]*Answer{}
	for i := range run.Answers {
		a := &run.Answers[i]
		switch {
		case a.Pos >= 0:
			out[answerKey{a.Pos, a.Method}] = a
		case a.Method == mReferences:
			out[answerKey{-1, sFirstRefs}] = a
		}
	}
	return out
}

// diffMethod compares one method over every position either run answered.
func diffMethod(method string, base, cand map[answerKey]*Answer) Diff {
	d := Diff{Method: method}
	var positions []int
	for _, answers := range []map[answerKey]*Answer{base, cand} {
		for k := range answers {
			if k.method == method {
				positions = append(positions, k.pos)
			}
		}
	}
	slices.Sort(positions)
	for _, pos := range slices.Compact(positions) {
		b, c := base[answerKey{pos, method}], cand[answerKey{pos, method}]
		switch {
		case b == nil || c == nil:
			d.Unpaired++
			continue
		case b.Outcome == outcomeTimeout || c.Outcome == outcomeTimeout:
			d.Timeouts++
			continue
		case b.Outcome != outcomeOK || c.Outcome != outcomeOK:
			d.Errors++
			continue
		}
		d.Compared++
		m := Mismatch{Pos: pos}
		if method == mHover {
			m = presenceMismatch(pos, b.Present, c.Present)
			if b.Present {
				d.Total++
			}
		} else {
			m.Missing, m.Extra = difference(b.Locations, c.Locations), difference(c.Locations, b.Locations)
			d.Total += len(b.Locations)
		}
		if len(m.Missing) == 0 && len(m.Extra) == 0 {
			d.Exact++
			continue
		}
		d.Missing += len(m.Missing)
		d.Extra += len(m.Extra)
		d.Mismatches = append(d.Mismatches, m)
	}
	return d
}

func presenceMismatch(pos int, base, cand bool) Mismatch {
	m := Mismatch{Pos: pos}
	switch {
	case base && !cand:
		m.Missing = []string{mHover}
	case cand && !base:
		m.Extra = []string{mHover}
	}
	return m
}

// difference returns the elements of a that are not in b.
func difference(a, b []string) []string {
	var out []string
	for _, v := range a {
		if !slices.Contains(b, v) {
			out = append(out, v)
		}
	}
	return out
}

// diffRuns compares the answers of two runs of the same plan.
func diffRuns(base, cand *Run) []Diff {
	b, c := keyedAnswers(base), keyedAnswers(cand)
	out := []Diff{diffMethod(mHover, b, c)}
	for _, method := range locationMethods {
		out = append(out, diffMethod(method, b, c))
	}
	return out
}

// ranking summarizes completion at the positions that use a name.
func ranking(plan *Plan, run *Run) Ranking {
	var r Ranking
	for i := range run.Answers {
		a := &run.Answers[i]
		if a.Method != mCompletion || a.Pos < 0 || a.Pos >= len(plan.Positions) || plan.Positions[a.Pos].Decl {
			continue
		}
		r.N++
		if a.Rank == 0 {
			r.Top1++
		}
		if a.Rank >= 0 {
			r.Found++
			if a.Rank < 5 {
				r.Top5++
			}
		}
	}
	return r
}

// freshCompletions counts the completions that saw the edit preceding them.
func freshCompletions(run *Run) (fresh, n int) {
	for i := range run.Answers {
		if a := &run.Answers[i]; a.Method == sComplTyped || a.Method == sComplKey {
			n++
			if a.Present {
				fresh++
			}
		}
	}
	return fresh, n
}

// listMethods are the requests judged only by whether they returned anything.
var listMethods = []string{mWorkspaceSymbol, mDocumentSymbol, mSemantic}

// nonEmpty counts the answers of method that list at least one item.
func nonEmpty(run *Run, method string) (full, n int) {
	for i := range run.Answers {
		if a := &run.Answers[i]; a.Method == method {
			n++
			if a.Count > 0 {
				full++
			}
		}
	}
	return full, n
}

// Thresholds is how much worse than the baseline a candidate may be.
type Thresholds struct {
	// Latency and Memory are relative: 0.2 allows 20% over the baseline.
	Latency, Memory float64
	// SlackMS and SlackMB are added to the limits, so that noise on very small
	// values does not count.
	SlackMS, SlackMB float64
	// Correctness is the share of the baseline's answers that may differ.
	Correctness float64
}

// Violation is one metric on which the candidate is worse than allowed.
type Violation struct {
	Mode, Metric, Detail string
}

func (v Violation) String() string {
	return fmt.Sprintf("%s %s: %s", v.Mode, v.Metric, v.Detail)
}

// runMetric names the violations that concern a whole run.
const runMetric = "run"

// checkedSeries are the latency series a candidate is judged on, in table order.
var checkedSeries = []string{
	sInitialize, sFirstHover, sFirstDiag, sFirstRefs, sFirstClear, sFirstInPackage,
	mHover, mDefinition, mReferences, mImplementation, mHighlight, mCompletion,
	mWorkspaceSymbol, mDocumentSymbol, mSemantic, mCodeAction,
	sEditDiag, sEditPackage, sEditClear, sComplTyped, sComplKey,
}

// findRun returns the run of server in mode, or nil.
func findRun(report *Report, server, mode string) *Run {
	for i := range report.Runs {
		if r := &report.Runs[i]; r.Server == server && r.Mode == mode {
			return r
		}
	}
	return nil
}

// modes returns the modes of a report in the order their runs appear.
func modes(report *Report) []string {
	var out []string
	for i := range report.Runs {
		if m := report.Runs[i].Mode; !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	return out
}

// regressions lists every way the candidate is worse than the baseline by
// more than th allows. It returns an error if no mode has both servers.
func regressions(report *Report, baseline, candidate string, th Thresholds) ([]Violation, error) {
	var out []Violation
	compared := 0
	for _, mode := range modes(report) {
		base, cand := findRun(report, baseline, mode), findRun(report, candidate, mode)
		if base == nil && cand == nil {
			continue
		}
		if base == nil || cand == nil {
			out = append(out, Violation{mode, runMetric, "only one of the two servers was measured"})
			continue
		}
		compared++
		for _, f := range []struct{ name, failure string }{{baseline, base.Failure}, {candidate, cand.Failure}} {
			if f.failure != "" {
				out = append(out, Violation{mode, runMetric, f.name + " did not finish: " + f.failure})
			}
		}
		out = append(out, latencyRegressions(mode, base, cand, th)...)
		out = append(out, memoryRegressions(mode, base, cand, th)...)
		out = append(out, answerRegressions(mode, &report.Plan, base, cand, th)...)
	}
	if compared == 0 {
		return out, fmt.Errorf("goplsbench: no mode has runs of both %q and %q", baseline, candidate)
	}
	return out, nil
}

func latencyRegressions(mode string, base, cand *Run, th Thresholds) []Violation {
	var out []Violation
	for _, name := range checkedSeries {
		b, c := base.lookup(name), cand.lookup(name)
		if b == nil {
			continue
		}
		if c == nil {
			out = append(out, Violation{mode, name, "not measured"})
			continue
		}
		if c.Timeouts > b.Timeouts {
			out = append(out, Violation{mode, name, fmt.Sprintf("%d timeouts, baseline %d", c.Timeouts, b.Timeouts)})
		}
		if c.Errors > b.Errors {
			out = append(out, Violation{mode, name, fmt.Sprintf("%d errors, baseline %d", c.Errors, b.Errors)})
		}
		if len(b.Samples) == 0 {
			continue
		}
		if len(c.Samples) == 0 {
			out = append(out, Violation{mode, name, fmt.Sprintf("no successful request (%d errors, %d timeouts)", c.Errors, c.Timeouts)})
			continue
		}
		for _, q := range []struct {
			label string
			q     float64
		}{{"p50", 0.5}, {"p95", 0.95}} {
			bv, cv := percentile(b.Samples, q.q), percentile(c.Samples, q.q)
			if limit := bv*(1+th.Latency) + th.SlackMS; cv > limit {
				out = append(out, Violation{mode, name, fmt.Sprintf("%s %.1fms, baseline %.1fms, limit %.1fms", q.label, cv, bv, limit)})
			}
		}
	}
	return out
}

func memoryRegressions(mode string, base, cand *Run, th Thresholds) []Violation {
	var out []Violation
	for _, m := range []struct {
		name       string
		base, cand float64
	}{
		{"rss_ready", base.Memory.Ready, cand.Memory.Ready},
		{"rss_end", base.Memory.End, cand.Memory.End},
		{"rss_peak", base.Memory.Peak, cand.Memory.Peak},
	} {
		if limit := m.base*(1+th.Memory) + th.SlackMB; m.base > 0 && m.cand > limit {
			out = append(out, Violation{mode, m.name, fmt.Sprintf("%.0fMB, baseline %.0fMB, limit %.0fMB", m.cand, m.base, limit)})
		}
	}
	return out
}

// answerCount is how many of a candidate's answers out of some total were
// useful, next to the same count for the baseline.
type answerCount struct {
	name       string
	base, cand int
	of         int
}

func answerRegressions(mode string, plan *Plan, base, cand *Run, th Thresholds) []Violation {
	var out []Violation
	diffs := diffRuns(base, cand)
	for i := range diffs {
		d := &diffs[i]
		allowed := th.Correctness * float64(d.Total)
		if float64(d.Missing) > allowed {
			out = append(out, Violation{mode, d.Method, fmt.Sprintf("%d of %d baseline results missing", d.Missing, d.Total)})
		}
		if float64(d.Extra) > allowed {
			out = append(out, Violation{mode, d.Method, fmt.Sprintf("%d results the baseline does not have", d.Extra)})
		}
	}
	b, c := ranking(plan, base), ranking(plan, cand)
	bf, _ := freshCompletions(base)
	cf, n := freshCompletions(cand)
	counts := []answerCount{
		{"completion_top1", b.Top1, c.Top1, c.N},
		{"completion_top5", b.Top5, c.Top5, c.N},
		{"completion_found", b.Found, c.Found, c.N},
		{"completion_fresh", bf, cf, n},
	}
	for _, method := range listMethods {
		bn, _ := nonEmpty(base, method)
		cn, total := nonEmpty(cand, method)
		counts = append(counts, answerCount{method + "_results", bn, cn, total})
	}
	for _, m := range counts {
		if float64(m.base-m.cand) > th.Correctness*float64(m.of) {
			out = append(out, Violation{mode, m.name, fmt.Sprintf("%d, baseline %d, of %d", m.cand, m.base, m.of)})
		}
	}
	return out
}
