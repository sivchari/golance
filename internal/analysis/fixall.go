package analysis

import (
	"cmp"
	"slices"
)

// fixAllNames are the analyzers whose fixes cannot change what a program
// does, which makes them the ones gopls lists under source.fixAll.
var fixAllNames = []string{nameSimplifyCompositeLit, nameSimplifyRange, nameSimplifySlice}

// FixAllAnalyzers returns those of enabled whose fixes SafeFixes takes.
func FixAllAnalyzers(enabled []*Analyzer) []*Analyzer {
	return slices.DeleteFunc(slices.Clone(enabled), func(a *Analyzer) bool {
		return !slices.Contains(fixAllNames, a.Name())
	})
}

// SafeFixes returns the edits to file that the findings of diags make without
// asking, in the order of the file. A fix overlapping one already taken is
// left out as a whole, so the result can be applied in one go.
func SafeFixes(diags []Diagnostic, file string) []TextEdit {
	var taken []TextEdit
	for i := range diags {
		d := &diags[i]
		if d.File != file || len(d.Fixes) == 0 || !slices.Contains(fixAllNames, d.Analyzer) {
			continue
		}
		edits := d.Fixes[0].Edits
		clashes := slices.ContainsFunc(edits, func(e TextEdit) bool {
			return e.File != file || slices.ContainsFunc(taken, func(t TextEdit) bool { return overlap(e, t) })
		})
		if !clashes {
			taken = append(taken, edits...)
		}
	}
	slices.SortFunc(taken, func(a, b TextEdit) int { return cmp.Or(cmp.Compare(a.Start, b.Start), cmp.Compare(a.End, b.End)) })
	return taken
}

// overlap reports whether a and b cannot both be applied: they share a byte,
// or start at the same place, which leaves their order open.
func overlap(a, b TextEdit) bool {
	return a.Start == b.Start || a.Start < b.End && b.Start < a.End
}
