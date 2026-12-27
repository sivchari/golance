package langfeat

import (
	"bytes"
	"go/ast"
	"go/constant"
	"go/format"
	"go/types"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/tools/go/ast/astutil"

	"github.com/sivchari/golance/internal/typecheck"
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

// instantiationWidth is the longest instantiated signature that keeps the
// generic one on its line.
const instantiationWidth = 60

// signature returns the declaration shown for obj, and its form on one line
// if that differs.
func (h *hoverer) signature(id *ast.Ident, obj types.Object, decl Declaration, declared bool) (full, brief string) {
	switch o := obj.(type) {
	case *types.Const:
		full = constSignature(o, h.q)
		if declared {
			full = withConstExpr(full, constExpr(decl))
		}
		return full, ""
	case *types.Func:
		generic := funcSignature(o, h.q)
		inst, ok := h.cp.Info().Instances[id]
		sig, isSig := inst.Type.(*types.Signature)
		if !ok || !isSig || o.Signature().TypeParams().Len() == 0 {
			return generic, ""
		}
		var b bytes.Buffer
		b.WriteString("func ")
		if name := h.q(o.Pkg()); name != "" {
			b.WriteString(name + ".")
		}
		b.WriteString(o.Name())
		types.WriteSignature(&b, sig, h.q)
		sep := " // "
		if b.Len() > instantiationWidth {
			sep = "\n// "
		}
		return b.String() + sep + types.TypeString(o.Type(), h.q), typecheck.ObjectString(o, h.q)
	case *types.TypeName:
		return h.typeSignature(o, decl, declared)
	}
	return typecheck.ObjectString(obj, h.q), ""
}

// constSignature adds a constant's value.
func constSignature(c *types.Const, q types.Qualifier) string {
	sig := typecheck.ObjectString(c, q)
	value := c.Val().String()
	if c.Val().Kind() == constant.Int {
		value = c.Val().ExactString()
	}
	sig += " = " + value
	if d, ok := durationValue(c); ok {
		sig += " // " + d
	}
	return sig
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
	if !ok || expr == "" || strings.HasPrefix(value, `"`) {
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

// declaringPath returns the nodes from the identifier decl declares to its
// file.
func declaringPath(decl Declaration) []ast.Node {
	path, _ := astutil.PathEnclosingInterval(decl.File, decl.Pos, decl.Pos)
	return path
}

// constExpr returns the source of the expression decl's constant is declared
// with, "" if the declaration leaves it implicit.
func constExpr(decl Declaration) string {
	for _, n := range declaringPath(decl) {
		if spec, ok := n.(*ast.ValueSpec); ok {
			i := slices.IndexFunc(spec.Names, func(id *ast.Ident) bool { return id.Pos() == decl.Pos })
			if i >= 0 && i < len(spec.Values) {
				var b bytes.Buffer
				if err := format.Node(&b, decl.Fset, spec.Values[i]); err != nil {
					return ""
				}
				return b.String()
			}
			return ""
		}
	}
	return ""
}

// fieldTag returns the tag decl's field is declared with, as written.
func fieldTag(decl Declaration) string {
	for _, n := range declaringPath(decl) {
		if field, ok := n.(*ast.Field); ok {
			if field.Tag == nil {
				return ""
			}
			return field.Tag.Value
		}
	}
	return ""
}

// funcSignature spells a method the way it is declared, receiver first.
func funcSignature(fn *types.Func, q types.Qualifier) string {
	sig := fn.Signature()
	recv := sig.Recv()
	if recv == nil {
		return typecheck.ObjectString(fn, q)
	}
	var b bytes.Buffer
	b.WriteString("func (")
	if name := recv.Name(); name != "" && name != "_" {
		b.WriteString(name + " ")
	}
	if _, literal := types.Unalias(recv.Type()).(*types.Interface); literal {
		// An unnamed interface's type is the whole literal.
		b.WriteString("interface")
	} else {
		types.WriteType(&b, recv.Type(), q)
	}
	b.WriteString(") " + fn.Name())
	types.WriteSignature(&b, sig, q)
	return b.String()
}

// typeSignature spells a type's declaration, one field or method per line,
// and for an alias of a named type that type's too.
func (h *hoverer) typeSignature(t *types.TypeName, decl Declaration, declared bool) (full, brief string) {
	if _, param := types.Unalias(t.Type()).(*types.TypeParam); param && !t.IsAlias() {
		return typecheck.ObjectString(t, h.q), ""
	}
	if declared {
		full = typeSource(decl)
	}
	if t.IsAlias() {
		if full == "" {
			full = typecheck.ObjectString(t, h.q)
		}
		brief = typecheck.ObjectString(t, h.q)
		if named, ok := types.Unalias(t.Type()).(*types.Named); ok && named.Obj().Pkg() != nil {
			if target := h.namedSource(named.Origin()); target != "" {
				full += "\n\n" + target
			}
		}
		return full, brief
	}
	named, ok := t.Type().(*types.Named)
	if !ok {
		return typecheck.ObjectString(t, h.q), ""
	}
	if full == "" {
		full = h.writtenFromTypes(named)
	}
	return full, "type " + t.Name() + " " + types.TypeString(named.Underlying(), h.q)
}

// namedSource returns the declaration of named, a type an alias stands for.
func (h *hoverer) namedSource(named *types.Named) string {
	if decl, ok := h.declaration(named.Obj()); ok {
		if src := typeSource(decl); src != "" {
			return src
		}
	}
	return h.writtenFromTypes(named)
}

// writtenFromTypes spells named's declaration from types alone, for when its
// source cannot be read.
func (h *hoverer) writtenFromTypes(named *types.Named) string {
	var b bytes.Buffer
	b.WriteString("type " + named.Obj().Name())
	writeTypeParams(&b, named, h.q)
	b.WriteByte(' ')
	writeUnderlying(&b, named.Underlying(), h.q)
	if formatted, err := format.Source(b.Bytes()); err == nil {
		return string(formatted)
	}
	return b.String()
}

// typeSource returns the declaration of decl's type as written, without the
// doc comment above it and the comments that document no field or method.
func typeSource(decl Declaration) string {
	for _, n := range declaringPath(decl) {
		spec, ok := n.(*ast.TypeSpec)
		if !ok || spec.Name.Pos() != decl.Pos {
			continue
		}
		bare := *spec
		bare.Doc, bare.Comment = nil, nil
		var b bytes.Buffer
		b.WriteString("type ")
		if err := format.Node(&b, decl.Fset, &bare); err != nil {
			return ""
		}
		return b.String()
	}
	return ""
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
		for e := range u.EmbeddedTypes() {
			types.WriteType(b, e, q)
			b.WriteByte('\n')
		}
		for m := range u.ExplicitMethods() {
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
