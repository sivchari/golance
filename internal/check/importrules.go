package check

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sivchari/golance/internal/graph"
)

const (
	mainPackage  = "main"
	internalElem = "internal"
	brokenImport = "BrokenImport"
)

// RuleProblem reports an import of a package that exists but that importer may
// not import. The go command and type checking each have their own say, as in
// gopls: only the latter leaves the import unresolved.
func RuleProblem(snap *graph.Snapshot, importer, path string, imported *graph.Package) (ImportProblem, bool) {
	var p ImportProblem
	// An external test is, to these rules, the package it tests. What follows
	// a space in importer tells such units apart.
	from, _, _ := strings.Cut(importer, " ")
	from = strings.TrimSuffix(from, "_test")
	switch {
	case imported.Name == mainPackage && from != path:
		p.Detail = fmt.Sprintf("import %q is a program, not an importable package", path)
	case !internalAllowed(snap, from, imported, path):
		p.Detail = fmt.Sprintf("use of internal package %s not allowed", path)
	}
	// gopls's rule, which knows an internal directory only with packages
	// below it: the standard library's own "internal/..." passes it.
	if i := strings.LastIndex(path, "/"+internalElem+"/"); i >= 0 && !strings.HasPrefix(from, path[:i]) {
		p.Reason = fmt.Sprintf("invalid use of internal package %q", path)
	}
	if p.Detail != "" {
		p.DetailSource, p.DetailAtStart = SourceGoList, true
	}
	return p, p.Detail != "" || p.Reason != ""
}

// internalAllowed reports whether the go command lets from import path, which
// only the tree rooted at the parent of its last internal element may.
func internalAllowed(snap *graph.Snapshot, from string, imported *graph.Package, path string) bool {
	elems := strings.Split(path, "/")
	last := -1
	for i, e := range slices.Backward(elems) {
		if e == internalElem {
			last = i
			break
		}
	}
	switch {
	case last < 0:
		return true
	case last > 0:
		parent := strings.Join(elems[:last], "/")
		return from == parent || strings.HasPrefix(from, parent+"/")
	}
	// The standard library's own: its tree has no import path, only a
	// directory.
	importer, ok := snap.Package(from)
	if !ok {
		return false
	}
	root := imported.Dir
	for range elems {
		root = filepath.Dir(root)
	}
	return graph.Within(root, importer.Dir)
}

// RuleProblems returns what [RuleProblem] finds among paths, imports of
// importer, by path, and nil if it finds nothing.
func RuleProblems(snap *graph.Snapshot, importer string, paths []string) map[string]ImportProblem {
	var problems map[string]ImportProblem
	for _, path := range paths {
		node, ok := snap.Package(path)
		if !ok || len(node.GoFiles) == 0 {
			continue
		}
		p, ok := RuleProblem(snap, importer, path, node)
		if !ok {
			continue
		}
		if problems == nil {
			problems = make(map[string]ImportProblem)
		}
		problems[path] = p
	}
	return problems
}

// ImportRules is [ImportDiagnostics] for the files of cp, a check of importer
// made without Options.CheckImports, read through read.
func (cp *CheckedPackage) ImportRules(snap *graph.Snapshot, importer string, read func(string) ([]byte, error)) []Diag {
	files := make([]string, len(cp.files))
	for i, f := range cp.files {
		files[i] = cp.fset.File(f.Package).Name()
	}
	return ImportDiagnostics(snap, importer, files, read)
}

// ImportDiagnostics returns what a check of the unit of files, those of
// importer, reports about its imports that break a rule of [RuleProblem]. The
// diagnostics are those of a check told of the problems, and are marked Rule.
//
// Only the imports are type checked, with nothing behind them: all that go/types
// says of a refused import is said at the import itself.
func ImportDiagnostics(snap *graph.Snapshot, importer string, files []string, read func(string) ([]byte, error)) []Diag {
	fset := token.NewFileSet()
	asts := make([]*ast.File, 0, len(files))
	texts := make(map[string][]byte, len(files))
	for _, file := range files {
		src, err := read(file)
		if err != nil {
			continue
		}
		f, _ := parser.ParseFile(fset, file, src, parser.ImportsOnly|parser.SkipObjectResolution)
		if f == nil || f.Name == nil {
			continue
		}
		asts = append(asts, f)
		texts[file] = src
	}
	problems := RuleProblems(snap, importer, importPaths(asts))
	if len(problems) == 0 {
		return nil
	}

	var errs []types.Error
	conf := types.Config{
		Importer: guard(stubImporter{}, problems, nil),
		Error: func(err error) {
			var e types.Error
			if errors.As(err, &e) && strings.HasPrefix(e.Msg, "could not import ") {
				errs = append(errs, e)
			}
		},
	}
	// Every error is taken from conf.Error.
	_, _ = conf.Check("p", fset, asts, nil)
	errs, notes, _ := applyImportProblems(asts, errs, problems)

	cp := &CheckedPackage{fset: fset, files: asts, typeErrs: errs, notes: notes, texts: texts}
	out := Diagnostics(cp, readerFunc(read))
	for i := range out {
		out[i].Rule = true
	}
	return out
}

// WithImportRules returns diags, what a check that resolved every import found,
// with rules, from [ImportDiagnostics]. A file with a syntax error gets nothing
// else. Where rules leave an import unresolved, the type errors of diags go: a
// check told so does not report those that follow from resolving it, which
// cannot be told apart from the others.
func WithImportRules(diags, rules []Diag) []Diag {
	if len(rules) == 0 {
		return diags
	}
	refused := slices.ContainsFunc(rules, func(d Diag) bool { return d.Code == brokenImport })
	unparsed := make(map[string]bool)
	out := make([]Diag, 0, len(diags)+len(rules))
	for i := range diags {
		if diags[i].Source == SourceSyntax {
			unparsed[diags[i].File] = true
		}
		if !refused || diags[i].Source != SourceCompiler {
			out = append(out, diags[i])
		}
	}
	for i := range rules {
		if !unparsed[rules[i].File] {
			out = append(out, rules[i])
		}
	}
	return out
}

// stubImporter answers every import with an empty package.
type stubImporter struct{}

// Import implements types.Importer.
func (s stubImporter) Import(path string) (*types.Package, error) {
	return s.ImportFrom(path, "", 0)
}

// ImportFrom implements types.ImporterFrom.
func (stubImporter) ImportFrom(path, _ string, _ types.ImportMode) (*types.Package, error) {
	pkg := types.NewPackage(path, "p")
	pkg.MarkComplete()
	return pkg, nil
}

// readerFunc is a function as an overlay.FileReader.
type readerFunc func(string) ([]byte, error)

// ReadFile implements overlay.FileReader.
func (f readerFunc) ReadFile(path string) ([]byte, error) { return f(path) }
