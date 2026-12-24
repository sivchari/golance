package xref

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"path/filepath"
	"slices"

	"golang.org/x/tools/go/types/objectpath"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/depindex"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/store"
)

// Dependencies type-checks the packages the facts index does not cover.
// *depcheck.Provider implements it.
type Dependencies interface {
	PackageWithBodies(ctx context.Context, pkgPath string) (*depcheck.CheckedPackage, error)
	FileSet() *token.FileSet
}

// MethodSets indexes the method sets of the dependencies' types.
// *depindex.Lazy implements it.
type MethodSets interface {
	Get(ctx context.Context) (*depindex.Index, error)
}

// WithDependencies lets queries start at, and answer within, a package
// outside the workspace.
func WithDependencies(d Dependencies) Option {
	return func(r *Resolver) { r.deps = d }
}

// WithMethodSets makes Implementation include the dependencies' types.
func WithMethodSets(m MethodSets) Option {
	return func(r *Resolver) { r.methodSets = m }
}

// dependencySymbol is a symbol declared outside the workspace, in the checked
// package that declares it.
type dependencySymbol struct {
	cp  *depcheck.CheckedPackage
	obj types.Object
}

// resolveWithDependency is resolveAt extended to dependencies: it also
// resolves a position inside a dependency's file, and returns a non-nil
// dependencySymbol when the symbol is declared outside the workspace.
// preferDefinition picks the field over the type at an embedded field.
func (r *Resolver) resolveWithDependency(ctx context.Context, file string, line, col uint32, preferDefinition bool) (resolvedSymbol, *dependencySymbol, error) {
	target, err := r.resolveAt(ctx, file, line, col)
	if err != nil {
		if r.deps == nil || !errors.Is(err, ErrNoSymbolAt) {
			return resolvedSymbol{}, nil, err
		}
		obj, ok := r.dependencyObjectAt(ctx, file, line, col, preferDefinition)
		if !ok {
			return resolvedSymbol{}, nil, err
		}
		return r.resolveObject(ctx, obj)
	}
	if preferDefinition {
		if field, ok := r.fieldDefinedAt(ctx, file, line, col); ok {
			target = field
		}
	}
	pkgPath, ok := r.dependencyPath(target.PkgHash)
	if !ok || r.deps == nil {
		return target, nil, nil
	}
	dep, derr := r.dependencySymbol(ctx, pkgPath, target.IDHash)
	if derr != nil {
		if cerr := ctx.Err(); cerr != nil {
			return resolvedSymbol{}, nil, cerr
		}
		// The workspace's own references to it need no declaration.
		if r.logger != nil {
			r.logger.Printf("xref: %s: declaration unavailable: %v", pkgPath, derr)
		}
		return target, nil, nil
	}
	target.Kind, target.Name = kindOf(dep.obj), dep.obj.Name()
	return target, dep, nil
}

// dependencyPath returns the package path of pkgHash if the facts index does
// not cover it.
func (r *Resolver) dependencyPath(pkgHash uint64) (string, bool) {
	path, ok := r.pkgPathByHash[pkgHash]
	if !ok {
		return "", false
	}
	pkg, ok := r.snap.Packages[path]
	return path, ok && !pkg.Root && !isExternalTestOfRoot(r.snap, pkg)
}

// resolveObject identifies obj, found by type-checking a dependency, which
// may itself be declared in the workspace.
func (r *Resolver) resolveObject(ctx context.Context, obj types.Object) (resolvedSymbol, *dependencySymbol, error) {
	obj = depcheck.OriginObject(obj)
	pkgPath := obj.Pkg().Path()
	target := resolvedSymbol{
		PkgHash: store.Hash(pkgPath),
		IDHash:  store.Hash(index.ObjectSymbolID(obj, r.deps.FileSet())),
		Kind:    kindOf(obj),
		Name:    obj.Name(),
	}
	if _, ok := r.dependencyPath(target.PkgHash); !ok {
		return target, nil, nil
	}
	cp, err := r.deps.PackageWithBodies(ctx, pkgPath)
	if err != nil {
		return resolvedSymbol{}, nil, fmt.Errorf("xref: check %s: %w", pkgPath, err)
	}
	// obj may come from the export data of another package's imports; take
	// the declaring package's own object.
	if path, err := objectpath.For(obj); err == nil {
		if own, err := objectpath.Object(cp.Types(), path); err == nil {
			obj = own
		}
	}
	return target, &dependencySymbol{cp: cp, obj: obj}, nil
}

// dependencySymbol loads pkgPath and returns the object the facts index
// identifies by idHash, which some workspace package refers to.
func (r *Resolver) dependencySymbol(ctx context.Context, pkgPath string, idHash uint64) (*dependencySymbol, error) {
	ids, err := r.db.SymbolIDStrings(ctx, idHash)
	if err != nil {
		return nil, err
	}
	cp, err := r.deps.PackageWithBodies(ctx, pkgPath)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		p, path, ok := splitSymbolID(id)
		if !ok || p != pkgPath {
			continue
		}
		if obj, err := objectpath.Object(cp.Types(), objectpath.Path(path)); err == nil {
			return &dependencySymbol{cp: cp, obj: obj}, nil
		}
		for _, obj := range cp.Info().Defs {
			if obj != nil && index.ObjectSymbolID(obj, r.deps.FileSet()) == id {
				return &dependencySymbol{cp: cp, obj: obj}, nil
			}
		}
	}
	return nil, fmt.Errorf("xref: no declaration of symbol %x in %s: %w", idHash, pkgPath, errSymbolNotFound)
}

// dependencyObjectAt returns the object named at (file, line, col), a file of
// a dependency.
func (r *Resolver) dependencyObjectAt(ctx context.Context, file string, line, col uint32, preferDefinition bool) (types.Object, bool) {
	pkgPath, ok := r.dependencyOfFile(file)
	if !ok {
		return nil, false
	}
	cp, err := r.deps.PackageWithBodies(ctx, pkgPath)
	if err != nil {
		return nil, false
	}
	id := identContaining(r.deps.FileSet(), cp.Files(), file, line, col)
	if id == nil {
		return nil, false
	}
	first, second := cp.Info().Uses[id], cp.Info().Defs[id]
	if preferDefinition && second != nil {
		first, second = second, first
	}
	if first == nil {
		first = second
	}
	if first == nil || first.Pkg() == nil {
		return nil, false
	}
	if _, isImport := first.(*types.PkgName); isImport {
		return nil, false
	}
	return first, true
}

// dependencyOfFile returns the dependency whose files include file.
func (r *Resolver) dependencyOfFile(file string) (string, bool) {
	dir := filepath.Dir(file)
	for path, pkg := range r.snap.Packages {
		if !pkg.Root && pkg.ForTest == "" && pkg.Dir == dir && slices.Contains(pkg.GoFiles, file) {
			return path, true
		}
	}
	return "", false
}

func identContaining(fset *token.FileSet, files []*ast.File, file string, line, col uint32) *ast.Ident {
	var found *ast.Ident
	for _, f := range files {
		if tf := fset.File(f.Pos()); tf == nil || tf.Name() != file {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && found == nil {
				p := fset.Position(id.Pos())
				if u32pos(p.Line) == line && col >= u32pos(p.Column) && col < u32pos(p.Column+len(id.Name)) {
					found = id
				}
			}
			return found == nil
		})
	}
	return found
}

// kindOf classifies obj as the facts index's Kind constants do, as far as
// queries distinguish them.
func kindOf(obj types.Object) uint8 {
	switch o := obj.(type) {
	case *types.Func:
		if o.Signature().Recv() != nil {
			return index.KindMethod
		}
		return index.KindFunc
	case *types.TypeName:
		if types.IsInterface(o.Type()) {
			return index.KindInterface
		}
		return index.KindType
	case *types.Var:
		if o.IsField() {
			return index.KindField
		}
		return index.KindVar
	case *types.Const:
		return index.KindConst
	default:
		return index.KindVar
	}
}

// declarationOf returns the location of obj's declaring identifier.
func (r *Resolver) declarationOf(obj types.Object) (Location, bool) {
	if !obj.Pos().IsValid() {
		return Location{}, false
	}
	return r.dependencySpan(obj.Pos(), obj.Name()), true
}

func (r *Resolver) dependencySpan(pos token.Pos, name string) Location {
	p := r.deps.FileSet().Position(pos)
	return Location{File: p.Filename, Line: u32pos(p.Line), Col: u32pos(p.Column), EndCol: u32pos(p.Column + len(name))}
}

// dependencyReferences is References for a symbol declared outside the
// workspace: its declaration, the uses in its own package, and the uses in
// the workspace.
func (r *Resolver) dependencyReferences(ctx context.Context, target resolvedSymbol, dep *dependencySymbol, includeDecl bool) ([]Location, error) {
	obj := depcheck.OriginObject(dep.obj)
	var out []Location
	if includeDecl {
		if loc, ok := r.declarationOf(obj); ok {
			out = append(out, loc)
		}
	}
	method := methodOf(obj)
	for id, used := range dep.cp.Info().Uses {
		used = depcheck.OriginObject(used)
		if used == obj || (method != nil && sameMethodFamily(method, used)) {
			out = append(out, r.dependencySpan(id.Pos(), id.Name))
		}
	}

	wanted := []resolvedSymbol{target}
	if method != nil {
		counterparts, err := r.workspaceCounterparts(ctx, method)
		if err != nil {
			return nil, err
		}
		wanted = append(wanted, counterparts...)
	}
	refs, err := r.locationsForAll(ctx, wanted)
	if err != nil {
		return nil, err
	}
	out = dedupeLocations(append(out, refs...))
	sortLocations(out)
	return out, nil
}

// methodOf returns obj if it is a method.
func methodOf(obj types.Object) *types.Func {
	if fn, ok := obj.(*types.Func); ok && fn.Signature().Recv() != nil {
		return fn
	}
	return nil
}

// receiverNamed returns the named type fn is a method of, or nil for a method
// of an unnamed interface.
func receiverNamed(fn *types.Func) *types.Named {
	recv := fn.Signature().Recv()
	if recv == nil {
		return nil
	}
	t := types.Unalias(recv.Type())
	if ptr, ok := t.(*types.Pointer); ok {
		t = types.Unalias(ptr.Elem())
	}
	named, _ := t.(*types.Named)
	return named
}

// sameMethodFamily reports whether other is a method that a call through an
// interface connects to method: the same name, on types of which one
// implements the other.
func sameMethodFamily(method *types.Func, other types.Object) bool {
	fn, ok := other.(*types.Func)
	if !ok || fn.Id() != method.Id() {
		return false
	}
	a, b := receiverNamed(method), receiverNamed(fn)
	if a == nil || b == nil {
		return false
	}
	implements := func(t, iface *types.Named) bool {
		i, ok := iface.Underlying().(*types.Interface)
		if !ok {
			return false
		}
		return types.Implements(t, i) || types.Implements(types.NewPointer(t), i)
	}
	return implements(a, b) || implements(b, a)
}

// methodSetQuery is the question Implementation asks of method sets.
type methodSetQuery struct {
	methods []depindex.Method
	names   []string // the bare names, parallel to methods
	iface   bool     // find implementations rather than implemented interfaces
	method  string   // the queried method's name, empty for a query on a type
	self    Location // the queried declaration, never its own result
	live    *types.Interface
}

// namedQuery returns the query about named's method set.
func namedQuery(named *types.Named) methodSetQuery {
	q := methodSetQuery{iface: types.IsInterface(named)}
	var typ types.Type = named
	if q.iface {
		q.live, _ = named.Underlying().(*types.Interface)
	} else {
		typ = types.NewPointer(named)
	}
	for sel := range types.NewMethodSet(typ).Methods() {
		fn, ok := sel.Obj().(*types.Func)
		if !ok || fn.Signature().TypeParams().Len() > 0 {
			continue
		}
		pkgPath := ""
		if fn.Pkg() != nil {
			pkgPath = fn.Pkg().Path()
		}
		var sig uint64
		if named.TypeParams().Len() == 0 {
			sig = index.MethodFingerprint(fn.Signature())
		}
		q.methods = append(q.methods, depindex.Method{ID: depindex.MethodID(pkgPath, fn.Name()), Signature: sig})
		q.names = append(q.names, fn.Name())
	}
	return q
}

// dependencyImplementationsOf is Implementation for a symbol declared outside
// the workspace.
func (r *Resolver) dependencyImplementationsOf(ctx context.Context, dep *dependencySymbol) ([]Location, error) {
	var named *types.Named
	method := methodOf(dep.obj)
	switch obj := dep.obj.(type) {
	case *types.TypeName:
		named, _ = types.Unalias(obj.Type()).(*types.Named)
	case *types.Func:
		if method != nil {
			named = receiverNamed(method)
		}
	}
	if named == nil {
		return nil, nil
	}
	q := namedQuery(named)
	q.self, _ = r.declarationOf(named.Obj())
	if method != nil {
		q.method = method.Name()
		q.self, _ = r.declarationOf(method)
	}
	if len(q.methods) == 0 {
		return nil, nil
	}
	out, err := r.workspaceMatches(ctx, &q)
	if err != nil {
		return nil, err
	}
	found, err := r.dependencyMatches(ctx, &q)
	if err != nil {
		return nil, err
	}
	return finishImplementations(append(out, found...), q.self), nil
}

// finishImplementations orders locs, without duplicates and without self.
func finishImplementations(locs []Location, self Location) []Location {
	locs = slices.DeleteFunc(dedupeLocations(locs), func(l Location) bool { return l == self })
	sortLocations(locs)
	return locs
}

// addDependencyMatches extends locs, the workspace's answer about target, with
// the dependencies' types.
func (r *Resolver) addDependencyMatches(ctx context.Context, target resolvedSymbol, locs []Location) ([]Location, error) {
	if r.methodSets == nil {
		return locs, nil
	}
	q, ok, err := r.factsQuery(ctx, target)
	if err != nil || !ok {
		return locs, err
	}
	found, err := r.dependencyMatches(ctx, &q)
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return locs, nil
	}
	return finishImplementations(append(locs, found...), q.self), nil
}

// factsQuery builds the query about a workspace symbol from the facts index.
// ok is false if target has no method set to ask about.
func (r *Resolver) factsQuery(ctx context.Context, target resolvedSymbol) (methodSetQuery, bool, error) {
	var q methodSetQuery
	typ := candidateKey{PkgHash: target.PkgHash, TypeSymbolIDHash: target.IDHash}
	switch target.Kind {
	case index.KindType:
	case index.KindInterface:
		q.iface = true
	case index.KindMethod:
		key, _, ok, err := r.methodReceiverKey(ctx, target)
		if err != nil || !ok {
			return q, false, err
		}
		_, kind, _, err := r.symbolByHash(ctx, key.PkgHash, key.TypeSymbolIDHash)
		if err != nil {
			return q, false, ignoreNotFound(err)
		}
		typ, q.iface, q.method = key, kind == index.KindInterface, target.Name
	default:
		return q, false, nil
	}
	_, _, self, err := r.symbolByHash(ctx, target.PkgHash, target.IDHash)
	if err != nil {
		return q, false, ignoreNotFound(err)
	}
	q.self = self
	entries, err := r.ownMethodEntries(ctx, typ.PkgHash, typ.TypeSymbolIDHash)
	if err != nil {
		return q, false, err
	}
	for _, e := range entries {
		id := depindex.MethodID(r.pkgPathForHash(e.Entry.MethodPkgHash), e.Name)
		q.methods = append(q.methods, depindex.Method{ID: id, Signature: e.Entry.Fingerprint})
		q.names = append(q.names, e.Name)
	}
	return q, len(q.methods) > 0, nil
}

func ignoreNotFound(err error) error {
	if errors.Is(err, errSymbolNotFound) {
		return nil
	}
	return err
}

// dependencyMatches answers q over the dependencies' types.
func (r *Resolver) dependencyMatches(ctx context.Context, q *methodSetQuery) ([]Location, error) {
	if r.methodSets == nil {
		return nil, nil
	}
	sets, err := r.methodSets.Get(ctx)
	if err != nil {
		return nil, fmt.Errorf("xref: index dependency method sets: %w", err)
	}
	var matches []depindex.Match
	if q.iface {
		matches = sets.Subtypes(q.methods)
	} else {
		matches = sets.Supertypes(q.methods)
	}
	var queried string
	if i := slices.Index(q.names, q.method); i >= 0 {
		queried = q.methods[i].ID
	}
	out := make([]Location, 0, len(matches))
	for _, m := range matches {
		loc := m.Location
		// The predeclared error interface is reported as the type, also for
		// a query on its method, as gopls does.
		if q.method != "" && !m.Builtin {
			var ok bool
			if loc, ok = m.Methods[queried]; !ok {
				continue
			}
		}
		out = append(out, Location{File: loc.File, Line: loc.Line, Col: loc.Col, EndCol: loc.EndCol})
	}
	return out, nil
}

// workspaceMatches answers q over the workspace's types, from the facts
// index.
func (r *Resolver) workspaceMatches(ctx context.Context, q *methodSetQuery) ([]Location, error) {
	found, err := r.workspaceCandidates(ctx, q)
	if err != nil {
		return nil, err
	}
	var out []Location
	for key, byName := range found {
		pkgHash, idHash := key.PkgHash, key.TypeSymbolIDHash
		if q.method != "" {
			sym, ok := candidateMethodSymbol(byName, q.method)
			if !ok {
				continue
			}
			pkgHash, idHash = sym.PkgHash, sym.IDHash
		}
		_, _, loc, err := r.symbolByHash(ctx, pkgHash, idHash)
		if err != nil {
			if err := ignoreNotFound(err); err != nil {
				return nil, err
			}
			continue
		}
		out = append(out, loc)
	}
	return out, nil
}

// workspaceCandidates returns the workspace types that answer q, with their
// matching method entries.
func (r *Resolver) workspaceCandidates(ctx context.Context, q *methodSetQuery) (candidateOccurrences, error) {
	want := make(map[string]depindex.Method, len(q.names))
	for i, name := range q.names {
		want[name] = q.methods[i]
	}
	if q.iface {
		return r.workspaceImplementers(ctx, q, want)
	}
	return r.workspaceImplemented(ctx, q.names, want)
}

// workspaceImplementers returns the workspace types and interfaces whose
// method set includes q's.
func (r *Resolver) workspaceImplementers(ctx context.Context, q *methodSetQuery, want map[string]depindex.Method) (candidateOccurrences, error) {
	diag := newImplDiag(q.names)
	entries := make([]store.MethodSymbolEntry, len(q.names))
	for i, name := range q.names {
		entries[i] = store.MethodSymbolEntry{Name: name, Entry: store.MethodEntry{Fingerprint: q.methods[i].Signature}}
	}
	live := func() (*types.Interface, bool) { return q.live, q.live != nil }
	out, err := r.implementingTypesConfirmByFacts(ctx, entries, live, diag)
	if err != nil {
		return nil, err
	}
	embedders, err := r.embeddingInterfacesConfirmByFacts(ctx, candidateKey{}, entries, live, diag)
	if err != nil {
		return nil, err
	}
	maps.Copy(out, embedders)
	// An unexported method is satisfied only by its own package's.
	for key, byName := range out {
		if !declaredAsQueried(byName, want) {
			delete(out, key)
		}
	}
	return out, nil
}

// workspaceImplemented returns the workspace interfaces whose method set is
// included in the one want describes.
func (r *Resolver) workspaceImplemented(ctx context.Context, names []string, want map[string]depindex.Method) (candidateOccurrences, error) {
	diag := newImplDiag(names)
	out := make(candidateOccurrences)
	for _, name := range names {
		set, err := r.methodEntriesOfKind(ctx, name, index.KindInterface, diag)
		if err != nil {
			return nil, err
		}
		for key, entries := range set {
			if out[key] == nil {
				out[key] = make(map[string][]store.MethodEntry)
			}
			out[key][name] = entries
		}
	}
	for key := range out {
		ok, err := r.requiresOnly(ctx, key, want)
		if err != nil {
			return nil, err
		}
		if !ok {
			delete(out, key)
		}
	}
	return out, nil
}

// requiresOnly reports whether every method of the interface key is among
// want, with the same signature.
func (r *Resolver) requiresOnly(ctx context.Context, key candidateKey, want map[string]depindex.Method) (bool, error) {
	own, err := r.ownMethodEntries(ctx, key.PkgHash, key.TypeSymbolIDHash)
	if err != nil {
		return false, err
	}
	for _, m := range own {
		w, ok := want[m.Name]
		sameSignature := w.Signature == 0 || m.Entry.Fingerprint == 0 || w.Signature == m.Entry.Fingerprint
		if !ok || !sameSignature || w.ID != depindex.MethodID(r.pkgPathForHash(m.Entry.MethodPkgHash), m.Name) {
			return false, nil
		}
	}
	return true, nil
}

// declaredAsQueried reports whether every unexported method among byName is
// declared by the package the queried one is.
func declaredAsQueried(byName map[string][]store.MethodEntry, want map[string]depindex.Method) bool {
	for name, entries := range byName {
		w := want[name]
		if w.ID == name {
			continue
		}
		pkgPath := w.ID[:len(w.ID)-len(name)-1]
		if !slices.ContainsFunc(entries, func(e store.MethodEntry) bool { return e.MethodPkgHash == store.Hash(pkgPath) }) {
			return false
		}
	}
	return true
}

// workspaceCounterparts returns the workspace methods that References on the
// dependency method fn also covers: the implementations of an interface
// method, or the interface methods a concrete one satisfies.
func (r *Resolver) workspaceCounterparts(ctx context.Context, fn *types.Func) ([]resolvedSymbol, error) {
	named := receiverNamed(fn)
	if named == nil {
		return nil, nil
	}
	q := namedQuery(named)
	q.method = fn.Name()
	found, err := r.workspaceCandidates(ctx, &q)
	if err != nil {
		return nil, err
	}
	out := make([]resolvedSymbol, 0, len(found))
	for _, byName := range found {
		if sym, ok := candidateMethodSymbol(byName, fn.Name()); ok {
			out = append(out, sym)
		}
	}
	return out, nil
}
