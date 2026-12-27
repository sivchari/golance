package analysis

import (
	"slices"
	"testing"
)

func TestSafeFixes_SkipsWhatOverlapsOrIsNotSafe(t *testing.T) {
	t.Parallel()
	edit := func(file string, start, end int, text string) TextEdit {
		return TextEdit{File: file, Start: start, End: end, NewText: text}
	}
	diag := func(analyzer, file string, edits ...TextEdit) Diagnostic {
		return Diagnostic{Analyzer: analyzer, File: file, Fixes: []Fix{{Edits: edits}}}
	}

	got := SafeFixes([]Diagnostic{
		diag("simplifyrange", "a.go", edit("a.go", 10, 14, "")),
		// Its second edit overlaps the fix above, so none of it is taken.
		diag("simplifyslice", "a.go", edit("a.go", 2, 3, ""), edit("a.go", 12, 20, "")),
		diag("simplifycompositelit", "a.go", edit("a.go", 30, 32, "")),
		// Two insertions at one place have no order.
		diag("simplifycompositelit", "a.go", edit("a.go", 40, 40, "x")),
		diag("simplifycompositelit", "a.go", edit("a.go", 40, 40, "y")),
		// Adjacent edits do not overlap.
		diag("simplifyslice", "a.go", edit("a.go", 14, 16, "")),
		diag("unusedfunc", "a.go", edit("a.go", 50, 60, "")),
		diag("simplifyrange", "b.go", edit("b.go", 1, 2, "")),
		{Analyzer: "simplifyrange", File: "a.go"},
	}, "a.go")

	want := []TextEdit{
		edit("a.go", 10, 14, ""), edit("a.go", 14, 16, ""), edit("a.go", 30, 32, ""), edit("a.go", 40, 40, "x"),
	}
	if !slices.Equal(got, want) {
		t.Errorf("SafeFixes = %+v, want %+v", got, want)
	}
}

func TestFixAllAnalyzers_KeepsTheEnabledOnes(t *testing.T) {
	t.Parallel()
	names := func(analyzers []*Analyzer) []string {
		out := make([]string, 0, len(analyzers))
		for _, a := range analyzers {
			out = append(out, a.Name())
		}
		return out
	}
	want := []string{"simplifycompositelit", "simplifyrange", "simplifyslice"}
	if got := names(FixAllAnalyzers(Enabled(nil))); !slices.Equal(got, want) {
		t.Errorf("by default = %q, want %q", got, want)
	}
	want = []string{"simplifycompositelit", "simplifyslice"}
	if got := names(FixAllAnalyzers(Enabled(map[string]bool{"simplifyrange": false}))); !slices.Equal(got, want) {
		t.Errorf("with simplifyrange off = %q, want %q", got, want)
	}
}
