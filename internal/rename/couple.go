package rename

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/types"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"

	"golang.org/x/tools/refactor/satisfy"
)

// constraint is a method an interface requires of a type somewhere in the
// program: renaming either the interface's method or the type's one alone
// breaks that requirement.
type constraint struct {
	iface, method objectKey
	lhs, rhs      types.Type // the interface and the type assigned to it
	required      *types.Func
}

// constraints returns every method requirement on the methods named names,
// in a stable order.
func (x *index) constraints(names []string) (out []constraint, err error) {
	all, err := x.satisfied()
	if err != nil {
		return nil, err
	}
	for _, pairs := range all {
		for _, c := range pairs {
			for method := range types.NewMethodSet(c.LHS).Methods() {
				required, ok := method.Obj().(*types.Func)
				if !ok || !slices.Contains(names, required.Name()) {
					continue
				}
				obj, _, _ := types.LookupFieldOrMethod(c.RHS, true, required.Pkg(), required.Name())
				if fn, ok := obj.(*types.Func); ok {
					out = append(out, constraint{iface: x.key(required), method: x.key(fn), lhs: c.LHS, rhs: c.RHS, required: required})
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b constraint) int {
		return cmp.Or(compareKeys(a.iface, b.iface), compareKeys(a.method, b.method),
			strings.Compare(types.TypeString(a.rhs, nil), types.TypeString(b.rhs, nil)))
	})
	return out, nil
}

func compareKeys(a, b objectKey) int {
	return cmp.Or(strings.Compare(a.file, b.file), cmp.Compare(a.ord, b.ord), strings.Compare(a.pkg, b.pkg), strings.Compare(a.name, b.name))
}

// satisfied returns satisfiedBy of every unit whose bodies are checked,
// computed on first use.
func (x *index) satisfied() ([][]satisfy.Constraint, error) {
	if x.pairs != nil {
		return x.pairs, nil
	}
	pairs := make([][]satisfy.Constraint, len(x.p.units))
	errs := make([]error, len(x.p.units))
	var wg sync.WaitGroup
	slots := make(chan struct{}, runtime.GOMAXPROCS(0))
	for i, u := range x.p.units {
		if u.info == nil || !u.bodies {
			continue
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			pairs[i], errs[i] = satisfiedBy(u)
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	x.pairs = pairs
	return pairs, nil
}

// satisfiedBy returns the interface requirements u's code relies on: those of
// its assignments and conversions, and of its generic instantiations.
func satisfiedBy(u *unit) (out []satisfy.Constraint, err error) {
	found, err := assignments(u.info, u.asts)
	if err != nil {
		found, err = assignments(invalidated(u.info, u.asts), u.asts)
	}
	if err != nil {
		return nil, refusef("cannot tell which interfaces package %s relies on: %v", u.path, err)
	}
	for c := range found {
		out = append(out, c)
	}
	for id, inst := range u.info.Instances {
		var params *types.TypeParamList
		switch obj := u.info.Uses[id].(type) {
		case *types.Func:
			params = obj.Signature().TypeParams()
		case *types.TypeName:
			if named, ok := types.Unalias(obj.Type()).(*types.Named); ok {
				params = named.Origin().TypeParams()
			}
		}
		for i := range min(params.Len(), inst.TypeArgs.Len()) {
			out = append(out, satisfy.Constraint{LHS: params.At(i).Constraint(), RHS: inst.TypeArgs.At(i)})
		}
	}
	return out, nil
}

// assignments returns the requirements of the assignments and conversions of
// files. The finder panics on what it does not expect of code without type
// errors.
func assignments(info *types.Info, files []*ast.File) (found map[satisfy.Constraint]bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	var finder satisfy.Finder
	finder.Find(info, files)
	return finder.Result, nil
}

// invalidated returns info with the invalid type on every expression it has
// none for, as the checker leaves what comes from C: the finder needs one on
// each. It does not look into the arguments of a call to such a function,
// which the check of the renamed program covers.
func invalidated(info *types.Info, files []*ast.File) *types.Info {
	out := *info
	out.Types = maps.Clone(info.Types)
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			if e, ok := n.(ast.Expr); ok {
				if _, typed := out.Types[e]; !typed {
					out.Types[e] = types.TypeAndValue{Type: types.Typ[types.Invalid]}
				}
			}
			return true
		})
	}
	return &out
}

// link couples two declarations: renaming one renames the other, or is
// refused.
type link struct {
	to  objectKey
	via *constraint // nil unless an interface requirement couples them
	// field reports whether an embedded field's name couples them.
	field bool
}

type links map[objectKey][]link

func (l links) add(a, b objectKey, via *constraint) {
	if a == b {
		return
	}
	l[a] = append(l[a], link{to: b, via: via})
	l[b] = append(l[b], link{to: a, via: via})
}

// embeds couples an embedded field to the type it is named after.
func (l links) embeds(field, typ objectKey) {
	l[field] = append(l[field], link{to: typ, field: true})
	l[typ] = append(l[typ], link{to: field, field: true})
}

// required reports whether some interface requirement involves k.
func (l links) required(k objectKey) bool {
	return slices.ContainsFunc(l[k], func(e link) bool { return e.via != nil })
}

// join couples k in l to the declaration first found under id, if another
// was.
func join[T comparable](l links, found map[T]objectKey, id T, k objectKey) {
	if first, ok := found[id]; ok {
		l.add(first, k, nil)
	} else {
		found[id] = k
	}
}

type site struct {
	file string
	ord  int
}

// exported identifies a declaration as other files of its package clause and
// the packages importing it name it.
type exported struct {
	namespace, clause string
	owner, name       string // owner is the type of a method or field
}

// exportedAs returns obj's identity among the declarations of the package or
// program namespace names, or false if it is declared inside a function or a
// file.
//
// The language keeps one build from holding two declarations of an identity.
// init functions are the exception, and no query gets this far for one.
func exportedAs(namespace string, obj types.Object) (exported, bool) {
	pkg := obj.Pkg()
	if pkg == nil {
		return exported{}, false
	}
	out := exported{namespace: namespace, clause: pkg.Name(), name: obj.Name()}
	if obj.Parent() == pkg.Scope() {
		return out, true
	}
	switch obj := obj.(type) {
	case *types.Func:
		if recv := obj.Signature().Recv(); recv != nil {
			if typ := receiverType(recv); typ != nil && typ.Parent() == pkg.Scope() {
				out.owner = typ.Name()
			}
		}
	case *types.Var:
		if obj.IsField() {
			out.owner = fieldOwner(obj)
		}
	}
	return out, out.owner != ""
}

// fieldOwner returns the name of the package-level struct type with field, or
// "" if none has it.
func fieldOwner(field *types.Var) string {
	scope := field.Pkg().Scope()
	for _, name := range scope.Names() {
		typ, ok := scope.Lookup(name).(*types.TypeName)
		if !ok || typ.IsAlias() {
			continue
		}
		if s, ok := typ.Type().Underlying().(*types.Struct); ok {
			for f := range s.Fields() {
				if f == field {
					return name
				}
			}
		}
	}
	return ""
}

// links returns the couplings of the declarations named name, those an
// interface requires included if member is set.
func (x *index) links(name string, member bool) (links, error) {
	out := x.identityLinks(name)
	if !member {
		return out, nil
	}
	constraints, err := x.constraints([]string{name})
	if err != nil {
		return nil, err
	}
	for i := range constraints {
		out.add(constraints[i].iface, constraints[i].method, &constraints[i])
	}
	return out, nil
}

// identityLinks couples the declarations named name that are one to the
// language, whatever requires them of each other. It takes two ways: a use
// that different builds resolve to different declarations, such as a method
// of a type per platform, names them all, and declarations of one name that no
// checked use reaches, such as those only importers call, are one by it.
func (x *index) identityLinks(name string) links {
	out := make(links)
	seen := make(map[site]objectKey)
	declared := make(map[exported]objectKey)
	for _, u := range x.p.units {
		x.refs(u, []string{name}, func(r ref) {
			if r.key == (objectKey{}) {
				return
			}
			// An identifier several units resolve differently, as under
			// different build constraints, names every one of them.
			join(out, seen, site{r.file, r.ord}, r.key)
			if r.declares != nil && r.declares == r.obj {
				if in, ok := exportedAs(u.namespace(), r.declares); ok {
					join(out, declared, in, r.key)
				}
			}
			// An embedded field is named after its type.
			if v, ok := r.declares.(*types.Var); ok && v.Embedded() {
				if _, ok := u.info.Uses[r.ident].(*types.TypeName); ok {
					out.embeds(x.key(v), r.key)
				}
			}
		})
	}
	return out
}

// coupleReceivers adds to l the coupling of the receivers named name that one
// type's methods declare, if one of seeds declares a receiver: as gopls,
// renaming a use of a receiver renames only its own method's.
func (x *index) coupleReceivers(l links, name string, seeds []ref) {
	declares := false
	for i := range seeds {
		v, ok := seeds[i].declares.(*types.Var)
		declares = declares || ok && v.Kind() == types.RecvVar
	}
	if !declares {
		return
	}
	first := make(map[objectKey]objectKey) // receiver type to one of its receivers
	for _, u := range x.p.units {
		if u.info == nil || !u.bodies {
			continue
		}
		receivers(u.asts, u.info, name, func(typ *types.TypeName, recv types.Object) {
			t, k := x.key(typ), x.key(recv)
			if known, ok := first[t]; ok {
				l.add(known, k, nil)
			} else {
				first[t] = k
			}
		})
	}
}

// receivers calls f for every method receiver of files named name, with the
// type declaring its method.
func receivers(files []*ast.File, info *types.Info, name string, f func(typ *types.TypeName, recv types.Object)) {
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || len(fn.Recv.List) == 0 || len(fn.Recv.List[0].Names) == 0 {
				continue
			}
			id := fn.Recv.List[0].Names[0]
			obj := info.Defs[id]
			if id.Name != name || obj == nil {
				continue
			}
			if typ := receiverType(obj); typ != nil {
				f(typ, obj)
			}
		}
	}
}

// receiverType returns the type declaring the method recv is the receiver of,
// or nil if recv's type names none.
func receiverType(recv types.Object) *types.TypeName {
	t := recv.Type()
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	if named, ok := types.Unalias(t).(*types.Named); ok {
		return named.Origin().Obj()
	}
	return nil
}

// interfaceMethod returns the interface declaring obj, if obj is a method of
// one.
func interfaceMethod(obj types.Object) (*types.Interface, bool) {
	fn, ok := obj.(*types.Func)
	if !ok || fn.Signature().Recv() == nil {
		return nil, false
	}
	iface, ok := fn.Signature().Recv().Type().Underlying().(*types.Interface)
	return iface, ok
}

// namedTypes returns the non-interface named types declared in units of
// packages in within.
func (p *program) namedTypes(within map[string]bool) []*types.Named {
	var out []*types.Named
	for _, u := range p.units {
		if u.info == nil || !u.bodies || !within[u.pkg.path] {
			continue
		}
		for _, obj := range u.info.Defs {
			name, ok := obj.(*types.TypeName)
			if !ok || name.IsAlias() {
				continue
			}
			if named, ok := name.Type().(*types.Named); ok && !types.IsInterface(named) {
				out = append(out, named)
			}
		}
	}
	slices.SortFunc(out, func(a, b *types.Named) int {
		return strings.Compare(types.TypeString(a, nil), types.TypeString(b, nil))
	})
	return out
}

// methodNamed returns the method called like want in named's pointer method
// set, unless it is promoted from an interface.
func methodNamed(named *types.Named, want *types.Func) (*types.Func, bool) {
	for method := range types.NewMethodSet(types.NewPointer(named)).Methods() {
		fn, ok := method.Obj().(*types.Func)
		if !ok || !sameID(fn, want) {
			continue
		}
		if _, isInterface := interfaceMethod(fn); isInterface {
			return nil, false
		}
		return fn.Origin(), true
	}
	return nil, false
}
