package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
)

var errMerge = errors.New("goplsbench: results cannot be merged")

// loadReports reads results files and merges their runs, which must share one plan.
func loadReports(paths []string) (*Report, error) {
	var out *Report
	for _, path := range paths {
		data, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			return nil, fmt.Errorf("goplsbench: %w", err)
		}
		r := &Report{}
		if err := json.Unmarshal(data, r); err != nil {
			return nil, fmt.Errorf("goplsbench: decode %s: %w", path, err)
		}
		if r.Schema != schemaVersion {
			return nil, fmt.Errorf("%w: %s has schema %d, want %d", errMerge, path, r.Schema, schemaVersion)
		}
		if out == nil {
			out = r
			continue
		}
		if !reflect.DeepEqual(out.Plan, r.Plan) {
			return nil, fmt.Errorf("%w: %s queried different positions", errMerge, path)
		}
		for i := range r.Runs {
			if findRun(out, r.Runs[i].Server, r.Runs[i].Mode) != nil {
				return nil, fmt.Errorf("%w: two results for %s %s", errMerge, r.Runs[i].Server, r.Runs[i].Mode)
			}
			out.Runs = append(out.Runs, r.Runs[i])
		}
	}
	if out == nil {
		return nil, fmt.Errorf("%w: no results file", errMerge)
	}
	return out, nil
}

func writeReport(path string, report *Report) error {
	data, err := json.MarshalIndent(report, "", " ")
	if err != nil {
		return fmt.Errorf("goplsbench: encode results: %w", err)
	}
	if err := os.WriteFile(filepath.Clean(path), append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("goplsbench: write results: %w", err)
	}
	return nil
}

// printer writes formatted text and keeps the first write error.
type printer struct {
	w   io.Writer
	err error
}

func (p *printer) printf(format string, args ...any) {
	if p.err == nil {
		_, p.err = fmt.Fprintf(p.w, format, args...)
	}
}

// printReport writes the measurements of every run, then how the candidate's
// answers differ from the baseline's, listing up to show positions per method.
func printReport(w io.Writer, report *Report, baseline, candidate string, show int) error {
	p := &printer{w: w}
	p.printf("corpus %s, %d positions, seed %d, %s, %s\n\n", report.Corpus, len(report.Plan.Positions), report.Seed, report.GoVersion, report.Date)
	printTable(p, report)
	for _, mode := range modes(report) {
		base, cand := findRun(report, baseline, mode), findRun(report, candidate, mode)
		if base != nil && cand != nil {
			printAnswers(p, report, base, cand, show)
		}
	}
	return p.err
}

func printTable(p *printer, report *Report) {
	tw := tabwriter.NewWriter(p.w, 0, 0, 2, ' ', tabwriter.AlignRight)
	row := func(name string, cell func(*Run) string) {
		cells := make([]string, 0, len(report.Runs)+2)
		cells = append(cells, name)
		for i := range report.Runs {
			cells = append(cells, cell(&report.Runs[i]))
		}
		if p.err == nil {
			_, p.err = fmt.Fprintln(tw, strings.Join(cells, "\t")+"\t")
		}
	}
	row("latency ms: p50/p95/max", func(r *Run) string { return r.Server + " " + r.Mode })
	for _, name := range checkedSeries {
		label := name
		if slices.Contains([]string{sInitialize, sFirstHover, sFirstDiag, sFirstRefs, sFirstClear}, name) {
			label += " (once)"
		}
		row(label, func(r *Run) string { return seriesCell(r.lookup(name)) })
	}
	for _, name := range repeatedGroups(report) {
		row(repeatPrefix+name, func(r *Run) string { return seriesCell(r.lookup(repeatPrefix + name)) })
		row("  cpu ms / alloc KB", func(r *Run) string {
			c, ok := r.Costs[name]
			if !ok {
				return "-"
			}
			return formatMS(c.CPUMillis) + " / " + formatMS(c.AllocKB)
		})
	}
	row("rss ready/end/peak MB", func(r *Run) string {
		return fmt.Sprintf("%.0f/%.0f/%.0f", r.Memory.Ready, r.Memory.End, r.Memory.Peak)
	})
	row("run seconds", func(r *Run) string { return fmt.Sprintf("%.0f", r.Seconds) })
	if p.err == nil {
		p.err = tw.Flush()
	}
	p.printf("\nT = timeouts, E = errors; neither is a latency sample. Repeat rows exclude the first request in each package.\n")
	for i := range report.Runs {
		r := &report.Runs[i]
		if r.Failure != "" {
			p.printf("INCOMPLETE %s %s: %s\n", r.Server, r.Mode, r.Failure)
		}
		if r.Unsettled {
			p.printf("note: %s %s was shut down with background work still running\n", r.Server, r.Mode)
		}
	}
}

// repeatedGroups returns the kinds of repeated requests any run measured.
func repeatedGroups(report *Report) []string {
	seen := map[string]bool{}
	for i := range report.Runs {
		for name := range report.Runs[i].Costs {
			seen[name] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

func seriesCell(s *Series) string {
	if s == nil {
		return "-"
	}
	var parts []string
	switch {
	case len(s.Samples) == 1:
		parts = append(parts, formatMS(s.Samples[0]))
	case len(s.Samples) > 1:
		parts = append(parts, formatMS(percentile(s.Samples, 0.5))+"/"+formatMS(percentile(s.Samples, 0.95))+"/"+formatMS(percentile(s.Samples, 1)))
	}
	if s.Timeouts > 0 {
		parts = append(parts, "T"+strconv.Itoa(s.Timeouts))
	}
	if s.Errors > 0 {
		parts = append(parts, "E"+strconv.Itoa(s.Errors))
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, " ")
}

func formatMS(v float64) string {
	if v < 10 {
		return strconv.FormatFloat(v, 'f', 1, 64)
	}
	return strconv.FormatFloat(v, 'f', 0, 64)
}

func printAnswers(p *printer, report *Report, base, cand *Run, show int) {
	p.printf("\n%s: %s answers compared with %s\n", base.Mode, cand.Server, base.Server)
	diffs := diffRuns(base, cand)
	for i := range diffs {
		d := &diffs[i]
		p.printf("  %-18s %d/%d positions equal, %d missing of %d, %d extra", d.Method, d.Exact, d.Compared, d.Missing, d.Total, d.Extra)
		if skipped := d.Errors + d.Timeouts + d.Unpaired; skipped > 0 {
			p.printf(", %d not compared (errors %d, timeouts %d, unpaired %d)", skipped, d.Errors, d.Timeouts, d.Unpaired)
		}
		p.printf("\n")
		for _, m := range d.Mismatches[:min(show, len(d.Mismatches))] {
			printMismatch(p, &report.Plan, m)
		}
	}
	for _, run := range []*Run{base, cand} {
		r := ranking(&report.Plan, run)
		fresh, n := freshCompletions(run)
		p.printf("  completion after 2 characters, %s: top1 %d, top5 %d, listed %d of %d; saw the preceding edit %d of %d\n",
			run.Server, r.Top1, r.Top5, r.Found, r.N, fresh, n)
	}
	for _, method := range append(slices.Clone(listMethods), mCodeAction) {
		b, bn := nonEmpty(base, method)
		c, cn := nonEmpty(cand, method)
		p.printf("  %-18s non-empty results: %s %d of %d, %s %d of %d\n", method, base.Server, b, bn, cand.Server, c, cn)
	}
	for _, run := range []*Run{base, cand} {
		first, final := startupReferences(run)
		p.printf("  startup references, %s: %d in the first answer, %d at the end\n", run.Server, first, final)
	}
}

// startupReferences returns the number of references of the startup position
// in the first and in the last answer.
func startupReferences(run *Run) (first, final int) {
	for i := range run.Answers {
		switch a := &run.Answers[i]; {
		case a.Method == aFinalRefs:
			final = len(a.Locations)
		case a.Method == mReferences && a.Pos < 0:
			first = len(a.Locations)
		}
	}
	return first, final
}

func printMismatch(p *printer, plan *Plan, m Mismatch) {
	position := &plan.Startup
	if m.Pos >= 0 && m.Pos < len(plan.Positions) {
		position = &plan.Positions[m.Pos]
	}
	p.printf("      %s:%d:%d %s:", position.File, position.Line+1, position.Char+1, position.Name)
	for _, part := range []struct {
		label string
		list  []string
	}{{"missing", m.Missing}, {"extra", m.Extra}} {
		if len(part.list) > 0 {
			p.printf(" %s %d (%s)", part.label, len(part.list), part.list[0])
		}
	}
	p.printf("\n")
}
