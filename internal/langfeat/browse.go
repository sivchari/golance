package langfeat

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/doc"
	"go/format"
	"go/parser"
	"go/token"
	"go/types"
	"strconv"
	"strings"

	"github.com/sivchari/golance/internal/check"
)

// DocTarget names what documentation to show for a position.
type DocTarget struct {
	PkgPath string
	// Symbol is the package-level name, "T.M" for a method, or "" for the
	// package itself.
	Symbol string
	// Title is what the documentation is of, such as "func strings.ToUpper".
	Title string
}

// DocTargetAt returns what the position at offset in file refers to: the
// package-level symbol named there, the imported package, else the
// enclosing declaration or the file's package. It fails where there is
// nothing to show: documentation is rendered without test files.
func DocTargetAt(cp *check.CheckedPackage, file string, offset int) (DocTarget, error) {
	f, tf, err := astFileByName(cp, file)
	if err != nil {
		return DocTarget{}, err
	}
	pos, err := posForOffset(tf, offset)
	if err != nil {
		return DocTarget{}, err
	}
	pkg := cp.Package()
	path := enclosingPath(f, pos, pos)
	for i, n := range path {
		var id *ast.Ident
		switch n := n.(type) {
		case *ast.ImportSpec:
			if p, err := strconv.Unquote(n.Path.Value); err == nil {
				return DocTarget{PkgPath: p, Title: "package " + p}, nil
			}
		case *ast.Ident:
			id = n
		case *ast.FuncDecl:
			id = n.Name
		case *ast.ValueSpec, *ast.TypeSpec:
			if _, ok := path[i+1].(*ast.GenDecl); ok {
				id = specName(n)
			}
		}
		if t, ok := identTarget(cp, id); ok {
			return t, nil
		}
	}
	// An external test package has no other files.
	if isTestFile(file) && strings.HasSuffix(pkg.Name(), "_test") {
		return DocTarget{}, fmt.Errorf("langfeat: %s has nothing to document", file)
	}
	return DocTarget{PkgPath: pkg.Path(), Title: "package " + pkg.Name()}, nil
}

func isTestFile(name string) bool { return strings.HasSuffix(name, "_test.go") }

// identTarget returns the documentation of what id, which may be nil, names.
func identTarget(cp *check.CheckedPackage, id *ast.Ident) (DocTarget, bool) {
	if id == nil {
		return DocTarget{}, false
	}
	info := cp.Info()
	obj := info.Uses[id]
	if obj == nil {
		obj = info.Defs[id]
	}
	obj = cp.Declared(obj)
	switch name, imported := obj.(*types.PkgName); {
	case imported:
		p := name.Imported().Path()
		return DocTarget{PkgPath: p, Title: "package " + p}, true
	case obj != nil && isTestFile(cp.FileSet().Position(obj.Pos()).Filename):
		return DocTarget{}, false
	}
	return objectTarget(obj, cp.Package())
}

func specName(n ast.Node) *ast.Ident {
	switch n := n.(type) {
	case *ast.ValueSpec:
		return n.Names[0]
	case *ast.TypeSpec:
		return n.Name
	}
	return nil
}

// objectTarget returns the documentation of obj, if go doc lists it: a
// package-level declaration or a method of one.
func objectTarget(obj types.Object, from *types.Package) (DocTarget, bool) {
	if obj == nil || obj.Pkg() == nil || obj.Name() == "_" || obj.Name() == identInit {
		return DocTarget{}, false
	}
	p := obj.Pkg()
	qualified := obj.Name()
	if p.Path() != from.Path() {
		qualified = p.Path() + "." + obj.Name()
	}
	target := DocTarget{PkgPath: p.Path(), Symbol: obj.Name()}
	switch obj := obj.(type) {
	case *types.Func:
		if recv := obj.Signature().Recv(); recv != nil {
			named := namedType(recv.Type())
			if named == nil {
				return DocTarget{}, false
			}
			target.Symbol = named.Obj().Name() + "." + obj.Name()
			target.Title = "method " + target.Symbol
			return target, true
		}
		target.Title = "func " + qualified
	case *types.TypeName:
		target.Title = "type " + qualified
	case *types.Var:
		target.Title = "var " + qualified
	case *types.Const:
		target.Title = "const " + qualified
	default:
		return DocTarget{}, false
	}
	return target, obj.Parent() == p.Scope()
}

// SourceFile is one file of a package to document.
type SourceFile struct {
	Name    string
	Content []byte
}

// RenderDoc writes the documentation of the package made of files as
// Markdown, and returns the line, counted from zero, on which symbol's
// heading is. Unexported declarations are included when symbol is one.
func RenderDoc(importPath string, files []SourceFile, symbol string) (markdown []byte, line int, err error) {
	fset := token.NewFileSet()
	var parsed []*ast.File
	for _, f := range files {
		file, err := parser.ParseFile(fset, f.Name, f.Content, parser.ParseComments|parser.SkipObjectResolution)
		if file == nil {
			return nil, 0, fmt.Errorf("langfeat: parse %s: %w", f.Name, err)
		}
		parsed = append(parsed, file)
	}
	mode := doc.Mode(0)
	for _, part := range strings.Split(symbol, ".") {
		if part != "" && !token.IsExported(part) {
			mode = doc.AllDecls | doc.AllMethods
		}
	}
	pkg, err := doc.NewFromFiles(fset, parsed, importPath, mode)
	if err != nil {
		return nil, 0, fmt.Errorf("langfeat: document %s: %w", importPath, err)
	}
	w := &docWriter{fset: fset, pkg: pkg, symbol: symbol}
	w.write()
	return w.b.Bytes(), w.line, nil
}

type docWriter struct {
	b      bytes.Buffer
	fset   *token.FileSet
	pkg    *doc.Package
	symbol string
	line   int
}

func (w *docWriter) heading(level int, text string, names ...string) {
	for _, n := range names {
		if n == w.symbol && w.symbol != "" {
			w.line = bytes.Count(w.b.Bytes(), []byte("\n"))
		}
	}
	fmt.Fprintf(&w.b, "%s %s\n\n", strings.Repeat("#", level), text)
}

func (w *docWriter) comment(text string) {
	if text != "" {
		w.b.Write(w.pkg.Printer().Markdown(w.pkg.Parser().Parse(text)))
		w.b.WriteString("\n")
	}
}

func (w *docWriter) code(node any) {
	w.b.WriteString("```go\n")
	if err := format.Node(&w.b, w.fset, node); err != nil {
		fmt.Fprintf(&w.b, "// %v", err)
	}
	w.b.WriteString("\n```\n\n")
}

func (w *docWriter) values(level int, values []*doc.Value) {
	for _, v := range values {
		w.heading(level, strings.Join(v.Names, ", "), v.Names...)
		w.code(v.Decl)
		w.comment(v.Doc)
	}
}

func (w *docWriter) funcs(level int, funcs []*doc.Func) {
	for _, f := range funcs {
		name, title := f.Name, "func "+f.Name
		if f.Recv != "" {
			name = strings.TrimPrefix(f.Recv, "*")
			name, _, _ = strings.Cut(name, "[")
			name += "." + f.Name
			title = "func (" + f.Recv + ") " + f.Name
		}
		w.heading(level, title, name)
		decl := *f.Decl
		decl.Doc, decl.Body = nil, nil
		w.code(&decl)
		w.comment(f.Doc)
	}
}

func (w *docWriter) write() {
	fmt.Fprintf(&w.b, "# package %s\n\n```go\nimport %q\n```\n\n", w.pkg.Name, w.pkg.ImportPath)
	w.comment(w.pkg.Doc)
	w.values(2, w.pkg.Consts)
	w.values(2, w.pkg.Vars)
	w.funcs(2, w.pkg.Funcs)
	for _, t := range w.pkg.Types {
		w.heading(2, "type "+t.Name, t.Name)
		w.code(t.Decl)
		w.comment(t.Doc)
		w.values(3, t.Consts)
		w.values(3, t.Vars)
		w.funcs(3, t.Funcs)
		w.funcs(3, t.Methods)
	}
}

// AssemblyTarget is the code whose assembly to show.
type AssemblyTarget struct {
	// Name is the function's, or "package initializer".
	Name string
	// File, From and To are the lines its declaration spans.
	File     string
	From, To int
	// Initializer marks the code that assigns package variables.
	Initializer bool
}

// AssemblyTargetAt returns the declaration around offset in file whose
// compiled code can be listed; ok is false outside one, in a generic
// function, or in a test file, which a plain build leaves out.
func AssemblyTargetAt(cp *check.CheckedPackage, file string, offset int) (AssemblyTarget, bool) {
	none := AssemblyTarget{}
	f, tf, err := astFileByName(cp, file)
	if err != nil || isTestFile(file) {
		return none, false
	}
	pos, err := posForOffset(tf, offset)
	if err != nil {
		return none, false
	}
	for _, d := range f.Decls {
		if pos < d.Pos() || pos > d.End() {
			continue
		}
		t := AssemblyTarget{File: file, From: tf.Line(d.Pos()), To: tf.Line(d.End())}
		switch d := d.(type) {
		case *ast.FuncDecl:
			fn, ok := cp.Info().Defs[d.Name].(*types.Func)
			if !ok || d.Body == nil || fn.Signature().TypeParams().Len() > 0 || fn.Signature().RecvTypeParams().Len() > 0 {
				return none, false
			}
			t.Name = d.Name.Name
			return t, true
		case *ast.GenDecl:
			t.Name, t.Initializer = "package initializer", true
			return t, d.Tok == token.VAR && hasValues(d)
		}
	}
	return none, false
}

func hasValues(d *ast.GenDecl) bool {
	for _, spec := range d.Specs {
		if vs, ok := spec.(*ast.ValueSpec); ok && len(vs.Values) > 0 {
			return true
		}
	}
	return false
}

// FilterAssembly returns, from the output of a build with -gcflags=-S, the
// symbols compiled from t's lines.
func FilterAssembly(output []byte, t *AssemblyTarget) []byte {
	var out bytes.Buffer
	var block []byte
	keep := false
	flush := func() {
		if keep {
			out.Write(block)
		}
		block, keep = block[:0], false
	}
	for line := range bytes.Lines(output) {
		if len(line) == 0 || line[0] != '\t' {
			flush()
			symbol, rest, ok := bytes.Cut(line, []byte(" STEXT"))
			if !ok || len(rest) == 0 {
				continue
			}
			block = append(block, line...)
			// Variables are assigned by a function no line declares.
			keep = t.Initializer && bytes.HasSuffix(symbol, []byte(".init"))
			continue
		}
		if len(block) == 0 {
			continue
		}
		// The TEXT instruction carries the position of the function.
		if len(block) > 0 && bytes.Contains(line, []byte("\tTEXT\t")) && declaredWithin(line, t) {
			keep = true
		}
		block = append(block, line...)
	}
	flush()
	return out.Bytes()
}

// declaredWithin reports whether the position "(file:line)" of an assembly
// line falls in t.
func declaredWithin(line []byte, t *AssemblyTarget) bool {
	i := bytes.Index(line, []byte("("+t.File+":"))
	if i < 0 {
		return false
	}
	number, _, ok := bytes.Cut(line[i+len(t.File)+2:], []byte(")"))
	if !ok {
		return false
	}
	n, err := strconv.Atoi(string(number))
	return err == nil && t.From <= n && n <= t.To
}
