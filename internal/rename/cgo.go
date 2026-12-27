package rename

import (
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/typecheck"
)

// golance type-checks without running cgo, so what comes from C has no type,
// and an expression of C has none recorded at all. The checker then complains
// about code that compiles, leaves identifiers on such values unresolved, and
// says nothing where a Go value meets a C type, or where inferring a type
// argument from one gives up before checking the constraints. A rename
// tolerates the complaints and trusts the checker with none of the rest: it
// is refused where an identifier of either name is unresolved, where a value
// with the field meets one from C, or where a constraint that was not checked
// asks for a member of the old name.

// fromC reports whether e can be the checker's ignorance of C.
func fromC(e types.Error) bool { return typecheck.OfUntyped(e.Msg) }

// renaming is a rename a file is searched for what the checker cannot vouch
// for.
type renaming struct {
	old, next string
	// member is set for a method or a field, field for a field.
	member, field bool
}

// beyond returns where file, checked into info, leaves the rename to the
// compiler: an identifier it cannot tell the meaning of, or else a value
// meeting C. Both are nil if there is no such place.
func (r renaming) beyond(file *ast.File, info *types.Info) (id *ast.Ident, met ast.Expr) {
	if id := r.unresolved(file, info); id != nil {
		return id, nil
	}
	if r.member {
		return nil, r.meets(file, info)
	}
	return nil, nil
}

// unresolved returns an identifier of either name that the checker resolved to
// nothing, C's own names aside: it does so only within what it cannot type.
func (r renaming) unresolved(file *ast.File, info *types.Info) *ast.Ident {
	ofC := make(map[*ast.Ident]bool)
	var found *ast.Ident
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			ofC[n.Sel] = namesC(n, info)
		case *ast.CompositeLit:
			if r.member {
				markCKeys(n, info, ofC)
			}
		case *ast.Ident:
			if found == nil && r.names(n) && n != file.Name && !ofC[n] && !resolved(info, n) {
				found = n
			}
		}
		return found == nil
	})
	return found
}

func (r renaming) names(id *ast.Ident) bool { return id.Name == r.old || id.Name == r.next }

// markCKeys marks in ofC the keys of lit if it is a C struct literal: they are
// C's fields, and so no member of Go's. Those of a C array are expressions.
func markCKeys(lit *ast.CompositeLit, info *types.Info, ofC map[*ast.Ident]bool) {
	if t, ok := lit.Type.(*ast.SelectorExpr); !ok || !namesC(t, info) {
		return
	}
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if key, ok := kv.Key.(*ast.Ident); ok {
				ofC[key] = true
			}
		}
	}
}

// namesC reports whether e selects a name of the C pseudo-package.
func namesC(e *ast.SelectorExpr, info *types.Info) bool {
	x, ok := e.X.(*ast.Ident)
	if !ok || x.Name != "C" {
		return false
	}
	_, ok = info.Uses[x].(*types.PkgName)
	return ok
}

func resolved(info *types.Info, id *ast.Ident) bool {
	_, defined := info.Defs[id]
	return defined || info.Uses[id] != nil
}

// flow is a value handed from one type to another.
type flow struct {
	at       ast.Expr
	from, to types.Type
	// skipped has the type parameters of a generic reference whose
	// constraints are not checked, for want of a type to infer from or to
	// instantiate with.
	skipped *types.TypeParamList
}

// meets returns an expression of file where a value the rename concerns meets
// a type the checker could not tell: it accepts that without knowing whether
// the two still fit after the rename.
func (r renaming) meets(file *ast.File, info *types.Info) ast.Expr {
	var found ast.Expr
	ast.Inspect(file, func(n ast.Node) bool {
		for _, f := range flows(n, info) {
			if found == nil && r.breaks(f) {
				found = f.at
			}
		}
		return found == nil
	})
	return found
}

// breaks reports whether the rename can stop f from compiling, which the
// checker does not tell. A constraint it skipped can ask for the member of a
// type the flow only mentions, such as a slice's element or a type argument,
// so asking for one of that name is enough. Beyond that only a field is concerned, where a value
// of its struct meets an untyped one. A skipped inference can also give a
// struct written out a C struct's type, which takes it only while the fields
// match.
func (r renaming) breaks(f flow) bool {
	if f.skipped != nil && r.required(f.skipped) {
		return true
	}
	if !r.field || f.skipped != nil && !literal(f.from) {
		return false
	}
	return untypedType(f.from) && r.holds(f.to) || r.holds(f.from) && untypedType(f.to)
}

// literal reports whether t is, or points to, a struct type written out.
func literal(t types.Type) bool {
	if p, ok := types.Unalias(t).(*types.Pointer); ok {
		t = p.Elem()
	}
	_, ok := types.Unalias(t).(*types.Struct)
	return ok
}

// flows returns the values n hands from one type to another.
func flows(n ast.Node, info *types.Info) []flow {
	if e, ok := n.(ast.Expr); ok {
		return exprFlows(e, info)
	}
	return stmtFlows(n, info)
}

// flowTo is at handed to want.
func flowTo(info *types.Info, at ast.Expr, want types.Type) flow {
	return flow{at: at, from: info.TypeOf(at), to: want}
}

func exprFlows(e ast.Expr, info *types.Info) []flow {
	switch e := e.(type) {
	case *ast.CallExpr:
		return callFlows(e, info)
	case *ast.CompositeLit:
		return literalFlows(e, info)
	case *ast.FuncLit:
		if sig, ok := info.TypeOf(e).(*types.Signature); ok {
			return returnFlows(e.Body, sig, info)
		}
	case *ast.BinaryExpr:
		if e.Op == token.EQL || e.Op == token.NEQ {
			return []flow{flowTo(info, e.X, info.TypeOf(e.Y))}
		}
	case *ast.IndexExpr:
		if m, ok := underlying(info.TypeOf(e.X)).(*types.Map); ok {
			return []flow{flowTo(info, e.Index, m.Key())}
		}
		return typeArgFlows(info, e, e.X, []ast.Expr{e.Index})
	case *ast.IndexListExpr:
		return typeArgFlows(info, e, e.X, e.Indices)
	}
	return nil
}

// typeArgFlows returns a flow for e, which instantiates x with args, if one of
// them has no type: the checker then checks none of x's constraints, and says
// nothing.
func typeArgFlows(info *types.Info, e, x ast.Expr, args []ast.Expr) []flow {
	params := typeParams(callee(info, x))
	if params.Len() == 0 || !slices.ContainsFunc(args, func(arg ast.Expr) bool { return untypedType(info.TypeOf(arg)) }) {
		return nil
	}
	return []flow{{at: e, skipped: params}}
}

// typeParams returns the type parameters of the function or type obj is, nil
// if it has none.
func typeParams(obj types.Object) *types.TypeParamList {
	switch obj := obj.(type) {
	case *types.Func:
		return obj.Signature().TypeParams()
	case *types.TypeName:
		if generic, ok := obj.Type().(interface{ TypeParams() *types.TypeParamList }); ok {
			return generic.TypeParams()
		}
	}
	return nil
}

func stmtFlows(n ast.Node, info *types.Info) []flow {
	var out []flow
	switch n := n.(type) {
	case *ast.AssignStmt:
		if len(n.Lhs) == len(n.Rhs) {
			for i, rhs := range n.Rhs {
				// The blank identifier has no type, and takes any.
				if id, ok := n.Lhs[i].(*ast.Ident); !ok || id.Name != "_" {
					out = append(out, flowTo(info, rhs, info.TypeOf(n.Lhs[i])))
				}
			}
		}
	case *ast.ValueSpec:
		if n.Type != nil {
			for _, v := range n.Values {
				out = append(out, flowTo(info, v, info.TypeOf(n.Type)))
			}
		}
	case *ast.FuncDecl:
		if fn, ok := info.Defs[n.Name].(*types.Func); ok && n.Body != nil {
			return returnFlows(n.Body, fn.Signature(), info)
		}
	case *ast.SendStmt:
		if ch, ok := underlying(info.TypeOf(n.Chan)).(*types.Chan); ok {
			out = append(out, flowTo(info, n.Value, ch.Elem()))
		}
	}
	return out
}

// callFlows returns the flows of a conversion or a call. What C or an untyped
// function is given has no type to flow to.
func callFlows(call *ast.CallExpr, info *types.Info) []flow {
	obj := callee(info, call.Fun)
	if b, ok := obj.(*types.Builtin); ok {
		return appendFlows(b, call, info)
	}
	fun := info.TypeOf(call.Fun)
	sig, _ := underlying(fun).(*types.Signature)
	if info.Types[call.Fun].IsType() {
		sig = nil // a conversion, to a function type too
	}
	var skipped *types.TypeParamList
	if fn, ok := obj.(*types.Func); ok && slices.ContainsFunc(call.Args, func(arg ast.Expr) bool { return untypedType(info.TypeOf(arg)) }) {
		skipped = fn.Signature().TypeParams()
	}
	out := make([]flow, 0, len(call.Args))
	for i, arg := range call.Args {
		want := fun
		switch {
		case skipped.Len() > 0:
			want = nil
		case sig != nil:
			want = paramType(sig, i)
		}
		f := flow{at: arg, from: info.TypeOf(arg), to: want}
		if skipped.Len() > 0 {
			f.skipped = skipped
		}
		out = append(out, f)
	}
	return out
}

// callee returns the object fun names, nil if it names none.
func callee(info *types.Info, fun ast.Expr) types.Object {
	switch f := ast.Unparen(fun).(type) {
	case *ast.Ident:
		return info.Uses[f]
	case *ast.SelectorExpr:
		return info.Uses[f.Sel]
	case *ast.IndexExpr:
		return callee(info, f.X)
	case *ast.IndexListExpr:
		return callee(info, f.X)
	}
	return nil
}

// appendFlows returns the flows of a call to append, the only builtin that
// takes a value as another type. The checker records no signature for some of
// the others.
func appendFlows(b *types.Builtin, call *ast.CallExpr, info *types.Info) []flow {
	if b.Name() != "append" || len(call.Args) == 0 {
		return nil
	}
	var elem types.Type
	if s, ok := underlying(info.TypeOf(call.Args[0])).(*types.Slice); ok {
		elem = s.Elem()
	}
	out := make([]flow, 0, len(call.Args)-1)
	for _, arg := range call.Args[1:] {
		out = append(out, flowTo(info, arg, elem))
	}
	return out
}

// paramType returns the type sig takes its argument i as, nil if it takes
// none.
func paramType(sig *types.Signature, i int) types.Type {
	n := sig.Params().Len()
	if sig.Variadic() && i >= n-1 {
		if s, ok := sig.Params().At(n - 1).Type().(*types.Slice); ok {
			return s.Elem()
		}
	}
	if i >= n {
		return nil
	}
	return sig.Params().At(i).Type()
}

// literalFlows returns the flows of a composite literal's elements.
func literalFlows(lit *ast.CompositeLit, info *types.Info) []flow {
	t := info.TypeOf(lit)
	var out []flow
	for i, elt := range lit.Elts {
		key, value := ast.Expr(nil), elt
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			key, value = kv.Key, kv.Value
		}
		want := t
		switch u := underlying(t).(type) {
		case *types.Struct:
			want = fieldType(u, key, i)
		case *types.Slice:
			want = u.Elem()
		case *types.Array:
			want = u.Elem()
		case *types.Map:
			want = u.Elem()
			out = append(out, flow{at: key, from: info.TypeOf(key), to: u.Key()})
		}
		out = append(out, flow{at: value, from: info.TypeOf(value), to: want})
	}
	return out
}

// fieldType returns the type of the field of s a literal's element i sets,
// named by key if it has one.
func fieldType(s *types.Struct, key ast.Expr, i int) types.Type {
	if id, ok := key.(*ast.Ident); ok {
		for f := range s.Fields() {
			if f.Name() == id.Name {
				return f.Type()
			}
		}
		return nil
	}
	if i < s.NumFields() {
		return s.Field(i).Type()
	}
	return nil
}

// returnFlows returns the flows of the return statements of body, those of the
// function literals in it aside.
func returnFlows(body *ast.BlockStmt, sig *types.Signature, info *types.Info) []flow {
	var out []flow
	ast.Inspect(body, func(n ast.Node) bool {
		if ret, ok := n.(*ast.ReturnStmt); ok && len(ret.Results) == sig.Results().Len() {
			for i, result := range ret.Results {
				out = append(out, flow{at: result, from: info.TypeOf(result), to: sig.Results().At(i).Type()})
			}
		}
		_, nested := n.(*ast.FuncLit)
		return !nested
	})
	return out
}

func underlying(t types.Type) types.Type {
	if t == nil {
		return nil
	}
	return t.Underlying()
}

// untypedType reports whether t, or a type it is made of, is one the checker
// could not tell. It records none for an expression it could not type.
func untypedType(t types.Type) bool {
	switch t := t.(type) {
	case nil:
		return true
	case *types.Alias:
		return untypedType(types.Unalias(t))
	case *types.Basic:
		return t.Kind() == types.Invalid
	case *types.Pointer:
		return untypedType(t.Elem())
	case *types.Slice:
		return untypedType(t.Elem())
	case *types.Array:
		return untypedType(t.Elem())
	case *types.Chan:
		return untypedType(t.Elem())
	case *types.Map:
		return untypedType(t.Key()) || untypedType(t.Elem())
	case *types.Named:
		// A type defined from a C type, or embedding one.
		switch u := t.Underlying().(type) {
		case *types.Basic:
			return u.Kind() == types.Invalid
		case *types.Struct:
			return slices.ContainsFunc(slices.Collect(u.Fields()), func(f *types.Var) bool {
				return f.Embedded() && f.Type() == types.Typ[types.Invalid]
			})
		}
	}
	return false
}

// holds reports whether t, or what it points to, is a struct with a field of
// the old name, or a type parameter that can be one.
func (r renaming) holds(t types.Type) bool {
	if t == nil {
		return false
	}
	if p, ok := types.Unalias(t).(*types.Pointer); ok {
		t = p.Elem()
	}
	switch u := t.Underlying().(type) {
	case *types.Struct:
		return slices.ContainsFunc(slices.Collect(u.Fields()), func(f *types.Var) bool { return f.Name() == r.old })
	case *types.Interface:
		return r.anyTermHolds(u)
	}
	return false
}

// required reports whether a constraint of params asks for what the rename
// takes away.
func (r renaming) required(params *types.TypeParamList) bool {
	for p := range params.TypeParams() {
		c, ok := p.Constraint().Underlying().(*types.Interface)
		if !ok {
			continue
		}
		if r.field && r.anyTermHolds(c) {
			return true
		}
		for m := range c.Methods() {
			if !r.field && m.Name() == r.old {
				return true
			}
		}
	}
	return false
}

// anyTermHolds reports whether a type of the type set of iface holds.
func (r renaming) anyTermHolds(iface *types.Interface) bool {
	for e := range iface.EmbeddedTypes() {
		union, ok := e.(*types.Union)
		if !ok {
			if r.holds(e) {
				return true
			}
			continue
		}
		for term := range union.Terms() {
			if r.holds(term.Type()) {
				return true
			}
		}
	}
	return false
}

// checkUntyped refuses a rename that a place without types leaves to the
// compiler.
func (a *Analysis) checkUntyped(found *renamed) error {
	var units []*unit
	for _, u := range a.prog.units {
		if u.info != nil && u.bodies {
			units = append(units, u)
		}
	}
	// An ordinary rename has nothing to look for, and does not walk a file.
	if !a.mayHoldC(units) {
		return nil
	}
	r := renaming{old: a.old, next: a.next, member: a.member, field: a.member && found.declaresField()}
	// A walk visits every node, so the units are searched side by side; the
	// refusal is that of the first unit, whichever is done first.
	refusals := make([]error, len(units))
	var wg sync.WaitGroup
	slots := make(chan struct{}, runtime.GOMAXPROCS(0))
	for i, u := range units {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			refusals[i] = a.beyondUnit(r, u)
		})
	}
	wg.Wait()
	for _, err := range refusals {
		if err != nil {
			return err
		}
	}
	return nil
}

// beyondUnit refuses r if a file of u has a place r cannot be checked at.
func (a *Analysis) beyondUnit(r renaming, u *unit) error {
	for _, file := range u.asts {
		id, met := r.beyond(file, u.info)
		if id != nil {
			pos := a.prog.fset.PositionFor(id.Pos(), false)
			return refusef("cannot rename %s: golance does not run cgo, and cannot tell what %s at %s:%d refers to", a.old, id.Name, filepath.Base(pos.Filename), pos.Line)
		}
		if met != nil {
			pos := a.prog.fset.PositionFor(met.Pos(), false)
			return refusef("cannot rename %s: golance does not run cgo, and cannot check what it would break at %s:%d, which involves C", a.old, filepath.Base(pos.Filename), pos.Line)
		}
	}
	return nil
}

// mayHoldC reports whether a value without a type can be in units: C reaches
// them, or the checker complained of one.
func (a *Analysis) mayHoldC(units []*unit) bool {
	var files []*ast.File
	for _, u := range units {
		if slices.ContainsFunc(u.errs, fromC) {
			return true
		}
		files = append(files, u.asts...)
	}
	return seesC(a.src, files)
}

// seesC reports whether a value of C can be in files: one of them imports "C",
// or a package outside the standard library that they import, directly or not,
// uses cgo. It is true where that cannot be told.
func seesC(src *Source, files []*ast.File) bool {
	var queue []string
	for _, f := range files {
		for _, spec := range f.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil || path == "C" {
				return true
			}
			queue = append(queue, path)
		}
	}
	return src.cgoAmong(queue)
}

// cgoAmong reports whether a package of paths, or one they import, uses cgo,
// or is unknown. No package of the standard library has a C type in its API,
// so those are passed over unless the workspace is theirs.
func (s *Source) cgoAmong(paths []string) bool {
	std := s.standardDir()
	seen := map[string]bool{"unsafe": true}
	for len(paths) > 0 {
		path := paths[len(paths)-1]
		paths = paths[:len(paths)-1]
		if seen[path] {
			continue
		}
		seen[path] = true
		if s.Snapshot == nil {
			return true
		}
		meta, ok := s.Snapshot.Package(path)
		switch {
		case !ok:
			return true
		case std != "" && strings.HasPrefix(meta.Dir, std) && !s.owned(path):
		case s.usesCgo(path, meta):
			return true
		default:
			paths = append(paths, meta.Imports...)
		}
	}
	return false
}

// standardDir returns the directory holding the standard library's packages,
// with a trailing separator, or "" if the graph does not show it.
func (s *Source) standardDir() string {
	if s.Snapshot == nil {
		return ""
	}
	p, ok := s.Snapshot.Package("runtime")
	if !ok || p.Dir == "" {
		return ""
	}
	return filepath.Dir(p.Dir) + string(filepath.Separator)
}

// usesCgo reports whether a file of meta, the graph's package at path, imports
// "C", or cannot be read. The answer is kept with the graph, but not for a
// package with a file open, which may change.
func (s *Source) usesCgo(path string, meta *graph.Package) bool {
	if s.Cache == nil {
		s.Cache = &Cache{}
	}
	open := slices.ContainsFunc(meta.GoFiles, func(path string) bool { return slices.Contains(s.OpenFiles, path) })
	if uses, ok := s.Cache.cgoUse(s.Snapshot, path); ok && !open {
		return uses
	}
	uses := slices.ContainsFunc(meta.GoFiles, func(file string) bool {
		data, err := s.ReadFile(file)
		return err != nil || slices.Contains(readHeader(file, data).imports, "C")
	})
	if !open {
		s.Cache.setCgoUse(s.Snapshot, path, uses)
	}
	return uses
}
