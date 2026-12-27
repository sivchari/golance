package server

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/index"
)

// chainModule writes a module in which d1 declares a type of c's and each of
// d2 to d8 one of its predecessor's, next to e, which imports none of them.
func chainModule(t *testing.T, root string) {
	t.Helper()
	files := map[string]string{
		"go.mod": "module example.com/chain\n\ngo 1.26\n",
		"c/c.go": "package c\n\ntype T struct{}\n",
		"e/e.go": "package e\n\ntype E struct{}\n",
		"m/m.go": chainUser,
	}
	prev, typ := "c", "c.T"
	for i := 1; i <= 8; i++ {
		name := fmt.Sprintf("d%d", i)
		files[name+"/d.go"] = fmt.Sprintf("package %s\n\nimport \"example.com/chain/%s\"\n\ntype U struct{ P %s }\n\nfunc New() U { return U{} }\n\nfunc Use(U) {}\n", name, prev, typ)
		prev, typ = name, name+".U"
	}
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		writeTempFile(t, filepath.Dir(path), filepath.Base(path), content)
	}
}

// chainUser passes values of one end of the chain to packages further down it.
const chainUser = `package m

import (
	"example.com/chain/c"
	"example.com/chain/d1"
	"example.com/chain/d3"
	"example.com/chain/d8"
	"example.com/chain/e"
)

func F() {
	v := d8.New()
	d8.Use(v)
	d3.Use(v.P.P.P.P.P)
	d1.Use(v.P.P.P.P.P.P.P)
	var _ c.T = v.P.P.P.P.P.P.P.P
	var _ e.E
}
`

// More packages than any engine keeps can import one without export data. Each
// is checked from source once, all see the same types, and nothing is kept once
// the export data is back.
func TestEngineImporter_WithheldExport_ChecksALongChainOnce(t *testing.T) {
	const pkgC = "example.com/chain/c"
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	chainModule(t, root)
	s, _ := newRootExportTestServerAt(t, root)
	withholdIndexedExport(t, s, pkgC)

	ws := s.workspace()
	// checkSource asks for the Go version of each directory it checks.
	checked := make(map[string]int)
	// The engine behind root imports only lists files here: a check by it,
	// which is what a root import reaching it takes, would panic.
	listing := check.New(ws.graphSrc, s.overlay, func(context.Context) types.ImporterFrom {
		panic("a root import reached the engine behind them")
	}, check.Options{})
	ei := &engineImporter{
		fallback:   listing,
		unsaved:    s.unsaved,
		depCache:   ws.depCache,
		graphSrc:   ws.graphSrc,
		rootExport: newRootExportSource(ws.graphSrc, s.overlay, s.idx.Load, RelativeIndexPaths(root)),
		goVersion: func(dir string) string {
			checked[filepath.Base(dir)]++
			return "go1.26"
		},
	}
	check := func() {
		t.Helper()
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "m.go", chainUser, 0)
		if err != nil {
			t.Fatalf("ParseFile: %v", err)
		}
		var errs []string
		conf := types.Config{
			Importer: ei.importer(context.Background()),
			Error:    func(err error) { errs = append(errs, err.Error()) },
		}
		_, _ = conf.Check("example.com/chain/m", fset, []*ast.File{file}, nil)
		if len(errs) != 0 {
			t.Errorf("type errors:\n%s", strings.Join(errs, "\n"))
		}
	}

	check()
	check()
	for _, dir := range []string{"c", "d1", "d2", "d3", "d4", "d5", "d6", "d7", "d8"} {
		if checked[dir] != 1 {
			t.Errorf("%s was checked from source %d times in two checks, want once", dir, checked[dir])
		}
	}
	if checked["e"] != 0 {
		t.Errorf("e, which imports nothing withheld, was checked from source %d times, want none", checked["e"])
	}

	writeTempFile(t, filepath.Join(root, "c"), "c.go", "package c\n\ntype T struct{ X int }\n")
	idx := s.idx.Load()
	opts := withSharedDepCAS(t, &index.Options{RelativePaths: RelativeIndexPaths(root)})
	stats, err := index.ReindexPackages(context.Background(), ws.snap, idx.db, idx.cas, []string{pkgC}, os.ReadFile, opts)
	if err != nil {
		t.Fatalf("ReindexPackages: %v", err)
	}
	ws.depCache.invalidate(stats.Changed)
	clear(checked)
	check()
	if len(checked) != 0 {
		t.Errorf("checked from source with nothing withheld: %v", checked)
	}
	if ei.sourced != nil {
		t.Error("the packages checked from source are kept with nothing withheld")
	}
}
