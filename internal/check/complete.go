package check

import "go/types"

// Complete returns pkg, a package the check knows of, holding everything it
// declares, see typecheck.Declarations.Complete. Ask it before listing the
// scope of a package the file may not import.
func (cp *CheckedPackage) Complete(pkg *types.Package) *types.Package {
	if cp.declared == nil {
		return pkg
	}
	return cp.declared.Complete(pkg)
}
