package typecheck

import (
	"go/token"
	"go/types"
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
	declaring func(from, filename string) string
	importer  func() types.ImporterFrom

	mu       sync.Mutex
	answered map[types.Object]types.Object
}

// NewDeclarations returns the Declarations of pkg. declaring is as
// PathEncoder.Declaring. importer returns an importer decoding into what pkg
// was checked against; without one that can place what it decoded, every
// object is answered with itself.
func NewDeclarations(pkg *types.Package, declaring func(from, filename string) string, importer func() types.ImporterFrom) *Declarations {
	return &Declarations{pkg: pkg, declaring: declaring, importer: importer}
}

// Object returns the object declaring obj, obj itself unless it is such a
// member.
func (d *Declarations) Object(obj types.Object) types.Object {
	if obj == nil || !isMember(obj) || obj.Pkg() == d.pkg {
		return obj
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if declared, ok := d.answered[obj]; ok {
		return declared
	}
	declared := d.resolve(obj)
	if d.answered == nil {
		d.answered = make(map[types.Object]types.Object)
	}
	d.answered[obj] = declared
	return declared
}

// Position returns the file and line export data records for obj, an object
// of an imported package; it records no column. ok is false if obj is not one
// pkg was checked against, or has no position.
func (d *Declarations) Position(obj types.Object) (token.Position, bool) {
	if obj == nil || obj.Pkg() == nil || obj.Pkg() == d.pkg || !obj.Pos().IsValid() {
		return token.Position{}, false
	}
	dec, ok := d.importer().(decoder)
	if !ok || dec.FileSet() == nil || !dec.Decoded(obj.Pkg()) {
		return token.Position{}, false
	}
	return dec.FileSet().PositionFor(obj.Pos(), false), true
}

// resolve looks up the object declaring the member obj of another package.
func (d *Declarations) resolve(obj types.Object) types.Object {
	imp := d.importer()
	dec, ok := imp.(decoder)
	if !ok || dec.FileSet() == nil || !dec.Decoded(obj.Pkg()) {
		return obj
	}
	enc := &PathEncoder{Declaring: d.declaring, Import: func(path string) (*types.Package, error) {
		return imp.ImportFrom(path, "", 0)
	}}
	return enc.declared(obj, dec.FileSet())
}
