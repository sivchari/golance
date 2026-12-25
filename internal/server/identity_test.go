package server

import (
	"path/filepath"
	"strings"
	"testing"
)

// identityModule passes a type of a package the nested module does not import
// itself from one root package to another.
var identityModule = map[string]string{
	"go.mod":      "module example.com/root\n\ngo 1.26\n",
	"a/a.go":      "package a\n\nimport \"log\"\n\n// Logger returns the default logger.\nfunc Logger() *log.Logger { return log.Default() }\n",
	"b/b.go":      identityB,
	"test/go.mod": "module example.com/root/test\n\ngo 1.26\n\nrequire example.com/root v0.0.0\n\nreplace example.com/root => ../\n",
	"test/use.go": "package test\n\nimport (\n\t\"example.com/root/a\"\n\t\"example.com/root/b\"\n)\n\n// Use hands a's logger to b.\nfunc Use() { b.Use(a.Logger()) }\n",
}

const identityB = "package b\n\nimport \"log\"\n\n// Use takes a logger.\nfunc Use(*log.Logger) {}\n"

// An edit of one root package must not give the types it shares with another
// a second identity.
func TestSession_NestedModule_AnEditKeepsTypeIdentity(t *testing.T) {
	c, root := startModules(t, identityModule, []string{".", "test"}, []string{"."})
	use := filepath.Join(root, "test", "use.go")
	b := filepath.Join(root, "b", "b.go")
	c.open(use)
	c.awaitClean(use)
	c.open(b)
	before := len(c.history(use))

	c.change(b, 2, strings.Replace(identityB, "// Use takes", "// Added is new.\nfunc Added() {}\n\n// Use takes", 1))

	awaitLoaded(t, "the check following the edit", func() bool { return len(c.history(use)) > before })
	if messages, _ := c.published(use); len(messages) != 0 {
		t.Errorf("use.go after editing b = %q, want none", messages)
	}
}
