package depindex

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"strings"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/typecheck"
)

// refMark delimits a reference to a named type, "path.Name", in a signature
// rendered before the aliases of all packages are known.
const refMark = "\x01"

// position locates an identifier, in the byte columns go/token reports.
type position struct {
	file      string
	line, col uint32
}

// typeRef names a package-level type.
type typeRef struct {
	pkg, name string
}

// rawMethod is a method as declared, before aliases are resolved.
type rawMethod struct {
	name   string
	sig    string // canonical rendering with refMark-delimited references
	tricky bool   // syntax does not determine sig
	arity  uint32
	pos    position
}

// rawType is a package-level type declaration.
type rawType struct {
	pos       position
	methods   []rawMethod // declared with this receiver, or listed by an interface literal
	embeds    []typeRef   // embedded struct fields or interfaces
	fields    []string    // named struct fields, which shadow deeper methods
	named     *typeRef    // the declaration's right side, when it is a type name
	alias     bool
	aliasSig  string // the alias's rendering, when it is not a type name
	aliasRaw  bool   // aliasSig is not determined by syntax
	iface     bool
	declIndex int // order of declaration within the package, for stable output
}

// rawPackage is what one package's files declare.
type rawPackage struct {
	path  string
	types map[string]*rawType
}

// fileScope resolves the identifiers of one file's declarations.
type fileScope struct {
	pkg     *rawPackage
	imports map[string]string // import name -> package path
	fset    *token.FileSet
	params  []string // type parameters in scope
}

// parsePackage reads pkg's files with read and records its type and method
// declarations. A file that cannot be read contributes what could be parsed
// of it, if anything.
func parsePackage(snap *graph.Snapshot, pkg *graph.Package, read func(string) ([]byte, error)) *rawPackage {
	fset := token.NewFileSet()
	out := &rawPackage{path: pkg.ImportPath, types: make(map[string]*rawType)}
	files := parseFiles(fset, pkg.GoFiles, read)
	// Every type name of the package first: a signature in one file may
	// refer to a type declared in another, shadowing a predeclared one.
	for _, f := range files {
		out.declare(fset, f)
	}
	imports := importResolver(snap, pkg)
	for _, f := range files {
		scope := newFileScope(out, fset, f, imports)
		for _, decl := range f.Decls {
			switch decl := decl.(type) {
			case *ast.GenDecl:
				scope.typeDecls(decl)
			case *ast.FuncDecl:
				scope.method(decl)
			}
		}
	}
	return out
}

func parseFiles(fset *token.FileSet, paths []string, read func(string) ([]byte, error)) []*ast.File {
	files := make([]*ast.File, 0, len(paths))
	for _, path := range paths {
		if !strings.HasSuffix(path, ".go") {
			continue
		}
		src, err := read(path)
		if err != nil {
			continue
		}
		// A syntax error still yields what could be read.
		if f, _ := typecheck.ParseDependency(fset, path, src, parser.SkipObjectResolution); f != nil {
			files = append(files, f)
		}
	}
	return files
}

// declare records the names of f's package-level types.
func (p *rawPackage) declare(fset *token.FileSet, f *ast.File) {
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name.Name != "_" {
				p.types[ts.Name.Name] = &rawType{pos: positionOf(fset, ts.Name), alias: ts.Assign.IsValid(), declIndex: len(p.types)}
			}
		}
	}
}

func newFileScope(pkg *rawPackage, fset *token.FileSet, f *ast.File, imports func(string) (string, string)) *fileScope {
	scope := &fileScope{pkg: pkg, imports: make(map[string]string), fset: fset}
	for _, spec := range f.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		path, name := imports(path)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		switch name {
		case ".", "_":
		default:
			scope.imports[name] = path
		}
	}
	return scope
}

// importResolver returns a function mapping an import path written in pkg's
// source to the graph's path for it and the imported package's name. The
// standard library's vendored packages are imported without their "vendor/"
// prefix.
func importResolver(snap *graph.Snapshot, pkg *graph.Package) func(string) (string, string) {
	return func(path string) (string, string) {
		if slices.Contains(pkg.Imports, "vendor/"+path) {
			path = "vendor/" + path
		}
		if dep, ok := snap.Packages[path]; ok && dep.Name != "" {
			return path, dep.Name
		}
		return path, path[strings.LastIndexByte(path, '/')+1:]
	}
}

func positionOf(fset *token.FileSet, id *ast.Ident) position {
	p := fset.Position(id.Pos())
	return position{file: p.Filename, line: uint32(max(p.Line, 0)), col: uint32(max(p.Column, 0))} //nolint:gosec // go/token positions fit in uint32 for any parseable file
}

func (s *fileScope) typeDecls(decl *ast.GenDecl) {
	if decl.Tok != token.TYPE {
		return
	}
	for _, spec := range decl.Specs {
		ts, ok := spec.(*ast.TypeSpec)
		if !ok {
			continue
		}
		t := s.pkg.types[ts.Name.Name]
		if t == nil {
			continue
		}
		s.params = fieldNames(ts.TypeParams)
		s.declaredType(t, ts.Type)
		s.params = nil
	}
}

// structMembers records the fields and embedded types of t, a struct.
func (s *fileScope) structMembers(t *rawType, e *ast.StructType) {
	for _, f := range e.Fields.List {
		if len(f.Names) == 0 {
			if ref, ok := s.typeName(f.Type); ok {
				t.embeds = append(t.embeds, ref)
			}
			continue
		}
		for _, n := range f.Names {
			t.fields = append(t.fields, n.Name)
		}
	}
}

// interfaceMembers records the methods and embedded types of t, an interface.
func (s *fileScope) interfaceMembers(t *rawType, e *ast.InterfaceType) {
	t.iface = true
	for _, f := range e.Methods.List {
		ft, isMethod := f.Type.(*ast.FuncType)
		if !isMethod || len(f.Names) == 0 {
			if ref, ok := s.typeName(f.Type); ok {
				t.embeds = append(t.embeds, ref)
			}
			continue
		}
		for _, n := range f.Names {
			t.methods = append(t.methods, s.rawMethod(n, ft))
		}
	}
}

// declaredType records what expr, the right side of t's declaration, says
// about t's method set.
func (s *fileScope) declaredType(t *rawType, expr ast.Expr) {
	switch e := ast.Unparen(expr).(type) {
	case *ast.StructType:
		s.structMembers(t, e)
	case *ast.InterfaceType:
		s.interfaceMembers(t, e)
	default:
		if ref, ok := s.typeName(e); ok {
			t.named = &ref
			return
		}
	}
	if t.alias {
		var b strings.Builder
		// A generic alias' parameters are not those of a signature naming it.
		t.aliasRaw = !s.render(&b, expr) || len(s.params) > 0
		t.aliasSig = b.String()
	}
}

// typeName resolves expr, an embedded field or the right side of a type
// declaration, to the package-level type it names, if it names one.
func (s *fileScope) typeName(expr ast.Expr) (typeRef, bool) {
	switch e := ast.Unparen(expr).(type) {
	case *ast.StarExpr:
		return s.typeName(e.X)
	case *ast.IndexExpr:
		return s.typeName(e.X)
	case *ast.IndexListExpr:
		return s.typeName(e.X)
	case *ast.Ident:
		if slices.Contains(s.params, e.Name) {
			return typeRef{}, false
		}
		if s.pkg.types[e.Name] != nil {
			return typeRef{pkg: s.pkg.path, name: e.Name}, true
		}
		if e.Name == errorName || e.Name == "any" {
			return typeRef{name: e.Name}, true
		}
	case *ast.SelectorExpr:
		if x, ok := e.X.(*ast.Ident); ok {
			if path, ok := s.imports[x.Name]; ok {
				return typeRef{pkg: path, name: e.Sel.Name}, true
			}
		}
	}
	return typeRef{}, false
}

func (s *fileScope) method(decl *ast.FuncDecl) {
	if decl.Recv == nil || len(decl.Recv.List) != 1 || decl.Name.Name == "_" || decl.Type.TypeParams != nil {
		return
	}
	expr := decl.Recv.List[0].Type
	if star, ok := ast.Unparen(expr).(*ast.StarExpr); ok {
		expr = star.X
	}
	var params []ast.Expr
	switch e := ast.Unparen(expr).(type) {
	case *ast.IndexExpr:
		expr, params = e.X, []ast.Expr{e.Index}
	case *ast.IndexListExpr:
		expr, params = e.X, e.Indices
	}
	base, ok := ast.Unparen(expr).(*ast.Ident)
	if !ok {
		return
	}
	t := s.pkg.types[base.Name]
	if t == nil {
		return
	}
	s.params = s.params[:0]
	for _, p := range params {
		if id, ok := p.(*ast.Ident); ok {
			s.params = append(s.params, id.Name)
		}
	}
	t.methods = append(t.methods, s.rawMethod(decl.Name, decl.Type))
	s.params = nil
}

func (s *fileScope) rawMethod(name *ast.Ident, ft *ast.FuncType) rawMethod {
	var b strings.Builder
	ok := s.signature(&b, ft)
	return rawMethod{name: name.Name, sig: b.String(), tricky: !ok, arity: FuncArity(ft), pos: positionOf(s.fset, name)}
}

func fieldNames(list *ast.FieldList) []string {
	if list == nil {
		return nil
	}
	var out []string
	for _, f := range list.List {
		for _, n := range f.Names {
			out = append(out, n.Name)
		}
	}
	return out
}

// FuncArity returns the Arity of the signature written as ft.
func FuncArity(ft *ast.FuncType) uint32 {
	count := func(list *ast.FieldList) (n int, variadic bool) {
		if list == nil {
			return 0, false
		}
		for _, f := range list.List {
			n += max(1, len(f.Names))
			_, variadic = f.Type.(*ast.Ellipsis)
		}
		return n, variadic
	}
	params, variadic := count(ft.Params)
	results, _ := count(ft.Results)
	return Arity(params, results, variadic)
}
