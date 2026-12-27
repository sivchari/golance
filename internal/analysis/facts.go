package analysis

import (
	"bytes"
	"cmp"
	"encoding/gob"
	"fmt"
	"go/types"
	"reflect"
	"slices"

	goanalysis "golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/types/objectpath"

	"github.com/sivchari/golance/internal/typecheck"
)

// factKey identifies a fact of one package: object is empty for a package
// fact.
type factKey struct {
	object objectpath.Path
	typ    reflect.Type
}

// factSet holds the facts one package exports, addressed by object path so
// that they apply to the objects of any type-checker run.
type factSet struct {
	facts map[factKey]goanalysis.Fact
	types map[reflect.Type]bool
}

func newFactSet() *factSet {
	return &factSet{facts: make(map[factKey]goanalysis.Fact), types: make(map[reflect.Type]bool)}
}

func (s *factSet) add(k factKey, f goanalysis.Fact) {
	s.facts[k] = f
	s.types[k.typ] = true
}

// keys returns the set's keys in a deterministic order.
func (s *factSet) keys() []factKey {
	out := make([]factKey, 0, len(s.facts))
	for k := range s.facts {
		out = append(out, k)
	}
	slices.SortFunc(out, func(a, b factKey) int {
		return cmp.Or(cmp.Compare(a.object, b.object), cmp.Compare(a.typ.String(), b.typ.String()))
	})
	return out
}

type wireFact struct {
	Object string
	Fact   goanalysis.Fact
}

type wireFacts struct {
	// Key is the full content key, guarding against a collision of the
	// store's shorter one.
	Key   string
	Facts []wireFact
}

func (s *factSet) encode(key string) ([]byte, error) {
	w := wireFacts{Key: key}
	for _, k := range s.keys() {
		w.Facts = append(w.Facts, wireFact{Object: string(k.object), Fact: s.facts[k]})
	}
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(w); err != nil {
		return nil, fmt.Errorf("analysis: encode facts: %w", err)
	}
	return buf.Bytes(), nil
}

// decodeFacts returns the set encoded in blob. ok is false if blob is not
// the set stored under key.
func decodeFacts(blob []byte, key string) (*factSet, bool) {
	var w wireFacts
	if err := gob.NewDecoder(bytes.NewReader(blob)).Decode(&w); err != nil || w.Key != key {
		return nil, false
	}
	s := newFactSet()
	for _, f := range w.Facts {
		s.add(factKey{object: objectpath.Path(f.Object), typ: reflect.TypeOf(f.Fact)}, f.Fact)
	}
	return s, true
}

type objectFactKey struct {
	object types.Object
	typ    reflect.Type
}

// passFacts serves one package's analysis: the facts its analyzers export,
// and those of the packages it imports, resolved through deps.
type passFacts struct {
	pkg *types.Package
	// deps returns the facts of an imported package, nil if unavailable.
	deps    func(pkgPath string) *factSet
	objects map[objectFactKey]goanalysis.Fact
	own     map[reflect.Type]goanalysis.Fact
	paths   typecheck.PathEncoder
}

func newPassFacts(pkg *types.Package, deps func(string) *factSet) *passFacts {
	return &passFacts{
		pkg:     pkg,
		deps:    deps,
		objects: make(map[objectFactKey]goanalysis.Fact),
		own:     make(map[reflect.Type]goanalysis.Fact),
	}
}

// copyFact stores src, if any, into dst.
func copyFact(dst, src goanalysis.Fact) bool {
	if src == nil {
		return false
	}
	reflect.ValueOf(dst).Elem().Set(reflect.ValueOf(src).Elem())
	return true
}

func (p *passFacts) importObjectFact(obj types.Object, fact goanalysis.Fact) bool {
	if obj == nil || obj.Pkg() == nil {
		return false
	}
	typ := reflect.TypeOf(fact)
	if obj.Pkg() == p.pkg {
		return copyFact(fact, p.objects[objectFactKey{obj, typ}])
	}
	set := p.deps(obj.Pkg().Path())
	// The set is consulted first: computing an object path is the costly part.
	if set == nil || !set.types[typ] {
		return false
	}
	path, err := p.paths.For(obj)
	if err != nil {
		return false
	}
	return copyFact(fact, set.facts[factKey{path, typ}])
}

func (p *passFacts) importPackageFact(pkg *types.Package, fact goanalysis.Fact) bool {
	typ := reflect.TypeOf(fact)
	if pkg == p.pkg {
		return copyFact(fact, p.own[typ])
	}
	set := p.deps(pkg.Path())
	if set == nil {
		return false
	}
	return copyFact(fact, set.facts[factKey{typ: typ}])
}

func (p *passFacts) exportObjectFact(obj types.Object, fact goanalysis.Fact) {
	if obj.Pkg() != p.pkg {
		panic(fmt.Sprintf("analysis: fact exported for %v, which is not in %s", obj, p.pkg.Path()))
	}
	p.objects[objectFactKey{obj, reflect.TypeOf(fact)}] = fact
}

func (p *passFacts) exportPackageFact(fact goanalysis.Fact) {
	p.own[reflect.TypeOf(fact)] = fact
}

func factTypes(a *goanalysis.Analyzer) map[reflect.Type]bool {
	out := make(map[reflect.Type]bool, len(a.FactTypes))
	for _, f := range a.FactTypes {
		out[reflect.TypeOf(f)] = true
	}
	return out
}

// allObjectFacts returns the facts of a's types known for the analyzed
// package and its direct imports.
func (p *passFacts) allObjectFacts(a *goanalysis.Analyzer) []goanalysis.ObjectFact {
	want := factTypes(a)
	var out []goanalysis.ObjectFact
	for k, f := range p.objects {
		if want[k.typ] {
			out = append(out, goanalysis.ObjectFact{Object: k.object, Fact: f})
		}
	}
	slices.SortFunc(out, func(a, b goanalysis.ObjectFact) int { return cmp.Compare(a.Object.Pos(), b.Object.Pos()) })
	for _, imp := range p.pkg.Imports() {
		set := p.deps(imp.Path())
		if set == nil {
			continue
		}
		for _, k := range set.keys() {
			if k.object == "" || !want[k.typ] {
				continue
			}
			if obj, err := objectpath.Object(imp, k.object); err == nil {
				out = append(out, goanalysis.ObjectFact{Object: obj, Fact: set.facts[k]})
			}
		}
	}
	return out
}

func (p *passFacts) allPackageFacts(a *goanalysis.Analyzer) []goanalysis.PackageFact {
	want := factTypes(a)
	var out []goanalysis.PackageFact
	for typ, f := range p.own {
		if want[typ] {
			out = append(out, goanalysis.PackageFact{Package: p.pkg, Fact: f})
		}
	}
	for _, imp := range p.pkg.Imports() {
		set := p.deps(imp.Path())
		if set == nil {
			continue
		}
		for _, k := range set.keys() {
			if k.object == "" && want[k.typ] {
				out = append(out, goanalysis.PackageFact{Package: imp, Fact: set.facts[k]})
			}
		}
	}
	return out
}

// exported returns the facts other packages can observe: those of the
// package and of objects reachable from its API.
func (p *passFacts) exported() *factSet {
	s := newFactSet()
	for k, f := range p.objects {
		if path, err := p.paths.For(k.object); err == nil {
			s.add(factKey{path, k.typ}, f)
		}
	}
	for typ, f := range p.own {
		s.add(factKey{typ: typ}, f)
	}
	return s
}
