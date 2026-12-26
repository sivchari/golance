package typecheck

import (
	"go/ast"
	"go/types"
	"maps"
	"sync"
)

// Declarations answers which objects declare the fields and methods that a
// checked package reaches through another package's type, resolving each when
// first asked for it. It is safe for concurrent use.
//
// Only those objectpath cannot name where go/types found them are answered
// with another object, that of the declaring package.
type Declarations struct {
	pkg       *types.Package
	info      *types.Info
	declaring func(from, filename string) string
	importer  func() types.ImporterFrom

	mu       sync.Mutex
	answered map[types.Object]types.Object
	recorded *types.Info
}

// NewDeclarations returns the Declarations of pkg, checked into info.
// declaring is as PathEncoder.Declaring. importer returns an importer decoding
// into what pkg was checked against; without one that can place what it
// decoded, every object is answered with itself.
func NewDeclarations(pkg *types.Package, info *types.Info, declaring func(from, filename string) string, importer func() types.ImporterFrom) *Declarations {
	return &Declarations{pkg: pkg, info: info, declaring: declaring, importer: importer}
}

// Object returns the object declaring obj, obj itself unless it is such a
// member.
func (d *Declarations) Object(obj types.Object) types.Object {
	if !d.reached(obj) {
		return obj
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.resolver()(obj)
}

// Info returns the info of the package with every use of such a member recorded
// as the object declaring it. The result shares everything else with the info
// the package was checked into, which is left as it was.
func (d *Declarations) Info() *types.Info {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.recorded != nil {
		return d.recorded
	}
	var uses map[*ast.Ident]types.Object
	resolve := d.resolver()
	for id, obj := range d.info.Uses {
		if !d.reached(obj) {
			continue
		}
		declared := resolve(obj)
		if declared == obj {
			continue
		}
		if uses == nil {
			uses = maps.Clone(d.info.Uses)
		}
		uses[id] = declared
	}
	d.recorded = d.info
	if uses != nil {
		info := *d.info
		info.Uses = uses
		d.recorded = &info
	}
	return d.recorded
}

// reached reports whether obj is a struct field or an interface method of
// another package than the one checked.
func (d *Declarations) reached(obj types.Object) bool {
	return obj != nil && isMember(obj) && obj.Pkg() != d.pkg
}

// resolver returns the lookup of the declaring object of a reached member,
// which shares one importer among its calls. d.mu is held while it is used.
func (d *Declarations) resolver() func(obj types.Object) types.Object {
	var (
		enc *PathEncoder
		dec decoder
	)
	return func(obj types.Object) types.Object {
		if declared, ok := d.answered[obj]; ok {
			return declared
		}
		if enc == nil {
			imp := d.importer()
			dec, _ = imp.(decoder)
			enc = &PathEncoder{Declaring: d.declaring, Import: func(path string) (*types.Package, error) {
				return imp.ImportFrom(path, "", 0)
			}}
		}
		declared := obj
		if dec != nil && dec.FileSet() != nil && dec.Decoded(obj.Pkg()) {
			declared = enc.declared(obj, dec.FileSet())
		}
		if d.answered == nil {
			d.answered = make(map[types.Object]types.Object)
		}
		d.answered[obj] = declared
		return declared
	}
}
