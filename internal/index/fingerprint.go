package index

import (
	"go/types"
	"slices"
	"strconv"
	"strings"

	"github.com/sivchari/golance/internal/sigmatch"
)

// CanonicalSignature renders sig so that two signatures go/types considers
// identical render identically, whichever type-check produced them:
// parameter and result names are left out, aliases are resolved, byte, rune
// and any are spelled as the types they alias, every named type is qualified
// by its full package path, and a type parameter is its index (see
// internal/sigmatch.Param). The receiver is not part of the rendering. A
// renderer of signatures from syntax alone must produce the same text (see
// internal/depindex).
func CanonicalSignature(sig *types.Signature) string {
	return renderSignature(sig, false)
}

// ScopedSignature renders sig for comparison within one type check, where
// the declaration position distinguishes local types with the same name.
func ScopedSignature(sig *types.Signature) string {
	return renderSignature(sig, true)
}

func renderSignature(sig *types.Signature, scoped bool) string {
	var b strings.Builder
	writeSignature(&b, sig, scoped)
	return b.String()
}

func writeSignature(b *strings.Builder, sig *types.Signature, scoped bool) {
	b.WriteByte('(')
	params := sig.Params()
	for i := range params.Len() {
		if i > 0 {
			b.WriteByte(',')
		}
		t := params.At(i).Type()
		if sig.Variadic() && i == params.Len()-1 {
			if s, ok := t.(*types.Slice); ok {
				b.WriteString("...")
				t = s.Elem()
			}
		}
		writeType(b, t, scoped)
	}
	b.WriteString(")(")
	results := sig.Results()
	for i := range results.Len() {
		if i > 0 {
			b.WriteByte(',')
		}
		writeType(b, results.At(i).Type(), scoped)
	}
	b.WriteByte(')')
}

func writeType(b *strings.Builder, t types.Type, scoped bool) {
	switch t := types.Unalias(t).(type) {
	case *types.Basic:
		// byte and rune are distinct *types.Basic values named after the
		// spelling, identical to uint8 and int32.
		if t.Kind() == types.UnsafePointer {
			b.WriteString("unsafe.Pointer")
			return
		}
		b.WriteString(types.Typ[t.Kind()].Name())
	case *types.Pointer:
		b.WriteByte('*')
		writeType(b, t.Elem(), scoped)
	case *types.Slice:
		b.WriteString("[]")
		writeType(b, t.Elem(), scoped)
	case *types.Array:
		b.WriteByte('[')
		b.WriteString(strconv.FormatInt(t.Len(), 10))
		b.WriteByte(']')
		writeType(b, t.Elem(), scoped)
	case *types.Map:
		b.WriteString("map[")
		writeType(b, t.Key(), scoped)
		b.WriteByte(']')
		writeType(b, t.Elem(), scoped)
	case *types.Chan:
		b.WriteString(chanPrefix(t.Dir()))
		writeType(b, t.Elem(), scoped)
	case *types.Signature:
		b.WriteString("func")
		writeSignature(b, t, scoped)
	case *types.Named:
		writeNamed(b, t, scoped)
	case *types.TypeParam:
		b.WriteString(sigmatch.Param(t.Index()))
	case *types.Struct:
		writeStruct(b, t, scoped)
	case *types.Interface:
		writeInterface(b, t, scoped)
	default:
		b.WriteString(types.TypeString(t, fingerprintQualifier))
	}
}

func chanPrefix(dir types.ChanDir) string {
	switch dir {
	case types.RecvOnly:
		return "<-chan "
	case types.SendOnly:
		return "chan<- "
	default:
		return "chan "
	}
}

func writeNamed(b *strings.Builder, t *types.Named, scoped bool) {
	obj := t.Obj()
	pkg := obj.Pkg()
	if pkg != nil {
		b.WriteString(pkg.Path())
		b.WriteByte('.')
	}
	b.WriteString(obj.Name())
	if scoped && pkg != nil && obj.Parent() != pkg.Scope() {
		b.WriteByte('@')
		b.WriteString(strconv.Itoa(int(obj.Pos())))
	}
	if args := t.TypeArgs(); args.Len() > 0 {
		b.WriteByte('[')
		for i := range args.Len() {
			if i > 0 {
				b.WriteByte(',')
			}
			writeType(b, args.At(i), scoped)
		}
		b.WriteByte(']')
	}
}

func writeStruct(b *strings.Builder, t *types.Struct, scoped bool) {
	b.WriteString("struct{")
	for i := range t.NumFields() {
		f := t.Field(i)
		if i > 0 {
			b.WriteByte(';')
		}
		if !f.Embedded() {
			if !f.Exported() && f.Pkg() != nil {
				b.WriteString(f.Pkg().Path())
				b.WriteByte('.')
			}
			b.WriteString(f.Name())
			b.WriteByte(' ')
		}
		writeType(b, f.Type(), scoped)
		if tag := t.Tag(i); tag != "" {
			b.WriteByte(' ')
			b.WriteString(strconv.Quote(tag))
		}
	}
	b.WriteByte('}')
}

func writeInterface(b *strings.Builder, t *types.Interface, scoped bool) {
	b.WriteString("interface{")
	methods := make([]string, 0, t.NumMethods())
	for m := range t.Methods() {
		var mb strings.Builder
		if !m.Exported() && m.Pkg() != nil {
			mb.WriteString(m.Pkg().Path())
			mb.WriteByte('.')
		}
		mb.WriteString(m.Name())
		if sig, ok := m.Type().(*types.Signature); ok {
			writeSignature(&mb, sig, scoped)
		}
		methods = append(methods, mb.String())
	}
	slices.Sort(methods)
	b.WriteString(strings.Join(methods, ";"))
	if !t.IsMethodSet() {
		for e := range t.EmbeddedTypes() {
			b.WriteByte('|')
			b.WriteString(types.TypeString(e, fingerprintQualifier))
		}
	}
	b.WriteByte('}')
}
