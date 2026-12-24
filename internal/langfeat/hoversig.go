package langfeat

import (
	"bytes"
	"go/ast"
	"go/constant"
	"go/format"
	"go/printer"
	"go/token"
	"go/types"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sivchari/golance/internal/check"
)

// fileQualifier returns a qualifier spelling each package as file does: by
// the name it is imported under, and not at all for the file's own package
// or a dot import.
func fileQualifier(info *types.Info, pkg *types.Package, file *ast.File) types.Qualifier {
	names := make(map[*types.Package]string, len(file.Imports))
	for _, spec := range file.Imports {
		var obj types.Object
		if spec.Name != nil {
			obj = info.Defs[spec.Name]
		} else {
			obj = info.Implicits[spec]
		}
		imported, ok := obj.(*types.PkgName)
		if spec.Name != nil && spec.Name.Name == "." {
			if p, err := strconv.Unquote(spec.Path.Value); err == nil {
				for _, dep := range pkg.Imports() {
					if dep.Path() == p {
						names[dep] = ""
					}
				}
			}
			continue
		}
		if ok && imported.Name() != "_" {
			names[imported.Imported()] = imported.Name()
		}
	}
	return func(other *types.Package) string {
		if other == pkg {
			return ""
		}
		if name, ok := names[other]; ok {
			return name
		}
		return other.Name()
	}
}

// hoverSignature returns the declaration shown for obj.
func hoverSignature(cp *check.CheckedPackage, obj types.Object, q types.Qualifier) string {
	switch o := obj.(type) {
	case *types.Const:
		return constSignature(cp, o, q)
	case *types.Func:
		return funcSignature(o, q)
	case *types.TypeName:
		return typeSignature(cp, o, q)
	case *types.PkgName:
		name := path.Base(o.Imported().Path())
		if n := o.Imported().Name(); n != "" {
			name = n
		}
		return "package " + name
	}
	return types.ObjectString(obj, q)
}

// constSignature adds a constant's value, and the expression it is declared
// with where that says more.
func constSignature(cp *check.CheckedPackage, c *types.Const, q types.Qualifier) string {
	sig := types.ObjectString(c, q)
	if c.Pkg() == nil {
		return sig
	}
	value := c.Val().String()
	if c.Val().Kind() == constant.Int {
		value = c.Val().ExactString()
	}
	sig += " = " + value
	if d, ok := durationValue(c); ok {
		sig += " // " + d
	}
	return withConstExpr(sig, constExpr(cp, c))
}

// durationValue spells a time.Duration constant in units.
func durationValue(c *types.Const) (string, bool) {
	named, ok := c.Type().(*types.Named)
	if !ok || named.Obj().Name() != "Duration" || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != "time" {
		return "", false
	}
	n, exact := constant.Int64Val(c.Val())
	return time.Duration(n).String(), exact
}

// withConstExpr rewrites sig, a constant's signature ending in its value and
// possibly a comment on it, to show the expression expr declaring it and the
// value in the comment. It leaves sig as it is when expr adds nothing.
func withConstExpr(sig, expr string) string {
	head, value, ok := strings.Cut(sig, " = ")
	if !ok || expr == "" || strings.HasPrefix(value, `"`) || strings.Contains(expr, "iota") {
		return sig
	}
	value, note, noted := strings.Cut(value, " // ")
	if expr == value {
		return sig
	}
	if !noted {
		note = value
	}
	return head + " = " + expr + " // " + note
}

// DeclSignature completes signature, built from types alone, with what the
// declaration named at line and col of file says and types do not carry: a
// type as written, a constant's expression, a struct field's tag.
func DeclSignature(signature string, fset *token.FileSet, file *ast.File, line, col int) string {
	named := func(id *ast.Ident) bool {
		p := fset.Position(id.Pos())
		return p.Line == line && p.Column == col
	}
	out, found := signature, false
	ast.Inspect(file, func(n ast.Node) bool {
		switch d := n.(type) {
		case *ast.TypeSpec:
			if named(d.Name) && strings.HasPrefix(signature, "type ") {
				if src := TypeSpecSource(fset, file, d); src != "" {
					out, found = src, true
				}
			}
		case *ast.ValueSpec:
			if i := slices.IndexFunc(d.Names, named); i >= 0 && i < len(d.Values) && strings.HasPrefix(signature, "const ") {
				out, found = withConstExpr(signature, types.ExprString(d.Values[i])), true
			}
		case *ast.Field:
			if slices.ContainsFunc(d.Names, named) && d.Tag != nil && strings.HasPrefix(signature, "field ") {
				out, found = signature+" "+d.Tag.Value, true
			}
		}
		return !found
	})
	return out
}

// constExpr returns the source of the expression c is declared with, ""
// if cp does not declare c or the declaration leaves it implicit.
func constExpr(cp *check.CheckedPackage, c *types.Const) string {
	for id, obj := range cp.Info().Defs {
		if obj != types.Object(c) {
			continue
		}
		for _, file := range cp.Files() {
			if id.Pos() < file.FileStart || id.Pos() > file.FileEnd {
				continue
			}
			var expr string
			ast.Inspect(file, func(n ast.Node) bool {
				spec, ok := n.(*ast.ValueSpec)
				if !ok {
					return true
				}
				for i, name := range spec.Names {
					if name == id && i < len(spec.Values) {
						expr = types.ExprString(spec.Values[i])
					}
				}
				return true
			})
			return expr
		}
	}
	return ""
}

// funcSignature spells a method the way it is declared, receiver first.
func funcSignature(fn *types.Func, q types.Qualifier) string {
	sig := fn.Signature()
	recv := sig.Recv()
	if recv == nil || fn.Pkg() == nil {
		return types.ObjectString(fn, q)
	}
	var b bytes.Buffer
	b.WriteString("func (")
	if name := recv.Name(); name != "" && name != "_" {
		b.WriteString(name + " ")
	}
	types.WriteType(&b, recv.Type(), q)
	if types.IsInterface(recv.Type()) {
		// An unnamed interface's type is the whole literal.
		if _, named := types.Unalias(recv.Type()).(*types.Named); !named {
			return types.ObjectString(fn, q)
		}
	}
	b.WriteString(") " + fn.Name())
	types.WriteSignature(&b, sig, q)
	return b.String()
}

// typeSignature spells a type's declaration, one field or method per line.
func typeSignature(cp *check.CheckedPackage, t *types.TypeName, q types.Qualifier) string {
	if t.Pkg() == nil || t.IsAlias() {
		return types.ObjectString(t, q)
	}
	named, ok := t.Type().(*types.Named)
	if !ok {
		return types.ObjectString(t, q)
	}
	if src := typeSource(cp, t); src != "" {
		return src
	}
	var b bytes.Buffer
	b.WriteString("type " + t.Name())
	writeTypeParams(&b, named, q)
	b.WriteByte(' ')
	writeUnderlying(&b, named.Underlying(), q)
	if formatted, err := format.Source(b.Bytes()); err == nil {
		return string(formatted)
	}
	return b.String()
}

// typeSource returns t's declaration as written, if cp's files declare it.
func typeSource(cp *check.CheckedPackage, t *types.TypeName) string {
	if t.Pkg() != cp.Package() {
		return ""
	}
	for _, file := range cp.Files() {
		if t.Pos() < file.FileStart || t.Pos() > file.FileEnd {
			continue
		}
		var src string
		ast.Inspect(file, func(n ast.Node) bool {
			if spec, ok := n.(*ast.TypeSpec); ok && spec.Name.Pos() == t.Pos() {
				src = TypeSpecSource(cp.FileSet(), file, spec)
			}
			return src == ""
		})
		return src
	}
	return ""
}

// TypeSpecSource prints spec, a declaration in file, with the comments on
// its fields and methods but not its own doc comment.
func TypeSpecSource(fset *token.FileSet, file *ast.File, spec *ast.TypeSpec) string {
	bare := *spec
	bare.Doc, bare.Comment = nil, nil
	var within []*ast.CommentGroup
	for _, c := range file.Comments {
		if c.Pos() > spec.Type.Pos() && c.End() <= spec.End() {
			within = append(within, c)
		}
	}
	var b bytes.Buffer
	b.WriteString("type ")
	if err := format.Node(&b, fset, &printer.CommentedNode{Node: &bare, Comments: within}); err != nil {
		return ""
	}
	return b.String()
}

func writeTypeParams(b *bytes.Buffer, named *types.Named, q types.Qualifier) {
	params := named.TypeParams()
	if params.Len() == 0 {
		return
	}
	b.WriteByte('[')
	for i := range params.Len() {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(params.At(i).Obj().Name() + " ")
		types.WriteType(b, params.At(i).Constraint(), q)
	}
	b.WriteByte(']')
}

func writeUnderlying(b *bytes.Buffer, t types.Type, q types.Qualifier) {
	switch u := t.(type) {
	case *types.Struct:
		if u.NumFields() == 0 {
			b.WriteString("struct{}")
			return
		}
		b.WriteString("struct {\n")
		for i := range u.NumFields() {
			f := u.Field(i)
			if !f.Embedded() {
				b.WriteString(f.Name() + " ")
			}
			types.WriteType(b, f.Type(), q)
			if tag := u.Tag(i); tag != "" {
				b.WriteString(" " + quoteTag(tag))
			}
			b.WriteByte('\n')
		}
		b.WriteByte('}')
	case *types.Interface:
		if u.NumEmbeddeds() == 0 && u.NumExplicitMethods() == 0 {
			types.WriteType(b, u, q)
			return
		}
		b.WriteString("interface {\n")
		for i := range u.NumEmbeddeds() {
			types.WriteType(b, u.EmbeddedType(i), q)
			b.WriteByte('\n')
		}
		for i := range u.NumExplicitMethods() {
			m := u.ExplicitMethod(i)
			b.WriteString(m.Name())
			types.WriteSignature(b, m.Signature(), q)
			b.WriteByte('\n')
		}
		b.WriteByte('}')
	default:
		types.WriteType(b, t, q)
	}
}

func quoteTag(tag string) string {
	if strings.ContainsRune(tag, '`') {
		return strconv.Quote(tag)
	}
	return "`" + tag + "`"
}

// methodList returns the declarations of the methods a value of the named
// type obj has, one per line.
func methodList(obj types.Object, q types.Qualifier) string {
	t, ok := obj.(*types.TypeName)
	if !ok || t.IsAlias() || t.Pkg() == nil || types.IsInterface(t.Type()) {
		return ""
	}
	if _, ok := t.Type().(*types.Named); !ok {
		return ""
	}
	var lines []string
	for sel := range types.NewMethodSet(types.NewPointer(t.Type())).Methods() {
		fn, ok := sel.Obj().(*types.Func)
		if !ok {
			continue
		}
		if !fn.Exported() && fn.Pkg() != t.Pkg() {
			continue
		}
		lines = append(lines, funcSignature(fn, q))
	}
	return strings.Join(lines, "\n")
}
