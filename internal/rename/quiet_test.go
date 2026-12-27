package rename

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/graph"
)

// noExportData is an importer that has no package.
type noExportData struct{}

func (noExportData) Import(path string) (*types.Package, error) {
	return nil, errors.New("no export data for " + path)
}

func (i noExportData) ImportFrom(path, _ string, _ types.ImportMode) (*types.Package, error) {
	return i.Import(path)
}

// A package only excluded files import, such as one for another system, gives
// the built code no type to rely on, and checking every dependent could not
// read it either.
func TestDependenciesRely_UnimportablePackage(t *testing.T) {
	const importing = "package b\n\nimport _ \"example.org/elsewhere\"\n"
	for _, tt := range []struct {
		name  string
		files map[string]string
		want  bool
	}{
		{name: "only an excluded file imports it", files: map[string]string{"b/excluded.go": "//go:build never\n\n" + importing}},
		{name: "a built file imports it", files: map[string]string{"b/built.go": importing}, want: true},
		{
			name:  "both import it",
			files: map[string]string{"b/excluded.go": "//go:build never\n\n" + importing, "b/built.go": importing},
			want:  true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatalf("EvalSymlinks: %v", err)
			}
			files := map[string]string{
				"go.mod": "module example.com/q\n\ngo 1.26\n",
				"a/a.go": "package a\n\ntype T struct{ Field int }\n",
				"b/b.go": "package b\n\nimport \"example.com/q/a\"\n\nfunc Read(t a.T) int { return t.Field }\n",
			}
			for name, content := range tt.files {
				files[name] = content
			}
			for name, content := range files {
				path := filepath.Join(root, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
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
			src := &Source{Snapshot: snap, ReadFile: os.ReadFile, Importer: noExportData{}}
			a := &Analysis{src: src, ws: scan(src)}
			search := &typeSearch{names: []string{"Field", "Renamed"}, structs: map[string]bool{}, seen: map[types.Type]bool{}}

			if got := a.dependenciesRely([]string{"example.com/q/a"}, search); got != tt.want {
				t.Errorf("dependenciesRely = %v, want %v", got, tt.want)
			}
		})
	}
}

// The keys that reach a promoted field type-check only since Go 1.27; a key
// of a struct with a deeper member of the new name is found the same way.
func TestClashingKey_MemberOfTheNewName(t *testing.T) {
	const src = `package p

type U struct{ Next int }

type Embedding struct {
	Old int
	U
}

type Alone struct{ Old int }

var _ = Embedding{Old: 1}

var _ = []*Alone{{Old: 1}}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{Types: make(map[ast.Expr]types.TypeAndValue)}
	pkg, err := (&types.Config{}).Check("p", fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		literal string
		want    bool
	}{
		{literal: "Embedding{Old", want: true},
		{literal: "{{Old", want: false},
	} {
		offsets := map[int]bool{strings.Index(src, tt.literal) + len(tt.literal) - len("Old"): true}
		if got := clashingKey(fset, file, info, pkg, offsets, "Next"); got != tt.want {
			t.Errorf("clashingKey(%q) = %v, want %v", tt.literal, got, tt.want)
		}
	}
}
