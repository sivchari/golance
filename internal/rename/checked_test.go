package rename

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// scopes has the ways renaming a local can go wrong.
const scopes = `package scopes

import (
	"fmt"
	"strings"
)

var outer = 1

const size = 8

type pair struct{ left, right int }

func shadows(in string) string {
	out := strings.TrimSpace(in)
	{
		in := out + in
		out = in
	}
	return out + fmt.Sprint(outer, size, len(in))
}

func captures() (result int) {
	first := 1
	for i := range 3 {
		second := i + first
		result += second + outer
	}
	func() {
		third := first
		result += third
	}()
	return
}

func naked(in int) (value int, err error) {
	if in > 0 {
		other := fmt.Errorf("x")
		_ = other
		return
	}
	{
		local := 2
		value = local
	}
	for {
		again := 1
		_ = again
		return
	}
}

func redeclares() int {
	a, b := 1, 2
	c, a := a+b, b
	if d := c; d > a {
		e, b := d, c
		return e + b
	}
	switch f := a; {
	case f > 0:
		g := f
		return g
	}
	return b + c
}

func types_(v any) int {
	type local struct{ n int }
	type other = int
	const step other = 1
	x := local{n: int(step)}
	m := map[int]int{x.n: x.n}
	p := pair{left: m[1], right: size}
	switch t := v.(type) {
	case local:
		return t.n + p.left
	case int:
		return t + p.right
	}
label:
	for range x.n {
		break label
	}
	return x.n
}

func constants() int {
	const (
		zero = iota
		one
		two
	)
	n := zero + one + two
	base := 3
	{
		const scale = 2
		const (
			low = scale
			high
		)
		n += low + high + base
	}
	return n
}

type list[E any] struct{ items []E }

// first returns the first of l.
func (l *list[E]) first() (e E) {
	if len(l.items) > 0 {
		return l.items[0]
	}
	return
}

func (l *list[E]) count() int {
	n := len(l.items)
	return n + outer
}

func generic[T comparable](in []T, want T) int {
	// found counts the matches.
	found := 0
	for _, v := range in {
		var seen T = v
		if seen == want {
			found++
		}
	}
	return found
}

func channels(in chan int) (total int) {
	for {
		select {
		case v, ok := <-in:
			if !ok {
				return
			}
			total += v
		}
	}
}
`

// TestRenameChecked_Locals judges every rename of a local by the type checker:
// each local of each file to every name its function spells, and to names of
// outer scopes. What FromChecked accepts must leave no new error and every
// identifier denoting what it did, and what it declines must not.
func TestRenameChecked_Locals(t *testing.T) {
	goroot := filepath.Join(build.Default.GOROOT, "src")
	for _, tt := range []struct {
		name, dir, file string
		every           int // judges one candidate in every
	}{
		{name: "scopes", file: "scopes.go", every: 1},
		{name: "strings", dir: "strings", file: "replace.go", every: 9},
		{name: "url", dir: "net/url", file: "url.go", every: 29},
		{name: "tabwriter", dir: "text/tabwriter", file: "tabwriter.go", every: 13},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sources := map[string][]byte{tt.file: []byte(scopes)}
			if tt.dir != "" {
				sources = readPackage(t, filepath.Join(goroot, tt.dir))
			}
			judgeLocals(t, sources, tt.file, tt.every)
		})
	}
}

// readPackage returns the files of dir the go command builds here.
func readPackage(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	pkg, err := build.ImportDir(dir, 0)
	if err != nil {
		t.Fatalf("list %s: %v", dir, err)
	}
	out := make(map[string][]byte)
	for _, name := range pkg.GoFiles {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		out[name] = data
	}
	return out
}

// judged is one type check of a file among the declarations of its package.
type judged struct {
	fset   *token.FileSet
	files  []*ast.File
	target *ast.File
	pkg    *types.Package
	info   *types.Info
	errs   []types.Error
}

// check type-checks sources, leaving out the bodies of every file but target.
func check(t *testing.T, imp types.Importer, fset *token.FileSet, sources map[string][]byte, target string) judged {
	t.Helper()
	out := judged{fset: fset, info: &types.Info{
		Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{}, Scopes: map[ast.Node]*types.Scope{},
		Implicits: map[ast.Node]types.Object{},
	}}
	for _, name := range sortedKeys(sources) {
		f, err := parser.ParseFile(fset, name, sources[name], parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		if name == target {
			out.target = f
		} else {
			f = prune(fset, f, sources[name], nil)
		}
		out.files = append(out.files, f)
	}
	config := types.Config{Importer: imp, Error: func(err error) {
		if e := err.(types.Error); !e.Soft { //nolint:errorlint,forcetypeassert // the checker reports no other type
			out.errs = append(out.errs, e)
		}
	}}
	out.pkg, _ = config.Check("p", fset, out.files, out.info)
	return out
}

// meanings describes what each identifier of the target file denotes, by
// identifiers that renaming leaves where they are.
func (j *judged) meanings() []string {
	var idents []*ast.Ident
	at := make(map[token.Pos]int)
	ast.Inspect(j.target, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			at[id.Pos()] = len(idents)
			idents = append(idents, id)
		}
		return true
	})
	out := make([]string, len(idents))
	for i, id := range idents {
		obj := j.info.Defs[id]
		if obj == nil {
			obj = j.info.Uses[id]
		}
		switch {
		case obj == nil:
			out[i] = "-"
		case obj.Parent() == types.Universe:
			out[i] = "universe " + obj.Name()
		default:
			if ordinal, ok := at[obj.Pos()]; ok {
				out[i] = fmt.Sprint("ident ", ordinal)
			} else if obj.Pkg() != nil {
				out[i] = obj.Pkg().Path() + "." + obj.Name()
			} else {
				out[i] = obj.Name()
			}
		}
	}
	return out
}

func (j *judged) errors(old, next string) []string {
	names := regexp.MustCompile(`\b` + regexp.QuoteMeta(next) + `\b`)
	var out []string
	for _, e := range j.errs {
		out = append(out, fmt.Sprintf("%d: %s", j.fset.Position(e.Pos).Line, names.ReplaceAllLiteralString(e.Msg, old)))
	}
	slices.Sort(out)
	return out
}

// judgeLocals renames every local of the file target to each candidate name,
// one in every, and compares FromChecked with the type checker.
func judgeLocals(t *testing.T, sources map[string][]byte, target string, every int) {
	t.Helper()
	fset := token.NewFileSet()
	imp := importer.ForCompiler(fset, "gc", nil)
	before := check(t, imp, fset, sources, target)
	if len(before.errs) > 0 {
		t.Fatalf("the sources do not compile: %v", before.errs[0])
	}
	cp := &Checked{
		Fset: fset, Files: before.files, Package: before.pkg, Info: before.info,
		Content: func(path string) ([]byte, bool) { data, ok := sources[path]; return data, ok },
	}
	subject := subject{imp: imp, sources: sources, target: target, before: &before, meanings: before.meanings(), cp: cp}
	locals := localsOf(&subject)

	var tried, accepted, refused int
	for _, id := range locals {
		for n, next := range candidates(&before, id) {
			if (n+tried)%every != 0 {
				continue
			}
			tried++
			if judgeRename(t, &subject, id, next) {
				accepted++
			} else {
				refused++
			}
			if t.Failed() && tried > 4000 {
				t.FailNow()
			}
		}
	}
	t.Logf("%d locals, %d renames: %d accepted, %d refused", len(locals), tried, accepted, refused)
	if len(locals) == 0 || accepted == 0 || refused == 0 {
		t.Errorf("%d locals, %d accepted, %d refused; the judge saw too little", len(locals), accepted, refused)
	}
}

// localsOf returns an identifier of every local of the subject, in order.
func localsOf(s *subject) []*ast.Ident {
	var out []*ast.Ident
	in := func(id *ast.Ident) bool {
		return id.Name != "_" && s.before.fset.Position(id.Pos()).Filename == s.target
	}
	for id, obj := range s.before.info.Defs {
		if obj != nil && isLocal(obj, s.before.pkg) && in(id) {
			out = append(out, id)
		}
	}
	// A type switch's symbol is declared by no identifier: seed from its uses.
	for id, obj := range s.before.info.Uses {
		if isLocal(obj, s.before.pkg) && s.cp.implicit(obj) && in(id) {
			out = append(out, id)
		}
	}
	slices.SortFunc(out, func(a, b *ast.Ident) int { return int(a.Pos() - b.Pos()) })
	return out
}

// subject is a file whose renames are judged.
type subject struct {
	imp      types.Importer
	sources  map[string][]byte
	target   string
	before   *judged
	meanings []string
	cp       *Checked
}

// judgeRename renames id to next, fails t if the type checker and FromChecked
// disagree about it, and reports whether it was accepted.
func judgeRename(t *testing.T, s *subject, id *ast.Ident, next string) bool {
	t.Helper()
	fset := s.before.fset
	seed := Position{File: s.target, Offset: fset.Position(id.Pos()).Offset}
	// Nothing is on disk: the sources are the whole package.
	direct, ok := FromChecked(&Source{}, s.cp, seed, next)
	edits := direct.Edits[s.target]
	if !ok {
		edits = referenceEdits(s.before, id, next)
	}
	edited := maps.Clone(s.sources)
	edited[s.target] = apply(s.sources[s.target], edits)
	after := check(t, s.imp, fset, edited, s.target)
	fine := slices.Equal(after.errors(id.Name, next), s.before.errors(id.Name, next)) && slices.Equal(after.meanings(), s.meanings)
	switch {
	case ok && !fine:
		t.Errorf("%s: renaming %s to %s is accepted and breaks: %v", fset.Position(id.Pos()), id.Name, next, after.errors(id.Name, next))
	case !ok && fine:
		t.Errorf("%s: renaming %s to %s is declined and would be right", fset.Position(id.Pos()), id.Name, next)
	}
	return ok
}

// candidates returns the names the declaration holding id spells and a few of
// the outer scopes, id's own left out.
func candidates(j *judged, id *ast.Ident) []string {
	names := map[string]bool{"len": true, "string": true, "int": true, "true": true, "nil": true, "iota": true, "error": true, "fresh": true}
	for _, decl := range j.target.Decls {
		if decl.Pos() <= id.Pos() && id.Pos() < decl.End() {
			ast.Inspect(decl, func(n ast.Node) bool {
				if other, ok := n.(*ast.Ident); ok && other.Name != "_" {
					names[other.Name] = true
				}
				return true
			})
		}
	}
	for _, spec := range j.target.Imports {
		names[filepath.Base(strings.Trim(spec.Path.Value, `"`))] = true
	}
	delete(names, id.Name)
	return sortedKeys(names)
}

// referenceEdits renames every identifier denoting what id declares, and for
// a receiver the other receivers of its name on the same type.
func referenceEdits(j *judged, id *ast.Ident, next string) []Edit {
	declared := j.info.Defs[id]
	if declared == nil {
		declared = j.info.Uses[id]
	}
	renamed := map[types.Object]bool{declared: true}
	receivers := make(map[string][]types.Object)
	var typ string
	for _, decl := range j.target.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || len(fn.Recv.List[0].Names) == 0 || fn.Recv.List[0].Names[0].Name != id.Name {
			continue
		}
		obj := j.info.Defs[fn.Recv.List[0].Names[0]]
		name := strings.TrimPrefix(types.TypeString(obj.Type(), nil), "*")
		name, _, _ = strings.Cut(name, "[")
		receivers[name] = append(receivers[name], obj)
		if renamed[obj] && j.info.Defs[id] != nil {
			typ = name
		}
	}
	for _, obj := range receivers[typ] {
		renamed[obj] = true
	}
	var offsets []int
	for _, objects := range []map[*ast.Ident]types.Object{j.info.Defs, j.info.Uses} {
		for other, denoted := range objects {
			if renamed[denoted] {
				offsets = append(offsets, j.fset.Position(other.Pos()).Offset)
			}
		}
	}
	slices.Sort(offsets)
	var out []Edit
	for _, offset := range slices.Compact(offsets) {
		out = append(out, Edit{Start: offset, End: offset + len(id.Name), NewText: next})
	}
	return out
}
