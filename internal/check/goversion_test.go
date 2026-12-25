package check

import (
	"context"
	"go/build"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sivchari/golance/internal/analysis"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/typecheck"
)

// TestEngine_Get_GoVersion covers the module's Go version limiting what a
// package may use, and a change of it, which edits none of the package's
// files, being noticed.
func TestEngine_Get_GoVersion(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "a.go")
	for name, content := range map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.26\n",
		"a.go":   "package m\n\nfunc F() {\n\tfor range 10 {\n\t}\n}\n",
		"b.go":   "//go:build go1.22\n\npackage m\n\nfunc G() {\n\tfor range 10 {\n\t}\n}\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	var version atomic.Pointer[string]
	use := func(v string) { version.Store(&v) }
	use("go1.21")
	reader := overlay.New()
	e := New(NewGraphSource(snap, reader), reader, func(context.Context) types.ImporterFrom {
		return typecheck.NewImporter(token.NewFileSet(), nil, nil, typecheck.NewCache())
	}, Options{GoVersion: func(string) string { return *version.Load() }})
	t.Cleanup(func() { e.Stop() })

	diagnostics := func() []Diag {
		t.Helper()
		cp, err := e.Get(context.Background(), path)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		return Diagnostics(cp, reader)
	}

	diags := diagnostics()
	if len(diags) != 1 || diags[0].File != path || !strings.Contains(diags[0].Message, "requires go1.22 or later") {
		t.Fatalf("go1.21 diagnostics = %+v, want one in a.go: b.go's build constraint allows the range", diags)
	}
	if dirs := e.OutdatedGoVersions(); len(dirs) != 0 {
		t.Errorf("OutdatedGoVersions = %q before any change, want none", dirs)
	}

	use("go1.22")
	if dirs := e.OutdatedGoVersions(); !slices.Equal(dirs, []string{root}) {
		t.Errorf("OutdatedGoVersions = %q, want %q", dirs, root)
	}
	if diags := diagnostics(); len(diags) != 0 {
		t.Errorf("go1.22 diagnostics = %+v, want none", diags)
	}
	if dirs := e.OutdatedGoVersions(); len(dirs) != 0 {
		t.Errorf("OutdatedGoVersions = %q after the recheck, want none", dirs)
	}
}

// TestEngine_Get_StandardLibraryGoVersion covers the standard library, whose
// go.mod declares the toolchain's own version: checking it with that version
// reports nothing.
func TestEngine_Get_StandardLibraryGoVersion(t *testing.T) {
	dir, err := filepath.EvalSymlinks(filepath.Join(build.Default.GOROOT, "src", "unicode", "utf8"))
	if err != nil {
		t.Fatal(err)
	}
	snap, err := graph.Load(graph.Options{Dir: dir}, ".")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	var versions analysis.ModuleVersions
	if v := versions.GoVersion(dir); v == "" || v == "go1.16" {
		t.Fatalf("GoVersion(%s) = %q, want the version GOROOT/src/go.mod declares", dir, v)
	}
	reader := overlay.New()
	e := New(NewGraphSource(snap, reader), reader, func(context.Context) types.ImporterFrom {
		return typecheck.NewImporter(token.NewFileSet(), nil, nil, typecheck.NewCache())
	}, Options{GoVersion: versions.GoVersion})
	t.Cleanup(func() { e.Stop() })

	cp, err := e.Get(context.Background(), filepath.Join(dir, "utf8.go"))
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if diags := Diagnostics(cp, reader); len(diags) != 0 {
		t.Errorf("diagnostics = %+v, want none", diags)
	}
}
