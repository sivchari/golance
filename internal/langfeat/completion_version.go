package langfeat

import (
	"go/types"
	"go/version"
	"strconv"
	"strings"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/stdversion"
	"github.com/sivchari/golance/internal/typecheck"
)

// FileGoMinor returns the minor version of the Go 1 release the language of
// file in cp is limited to, or 0 if it is not limited.
func FileGoMinor(cp *check.CheckedPackage, file string) int {
	declared := cp.Package().GoVersion()
	// A build constraint of the file overrides the module's version.
	if f, _, err := astFileByName(cp, file); err == nil && f.GoVersion != "" {
		declared = f.GoVersion
	}
	_, minor, _ := strings.Cut(version.Lang(declared), ".")
	n, err := strconv.Atoi(minor)
	if err != nil {
		return 0
	}
	return n
}

// tooNew reports whether obj is of the standard library and was added after
// the Go version of the file being completed.
func (c *completer) tooNew(obj types.Object) bool {
	pkg := obj.Pkg()
	if pkg == nil || pkg == c.pkg || c.goMinor == 0 {
		return false
	}
	newer, ok := c.newer[pkg]
	if !ok {
		newer = newerObjects(pkg, c.goMinor)
		if c.newer == nil {
			c.newer = map[*types.Package]map[types.Object]bool{}
		}
		c.newer[pkg] = newer
	}
	switch o := obj.(type) {
	case *types.Func:
		obj = o.Origin()
	case *types.Var:
		obj = o.Origin()
	}
	return newer[obj]
}

// newerObjects returns the objects of pkg added after the Go 1 release minor.
func newerObjects(pkg *types.Package, minor int) map[types.Object]bool {
	objects := map[types.Object]bool{}
	names := stdversion.Newer(pkg.Path(), minor)
	// pkg may be one the check did not import itself, and still being filled.
	typecheck.ReadScopes(func() {
		for _, name := range names {
			typeName, member, isMember := strings.Cut(name, ".")
			obj := pkg.Scope().Lookup(typeName)
			if isMember && obj != nil {
				obj, _, _ = types.LookupFieldOrMethod(obj.Type(), true, pkg, member)
			}
			if obj != nil {
				objects[obj] = true
			}
		}
	})
	return objects
}
