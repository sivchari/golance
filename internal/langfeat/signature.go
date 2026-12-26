package langfeat

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/token"
	"go/types"
	"strings"

	"github.com/sivchari/golance/internal/check"
	"golang.org/x/tools/go/ast/astutil"
)

// SigInfo is the result of a SignatureHelp query: the called function's
// signature, its parameters rendered individually, which one the cursor is
// currently in, and the doc comment of what is called.
type SigInfo struct {
	Label       string
	Params      []string
	ActiveParam int
	Doc         string
}

// SignatureHelp resolves the call whose parentheses hold offset (a byte
// offset from the start of file) to its signature and active parameter
// index. It returns (nil, nil) if offset is not among the arguments of a
// call to something with a signature, or is in a string literal or in a
// function literal there. opts supply the source of a callee declared in
// another package, from which its doc comment comes.
func SignatureHelp(cp *check.CheckedPackage, file string, offset int, opts ...HoverOption) (*SigInfo, error) {
	astFile, pos, _, err := locate(cp, file, offset)
	if err != nil {
		return nil, err
	}
	path, _ := astutil.PathEnclosingInterval(astFile, pos, pos)
	call := enclosingCall(path, pos)
	if call == nil {
		return nil, nil
	}
	h := newHoverer(cp, astFile, opts)
	var obj types.Object
	id := calleeIdent(call.Fun)
	if id != nil {
		obj = cp.Declared(cp.Info().Uses[id])
	}
	// A builtin's signature is recorded only for a call whose value is not
	// constant, so its declaration is what describes it.
	if builtin, ok := obj.(*types.Builtin); ok {
		info := &SigInfo{ActiveParam: argIndex(call, pos)}
		if !describeBuiltin(builtin, info) {
			return nil, nil
		}
		return info, nil
	}
	sig, ok := cp.Info().TypeOf(call.Fun).(*types.Signature)
	if !ok {
		return nil, nil
	}
	info := &SigInfo{ActiveParam: activeParamIndex(call, pos, sig)}

	info.Params = make([]string, sig.Params().Len())
	for i := range sig.Params().Len() {
		info.Params[i] = paramString(sig.Params().At(i), sig.Variadic() && i == sig.Params().Len()-1, h.q)
	}
	var label bytes.Buffer
	if id != nil {
		label.WriteString(id.Name)
	} else {
		label.WriteString("func")
	}
	types.WriteSignature(&label, sig, h.q)
	info.Label = label.String()
	if obj != nil {
		if decl, ok := h.declaration(obj); ok {
			info.Doc = declarationDoc(decl.Fset, decl.File, declaringPath(decl), decl.Pos)
		}
	}
	return info, nil
}

// paramString spells a parameter as a signature declares it.
func paramString(v *types.Var, variadic bool, q types.Qualifier) string {
	t, prefix := v.Type(), ""
	if slice, ok := t.(*types.Slice); ok && variadic {
		t, prefix = slice.Elem(), "..."
	}
	s := prefix + types.TypeString(t, q)
	if v.Name() != "" {
		s = v.Name() + " " + s
	}
	return s
}

// describeBuiltin fills info from the declaration of the predeclared or
// unsafe function obj, whose signature the type checker knows only as each
// call uses it. It reports false if there is no declaration to read.
func describeBuiltin(obj *types.Builtin, info *SigInfo) bool {
	id, file, fset, ok := resolveBuiltinIdent(obj)
	if !ok {
		return false
	}
	path, _ := astutil.PathEnclosingInterval(file, id.Pos(), id.Pos())
	var decl *ast.FuncDecl
	for _, n := range path {
		if d, ok := n.(*ast.FuncDecl); ok {
			decl = d
			break
		}
	}
	if decl == nil {
		return false
	}
	text := func(e ast.Expr) string {
		var b bytes.Buffer
		if err := format.Node(&b, fset, e); err != nil {
			return ""
		}
		return builtinTypeReplacer.Replace(b.String())
	}
	fields := func(list *ast.FieldList) (out []string, named bool) {
		if list == nil {
			return nil, false
		}
		for _, f := range list.List {
			typ := text(f.Type)
			if len(f.Names) == 0 {
				out = append(out, typ)
				continue
			}
			named = true
			for _, name := range f.Names {
				out = append(out, name.Name+" "+typ)
			}
		}
		return out, named
	}
	info.Params, _ = fields(decl.Type.Params)
	info.Label = obj.Name() + "(" + strings.Join(info.Params, ", ") + ")"
	switch results, named := fields(decl.Type.Results); {
	case len(results) == 1 && !named:
		info.Label += " " + results[0]
	case len(results) > 0:
		info.Label += " (" + strings.Join(results, ", ") + ")"
	}
	info.Doc = decl.Doc.Text()
	info.ActiveParam = max(0, min(info.ActiveParam, len(info.Params)-1))
	return true
}

// enclosingCall returns the innermost call of path whose parentheses hold
// pos, nil if a string or function literal comes first.
func enclosingCall(path []ast.Node, pos token.Pos) *ast.CallExpr {
	for _, n := range path {
		switch n := n.(type) {
		case *ast.CallExpr:
			if pos >= n.Lparen && pos <= n.Rparen {
				return n
			}
		case *ast.FuncLit, *ast.FuncType:
			return nil
		case *ast.BasicLit:
			if n.Kind == token.STRING {
				return nil
			}
		}
	}
	return nil
}

// activeParamIndex returns the index into sig.Params() that pos falls in,
// among call's arguments. A variadic signature's index is capped at its last
// (variadic) parameter.
func activeParamIndex(call *ast.CallExpr, pos token.Pos, sig *types.Signature) int {
	idx := argIndex(call, pos)
	if n := sig.Params().Len(); sig.Variadic() && idx >= n {
		idx = n - 1
	}
	return max(idx, 0)
}

// argIndex returns the index of the first of call's arguments whose end is at
// or after pos, or one past the last if pos is beyond all of them.
func argIndex(call *ast.CallExpr, pos token.Pos) int {
	for i, arg := range call.Args {
		if pos <= arg.End() {
			return i
		}
	}
	return len(call.Args)
}
