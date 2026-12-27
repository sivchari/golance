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
	"slices"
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

// DocTargetAt returns what documentation to show for the position at offset
// in file: that of what is named there, else of the declaration around it,
// else of the file's package. Documentation is rendered from a package's
// exported declarations outside its tests, so anything else stands for its
// package or, for a method, its type. It fails where there is nothing to
// show, as on a predeclared name.
func DocTargetAt(cp *check.CheckedPackage, file string, offset int) (DocTarget, error) {
	f, tf, err := astFileByName(cp, file)
	if err != nil {
		return DocTarget{}, err
	}
	pos, err := posForOffset(tf, offset)
	if err != nil {
		return DocTarget{}, err
	}
	info := cp.Info()
	path := enclosingPath(f, pos, pos)
	var obj types.Object
	switch n := path[0].(type) {
	case *ast.Ident:
		obj = info.ObjectOf(n)
	case *ast.SelectorExpr:
		obj = info.Uses[n.Sel]
	}
	var declared *ast.Ident
	for _, n := range path {
		switch n := n.(type) {
		case *ast.ImportSpec:
			if name := info.PkgNameOf(n); name != nil {
				obj = name
			}
		case *ast.FuncDecl:
			declared = n.Name
		case *ast.ValueSpec:
			declared = n.Names[0]
		case *ast.TypeSpec:
			declared = n.Name
		}
	}
	if obj == nil {
		obj = info.Defs[declared]
	}
	return objectDoc(cp, cp.Declared(obj))
}

func isTestFile(name string) bool { return strings.HasSuffix(name, "_test.go") }

// objectDoc returns the documentation in which obj, which may be nil, is
// found.
func objectDoc(cp *check.CheckedPackage, obj types.Object) (DocTarget, error) {
	if obj == nil {
		return packageDoc(cp, cp.Package())
	}
	if name, ok := obj.(*types.PkgName); ok {
		return packageDoc(cp, name.Imported())
	}
	p := obj.Pkg()
	if p == nil {
		return DocTarget{}, fmt.Errorf("langfeat: %s has no documentation to show", obj.Name())
	}
	declared := cp.FileSet().Position(obj.Pos())
	// The position of an imported object is not one of cp's file set.
	if p != cp.Package() {
		declared, _ = cp.ImportedPosition(obj)
	}
	if isTestFile(declared.Filename) {
		return packageDoc(cp, p)
	}
	qualifier := ""
	if p.Path() != cp.Package().Path() {
		qualifier = p.Name() + "."
	}
	if fn, ok := obj.(*types.Func); ok && fn.Signature().Recv() != nil {
		return methodDoc(cp, fn, qualifier)
	}
	// A field or a local.
	if obj.Parent() != p.Scope() {
		return packageDoc(cp, cp.Package())
	}
	if !obj.Exported() {
		return packageDoc(cp, p)
	}
	kind := "var"
	switch obj.(type) {
	case *types.Func:
		kind = "func"
	case *types.TypeName:
		kind = "type"
	case *types.Const:
		kind = "const"
	}
	return DocTarget{PkgPath: p.Path(), Symbol: obj.Name(), Title: kind + " " + qualifier + obj.Name()}, nil
}

// methodDoc returns the documentation of the method fn, whose package is
// named by qualifier in the title.
func methodDoc(cp *check.CheckedPackage, fn *types.Func, qualifier string) (DocTarget, error) {
	recv := fn.Signature().Recv().Type()
	named := namedType(recv)
	switch {
	case named == nil:
		return packageDoc(cp, cp.Package())
	case !named.Obj().Exported():
		return packageDoc(cp, fn.Pkg())
	case !fn.Exported():
		return objectDoc(cp, named.Obj())
	}
	star := ""
	if _, ok := types.Unalias(recv).(*types.Pointer); ok {
		star = "*"
	}
	symbol := named.Obj().Name() + "." + fn.Name()
	title := "method " + qualifier + "(" + star + named.Obj().Name() + ")." + fn.Name()
	// An interface lists its methods in its own declaration.
	if types.IsInterface(named) {
		symbol = named.Obj().Name()
	}
	return DocTarget{PkgPath: fn.Pkg().Path(), Symbol: symbol, Title: title}, nil
}

// packageDoc returns the documentation of pkg. An external test package has
// none, so the package it tests stands for it.
func packageDoc(cp *check.CheckedPackage, pkg *types.Package) (DocTarget, error) {
	under, external := strings.CutSuffix(check.ImportPath(pkg.Path()), "_test")
	if !external || !strings.HasSuffix(pkg.Name(), "_test") {
		return DocTarget{PkgPath: pkg.Path(), Title: "package " + pkg.Name()}, nil
	}
	// Without the import there may be no package under test at all.
	if !slices.ContainsFunc(cp.Package().Imports(), func(p *types.Package) bool { return p.Path() == under }) {
		return DocTarget{}, fmt.Errorf("langfeat: %s has no documentation to show", pkg.Path())
	}
	return DocTarget{PkgPath: under, Title: "package " + strings.TrimSuffix(pkg.Name(), "_test")}, nil
}

// SourceFile is one file of a package to document.
type SourceFile struct {
	Name    string
	Content []byte
}

// RenderDoc writes the documentation of the package made of files as
// Markdown, and returns the line, counted from zero, on which symbol's
// heading is.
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
	pkg, err := doc.NewFromFiles(fset, parsed, importPath)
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
// compiled code can be listed; ok is false outside one and in a generic
// function.
func AssemblyTargetAt(cp *check.CheckedPackage, file string, offset int) (AssemblyTarget, bool) {
	none := AssemblyTarget{}
	f, tf, err := astFileByName(cp, file)
	if err != nil {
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
