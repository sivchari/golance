package langfeat

import (
	"context"
	"go/ast"
	"go/token"
	"go/types"
	"path"
	"reflect"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/tools/go/ast/astutil"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/stdversion"
	"github.com/sivchari/golance/internal/typecheck"
)

// defaultMaxItems bounds a completion response. A lexical position in a
// large package matches thousands of names, and a client re-queries as
// more is typed.
const defaultMaxItems = 500

// completer collects the candidates of one completion request.
type completer struct {
	ctx  context.Context
	cp   *check.CheckedPackage
	pkg  *types.Package
	info *types.Info
	opts CompletionOptions

	path   string // the file being completed
	text   []byte
	offset int
	prefix string
	// identStart and identEnd span the identifier at the cursor.
	identStart, identEnd int

	file *ast.File // the checked syntax of path
	tf   *token.File
	pos  token.Pos // identStart in tf
	view *syntaxView

	scope   *types.Scope
	imports map[string]string // import path to its name in this file, "" for dot imports
	exp     expectation

	candidates []candidate
	incomplete bool
	unimported bool
	deprecated map[token.Pos]bool // this package's, built on first use

	goMinor int // see FileGoMinor
	// newer holds, by package, what goMinor does not have, built on first use.
	newer map[*types.Package]map[types.Object]bool
}

func newCompleter(ctx context.Context, cp *check.CheckedPackage, text []byte, file string, offset int, opts CompletionOptions) (*completer, error) {
	// text and offset are expected to already agree (the caller should have
	// derived offset from this same text), but clamp defensively anyway:
	// this is a public entry point, and slicing text must never run out of
	// bounds even against a stale offset.
	offset = min(max(offset, 0), len(text))
	astFile, tf, err := astFileByName(cp, file)
	if err != nil {
		return nil, err
	}
	identStart := scanIdentBack(text, offset)
	c := &completer{
		ctx:        ctx,
		cp:         cp,
		pkg:        cp.Package(),
		info:       cp.Info(),
		opts:       opts,
		path:       file,
		text:       text,
		offset:     offset,
		prefix:     string(text[identStart:offset]),
		identStart: identStart,
		identEnd:   scanIdentForward(text, offset),
		file:       astFile,
		tf:         tf,
		pos:        posAt(tf, identStart),
		goMinor:    FileGoMinor(cp, file),
		newer:      map[*types.Package]map[types.Object]bool{},
	}
	return c, nil
}

// hidden reports whether obj, though declared, would not compile at the
// cursor: only the test files of the package declare it and the file being
// completed is not one, or the standard library got it after the file's Go
// version.
func (c *completer) hidden(obj types.Object) bool {
	pkg := obj.Pkg()
	if pkg == c.pkg {
		// The file's own name, not what a line directive in it says.
		f := c.cp.FileSet().File(obj.Pos())
		return f != nil && isTestFile(f.Name()) && !isTestFile(c.path)
	}
	if pkg == nil || c.goMinor == 0 {
		return false
	}
	newer, ok := c.newer[pkg]
	if !ok {
		newer = map[types.Object]bool{}
		c.newer[pkg] = newer
		names := stdversion.Newer(pkg.Path(), c.goMinor)
		// pkg may be one the check did not import itself, and still being
		// filled.
		typecheck.ReadScopes(func() {
			for _, name := range names {
				typeName, member, isMember := strings.Cut(name, ".")
				found := pkg.Scope().Lookup(typeName)
				if isMember && found != nil {
					found, _, _ = types.LookupFieldOrMethod(found.Type(), true, pkg, member)
				}
				newer[found] = true
			}
		})
	}
	switch o := obj.(type) {
	case *types.Func:
		obj = o.Origin()
	case *types.Var:
		obj = o.Origin()
	}
	return newer[obj]
}

// collect gathers the candidates that apply at the cursor.
func (c *completer) collect() {
	word := c.text[c.identStart:c.identEnd]
	if r, _ := utf8.DecodeRune(word); unicode.IsDigit(r) {
		return // a number
	}
	switch tokenAt(c.text, c.offset) {
	case token.COMMENT, token.CHAR, token.INT, token.FLOAT, token.IMAG:
		return
	case token.STRING:
		c.collectImportPaths()
		return
	}

	c.view = newSyntaxView(c.text, c.identStart, c.identEnd)
	if c.view.tf == nil || len(c.view.path) == 0 {
		return
	}
	c.imports = fileImports(c.info, c.file)
	c.scope = c.innermostScope()
	if c.collectFromLine() {
		return
	}
	c.dispatch()
}

// dispatch collects according to the syntactic role of the identifier at
// the cursor.
func (c *completer) dispatch() {
	p := c.view.path
	var parent ast.Node
	if len(p) > 1 {
		parent = p[1]
	}
	switch n := parent.(type) {
	case *ast.File:
		if c.view.ident != nil && n.Name == c.view.ident {
			c.collectPackageName()
			return
		}
	case *ast.SelectorExpr:
		if ast.Node(n.Sel) == p[0] {
			c.exp = c.expectation(1)
			c.collectSelector(n)
			return
		}
	case *ast.BranchStmt:
		c.collectLabels(n)
		return
	}
	if c.atTopLevel() {
		c.collectTopLevelKeywords()
		return
	}
	if c.definesName() {
		return
	}
	c.exp = c.expectation(0)

	if lit, ok := c.structLiteral(); ok {
		c.collectFields(lit)
		if lit.keyOnly {
			return
		}
	}
	// Unimported packages are looked up by what is typed, so there are none
	// yet to filter when nothing is.
	c.unimported = c.prefix != ""
	c.incomplete = !c.unimported
	c.collectLexical()
	c.collectLiterals()
	c.collectKeywords()
	c.collectDeep()
	c.collectStatements()
}

// atTopLevel reports whether the cursor is outside every declaration, where
// the parser can make nothing of an identifier.
func (c *completer) atTopLevel() bool {
	for _, n := range c.view.path {
		switch n.(type) {
		case *ast.File, *ast.BadDecl:
		default:
			return false
		}
	}
	return true
}

func (c *completer) inFuncBody() bool {
	for _, n := range c.view.path {
		if _, ok := n.(*ast.BlockStmt); ok {
			return true
		}
	}
	return false
}

// definesName reports whether the identifier at the cursor introduces a new
// name, which there is nothing to complete against.
func (c *completer) definesName() bool {
	id := c.view.ident
	if id == nil || len(c.view.path) < 2 {
		return false
	}
	switch n := c.view.path[1].(type) {
	case *ast.FuncDecl:
		return n.Name == id
	case *ast.TypeSpec:
		return n.Name == id
	case *ast.ValueSpec:
		return slices.Contains(n.Names, id)
	case *ast.Field:
		return slices.Contains(n.Names, id)
	case *ast.LabeledStmt:
		return n.Label == id
	case *ast.ImportSpec:
		return n.Name == id
	case *ast.AssignStmt:
		if n.Tok != token.DEFINE || !slices.Contains(n.Lhs, ast.Expr(id)) {
			return false
		}
		_, obj := c.lookup(c.prefix)
		// "er := " offers nothing, but may yet become "err := ".
		c.incomplete = obj == nil
		return obj == nil
	case *ast.RangeStmt:
		return n.Tok == token.DEFINE && (n.Key == ast.Expr(id) || n.Value == ast.Expr(id))
	}
	return false
}

// innermostScope returns the narrowest scope of the checked package around
// the cursor.
func (c *completer) innermostScope() *types.Scope {
	if s := c.pkg.Scope().Innermost(c.pos); s != nil {
		return s
	}
	if s := c.info.Scopes[c.file]; s != nil {
		return s
	}
	return c.pkg.Scope()
}

// lookup resolves name as visible at the cursor.
func (c *completer) lookup(name string) (*types.Scope, types.Object) {
	return c.scope.LookupParent(name, c.pos)
}

// original returns the node of the checked syntax that the view's node e
// was parsed from, or nil if there is none.
func (c *completer) original(e ast.Node) ast.Node {
	start, end, ok := c.view.origSpan(e)
	if !ok || end > c.tf.Size() {
		return nil
	}
	from, to := c.tf.Pos(start), c.tf.Pos(end)
	nodes, _ := astutil.PathEnclosingInterval(c.file, from, to)
	want := reflect.TypeOf(e)
	for _, n := range nodes {
		if n.Pos() == from && n.End() == to && reflect.TypeOf(n) == want {
			return n
		}
	}
	return nil
}

// typeOf returns the type of the view's expression e: the one the checker
// recorded for the same source, or else that of a fresh check of e in the
// scope at the cursor. It returns nil if neither yields a type; an
// expression containing the cursor cannot be rechecked.
func (c *completer) typeOf(e ast.Expr) types.Type {
	if e == nil {
		return nil
	}
	if orig, ok := c.original(e).(ast.Expr); ok {
		if tv, ok := c.info.Types[orig]; ok && validType(tv.Type) {
			return tv.Type
		}
		if id, ok := orig.(*ast.Ident); ok {
			if obj := c.info.ObjectOf(id); obj != nil && validType(obj.Type()) {
				return obj.Type()
			}
		}
	}
	if id, ok := e.(*ast.Ident); ok {
		if _, obj := c.lookup(id.Name); obj != nil && validType(obj.Type()) {
			return obj.Type()
		}
		return nil
	}
	if c.view.containsCursor(e) || declaresScope(e) {
		return nil
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}}
	// The error only says e is wrong somewhere; its type is often still
	// recorded.
	_ = types.CheckExpr(c.cp.FileSet(), c.pkg, c.pos, e, info)
	if t := info.Types[e].Type; validType(t) {
		return t
	}
	return nil
}

// objectOf returns the object the view's expression e names, or nil.
func (c *completer) objectOf(e ast.Expr) types.Object {
	switch x := ast.Unparen(e).(type) {
	case *ast.Ident:
		if orig, ok := c.original(x).(*ast.Ident); ok {
			if obj := c.info.ObjectOf(orig); obj != nil {
				return obj
			}
		}
		_, obj := c.lookup(x.Name)
		return obj
	case *ast.SelectorExpr:
		if pn, ok := c.objectOf(x.X).(*types.PkgName); ok {
			return pn.Imported().Scope().Lookup(x.Sel.Name)
		}
		if t := c.typeOf(x.X); t != nil {
			obj, _, _ := types.LookupFieldOrMethod(t, true, c.pkg, x.Sel.Name)
			return obj
		}
	case *ast.IndexExpr:
		return c.objectOf(x.X)
	case *ast.IndexListExpr:
		return c.objectOf(x.X)
	}
	return nil
}

// declaresScope reports whether checking e would add a scope to the
// package's, which other requests may be reading: go/types creates one for
// every function type.
func declaresScope(e ast.Expr) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncType); ok {
			found = true
		}
		return !found
	})
	return found
}

// isTypeExpr reports whether e denotes a type.
func (c *completer) isTypeExpr(e ast.Expr) bool {
	switch x := ast.Unparen(e).(type) {
	case *ast.ArrayType, *ast.MapType, *ast.ChanType, *ast.StructType, *ast.InterfaceType:
		return true
	case *ast.StarExpr:
		return c.isTypeExpr(x.X)
	case *ast.FuncType:
		return true
	}
	_, ok := c.objectOf(e).(*types.TypeName)
	return ok
}

func validType(t types.Type) bool {
	return t != nil && t != types.Typ[types.Invalid]
}

// fileImports maps each import path of f to the name the file refers to it
// by.
func fileImports(info *types.Info, f *ast.File) map[string]string {
	out := make(map[string]string, len(f.Imports))
	for _, spec := range f.Imports {
		pn := info.PkgNameOf(spec)
		if pn == nil {
			continue
		}
		name := pn.Name()
		if name == "." {
			name = ""
		}
		if name != "_" {
			out[pn.Imported().Path()] = name
		}
	}
	return out
}

// qualifier names packages the way the file being edited refers to them.
func (c *completer) qualifier(p *types.Package) string {
	if p == c.pkg {
		return ""
	}
	if name, ok := c.imports[p.Path()]; ok {
		return name
	}
	return p.Name()
}

// importEdits returns the edit that imports p into the file, or nil if the
// file can already refer to it. ok is false if p cannot be referred to.
func (c *completer) importEdits(p *types.Package) (edits []Edit, ok bool) {
	if p == nil || p == c.pkg {
		return nil, true
	}
	if _, imported := c.imports[p.Path()]; imported {
		return nil, true
	}
	edit, err := importInsertEdit(c.path, c.text, c.opts.Local, p.Name(), p.Path())
	if err != nil {
		return nil, false
	}
	return []Edit{edit}, true
}

// typeString formats t as the file being edited would write it, along with
// the imports that writing it needs. ok is false if t mentions a type the
// file cannot name.
func (c *completer) typeString(t types.Type) (s string, edits []Edit, ok bool) {
	ok = true
	var seen []*types.Package
	s = types.TypeString(t, func(p *types.Package) string {
		if p != c.pkg && !slices.Contains(seen, p) {
			seen = append(seen, p)
		}
		return c.qualifier(p)
	})
	for _, p := range seen {
		e, eok := c.importEdits(p)
		if !eok || !canImport(c.pkg.Path(), p.Path()) {
			return "", nil, false
		}
		edits = append(edits, e...)
	}
	return s, edits, ok
}

// canImport reports whether a package at from may import the one at to,
// under the internal-directory rule.
func canImport(from, to string) bool {
	if strings.HasPrefix(to, "vendor/") {
		return false
	}
	i := strings.LastIndex(to, "/internal/")
	switch {
	case i >= 0:
	case strings.HasSuffix(to, "/internal"):
		i = len(to) - len("/internal")
	case to == "internal" || strings.HasPrefix(to, "internal/"):
		return !strings.Contains(strings.SplitN(from, "/", 2)[0], ".")
	default:
		return true
	}
	root := to[:i]
	return from == root || strings.HasPrefix(from, root+"/")
}

// collectImportPaths offers package paths inside the string of an import
// spec.
func (c *completer) collectImportPaths() {
	if c.opts.ImportPaths == nil {
		return
	}
	spec, ok := c.enterImportPath()
	if !ok {
		return
	}
	imported := make(map[string]bool, len(c.file.Imports))
	for _, s := range c.file.Imports {
		if s != spec {
			imported[strings.Trim(s.Path.Value, `"`)] = true
		}
	}
	for _, p := range c.opts.ImportPaths() {
		if imported[p] || p == c.pkg.Path() || !canImport(c.pkg.Path(), p) {
			continue
		}
		if score := c.importScore(p); score > 0 {
			c.candidates = append(c.candidates, candidate{label: p, kind: KindPackage, score: score, detail: "package"})
		}
	}
}

// importScore rates import path p against the typed path, which may name it
// from its start or by its last element.
func (c *completer) importScore(p string) float64 {
	switch {
	case strings.HasPrefix(p, c.prefix):
		return stdScore
	case strings.HasPrefix(strings.ToLower(path.Base(p)), strings.ToLower(c.prefix)):
		return stdScore / 2
	}
	return 0
}

// enterImportPath makes the string of the import spec around the cursor the
// text being completed.
func (c *completer) enterImportPath() (*ast.ImportSpec, bool) {
	pos := posAt(c.tf, c.offset)
	i := slices.IndexFunc(c.file.Imports, func(s *ast.ImportSpec) bool {
		return s.Path.Pos() < pos && pos <= s.Path.End()
	})
	if i < 0 {
		return nil, false
	}
	spec := c.file.Imports[i]
	start := c.tf.Offset(spec.Path.Pos()) + 1
	end := c.tf.Offset(spec.Path.End())
	// A closing quote stays in place; an unterminated path ends the line.
	if end > start && end <= len(c.text) && c.text[end-1] == '"' {
		end--
	}
	if c.offset < start || c.offset > end {
		return nil, false
	}
	c.identStart, c.identEnd = start, end
	c.prefix = string(c.text[start:c.offset])
	return spec, true
}

// collectPackageName offers the names the file's package clause can take.
func (c *completer) collectPackageName() {
	names := []string{c.pkg.Name()}
	if strings.HasSuffix(c.path, "_test.go") && !strings.HasSuffix(c.pkg.Name(), "_test") {
		names = append(names, c.pkg.Name()+"_test")
	}
	for _, name := range names {
		if score := matchScore(c.prefix, name); score > 0 {
			c.candidates = append(c.candidates, candidate{label: name, kind: KindPackage, score: score})
		}
	}
}
