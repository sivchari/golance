package langfeat

import (
	"go/version"
	"strconv"
	"strings"

	"github.com/sivchari/golance/internal/check"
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
