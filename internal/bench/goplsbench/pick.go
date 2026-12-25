package main

import (
	"cmp"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// minNameLen keeps identifiers long enough to complete after two characters.
const minNameLen = 3

// maxSymbolQueries is how many workspace/symbol queries a plan holds.
const maxSymbolQueries = 5

var errNoPositions = errors.New("goplsbench: corpus has no identifier to query")

// Position is one identifier of the corpus that requests are sent at.
type Position struct {
	// File is relative to the corpus root, with forward slashes.
	File string `json:"file"`
	// Line and Char are zero-based; Char counts UTF-16 code units, as LSP does.
	Line int    `json:"line"`
	Char int    `json:"char"`
	Name string `json:"name"`
	// Package identifies the type-checking unit of File.
	Package string `json:"package"`
	// Decl reports that the identifier declares the name, where completion
	// cannot be expected to offer it.
	Decl bool `json:"decl,omitempty"`
}

// Plan is what a run queries, chosen once so that every server gets the same
// requests.
type Plan struct {
	// EditFile is opened first and receives every edit.
	EditFile string `json:"edit_file"`
	// PeerFile is another file of EditFile's package, where an edit that only
	// the whole package can judge shows. It is empty if there is none.
	PeerFile string `json:"peer_file,omitempty"`
	// Startup is the position in EditFile that readiness is measured with.
	Startup Position `json:"startup"`
	// Positions are grouped by package.
	Positions []Position `json:"positions"`
	// Symbols are workspace/symbol queries.
	Symbols []string `json:"symbols"`
	// Calls are positions just inside the parentheses of a call, and Dots
	// just after the dot of a selector.
	Calls []Position `json:"calls,omitempty"`
	Dots  []Position `json:"dots,omitempty"`
	// Common are uses of the imported symbols the corpus uses most.
	Common []Position `json:"common,omitempty"`
	// Large are the largest hand-written files that are not tests.
	Large []Position `json:"large,omitempty"`
}

type sourceFile struct {
	rel    string
	pkg    string
	test   bool
	size   int
	idents []Position
	// exported are the exported top-level declarations, in source order.
	exported []Position
	calls    []Position
	dots     []Position
	// qualified are the uses of imported symbols, by "path.Name".
	qualified []qualifiedUse
}

type qualifiedUse struct {
	symbol string
	at     Position
}

type pickOptions struct {
	positions  int
	perPackage int
	seed       uint64
}

// pickPlan chooses the positions of a run from the modules under root.
//
// The choice depends only on the corpus content and opts.
func pickPlan(root string, modules []string, opts pickOptions) (Plan, error) {
	files, err := sourceFiles(root, modules)
	if err != nil {
		return Plan{}, err
	}
	packages := map[string][]*sourceFile{}
	for _, f := range files {
		packages[f.pkg] = append(packages[f.pkg], f)
	}
	//nolint:gosec // G404: the choice must be reproducible from the seed.
	rng := rand.New(rand.NewPCG(opts.seed, 0x676f706c73))

	positions, chosen := pickPositions(rng, packages, opts)
	if len(positions) == 0 {
		return Plan{}, errNoPositions
	}
	edit := pickEditFile(files, chosen)
	plan := Plan{EditFile: edit.rel, Positions: positions, Symbols: pickSymbols(rng, files, positions)}
	switch {
	case len(edit.exported) > 0:
		plan.Startup = edit.exported[0]
	case len(edit.idents) > 0:
		plan.Startup = edit.idents[0]
	default:
		plan.Startup, plan.EditFile = positions[0], positions[0].File
	}
	plan.PeerFile = pickPeerFile(files, plan.EditFile)
	plan.addRequests(rng, files)
	return plan, nil
}

const (
	// commonCount is how many of the most used imported symbols are queried,
	// and largeCount how many of the largest files.
	commonCount = 5
	largeCount  = 3
)

// addRequests chooses what the repeated requests add to the positions: calls
// and selectors from the files that hold positions, and the most used imported
// symbols and largest files of the corpus.
func (p *Plan) addRequests(rng *rand.Rand, files []*sourceFile) {
	used := map[string]bool{}
	for i := range p.Positions {
		used[p.Positions[i].File] = true
	}
	uses := map[string]int{}
	first := map[string]Position{}
	for _, f := range files {
		if used[f.rel] {
			p.Calls = append(p.Calls, f.calls...)
			p.Dots = append(p.Dots, f.dots...)
		}
		for _, q := range f.qualified {
			if uses[q.symbol] == 0 {
				first[q.symbol] = q.at
			}
			uses[q.symbol]++
		}
	}
	for _, list := range []*[]Position{&p.Calls, &p.Dots} {
		rng.Shuffle(len(*list), func(i, j int) { (*list)[i], (*list)[j] = (*list)[j], (*list)[i] })
		*list = (*list)[:min(len(p.Positions), len(*list))]
	}

	symbols := slices.SortedFunc(maps.Keys(uses), func(a, b string) int {
		return cmp.Or(cmp.Compare(uses[b], uses[a]), strings.Compare(a, b))
	})
	for _, symbol := range symbols[:min(commonCount, len(symbols))] {
		p.Common = append(p.Common, first[symbol])
	}

	bySize := slices.SortedFunc(slices.Values(files), func(a, b *sourceFile) int {
		return cmp.Or(cmp.Compare(b.size, a.size), strings.Compare(a.rel, b.rel))
	})
	for _, f := range bySize {
		if len(p.Large) < largeCount && !f.test {
			p.Large = append(p.Large, Position{File: f.rel, Package: f.pkg})
		}
	}
}

// pickPositions takes up to opts.perPackage positions from each of enough
// packages to reach opts.positions, a quarter of them from test files.
func pickPositions(rng *rand.Rand, packages map[string][]*sourceFile, opts pickOptions) ([]Position, map[string]bool) {
	var plain, tests []string
	for key, files := range packages {
		switch {
		case !slices.ContainsFunc(files, func(f *sourceFile) bool { return len(f.idents) > 0 }):
		case files[0].test:
			tests = append(tests, key)
		default:
			plain = append(plain, key)
		}
	}
	for _, keys := range [][]string{plain, tests} {
		slices.Sort(keys)
		rng.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })
	}

	// Every fourth package is a test unit, starting with the second.
	order := make([]string, 0, len(plain)+len(tests))
	for i, p, t := 0, 0, 0; p < len(plain) || t < len(tests); i++ {
		if t < len(tests) && (i%4 == 1 || p >= len(plain)) {
			order = append(order, tests[t])
			t++
			continue
		}
		order = append(order, plain[p])
		p++
	}

	var out []Position
	chosen := map[string]bool{}
	for _, key := range order {
		if len(out) >= opts.positions {
			break
		}
		chosen[key] = true
		out = append(out, pickInPackage(rng, packages[key], min(opts.perPackage, opts.positions-len(out)))...)
	}
	return out, chosen
}

// pickInPackage takes up to n identifiers with distinct names.
func pickInPackage(rng *rand.Rand, files []*sourceFile, n int) []Position {
	var all []Position
	for _, f := range files {
		all = append(all, f.idents...)
	}
	rng.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
	var out []Position
	seen := map[string]bool{}
	for i := range all {
		if len(out) == n {
			break
		}
		if !seen[all[i].Name] {
			seen[all[i].Name] = true
			out = append(out, all[i])
		}
	}
	return out
}

// pickEditFile returns a fairly large non-test file, from a package without a
// picked position if there is one, so that startup does not check a package
// whose first request is measured later.
func pickEditFile(files []*sourceFile, chosen map[string]bool) *sourceFile {
	for _, eligible := range []func(*sourceFile) bool{
		func(f *sourceFile) bool { return !f.test && !chosen[f.pkg] && len(f.exported) > 0 },
		func(f *sourceFile) bool { return !f.test && !chosen[f.pkg] },
		func(f *sourceFile) bool { return !f.test },
		func(*sourceFile) bool { return true },
	} {
		var c []*sourceFile
		for _, f := range files {
			if eligible(f) {
				c = append(c, f)
			}
		}
		if len(c) > 0 {
			slices.SortFunc(c, func(a, b *sourceFile) int {
				return cmp.Or(cmp.Compare(a.size, b.size), strings.Compare(a.rel, b.rel))
			})
			return c[len(c)*9/10]
		}
	}
	return files[0]
}

// pickPeerFile returns the smallest other non-test file of the package of
// edit, or "".
func pickPeerFile(files []*sourceFile, edit string) string {
	i := slices.IndexFunc(files, func(f *sourceFile) bool { return f.rel == edit })
	if i < 0 {
		return ""
	}
	var peer *sourceFile
	for _, f := range files {
		if f.test || f.pkg != files[i].pkg || f.rel == edit {
			continue
		}
		if peer == nil || cmp.Or(cmp.Compare(f.size, peer.size), strings.Compare(f.rel, peer.rel)) < 0 {
			peer = f
		}
	}
	if peer == nil {
		return ""
	}
	return peer.rel
}

// pickSymbols chooses workspace/symbol queries among the exported
// declarations of the files that hold positions.
func pickSymbols(rng *rand.Rand, files []*sourceFile, positions []Position) []string {
	used := map[string]bool{}
	for i := range positions {
		used[positions[i].File] = true
	}
	var names []string
	for _, f := range files {
		if !used[f.rel] {
			continue
		}
		for i := range f.exported {
			names = append(names, f.exported[i].Name)
		}
	}
	if len(names) == 0 {
		for i := range positions {
			names = append(names, positions[i].Name)
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	rng.Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
	return names[:min(maxSymbolQueries, len(names))]
}

// sourceFiles parses the hand-written Go files that build on this platform,
// in the order of their paths.
func sourceFiles(root string, modules []string) ([]*sourceFile, error) {
	var out []*sourceFile
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path != root && skipDir(path, name, modules) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || !d.Type().IsRegular() {
			return nil
		}
		if ok, err := build.Default.MatchFile(filepath.Dir(path), name); err != nil || !ok {
			return nil //nolint:nilerr // A file go/build cannot read is not part of the corpus.
		}
		f, err := parseSource(root, path)
		if err != nil {
			return err
		}
		if f != nil {
			out = append(out, f)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("goplsbench: walk corpus: %w", err)
	}
	if len(out) == 0 {
		return nil, errNoPositions
	}
	return out, nil
}

// skipDir reports whether the directory is outside the packages of the main modules.
func skipDir(path, name string, modules []string) bool {
	if name == "vendor" || name == "testdata" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
		return true
	}
	if _, err := os.Stat(filepath.Join(path, "go.mod")); err != nil {
		return false
	}
	return !slices.Contains(modules, resolvePath(path))
}

// parseSource returns nil for a generated file and for one that does not parse.
func parseSource(root, path string) (*sourceFile, error) {
	src, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil || ast.IsGenerated(file) {
		return nil, nil //nolint:nilerr // Unparsable and generated files are left out on purpose.
	}
	rel = filepath.ToSlash(rel)
	test := strings.HasSuffix(rel, "_test.go")
	f := &sourceFile{rel: rel, test: test, size: len(src)}
	f.pkg = fmt.Sprintf("%s:%s", filepath.ToSlash(filepath.Dir(rel)), file.Name.Name)
	if test {
		f.pkg += " [test]"
	}

	declared := declaredIdents(file)
	position := func(id *ast.Ident) Position {
		// PositionFor without adjustment ignores //line directives.
		p := fset.PositionFor(id.Pos(), false)
		start := p.Offset - (p.Column - 1)
		return Position{
			File: rel, Line: p.Line - 1, Char: utf16Len(src[start:p.Offset]),
			Name: id.Name, Package: f.pkg, Decl: declared[id],
		}
	}
	imports := importNames(file)
	after := func(pos token.Pos, name string) Position {
		return position(&ast.Ident{NamePos: pos, Name: name})
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident:
			if n != file.Name && queryable(n.Name) {
				f.idents = append(f.idents, position(n))
			}
		case *ast.CallExpr:
			if len(n.Args) > 0 {
				f.calls = append(f.calls, after(n.Lparen+1, ""))
			}
		case *ast.SelectorExpr:
			f.dots = append(f.dots, after(n.Sel.Pos(), n.Sel.Name))
			if x, ok := n.X.(*ast.Ident); ok && imports[x.Name] != "" {
				f.qualified = append(f.qualified, qualifiedUse{imports[x.Name] + "." + n.Sel.Name, position(n.Sel)})
			}
		}
		return true
	})
	for _, id := range exportedDecls(file) {
		f.exported = append(f.exported, position(id))
	}
	return f, nil
}

// importNames maps the names file's imports are used by to their paths,
// taking the last element of a path as the name of its package.
func importNames(file *ast.File) map[string]string {
	out := map[string]string{}
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		name := path[strings.LastIndex(path, "/")+1:]
		if spec.Name != nil {
			name = spec.Name.Name
		}
		out[name] = path
	}
	return out
}

// queryable reports whether an identifier names something a server can resolve.
func queryable(name string) bool {
	return utf8.RuneCountInString(name) >= minNameLen && types.Universe.Lookup(name) == nil
}

// declaredIdents returns the identifiers that declare a name.
func declaredIdents(file *ast.File) map[*ast.Ident]bool {
	out := map[*ast.Ident]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		for _, e := range declaredBy(n) {
			if id, ok := e.(*ast.Ident); ok && id != nil {
				out[id] = true
			}
		}
		return true
	})
	return out
}

// declaredBy returns the expressions of n that name what n declares.
func declaredBy(n ast.Node) []ast.Expr {
	switch n := n.(type) {
	case *ast.FuncDecl:
		return []ast.Expr{n.Name}
	case *ast.TypeSpec:
		return []ast.Expr{n.Name}
	case *ast.ValueSpec:
		return exprs(n.Names)
	case *ast.Field:
		return exprs(n.Names)
	case *ast.ImportSpec:
		return []ast.Expr{n.Name}
	case *ast.AssignStmt:
		if n.Tok == token.DEFINE {
			return n.Lhs
		}
	case *ast.RangeStmt:
		if n.Tok == token.DEFINE {
			return []ast.Expr{n.Key, n.Value}
		}
	case *ast.LabeledStmt:
		return []ast.Expr{n.Label}
	}
	return nil
}

func exprs(ids []*ast.Ident) []ast.Expr {
	out := make([]ast.Expr, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}

func exportedDecls(file *ast.File) []*ast.Ident {
	var out []*ast.Ident
	add := func(id *ast.Ident) {
		if id.IsExported() && queryable(id.Name) {
			out = append(out, id)
		}
	}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil {
				add(d.Name)
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				if ts, ok := spec.(*ast.TypeSpec); ok {
					add(ts.Name)
				}
			}
		}
	}
	return out
}

// utf16Len returns the number of UTF-16 code units that encode b.
func utf16Len(b []byte) int {
	n := 0
	for _, r := range string(b) {
		n += max(utf16.RuneLen(r), 1)
	}
	return n
}
