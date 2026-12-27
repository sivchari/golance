package index

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/sivchari/golance/internal/graph"
)

func TestTestFilesInPackage(t *testing.T) {
	const inPackage = "package a\n"
	tests := []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{"in-package test files, sorted", map[string]string{"a.go": inPackage, "z_test.go": inPackage, "b_test.go": inPackage}, []string{"b_test.go", "z_test.go"}},
		{"external test package", map[string]string{"a.go": inPackage, "a_test.go": "package a_test\n"}, nil},
		// Without the package's own file its name is unknown, and no test
		// file can be told to belong to it.
		{"unreadable package file", map[string]string{"a_test.go": inPackage}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range tt.files {
				writeTempFile(t, dir, name, []byte(content))
			}
			pkg := &graph.Package{Dir: dir, GoFiles: []string{filepath.Join(dir, "a.go")}}
			var got []string
			for _, path := range testFilesInPackage(pkg, readFileDisk) {
				got = append(got, filepath.Base(path))
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("testFilesInPackage() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsTestGoFile(t *testing.T) {
	cases := map[string]bool{
		"a_test.go":  true,
		"_a_test.go": false,
		".a_test.go": false,
		"a.go":       false,
		"a_test.txt": false,
	}
	for name, want := range cases {
		if got := isTestGoFile(name); got != want {
			t.Errorf("isTestGoFile(%q) = %v, want %v", name, got, want)
		}
	}
}
