package depindex

import (
	"go/ast"
	"go/token"
	"slices"
	"strconv"
	"strings"

	"github.com/sivchari/golance/internal/sigmatch"
)

// Spellings used more than once below.
const (
	errorName = "error"
	int32Name = "int32"
	uint8Name = "uint8"
)

// predeclared maps a predeclared type name to its canonical rendering.
var predeclared = map[string]string{
	"any": "interface{}", "bool": "bool", "byte": uint8Name, "comparable": refMark + "comparable" + refMark,
	"complex64": "complex64", "complex128": "complex128", errorName: refMark + errorName + refMark,
	"float32": "float32", "float64": "float64", "int": "int", "int8": "int8", "int16": "int16",
	int32Name: int32Name, "int64": "int64", "rune": int32Name, "string": "string", "uint": "uint",
	uint8Name: uint8Name, "uint16": "uint16", "uint32": "uint32", "uint64": "uint64", "uintptr": "uintptr",
}

// signature writes ft as internal/index.CanonicalSignature would, reporting
// false if syntax does not determine it.
func (s *fileScope) signature(b *strings.Builder, ft *ast.FuncType) bool {
	ok := true
	list := func(fields *ast.FieldList) {
		b.WriteByte('(')
		first := true
		if fields != nil {
			for _, f := range fields.List {
				for range max(len(f.Names), 1) {
					if !first {
						b.WriteByte(',')
					}
					first = false
					ok = s.render(b, f.Type) && ok
				}
			}
		}
		b.WriteByte(')')
	}
	list(ft.Params)
	list(ft.Results)
	return ok
}

// render writes the type expr denotes, reporting false if syntax does not
// determine it.
func (s *fileScope) render(b *strings.Builder, expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return s.render(b, e.X)
	case *ast.Ident:
		return s.renderIdent(b, e.Name)
	case *ast.SelectorExpr:
		return s.renderSelector(b, e)
	case *ast.StarExpr:
		b.WriteByte('*')
		return s.render(b, e.X)
	case *ast.Ellipsis:
		b.WriteString("...")
		return s.render(b, e.Elt)
	case *ast.IndexExpr:
		return s.renderInstance(b, e.X, []ast.Expr{e.Index})
	case *ast.IndexListExpr:
		return s.renderInstance(b, e.X, e.Indices)
	default:
		return s.renderLiteral(b, expr)
	}
}

// renderLiteral writes a type literal, as render does.
func (s *fileScope) renderLiteral(b *strings.Builder, expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.ArrayType:
		return s.renderArray(b, e)
	case *ast.MapType:
		b.WriteString("map[")
		ok := s.render(b, e.Key)
		b.WriteByte(']')
		return s.render(b, e.Value) && ok
	case *ast.ChanType:
		b.WriteString(chanPrefix(e.Dir))
		return s.render(b, e.Value)
	case *ast.FuncType:
		b.WriteString("func")
		return s.signature(b, e)
	case *ast.StructType:
		return s.renderStruct(b, e)
	case *ast.InterfaceType:
		return s.renderInterface(b, e)
	default:
		return false
	}
}

func chanPrefix(dir ast.ChanDir) string {
	switch dir {
	case ast.RECV:
		return "<-chan "
	case ast.SEND:
		return "chan<- "
	default:
		return "chan "
	}
}

func (s *fileScope) renderIdent(b *strings.Builder, name string) bool {
	if i := slices.Index(s.params, name); i >= 0 {
		b.WriteString(sigmatch.Param(i))
		return true
	}
	if s.pkg.types[name] != nil {
		b.WriteString(refMark + s.pkg.path + "." + name + refMark)
		return true
	}
	if out, ok := predeclared[name]; ok {
		b.WriteString(out)
		return true
	}
	return false // declared by a dot-imported package
}

func (s *fileScope) renderSelector(b *strings.Builder, e *ast.SelectorExpr) bool {
	x, ok := e.X.(*ast.Ident)
	if !ok {
		return false
	}
	path, ok := s.imports[x.Name]
	if !ok {
		return false
	}
	if path == "unsafe" {
		b.WriteString("unsafe." + e.Sel.Name)
		return true
	}
	b.WriteString(refMark + path + "." + e.Sel.Name + refMark)
	return true
}

func (s *fileScope) renderArray(b *strings.Builder, e *ast.ArrayType) bool {
	b.WriteByte('[')
	ok := true
	if e.Len != nil {
		n, valid := arrayLen(e.Len)
		ok = valid
		b.WriteString(n)
	}
	b.WriteByte(']')
	return s.render(b, e.Elt) && ok
}

// arrayLen evaluates an array length written as an integer literal.
func arrayLen(expr ast.Expr) (string, bool) {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.INT {
		return "", false
	}
	n, err := strconv.ParseInt(lit.Value, 0, 64)
	if err != nil {
		return "", false
	}
	return strconv.FormatInt(n, 10), true
}

func (s *fileScope) renderInstance(b *strings.Builder, x ast.Expr, args []ast.Expr) bool {
	ok := s.render(b, x)
	b.WriteByte('[')
	for i, a := range args {
		if i > 0 {
			b.WriteByte(',')
		}
		ok = s.render(b, a) && ok
	}
	b.WriteByte(']')
	return ok
}

func (s *fileScope) renderStruct(b *strings.Builder, e *ast.StructType) bool {
	b.WriteString("struct{")
	ok, first := true, true
	for _, f := range e.Fields.List {
		tag := ""
		if f.Tag != nil {
			if v, err := strconv.Unquote(f.Tag.Value); err == nil && v != "" {
				tag = " " + strconv.Quote(v)
			}
		}
		for i := range max(len(f.Names), 1) {
			if !first {
				b.WriteByte(';')
			}
			first = false
			if len(f.Names) > 0 {
				name := f.Names[i].Name
				if !ast.IsExported(name) {
					b.WriteString(s.pkg.path + ".")
				}
				b.WriteString(name + " ")
			}
			ok = s.render(b, f.Type) && ok
			b.WriteString(tag)
		}
	}
	b.WriteByte('}')
	return ok
}

func (s *fileScope) renderInterface(b *strings.Builder, e *ast.InterfaceType) bool {
	ok := true
	var methods []string
	for _, f := range e.Methods.List {
		ft, isMethod := f.Type.(*ast.FuncType)
		if !isMethod || len(f.Names) == 0 {
			ok = false // embedding changes the method set in ways only a type check knows
			continue
		}
		for _, n := range f.Names {
			var m strings.Builder
			if !n.IsExported() {
				m.WriteString(s.pkg.path + ".")
			}
			m.WriteString(n.Name)
			ok = s.signature(&m, ft) && ok
			methods = append(methods, m.String())
		}
	}
	slices.Sort(methods)
	b.WriteString("interface{" + strings.Join(methods, ";") + "}")
	return ok
}
