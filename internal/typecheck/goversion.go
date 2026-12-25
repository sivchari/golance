package typecheck

import (
	"go/token"
	"go/types"
)

// RecordGoVersion records on pkg, already checked, the Go version its module
// declares, which analyzers read to tell what the code may use. The check
// itself does not enforce the version, so type errors are unaffected. It
// must be called before pkg is shared between goroutines.
func RecordGoVersion(pkg *types.Package, version string) {
	conf := types.Config{GoVersion: version}
	// Checking no files only records the configuration on the package.
	_ = types.NewChecker(&conf, token.NewFileSet(), pkg, &types.Info{}).Files(nil)
}
