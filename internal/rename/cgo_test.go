package rename

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/sivchari/golance/internal/graph"
)

// cgoGraph is a source of packages of one file each, read from files.
func cgoGraph(files map[string]string) *Source {
	pkg := func(file string, imports ...string) *graph.Package {
		return &graph.Package{Dir: file[:len(file)-len("/x.go")], GoFiles: []string{file}, Imports: imports}
	}
	files["/go/src/runtime/x.go"] = "package runtime\n"
	files["/go/src/net/x.go"] = "package net\n\nimport \"C\"\n"
	files["/m/pure/x.go"] = "package pure\n"
	files["/m/binding/x.go"] = "package binding\n\nimport \"C\"\n"
	files["/m/wrapper/x.go"] = "package wrapper\n\nimport \"m/binding\"\n"
	return &Source{
		Snapshot: &graph.Snapshot{Packages: map[string]*graph.Package{
			"runtime":   pkg("/go/src/runtime/x.go"),
			"net":       pkg("/go/src/net/x.go"),
			"m/pure":    pkg("/m/pure/x.go"),
			"m/binding": pkg("/m/binding/x.go"),
			"m/wrapper": pkg("/m/wrapper/x.go", "m/binding"),
		}},
		ReadFile: func(path string) ([]byte, error) {
			text, ok := files[path]
			if !ok {
				return nil, fs.ErrNotExist
			}
			return []byte(text), nil
		},
	}
}

// importing is a file that imports paths.
func importing(t *testing.T, paths ...string) []*ast.File {
	t.Helper()
	src := "package p\n"
	for _, path := range paths {
		src += "import " + strconv.Quote(path) + "\n"
	}
	f, err := parser.ParseFile(token.NewFileSet(), "p.go", src, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	return []*ast.File{f}
}

func TestSeesC_Imports(t *testing.T) {
	for _, tt := range []struct {
		name    string
		imports []string
		want    bool
	}{
		{name: "nothing"},
		{name: "unsafe", imports: []string{"unsafe"}},
		{name: "a package without cgo", imports: []string{"m/pure"}},
		{name: "a standard package with cgo", imports: []string{"net"}},
		{name: "C", imports: []string{"C"}, want: true},
		{name: "a package with cgo", imports: []string{"m/binding"}, want: true},
		{name: "a package importing one with cgo", imports: []string{"m/pure", "m/wrapper"}, want: true},
		{name: "an unknown package", imports: []string{"m/gone"}, want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := seesC(cgoGraph(map[string]string{}), importing(t, tt.imports...)); got != tt.want {
				t.Errorf("seesC = %t, want %t", got, tt.want)
			}
		})
	}
}

// TestSeesC_LoadedGraph pins that a graph as the go command gives it lists
// the files that import "C", and none of its imports says so.
func TestSeesC_LoadedGraph(t *testing.T) {
	t.Setenv("CGO_ENABLED", "1")
	root := t.TempDir()
	for name, content := range map[string]string{
		"go.mod":       "module example.com/g\n\ngo 1.26\n",
		"binding/b.go": "package binding\n\nimport \"C\"\n\nconst N = 1\n",
		"wrapper/w.go": "package wrapper\n\nimport \"example.com/g/binding\"\n\nconst N = binding.N\n",
		"plain/p.go":   "package plain\n",
	} {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("mkdir for %s: %v", name, err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}

	for path, want := range map[string]bool{"example.com/g/plain": false, "example.com/g/binding": true, "example.com/g/wrapper": true} {
		src := &Source{Snapshot: snap, ReadFile: os.ReadFile}
		if got := seesC(src, importing(t, path)); got != want {
			t.Errorf("seesC of a file importing %s = %t, want %t", path, got, want)
		}
	}
}

func TestSeesC_OpenFileChanged(t *testing.T) {
	files := map[string]string{}
	src := cgoGraph(files)
	if seesC(src, importing(t, "m/pure")) {
		t.Fatal("seesC = true for a package without cgo")
	}
	files["/m/pure/x.go"] = "package pure\n\nimport \"C\"\n"
	src.OpenFiles = []string{"/m/pure/x.go"}
	if !seesC(src, importing(t, "m/pure")) {
		t.Error("seesC = false after an open file started to import C")
	}
}
