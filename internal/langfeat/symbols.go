package langfeat

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/sivchari/golance/internal/check"
)

// SymbolKind categorizes a Symbol, independent of any LSP protocol type.
type SymbolKind int

// Kinds a Symbol can have.
const (
	SymbolFunc SymbolKind = iota
	SymbolMethod
	// SymbolType is a struct type.
	SymbolType
	SymbolInterface
	SymbolVar
	SymbolConst
	SymbolField
	// SymbolClass is a type written as neither a struct nor an interface.
	SymbolClass
)

// Symbol is one declaration in a file's outline.
type Symbol struct {
	Name string
	Kind SymbolKind
	// Detail is the declared type, abbreviated for a struct or interface.
	Detail string
	// Range is the whole declaration, Selection the part naming it.
	Range     Range
	Selection Range
	// Children are a struct's fields or an interface's members.
	Children []Symbol
}

// DocumentSymbols returns file's declarations in source order, as gopls
// outlines them: methods are listed with the functions, named after their
// receiver.
func DocumentSymbols(cp *check.CheckedPackage, file string) ([]Symbol, error) {
	astFile, tf, err := astFileByName(cp, file)
	if err != nil {
		return nil, err
	}

	o := outline{tf: tf}
	var top []Symbol
	for _, decl := range astFile.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name.Name != "_" {
				top = append(top, o.function(d))
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					if spec.Name.Name != "_" {
						top = append(top, o.typ(spec))
					}
				case *ast.ValueSpec:
					top = o.values(top, spec, d.Tok)
				}
			}
		}
	}
	return top, nil
}

// outline makes the Symbols of one file.
type outline struct{ tf *token.File }

// symbol is a Symbol named by selection within node.
func (o outline) symbol(name string, kind SymbolKind, node, selection ast.Node) Symbol {
	return Symbol{
		Name:      name,
		Kind:      kind,
		Range:     o.rangeOf(node),
		Selection: o.rangeOf(selection),
	}
}

// rangeOf is node's range, cut to the file for a broken one that reaches
// past it.
func (o outline) rangeOf(node ast.Node) Range {
	end := min(node.End(), token.Pos(o.tf.Base()+o.tf.Size()))
	return rangeOf(o.tf, node.Pos(), end)
}

func (o outline) function(d *ast.FuncDecl) Symbol {
	s := o.symbol(d.Name.Name, SymbolFunc, d, d.Name)
	if d.Recv != nil {
		s.Kind = SymbolMethod
		if len(d.Recv.List) > 0 {
			s.Name = "(" + types.ExprString(d.Recv.List[0].Type) + ")." + s.Name
		}
	}
	s.Detail = types.ExprString(d.Type)
	return s
}

func (o outline) typ(spec *ast.TypeSpec) Symbol {
	s := o.symbol(spec.Name.Name, SymbolClass, spec, spec.Name)
	s.Kind, s.Detail, s.Children = o.typeDetails(spec.Type)
	return s
}

// values appends one Symbol for each name of spec, a var or const.
func (o outline) values(top []Symbol, spec *ast.ValueSpec, tok token.Token) []Symbol {
	kind := SymbolVar
	if tok == token.CONST {
		kind = SymbolConst
	}
	var detail string
	var children []Symbol
	if spec.Type != nil {
		_, detail, children = o.typeDetails(spec.Type)
	}
	for _, name := range spec.Names {
		if name.Name == "_" {
			continue
		}
		s := o.symbol(name.Name, kind, spec, name)
		s.Detail, s.Children = detail, children
		top = append(top, s)
	}
	return top
}

// typeDetails describes the type written as expr.
func (o outline) typeDetails(expr ast.Expr) (kind SymbolKind, detail string, children []Symbol) {
	switch t := expr.(type) {
	case *ast.StructType:
		children = o.fields(t.Fields, SymbolField)
		if len(children) == 0 {
			return SymbolType, "struct{}", nil
		}
		return SymbolType, "struct{...}", children
	case *ast.InterfaceType:
		children = o.fields(t.Methods, SymbolMethod)
		if len(children) == 0 {
			return SymbolInterface, "interface{}", nil
		}
		return SymbolInterface, "interface{...}", children
	}
	return SymbolClass, types.ExprString(expr), nil
}

// fields returns the members list declares, those named being of kind named.
func (o outline) fields(list *ast.FieldList, named SymbolKind) []Symbol {
	if list == nil {
		return nil
	}
	var out []Symbol
	for _, f := range list.List {
		var detail string
		var children []Symbol
		if f.Type != nil {
			_, detail, children = o.typeDetails(f.Type)
		}
		if len(f.Names) == 0 {
			// An embedded type goes by its name; a type-set element, having
			// none, by its text.
			s := o.symbol(detail, SymbolField, f.Type, f.Type)
			if id := embeddedIdent(f.Type); id != nil {
				s.Name, s.Detail, s.Selection = id.Name, detail, o.rangeOf(id)
			}
			s.Children = children
			out = append(out, s)
			continue
		}
		for _, name := range f.Names {
			s := o.symbol(name.Name, named, f, name)
			s.Detail, s.Children = detail, children
			out = append(out, s)
		}
	}
	return out
}

// embeddedIdent returns the identifier an embedded field or interface of type
// expr is named by, nil if expr names no type.
func embeddedIdent(expr ast.Expr) *ast.Ident {
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	switch e := expr.(type) {
	case *ast.IndexExpr:
		expr = e.X
	case *ast.IndexListExpr:
		expr = e.X
	}
	switch e := expr.(type) {
	case *ast.Ident:
		return e
	case *ast.SelectorExpr:
		if _, ok := e.X.(*ast.Ident); ok {
			return e.Sel
		}
	}
	return nil
}
