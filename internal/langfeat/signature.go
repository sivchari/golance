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

// SigInfo is the result of a SignatureHelp query: a function's signature,
// its parameters rendered individually, which one the cursor is in, and the
// function's doc comment.
type SigInfo struct {
	Label  string
	Params []string
	// ActiveParam is -1 where no parameter is to be marked.
	ActiveParam int
	Doc         string
}

// SignatureHelp describes, as gopls does, the function at offset (a byte
// offset from the start of file): the one whose name offset is on, or else
// the one whose call's parentheses hold it. It returns (nil, nil) if there is
// none, or offset is in a function or composite literal among the arguments,
// or in a string literal unless opts hold WithinString. opts also supply the
// source of a function declared in another package, from which its doc
// comment comes.
func SignatureHelp(cp *check.CheckedPackage, file string, offset int, opts ...HoverOption) (*SigInfo, error) {
	astFile, pos, _, err := locate(cp, file, offset)
	if err != nil {
		return nil, err
	}
	path, _ := astutil.PathEnclosingInterval(astFile, pos, pos)
	h := newHoverer(cp, astFile, opts)
	fun, call := signatureTarget(cp.Info(), path, pos, h.inString)
	if fun == nil {
		return nil, nil
	}
	obj := cp.Declared(signatureObject(cp.Info(), fun))
	// A builtin's signature is recorded only for a call whose value is not
	// constant, so its declaration is what describes it.
	if builtin, ok := obj.(*types.Builtin); ok {
		return builtinSignature(builtin, call, pos), nil
	}
	if cp.Info().Types[fun].IsType() {
		return nil, nil // a conversion, not a call
	}
	t := cp.Info().TypeOf(fun)
	if t == nil {
		return nil, nil
	}
	sig, ok := t.Underlying().(*types.Signature)
	if !ok {
		return nil, nil
	}
	// The one method of a predeclared type has no declaration to read.
	if method, ok := obj.(*types.Func); ok && method.Pkg() == nil {
		return &SigInfo{Label: "Error() string", ActiveParam: -1, Doc: "Error returns the error message."}, nil
	}
	info := h.sigInfo(obj, sig)
	info.ActiveParam = activeParamIndex(call, pos, sig)
	return info, nil
}

// signatureObject returns what fun names, nil if it names nothing. An index
// expression names something only where it instantiates a generic function:
// an element of a slice or map of functions has no name of its own.
func signatureObject(info *types.Info, fun ast.Expr) types.Object {
	id := calleeIdent(fun)
	if id == nil {
		return nil
	}
	obj := info.ObjectOf(id)
	switch ast.Unparen(fun).(type) {
	case *ast.IndexExpr, *ast.IndexListExpr:
		if _, ok := obj.(*types.Func); !ok {
			return nil
		}
	}
	return obj
}

// builtinSignature describes the predeclared or unsafe function obj, nil if
// its declaration cannot be read.
func builtinSignature(obj *types.Builtin, call *ast.CallExpr, pos token.Pos) *SigInfo {
	info := &SigInfo{ActiveParam: -1}
	if call != nil {
		info.ActiveParam = argIndex(call, pos)
	}
	if !describeBuiltin(obj, info) {
		return nil
	}
	return info
}

// sigInfo describes sig as that of obj, which is nil for a function no name
// leads to.
func (h *hoverer) sigInfo(obj types.Object, sig *types.Signature) *SigInfo {
	info := &SigInfo{Params: make([]string, sig.Params().Len())}
	for i := range sig.Params().Len() {
		info.Params[i] = paramString(sig.Params().At(i), sig.Variadic() && i == sig.Params().Len()-1, h.q)
	}
	var label bytes.Buffer
	if obj != nil {
		label.WriteString(obj.Name())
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
	return info
}

// signatureTarget returns the function to describe at pos, which path leads
// to, and the call it was found through: nil where pos is on the function's
// name. fun is nil if there is no function to describe.
func signatureTarget(info *types.Info, path []ast.Node, pos token.Pos, inString bool) (fun ast.Expr, call *ast.CallExpr) {
	for i, n := range path {
		switch n := n.(type) {
		case *ast.Ident:
			t := info.TypeOf(n)
			if t == nil || info.Defs[n] != nil {
				continue
			}
			if _, ok := t.Underlying().(*types.Signature); !ok {
				continue
			}
			if sel, ok := path[i+1].(*ast.SelectorExpr); ok && sel.Sel == n {
				return sel, nil
			}
			return n, nil
		case *ast.CallExpr:
			if pos >= n.Lparen && pos <= n.Rparen {
				return n.Fun, n
			}
		case *ast.FuncLit, *ast.FuncType, *ast.CompositeLit:
			return nil, nil
		case *ast.BasicLit:
			if n.Kind == token.STRING && !inString {
				return nil, nil
			}
		}
	}
	return nil, nil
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
	if info.ActiveParam >= 0 {
		info.ActiveParam = min(info.ActiveParam, len(info.Params)-1)
	}
	return true
}

// activeParamIndex returns the index into sig.Params() that pos falls in,
// among call's arguments, or -1 if pos is not among arguments of parameters.
// A variadic signature's index is capped at its last (variadic) parameter.
func activeParamIndex(call *ast.CallExpr, pos token.Pos, sig *types.Signature) int {
	n := sig.Params().Len()
	if call == nil || n == 0 || pos <= call.Lparen {
		return -1
	}
	idx := argIndex(call, pos)
	if sig.Variadic() && idx >= n {
		idx = n - 1
	}
	return idx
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
