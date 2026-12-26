package server

import (
	"path/filepath"
	"testing"
)

const unsavedX = "package x\n\n// F is what y uses.\nfunc F() int { return 0 }\n"

// unsavedNestedModules has two packages of a nested module, one using the
// other.
var unsavedNestedModules = map[string]string{
	"go.mod":      "module example.com/root\n\ngo 1.26\n",
	"r/r.go":      "package r\n",
	"test/go.mod": "module example.com/root/test\n\ngo 1.26\n",
	"test/x/x.go": unsavedX,
	"test/y/y.go": "package y\n\nimport \"example.com/root/test/x\"\n\n// G uses F as an int.\nfunc G() int { return x.F() }\n",
}

// The session of a module opened alongside another must check importers
// against unsaved declarations as the first session does.
func TestSession_NestedModule_AnUnsavedAPIChangeReachesImporters(t *testing.T) {
	c, root := startModules(t, unsavedNestedModules, []string{".", "test"}, []string{"."})
	y := filepath.Join(root, "test", "y", "y.go")
	x := filepath.Join(root, "test", "x", "x.go")
	c.open(y)
	c.awaitClean(y)
	c.open(x)

	c.change(x, 2, "package x\n\n// F is what y uses.\nfunc F() string { return \"\" }\n")

	awaitLoaded(t, "the error the unsaved edit causes in y", func() bool {
		messages, ok := c.published(y)
		return ok && len(messages) == 1
	})
}
