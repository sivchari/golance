package xref

import (
	"context"
	"go/types"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/sigmatch"
)

// localDependencyMatches checks the declaring package's function-local
// types, which the dependency method-set index does not cover.
func (r *Resolver) localDependencyMatches(ctx context.Context, cp *depcheck.CheckedPackage, query types.Type, method *types.Func, self Location) ([]Location, error) {
	iface := types.IsInterface(query)
	needle := implementationMethodSet(query)
	if needle.Len() == 0 {
		return nil, nil
	}
	scope := cp.Types().Scope()
	var out []Location
	for _, obj := range cp.Info().Defs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name, ok := obj.(*types.TypeName)
		if !ok || name.Parent() == scope || name.IsAlias() {
			continue
		}
		named, ok := name.Type().(*types.Named)
		if !ok || !iface && !types.IsInterface(named) {
			continue
		}
		methods := implementationMethodSet(named)
		have, want := needle, methods
		if iface {
			have, want = want, have
		}
		if !includesLocalMethods(have, want) {
			continue
		}
		if loc, ok := r.localImplementationLocation(name, methods, method); ok && loc != self {
			out = append(out, loc)
		}
	}
	return out, nil
}

// implementationMethodSet includes pointer methods of named concrete types.
func implementationMethodSet(typ types.Type) *types.MethodSet {
	if _, named := types.Unalias(typ).(*types.Named); named && !types.IsInterface(typ) {
		typ = types.NewPointer(typ)
	}
	return types.NewMethodSet(typ)
}

// includesLocalMethods checks same-package methods by identity first.
func includesLocalMethods(have, want *types.MethodSet) bool {
	if want.Len() == 0 || have.Len() < want.Len() {
		return false
	}
	for selection := range want.Methods() {
		fn := selection.Obj()
		found := have.Lookup(fn.Pkg(), fn.Name())
		if found == nil {
			return false
		}
		got, ok := found.Obj().Type().(*types.Signature)
		if !ok {
			return false
		}
		expected, ok := fn.Type().(*types.Signature)
		if !ok {
			return false
		}
		if types.Identical(got, expected) {
			continue
		}
		// A matching generic instantiation is sufficient for implementation search.
		// Ordinary local types with the same spelling may have different identities.
		a, b := index.ScopedSignature(got), index.ScopedSignature(expected)
		if !sigmatch.Generic(sigmatch.Fingerprint(a)) && !sigmatch.Generic(sigmatch.Fingerprint(b)) {
			return false
		}
		if a != b && !sigmatch.Unify(a, b) {
			return false
		}
	}
	return true
}

// localImplementationLocation points at the type or the corresponding method.
func (r *Resolver) localImplementationLocation(name *types.TypeName, methods *types.MethodSet, method *types.Func) (Location, bool) {
	if method == nil {
		return r.declarationOf(name)
	}
	if sel := methods.Lookup(method.Pkg(), method.Name()); sel != nil {
		return r.declarationOf(sel.Obj())
	}
	return Location{}, false
}
