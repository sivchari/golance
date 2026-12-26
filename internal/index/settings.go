package index

import "github.com/sivchari/golance/internal/typecheck"

// checkSettings is what checkOnePackage checks a unit under beyond its files
// and Go version.
type checkSettings struct {
	subject func() (typecheck.Subject, bool) // see subjectLoader
	arch    string                           // the GOARCH types are sized for
}
