package depindex

import (
	"cmp"
	"context"
	"runtime"
	"slices"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/sigmatch"
)

// Method identifies one method of a method set.
type Method struct {
	// ID is the method's name, qualified by its package path when
	// unexported (see MethodID).
	ID string
	// Signature is the fingerprint of the canonical signature (see
	// internal/sigmatch), 0 when it matches any (see the package doc).
	Signature uint64
	// Text is the canonical signature, needed where it or the signature it is
	// compared with mentions type parameters.
	Text string
	// Arity is the shape of the signature (see Arity), compared where
	// Signature matches any; 0 is unknown.
	Arity uint32
}

// Arity encodes how many parameters and results a signature has, and whether
// it is variadic: what even a signature mentioning type parameters fixes.
func Arity(params, results int, variadic bool) uint32 {
	a := uint32(params&0xfff)<<13 | uint32(results&0xfff)<<1 | 1<<25
	if variadic {
		a |= 1
	}
	return a
}

// MethodID returns the identity of the method name declared by pkgPath.
func MethodID(pkgPath, name string) string {
	if isExported(name) {
		return name
	}
	return pkgPath + "." + name
}

// Location is the span of a declaring identifier, in 1-based byte columns.
type Location struct {
	File   string
	Line   uint32
	Col    uint32
	EndCol uint32
}

// Match is a type a query found.
type Match struct {
	PkgPath   string
	Name      string
	Interface bool
	Location  Location
	// Methods maps the ID of each of the query's methods the type has to
	// the location of its declaration, which may be in another package.
	Methods map[string]Location
	// Builtin marks the predeclared error interface.
	Builtin bool
}

type entry struct {
	id    uint32 // index into Index.ids
	arity uint32
	sig   uint64
	decl  uint32 // index into Index.decls
}

type typeInfo struct {
	pkg, name string
	iface     bool
	decl      uint32
	methods   []entry // sorted by id
}

type decl struct {
	file      uint32
	line, col uint32
	nameLen   uint32
}

// Index holds the method sets of the types with at least one method among
// those declared at package level by the graph's non-workspace packages. It
// is immutable once built.
type Index struct {
	types []typeInfo
	byID  [][]uint32 // method id -> indexes into types
	ids   []string
	idOf  map[string]uint32
	decls []decl
	files []string
	named map[typeRef]uint32 // type or alias name -> index into types
	texts map[uint64]string  // signature fingerprint -> canonical text
}

// Build parses every non-root package of snap, reading files with read, and
// returns the index of their method sets.
func Build(ctx context.Context, snap *graph.Snapshot, read func(string) ([]byte, error)) (*Index, error) {
	var paths []string
	for path, pkg := range snap.Packages {
		if !pkg.Root && pkg.ForTest == "" && len(pkg.GoFiles) > 0 {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)

	raws := make([]*rawPackage, len(paths))
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(runtime.GOMAXPROCS(0))
	for i, path := range paths {
		g.Go(func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			raws[i] = parsePackage(snap, snap.Packages[path], read)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	if builtin := builtinPackage(snap, read); builtin != nil {
		raws = slices.Concat(raws, []*rawPackage{builtin})
	}
	return assemble(raws), nil
}

// Len returns the number of types indexed.
func (x *Index) Len() int { return len(x.types) }

// MethodSet returns the method set of the type, or alias, name declared by
// pkgPath, or of *name when it is not an interface. ok is false if the index
// has no such type with methods.
func (x *Index) MethodSet(pkgPath, name string) (methods []Method, iface, ok bool) {
	i, ok := x.named[typeRef{pkg: pkgPath, name: name}]
	if !ok {
		return nil, false, false
	}
	t := &x.types[i]
	methods = make([]Method, len(t.methods))
	for j, e := range t.methods {
		methods[j] = Method{ID: x.ids[e.id], Signature: e.sig, Text: x.texts[e.sig], Arity: e.arity}
	}
	return methods, t.iface, true
}

// MethodLocation returns where the method id of the type or alias name,
// declared by pkgPath, is declared; a promoted one is declared by another
// type, possibly of another package.
func (x *Index) MethodLocation(pkgPath, name, id string) (Location, bool) {
	i, ok := x.named[typeRef{pkg: pkgPath, name: name}]
	if !ok {
		return Location{}, false
	}
	method, ok := x.idOf[id]
	if !ok {
		return Location{}, false
	}
	e, ok := find(x.types[i].methods, method)
	if !ok {
		return Location{}, false
	}
	return x.location(e.decl), true
}

// Subtypes returns the types whose method set includes every method of
// methods: the implementations of an interface with that method set. It
// returns none for an empty set.
func (x *Index) Subtypes(methods []Method) []Match {
	if len(methods) == 0 {
		return nil
	}
	var candidates []uint32
	for i, m := range methods {
		id, ok := x.idOf[m.ID]
		if !ok {
			return nil
		}
		if i == 0 || len(x.byID[id]) < len(candidates) {
			candidates = x.byID[id]
		}
	}
	var out []Match
	for _, ti := range candidates {
		t := &x.types[ti]
		found := make(map[string]Location, len(methods))
		for _, m := range methods {
			e, ok := find(t.methods, x.idOf[m.ID])
			if !ok || !x.sameSignature(e, m) {
				break
			}
			found[m.ID] = x.location(e.decl)
		}
		if len(found) == len(methods) {
			out = append(out, x.match(t, found))
		}
	}
	return out
}

// Supertypes returns the interfaces whose non-empty method set is included in
// methods: the interfaces a type with that method set implements.
func (x *Index) Supertypes(methods []Method) []Match {
	have := make(map[uint32]Method, len(methods))
	var candidates []uint32
	for _, m := range methods {
		id, ok := x.idOf[m.ID]
		if !ok {
			continue
		}
		have[id] = m
		for _, ti := range x.byID[id] {
			if x.types[ti].iface {
				candidates = append(candidates, ti)
			}
		}
	}
	slices.Sort(candidates)
	var out []Match
	for _, ti := range slices.Compact(candidates) {
		t := &x.types[ti]
		found := make(map[string]Location, len(t.methods))
		for _, e := range t.methods {
			m, ok := have[e.id]
			if !ok || !x.sameSignature(e, m) {
				break
			}
			found[x.ids[e.id]] = x.location(e.decl)
		}
		if len(found) == len(t.methods) {
			out = append(out, x.match(t, found))
		}
	}
	return out
}

func (x *Index) match(t *typeInfo, methods map[string]Location) Match {
	return Match{PkgPath: t.pkg, Name: t.name, Interface: t.iface, Location: x.location(t.decl), Methods: methods, Builtin: t.pkg == builtinPath}
}

func (x *Index) location(i uint32) Location {
	d := x.decls[i]
	return Location{File: x.files[d.file], Line: d.line, Col: d.col, EndCol: d.col + d.nameLen}
}

func (x *Index) sameSignature(e entry, m Method) bool {
	if e.sig == 0 || m.Signature == 0 {
		return sameArity(e, m)
	}
	if e.sig == m.Signature {
		return true
	}
	if !sigmatch.Generic(e.sig) && !sigmatch.Generic(m.Signature) {
		return false
	}
	if m.Text == "" {
		return sameArity(e, m)
	}
	return sigmatch.Unify(x.texts[e.sig], m.Text)
}

func sameArity(e entry, m Method) bool {
	return e.arity == 0 || m.Arity == 0 || e.arity == m.Arity
}

func find(entries []entry, id uint32) (entry, bool) {
	i, ok := slices.BinarySearchFunc(entries, id, func(e entry, id uint32) int { return cmp.Compare(e.id, id) })
	if !ok {
		return entry{}, false
	}
	return entries[i], true
}

func isExported(name string) bool {
	r := []rune(name[:min(len(name), 4)])
	return len(r) > 0 && strings.ToUpper(string(r[0])) == string(r[0]) && strings.ToLower(string(r[0])) != string(r[0])
}
