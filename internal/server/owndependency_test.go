package server

import (
	"path/filepath"
	"testing"
)

// A dependency whose files belong to the session depending on it, as vendored
// ones do, is edited with no other session to tell that one.
func TestSession_UnsavedEditOfAnOwnDependencyReachesImporters(t *testing.T) {
	const dep = "package dep\n\n// Greet greets.\nfunc Greet(name string) string { return name }\n"
	c, root := startModules(t, map[string]string{
		"go.mod":                        "module example.com/app\n\ngo 1.26\n\nrequire example.com/dep v0.0.0\n",
		"vendor/modules.txt":            "# example.com/dep v0.0.0\n## explicit; go 1.26\nexample.com/dep\n",
		"vendor/example.com/dep/dep.go": dep,
		"main.go":                       "package main\n\nimport \"example.com/dep\"\n\nfunc main() { _ = dep.Greet(\"x\") }\n",
	}, []string{"."}, []string{"."})
	main := filepath.Join(root, "main.go")
	c.open(main)
	c.awaitClean(main)
	vendored := filepath.Join(root, "vendor", "example.com", "dep", "dep.go")
	c.open(vendored)

	c.change(vendored, 2, "package dep\n\n// Greet greets.\nfunc Greet(name int) string { return \"\" }\n")
	c.awaitDiagnostic(main, "as int value")

	c.change(vendored, 3, dep)
	c.awaitClean(main)
}
