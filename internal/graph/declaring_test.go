package graph

import (
	"path/filepath"
	"testing"
)

func TestSnapshot_DeclaringPath(t *testing.T) {
	root := t.TempDir()
	pkg := func(path string, imports ...string) *Package {
		return &Package{ImportPath: path, Dir: filepath.Join(root, path), Imports: imports}
	}
	s := &Snapshot{Packages: map[string]*Package{
		"main":  pkg("main", "mid"),
		"mid":   pkg("mid", "lib", "gone"),
		"lib":   pkg("lib"),
		"other": pkg("other"),
	}}
	for _, tt := range []struct{ name, from, dir, want string }{
		{"the package itself", "mid", "mid", "mid"},
		{"an import", "mid", "lib", "lib"},
		{"an import of an import", "main", "lib", "lib"},
		{"a package not imported", "main", "other", ""},
		{"an unknown package", "gone", "gone", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := s.DeclaringPath(tt.from, filepath.Join(root, tt.dir, "x.go")); got != tt.want {
				t.Errorf("DeclaringPath(%q) = %q, want %q", tt.from, got, tt.want)
			}
		})
	}
}
