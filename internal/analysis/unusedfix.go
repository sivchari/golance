package analysis

import (
	"bytes"
	"cmp"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strconv"

	goanalysis "golang.org/x/tools/go/analysis"
)

// This file builds the fixes deleting unused declarations, which have to
// leave a file that still compiles and is still formatted.

// cut is source a fix deletes. A whole cut takes the lines it leaves empty
// with it; any other is part of a line.
type cut struct {
	from, to token.Pos
	whole    bool
}

// deletion returns the edits making cuts to file, along with the imports only
// the deleted source used. ok is false if a whole cut shares its lines with
// code that stays.
func deletion(pass *goanalysis.Pass, file *ast.File, cuts ...cut) (edits []goanalysis.TextEdit, ok bool) {
	tf := pass.Fset.File(file.FileStart)
	text, err := pass.ReadFile(tf.Name())
	if err != nil {
		return nil, false
	}
	cuts = append(cuts, orphanedImportCuts(pass, file, cuts)...)

	spans := make([]span, 0, len(cuts))
	for _, c := range cuts {
		sp := span{from: tf.Offset(c.from), to: tf.Offset(c.to), whole: c.whole}
		if c.whole {
			var alone bool
			if sp.from, sp.to, alone = wholeLines(text, sp.from, sp.to); !alone {
				return nil, false
			}
		}
		spans = append(spans, sp)
	}
	for _, sp := range joinSpans(text, spans) {
		if sp.whole {
			sp = tidy(text, sp)
		}
		edits = append(edits, goanalysis.TextEdit{Pos: tf.Pos(sp.from), End: tf.Pos(sp.to)})
	}
	return edits, true
}

// span is the bytes [from, to) of a cut, in whole lines if whole.
type span struct {
	from, to int
	whole    bool
}

// joinSpans orders spans and makes one of those that touch, or that only
// blank lines part where nothing has to stay separated from what follows.
func joinSpans(text []byte, spans []span) []span {
	slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(a.from, b.from) })
	out := spans[:1]
	for _, s := range spans[1:] {
		last := &out[len(out)-1]
		reach := last.to
		if last.whole && s.whole && separated(text, last.from) {
			reach = afterBlankLines(text, reach)
		}
		if s.from <= reach {
			last.to = max(last.to, s.to)
		} else {
			out = append(out, s)
		}
	}
	return out
}

// tidy widens a deletion of lines over the blank lines that would be left
// doubled, at the end of the file or before the end of a group.
func tidy(text []byte, s span) span {
	// Where what precedes already separates, the blank lines after go too;
	// elsewhere they still separate what surrounds the deletion.
	if separated(text, s.from) {
		s.to = afterBlankLines(text, s.to)
	}
	if rest := bytes.TrimLeft(text[s.to:], " \t"); s.to == len(text) || len(rest) > 0 && rest[0] == ')' {
		s.from = withoutBlankLines(text, s.from)
	}
	return s
}

// wholeLines widens [from, to) to the lines it is on, reporting whether
// nothing else is on them.
func wholeLines(text []byte, from, to int) (start, end int, alone bool) {
	start = bytes.LastIndexByte(text[:from], '\n') + 1
	if len(bytes.TrimSpace(text[start:from])) != 0 {
		return from, to, false
	}
	end, alone = blankLine(text, to)
	if !alone {
		return from, to, false
	}
	return start, end, true
}

// afterBlankLines returns where the first line with something on it starts at
// or after from, the start of a line.
func afterBlankLines(text []byte, from int) int {
	for from < len(text) {
		next, blank := blankLine(text, from)
		if !blank {
			break
		}
		from = next
	}
	return from
}

// separated reports whether what precedes the line starting at start already
// separates it from the code above: nothing, a blank line or the opening of a
// group.
func separated(text []byte, start int) bool {
	if start == 0 {
		return true
	}
	previous := bytes.TrimSpace(text[bytes.LastIndexByte(text[:start-1], '\n')+1 : start])
	return len(previous) == 0 || previous[len(previous)-1] == '('
}

// blankLine reports whether nothing but space remains on the line at from,
// and returns where the next line starts.
func blankLine(text []byte, from int) (next int, blank bool) {
	line, _, found := bytes.Cut(text[from:], []byte("\n"))
	if len(bytes.TrimSpace(line)) != 0 {
		return from, false
	}
	next = from + len(line)
	if found {
		next++
	}
	return next, true
}

// withoutBlankLines moves start, the start of a line, back over the blank
// lines before it.
func withoutBlankLines(text []byte, start int) int {
	for start > 0 {
		previous := bytes.LastIndexByte(text[:start-1], '\n') + 1
		if len(bytes.TrimSpace(text[previous:start])) != 0 {
			break
		}
		start = previous
	}
	return start
}

// orphanedImportCuts returns the deletion of each import of file that only
// the source in cuts refers to.
func orphanedImportCuts(pass *goanalysis.Pass, file *ast.File, cuts []cut) []cut {
	var out []cut
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.IMPORT {
			continue
		}
		var orphaned []*ast.ImportSpec
		for _, spec := range gen.Specs {
			if imp, ok := spec.(*ast.ImportSpec); ok && onlyUsedIn(pass.TypesInfo, file, imp, cuts) {
				orphaned = append(orphaned, imp)
			}
		}
		if len(orphaned) == len(gen.Specs) && len(orphaned) > 0 {
			out = append(out, wholeCut(gen, gen.Doc, nil))
			continue
		}
		for _, imp := range orphaned {
			out = append(out, wholeCut(imp, imp.Doc, imp.Comment))
		}
	}
	return out
}

// onlyUsedIn reports whether every reference to what imp brings in lies in
// cuts, and there is at least one.
func onlyUsedIn(info *types.Info, file *ast.File, imp *ast.ImportSpec, cuts []cut) bool {
	// A blank import is there for its effects, and cgo's stands for the
	// preamble.
	if imp.Name != nil && imp.Name.Name == "_" || imp.Path.Value == strconv.Quote("C") {
		return false
	}
	name := info.PkgNameOf(imp)
	if name == nil {
		return false
	}
	dot := imp.Name != nil && imp.Name.Name == "."
	deleted, kept := false, false
	ast.Inspect(file, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return !kept
		}
		obj := info.Uses[id]
		// What a dot import brings in is referred to by its own name.
		refers := obj == name || dot && obj != nil && obj.Pkg() == name.Imported() && obj.Parent() == name.Imported().Scope()
		if !refers {
			return !kept
		}
		if slices.ContainsFunc(cuts, func(c cut) bool { return c.from <= id.Pos() && id.End() <= c.to }) {
			deleted = true
		} else {
			kept = true
		}
		return !kept
	})
	return deleted && !kept
}

// wholeCut deletes n with its comments.
func wholeCut(n ast.Node, doc, trailing *ast.CommentGroup) cut {
	c := cut{from: n.Pos(), to: n.End(), whole: true}
	if doc != nil {
		c.from = doc.Pos()
	}
	if trailing != nil {
		c.to = trailing.End()
	}
	return c
}

// specCut deletes spec, taking decl with it if it declares nothing else.
func specCut(decl *ast.GenDecl, spec ast.Spec) cut {
	var doc, trailing *ast.CommentGroup
	switch s := spec.(type) {
	case *ast.TypeSpec:
		doc, trailing = s.Doc, s.Comment
	case *ast.ValueSpec:
		doc, trailing = s.Doc, s.Comment
	}
	if len(decl.Specs) == 1 {
		if decl.Rparen.IsValid() {
			trailing = nil
		}
		return wholeCut(decl, decl.Doc, trailing)
	}
	return wholeCut(spec, doc, trailing)
}

// nameCuts deletes the i'th of several names of spec, and its value.
func nameCuts(spec *ast.ValueSpec, i int) []cut {
	part := func(n int, at func(int) ast.Node) cut {
		if i < n-1 {
			return cut{from: at(i).Pos(), to: at(i + 1).Pos()}
		}
		return cut{from: at(i - 1).End(), to: at(i).End()}
	}
	cuts := []cut{part(len(spec.Names), func(j int) ast.Node { return spec.Names[j] })}
	if len(spec.Values) == len(spec.Names) {
		cuts = append(cuts, part(len(spec.Values), func(j int) ast.Node { return spec.Values[j] }))
	}
	return cuts
}

// valueEdits returns the edits removing the i'th name of spec, a constant or
// variable nothing uses. The name is blanked instead where the value has to
// stay: it has effects, it also yields other names' values, or a later
// constant repeats it.
func valueEdits(pass *goanalysis.Pass, file *ast.File, decl *ast.GenDecl, spec *ast.ValueSpec, i int) ([]goanalysis.TextEdit, bool) {
	name := spec.Names[i]
	shared := len(spec.Values) != 0 && len(spec.Values) != len(spec.Names)
	values := spec.Values
	if len(values) == len(spec.Names) {
		values = values[i : i+1]
	}
	repeated := false
	if decl.Tok == token.CONST {
		at := slices.Index(decl.Specs, ast.Spec(spec))
		if len(spec.Values) > 0 && at+1 < len(decl.Specs) {
			next, ok := decl.Specs[at+1].(*ast.ValueSpec)
			repeated = ok && len(next.Values) == 0
		}
		// A spec without values must keep as many names as it repeats.
		repeated = repeated || len(spec.Values) == 0 && len(spec.Names) > 1
	}
	switch {
	case shared || repeated || hasEffects(pass.TypesInfo, values):
		return []goanalysis.TextEdit{{Pos: name.Pos(), End: name.End(), NewText: []byte("_")}}, true
	case len(spec.Names) == 1:
		return deletion(pass, file, specCut(decl, spec))
	}
	return deletion(pass, file, nameCuts(spec, i)...)
}

// receiverTypes returns the types methods are declared on, as their receivers
// name them.
func receiverTypes(pass *goanalysis.Pass) map[types.Object]bool {
	out := make(map[types.Object]bool)
	for _, f := range pass.Files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil {
				continue
			}
			for _, field := range fn.Recv.List {
				ast.Inspect(field.Type, func(n ast.Node) bool {
					if id, ok := n.(*ast.Ident); ok {
						out[pass.TypesInfo.Uses[id]] = true
					}
					return true
				})
			}
		}
	}
	return out
}
