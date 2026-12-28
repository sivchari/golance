package server

import (
	"path/filepath"
	"slices"
	"testing"
)

// nocgoModule declares Token with and without cgo, each on what only that
// build of a dependency has.
var nocgoModule = map[string]string{
	"go.mod": "module example.com/app\n\ngo 1.25\n",

	"dep/dep_cgo.go":   "//go:build cgo\n\npackage dep\n\nfunc Native() string { return \"native\" }\n",
	"dep/dep_nocgo.go": "//go:build !cgo\n\npackage dep\n\nfunc Fallback() string { return \"fallback\" }\n",

	"auth/auth.go":   "package auth\n\ntype Provider interface{ «iface»Token() string }\n",
	"auth/cgo.go":    "//go:build cgo\n\npackage auth\n\nimport \"example.com/app/dep\"\n\ntype native struct{}\n\nfunc (native) Token() string { return dep.Native() }\n\nfunc New() Provider { return native{} }\n",
	"auth/no_cgo.go": "//go:build !cgo\n\npackage auth\n\nimport \"example.com/app/dep\"\n\ntype fallback struct{}\n\nfunc (fallback) «nocgo»Token() string { return dep.Fallback() }\n\nfunc New() Provider { return fallback{} }\n",

	"main.go": "package main\n\nimport \"example.com/app/auth\"\n\nfunc main() { println(auth.New().Token()) }\n",
}

// TestRename_WithoutCgo renames an interface method that a file built only
// without cgo implements, and checks that file when renaming from it.
func TestRename_WithoutCgo(t *testing.T) {
	t.Setenv("CGO_ENABLED", "1")
	module, marks := renameMarks(nocgoModule)
	s, paths := newIndexedServerOver(t, module)
	root := filepath.Dir(paths[goModName])

	edit, err := renameAt(t, s, paths[marks["iface"].file], marks["iface"].pos, "Secret")
	if err != nil || edit == nil {
		t.Fatalf("rename of the interface's method = %v, %v; want edits", edit, err)
	}
	want := []string{"auth/auth.go:3", "auth/cgo.go:9", "auth/no_cgo.go:9", "main.go:5"}
	if got := editedLines(t, root, edit); !slices.Equal(got, want) {
		t.Errorf("edits at %v, want %v", got, want)
	}

	edit, err = renameAt(t, s, paths[marks["nocgo"].file], marks["nocgo"].pos, "Secret")
	checkRefused(t, edit, err, "no longer assignable to interface Provider")
}
