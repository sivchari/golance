package check

import (
	"context"
	"go/types"
)

// retainingImporter is implemented by an importer holding a set of packages of
// its own, which the importer newImporter returns later need not hold.
type retainingImporter interface {
	// Retained returns a source of importers over that same set, for use after
	// the check.
	Retained() func() types.ImporterFrom
}

// declarationsImporter returns the importers through which what a package
// checked through imp reaches in other packages is resolved: they must hold the
// packages the check was given, or a member has no declaration to be found.
func (e *Engine) declarationsImporter(imp types.ImporterFrom) func() types.ImporterFrom {
	if r, ok := imp.(retainingImporter); ok {
		return r.Retained()
	}
	return func() types.ImporterFrom { return e.newImporter(context.Background()) }
}
