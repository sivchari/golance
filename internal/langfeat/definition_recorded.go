package langfeat

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"math"
	"path/filepath"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/typecheck"
)

// RecordedDependencyDefinition answers as DependencyDefinition does from the
// file and line export data records for the object, parsing that one file
// instead of checking its package from source. ok is false if the two do not
// single out a declaration.
func RecordedDependencyDefinition(cp *check.CheckedPackage, file string, offset int) (*DependencyDefinitionInfo, bool) {
	obj, err := dependencyDefinitionObject(cp, file, offset)
	if err != nil || obj == nil {
		return nil, false
	}
	at, ok := cp.ImportedPosition(obj)
	if !ok || !filepath.IsAbs(at.Filename) {
		return nil, false
	}
	fset := token.NewFileSet()
	f, _ := typecheck.ParseDependency(fset, at.Filename, nil, parser.SkipObjectResolution)
	if f == nil {
		return nil, false
	}
	id := recordedIdent(fset, f, obj, at.Line)
	if id == nil {
		return nil, false
	}
	start := fset.PositionFor(id.Pos(), false)
	// A line directive puts what go/types records somewhere else.
	if fset.PositionFor(id.Pos(), true) != start {
		return nil, false
	}
	return &DependencyDefinitionInfo{
		PkgPath:  obj.Pkg().Path(),
		Filename: start.Filename,
		Line:     start.Line,
		Col:      start.Column,
		EndCol:   fset.PositionFor(id.End(), false).Column,
	}, true
}

// recordedIdent returns the identifier on line of f that declares something
// of the name and kind of obj, nil unless there is exactly one.
func recordedIdent(fset *token.FileSet, f *ast.File, obj types.Object, line int) *ast.Ident {
	if line <= 0 || line > math.MaxInt32 {
		return nil
	}
	m := declarationMatcher{fset: fset, obj: obj, line: line}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			m.function(d)
			// The signature may declare the fields or methods of an
			// unnamed type.
			if d.Recv != nil {
				ast.Inspect(d.Recv, m.member)
			}
			ast.Inspect(d.Type, m.member)
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				m.spec(spec)
			}
			ast.Inspect(d, m.member)
		}
	}
	if m.matches != 1 {
		return nil
	}
	return m.found
}

// declarationMatcher counts the declaring identifiers that fit obj.
type declarationMatcher struct {
	fset    *token.FileSet
	obj     types.Object
	line    int
	found   *ast.Ident
	matches int
}

func (m *declarationMatcher) offer(id *ast.Ident) {
	if id != nil && id.Name == m.obj.Name() && m.fset.PositionFor(id.Pos(), false).Line == m.line {
		m.found = id
		m.matches++
	}
}

// function offers the name of d if obj is a function or concrete method of
// the same receiver.
func (m *declarationMatcher) function(d *ast.FuncDecl) {
	fn, ok := m.obj.(*types.Func)
	if !ok {
		return
	}
	recv := fn.Signature().Recv()
	switch {
	case recv == nil:
		if d.Recv == nil {
			m.offer(d.Name)
		}
	case types.IsInterface(recv.Type()):
	case d.Recv != nil && len(d.Recv.List) == 1:
		if base := baseIdent(d.Recv.List[0].Type); base != nil && base.Name == recvTypeName(fn) {
			m.offer(d.Name)
		}
	}
}

// spec offers the names spec declares at package level, if obj is of the kind
// it declares.
func (m *declarationMatcher) spec(spec ast.Spec) {
	switch s := spec.(type) {
	case *ast.TypeSpec:
		if _, ok := m.obj.(*types.TypeName); ok {
			m.offer(s.Name)
		}
	case *ast.ValueSpec:
		switch obj := m.obj.(type) {
		case *types.Const:
		case *types.Var:
			if obj.IsField() {
				return
			}
		default:
			return
		}
		for _, name := range s.Names {
			m.offer(name)
		}
	}
}

// member offers the field or interface method names n declares, if obj is one.
func (m *declarationMatcher) member(n ast.Node) bool {
	switch t := n.(type) {
	case *ast.StructType:
		if v, ok := m.obj.(*types.Var); ok && v.IsField() {
			m.fields(t.Fields)
		}
	case *ast.InterfaceType:
		if fn, ok := m.obj.(*types.Func); ok {
			if recv := fn.Signature().Recv(); recv != nil && types.IsInterface(recv.Type()) {
				for _, field := range t.Methods.List {
					for _, name := range field.Names {
						m.offer(name)
					}
				}
			}
		}
	}
	return true
}

// fields offers the names of list, that of an embedded field being its type's.
func (m *declarationMatcher) fields(list *ast.FieldList) {
	for _, field := range list.List {
		if len(field.Names) == 0 {
			m.offer(baseIdent(field.Type))
			continue
		}
		for _, name := range field.Names {
			m.offer(name)
		}
	}
}

// baseIdent returns the identifier naming the type e refers to, nil if e is
// not a reference to a named type.
func baseIdent(e ast.Expr) *ast.Ident {
	for {
		switch t := e.(type) {
		case *ast.Ident:
			return t
		case *ast.SelectorExpr:
			return t.Sel
		case *ast.StarExpr:
			e = t.X
		case *ast.ParenExpr:
			e = t.X
		case *ast.IndexExpr:
			e = t.X
		case *ast.IndexListExpr:
			e = t.X
		default:
			return nil
		}
	}
}
