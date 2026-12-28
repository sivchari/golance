package server

import (
	"path/filepath"
	"testing"

	"go.lsp.dev/protocol"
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

// What the index recorded of a package holds the declarations of its
// dependencies as they were then, and is reused after one of them has changed.
func TestSession_UnsavedEditOfADependencyReachesThroughAnIndexedPackage(t *testing.T) {
	const dep = "package dep\n\ntype T struct{ Name string }\n"
	for _, tc := range []struct {
		name  string
		dep   string // where the dependency's file is
		files map[string]string
	}{
		{"replaced by a directory", "dep/dep.go", map[string]string{
			"go.mod":     "module example.com/app\n\ngo 1.26\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ./dep\n",
			"dep/go.mod": "module example.com/dep\n\ngo 1.26\n",
		}},
		{"vendored", "vendor/example.com/dep/dep.go", map[string]string{
			"go.mod":             "module example.com/app\n\ngo 1.26\n\nrequire example.com/dep v0.0.0\n",
			"vendor/modules.txt": "# example.com/dep v0.0.0\n## explicit; go 1.26\nexample.com/dep\n",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.files[tc.dep] = dep
			tc.files["lib/lib.go"] = "package lib\n\nimport \"example.com/dep\"\n\nfunc New() dep.T { return dep.T{} }\n"
			tc.files["main.go"] = "package main\n\nimport \"example.com/app/lib\"\n\nfunc main() { _ = lib.New().Name }\n"
			c, root := startModules(t, tc.files, []string{"."}, []string{"."})
			main := filepath.Join(root, "main.go")
			c.open(main)
			c.awaitClean(main)
			edited := filepath.Join(root, filepath.FromSlash(tc.dep))
			c.open(edited)

			c.change(edited, 2, "package dep\n\ntype T struct{ Title string }\n")
			c.awaitDiagnostic(main, "Name undefined")

			c.change(edited, 3, dep)
			c.awaitClean(main)

			// The same, written by something else than the editor.
			c.closeFile(edited)
			writeModuleFile(t, root, tc.dep, "package dep\n\ntype T struct{ Title string }\n")
			c.notify(protocol.MethodWorkspaceDidChangeWatchedFiles, watchedChange(edited, protocol.FileChangeTypeChanged))
			c.awaitDiagnostic(main, "Name undefined")
		})
	}
}
