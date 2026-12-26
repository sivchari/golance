package typecheck

import "go/types"

// Complete returns pkg holding everything its export data declares. A package
// the checked one reaches only through another's types holds just what those
// refer to, which is too little for a caller that lists what it declares.
//
// The result is pkg itself, filled in place so that its objects keep their
// identity, and pkg as it is if it cannot be filled.
func (d *Declarations) Complete(pkg *types.Package) *types.Package {
	var complete bool
	ReadScopes(func() { complete = pkg.Complete() })
	if complete {
		return pkg
	}
	imp := d.importer()
	// Another set of packages would answer with another pkg.
	if dec, ok := imp.(decoder); !ok || !dec.Decoded(pkg) {
		return pkg
	}
	filled, err := imp.ImportFrom(pkg.Path(), "", 0)
	if err != nil || filled != pkg {
		return pkg
	}
	return filled
}
