package langfeat

import (
	"fmt"
	"go/ast"
	"go/types"
	"slices"
	"strings"
	"unicode/utf8"
)

// methods returns the declarations of the methods a value of the type t names
// has, one per line. The methods an interface type spells out itself are left
// out, its declaration showing them.
func (h *hoverer) methods(t *types.TypeName) string {
	typ := types.Unalias(t.Type())
	if _, param := typ.(*types.TypeParam); param || (t.IsAlias() && namedOf(typ) == nil) {
		return ""
	}
	var spelled []*types.Func
	receiver := typ
	switch u := typ.Underlying().(type) {
	case *types.Interface:
		if !t.IsAlias() {
			spelled = slices.Collect(u.ExplicitMethods())
		}
	case *types.Pointer:
	default:
		receiver = types.NewPointer(typ)
	}
	var lines []string
	for sel := range types.NewMethodSet(receiver).Methods() {
		fn, ok := sel.Obj().(*types.Func)
		if !ok || !h.accessible(fn) || slices.ContainsFunc(spelled, func(s *types.Func) bool { return s.Origin() == fn.Origin() }) {
			continue
		}
		lines = append(lines, funcSignature(fn, h.q))
	}
	return strings.Join(lines, "\n")
}

func (h *hoverer) accessible(obj types.Object) bool {
	return obj.Exported() || obj.Pkg() == h.cp.Package()
}

// promotedField is a field a struct has through the embedded fields in path.
type promotedField struct {
	name, typ, path string
}

// embedded lists the fields the struct type t names has through embedding,
// those of an embedded field before the field itself.
func (h *hoverer) embedded(t *types.TypeName) string {
	st, ok := t.Type().Underlying().(*types.Struct)
	if !ok {
		return ""
	}
	var (
		fields []promotedField
		walk   func(st *types.Struct, path []string, within []types.Type)
	)
	walk = func(st *types.Struct, path []string, within []types.Type) {
		for f := range st.Fields() {
			if f.Embedded() {
				typ := f.Type()
				if ptr, ok := typ.Underlying().(*types.Pointer); ok {
					typ = ptr.Elem()
				}
				inner, ok := typ.Underlying().(*types.Struct)
				if ok && !slices.ContainsFunc(within, func(w types.Type) bool { return types.Identical(w, typ) }) {
					walk(inner, append(slices.Clip(path), f.Name()), append(slices.Clip(within), typ))
				}
			}
			if len(path) == 0 || !h.accessible(f) {
				continue
			}
			// A shallower or an ambiguous name is not this field.
			if found, _, _ := types.LookupFieldOrMethod(t.Type(), true, f.Pkg(), f.Name()); found != f {
				continue
			}
			fields = append(fields, promotedField{f.Name(), types.TypeString(f.Type(), h.q), strings.Join(path, ".")})
		}
	}
	walk(st, nil, []types.Type{t.Type()})
	if len(fields) == 0 {
		return ""
	}
	var name, typ, path int
	for _, f := range fields {
		name = max(name, utf8.RuneCountInString(f.name))
		typ = max(typ, utf8.RuneCountInString(f.typ))
		path = max(path, utf8.RuneCountInString(f.path))
	}
	var b strings.Builder
	b.WriteString("// Embedded fields:\n")
	for _, f := range fields {
		fmt.Fprintf(&b, "%-*s %-*s // through %-*s \n", name, f.name, typ, f.typ, path, f.path)
	}
	return b.String()
}

// throughNote names the embedded fields the selection of id goes through.
func (h *hoverer) throughNote(id *ast.Ident, path []ast.Node) string {
	if len(path) < 2 {
		return ""
	}
	expr, ok := path[1].(*ast.SelectorExpr)
	if !ok || expr.Sel != id {
		return ""
	}
	sel := h.cp.Info().Selections[expr]
	if sel == nil {
		return ""
	}
	var through []string
	typ := sel.Recv()
	for _, i := range sel.Index()[:len(sel.Index())-1] {
		if ptr, ok := typ.Underlying().(*types.Pointer); ok {
			typ = ptr.Elem()
		}
		st, ok := typ.Underlying().(*types.Struct)
		if !ok {
			break
		}
		typ = st.Field(i).Type()
		through = append(through, types.TypeString(typ, h.q))
	}
	if len(through) == 0 {
		return ""
	}
	return "through " + strings.Join(through, ", ")
}

// layoutNote gives the memory layout of the type or struct field id declares.
func (h *hoverer) layoutNote(id *ast.Ident, path []ast.Node, obj types.Object) string {
	if h.cp.Info().Defs[id] != obj {
		return ""
	}
	switch o := obj.(type) {
	case *types.TypeName:
		typ := types.Unalias(o.Type())
		if named, ok := typ.(*types.Named); ok && !o.IsAlias() && named.TypeParams().Len() > 0 {
			return ""
		}
		if !sizeable(typ) {
			return ""
		}
		size := h.sizes.Sizeof(typ)
		note := "size=" + decimalAndHex(size)
		if st, ok := typ.Underlying().(*types.Struct); ok {
			note += h.waste(st, size)
		}
		return note + sizeClassNote(size)
	case *types.Var:
		st, i := h.declaringStruct(o, path)
		if st == nil || !sizeable(st) {
			return ""
		}
		offsets := h.sizes.Offsetsof(slices.Collect(st.Fields()))
		size := h.sizes.Sizeof(o.Type())
		return "size=" + decimalAndHex(size) + sizeClassNote(size) + ", offset=" + decimalAndHex(offsets[i])
	}
	return ""
}

// declaringStruct returns the struct type literal of path that declares
// field, and the field's index in it.
func (h *hoverer) declaringStruct(field *types.Var, path []ast.Node) (*types.Struct, int) {
	if !field.IsField() {
		return nil, 0
	}
	for _, n := range path {
		expr, ok := n.(*ast.StructType)
		if !ok {
			continue
		}
		st, ok := h.cp.Info().TypeOf(expr).(*types.Struct)
		if !ok {
			return nil, 0
		}
		for i := range st.NumFields() {
			if st.Field(i) == field {
				return st, i
			}
		}
		return nil, 0
	}
	return nil, 0
}

// sizeable reports whether t has a size: it holds no type parameter, no type
// that failed to check, and not itself.
func sizeable(t types.Type) bool { return sizedWithin(t, nil) }

// sizedWithin is sizeable for a type held by the named types of within.
func sizedWithin(t types.Type, within []*types.Named) bool {
	switch u := t.(type) {
	case *types.TypeParam:
		return false
	case *types.Basic:
		return u.Kind() != types.Invalid
	case *types.Named:
		// Only a type that failed to check holds itself by value, and the
		// sizes of such a type would recurse without end.
		if slices.ContainsFunc(within, func(w *types.Named) bool { return w.Origin() == u.Origin() && types.Identical(w, u) }) {
			return false
		}
		return sizedWithin(u.Underlying(), append(slices.Clip(within), u))
	case *types.Alias:
		return sizedWithin(types.Unalias(u), within)
	case *types.Array:
		return sizedWithin(u.Elem(), within)
	case *types.Struct:
		for f := range u.Fields() {
			if !sizedWithin(f.Type(), within) {
				return false
			}
		}
	}
	return true
}

// wasteThreshold is the share of a struct, in percent, from which the bytes
// its fields leave unused are worth pointing out.
const wasteThreshold = 20

func (h *hoverer) waste(st *types.Struct, size int64) string {
	var used int64
	for f := range st.Fields() {
		// A zero-length array lays a struct out on purpose.
		if a, ok := f.Type().Underlying().(*types.Array); ok && a.Len() == 0 {
			return ""
		}
		used += h.sizes.Sizeof(f.Type())
	}
	if size == 0 {
		return ""
	}
	if percent := 100 * (size - used) / size; percent >= wasteThreshold {
		return fmt.Sprintf(" (%d%% wasted)", percent)
	}
	return ""
}

func decimalAndHex(n int64) string {
	if n < 10 {
		return fmt.Sprint(n)
	}
	return fmt.Sprintf("%d (0x%x)", n, n)
}

// The runtime allocates an object of at most maxSmallSize bytes in a size
// class, and a larger one in whole pages.
const (
	maxSmallSize = 32768
	pageSize     = 8192
)

// sizeClassNote says how many bytes the runtime allocates for size, if more.
func sizeClassNote(size int64) string {
	class := size
	switch {
	case size > maxSmallSize:
		class = (size + pageSize - 1) / pageSize * pageSize
	case size > 0:
		// Growing an empty slice rounds up to a size class.
		class = int64(cap(append([]byte(nil), make([]byte, size)...)))
	}
	if class == size {
		return ""
	}
	return ", class=" + decimalAndHex(class)
}
