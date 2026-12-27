package depcheck

import (
	"context"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"testing"
)

// TestProvider_Package_ChecksCgoFiles pins that a file importing "C" is
// checked without preprocessing: a plain file may use what it declares, the
// shape of net on GOOS=linux, where cgo_unix.go uses the _C_* names of
// cgo_unix_cgo.go. Skipping the cgo file left net, and every importer of
// it, Incomplete. Hermetic, so it holds on every GOOS.
func TestProvider_Package_ChecksCgoFiles(t *testing.T) {
	meta := writeCgoFixture(t, "example.com/cgomix", map[string]string{
		"plain.go": "package cgomix\n\n// Plain uses a name only the cgo file declares.\nfunc Plain(n _Cint) int { return 1 }\n",
		"cgo.go":   "package cgomix\n\n/*\n#include <stdlib.h>\n*/\nimport \"C\"\n\ntype _Cint = C.int\n\n// FromCgo leans on cgo preprocessing this checker never runs.\nfunc FromCgo() { C.free(nil) }\n",
	})

	cp, err := NewProvider(meta, Options{}).Package(context.Background(), "example.com/cgomix")
	if err != nil {
		t.Fatalf("Package(cgomix): %v", err)
	}
	if cp.Incomplete() {
		t.Fatalf("Package(cgomix).Incomplete() = true, want false: FirstError=%q", cp.FirstError())
	}
	for _, name := range []string{"Plain", "FromCgo"} {
		if cp.Types().Scope().Lookup(name) == nil {
			t.Errorf("checked package lacks %q", name)
		}
	}
}

// TestProvider_Package_OnlyCgoFiles pins the all-cgo edge: the package
// checks like any other, with its declarations present.
func TestProvider_Package_OnlyCgoFiles(t *testing.T) {
	meta := writeCgoFixture(t, "example.com/onlycgo", map[string]string{
		"only.go": "package onlycgo\n\nimport \"C\"\n\nfunc F() { C.free(nil) }\n",
	})

	cp, err := NewProvider(meta, Options{}).Package(context.Background(), "example.com/onlycgo")
	if err != nil {
		t.Fatalf("Package(onlycgo): %v", err)
	}
	if cp.Incomplete() || cp.Types().Scope().Lookup("F") == nil {
		t.Errorf("Package(onlycgo): Incomplete=%v FirstError=%q F=%v, want a complete package declaring F",
			cp.Incomplete(), cp.FirstError(), cp.Types().Scope().Lookup("F"))
	}
}

// TestProvider_CgoTypeErrorsDoNotDegrade pins that the type errors C's
// invalid types cause leave a cgo package usable and persistable.
func TestProvider_CgoTypeErrorsDoNotDegrade(t *testing.T) {
	const pkgPath = "example.com/cgoconv"
	meta := writeCgoFixture(t, pkgPath, map[string]string{
		// Converting to a type defined from a C type does not type-check.
		"cgo.go": "package cgoconv\n\nimport \"C\"\n\n// Code is a fixture type.\ntype Code C.int\n\n// Busy is a fixture value.\nvar Busy = Code(5)\n",
	})
	p := NewProvider(meta, Options{})

	cp, err := p.Package(context.Background(), pkgPath)
	if err != nil {
		t.Fatalf("Package: %v", err)
	}
	if cp.Incomplete() {
		t.Errorf("Package.Incomplete() = true, want false: FirstError=%q", cp.FirstError())
	}
	_, firstErr, err := p.CheckDecls(context.Background(), pkgPath, token.NewFileSet(), &ctxImporter{p: p, ctx: context.Background()}, nil)
	if err != nil || firstErr != "" {
		t.Errorf("CheckDecls: firstErr=%q err=%v, want neither", firstErr, err)
	}
}

// TestProvider_Package_CgoUnresolvedImportIsIncomplete pins that ignoring a
// cgo package's type errors does not hide an import that failed to resolve.
func TestProvider_Package_CgoUnresolvedImportIsIncomplete(t *testing.T) {
	meta := writeCgoFixture(t, "example.com/cgomissing", map[string]string{
		"cgo.go": "package cgomissing\n\nimport \"C\"\n\nimport \"example.com/absent\"\n\n// V is a fixture value.\nvar V absent.T\n",
	})

	cp, err := NewProvider(meta, Options{}).Package(context.Background(), "example.com/cgomissing")
	if err != nil {
		t.Fatalf("Package: %v", err)
	}
	if !cp.Incomplete() {
		t.Error("Package.Incomplete() = false, want true: an import is unresolvable")
	}
}

// writeCgoFixture writes files as the sources of the single package pkgPath
// and returns metadata describing it, so cgo fixtures need no go.mod.
func writeCgoFixture(t *testing.T, pkgPath string, files map[string]string) cgoStubMetadata {
	t.Helper()
	dir := t.TempDir()
	paths := make([]string, 0, len(files))
	for name, src := range files {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		if _, err := parser.ParseFile(token.NewFileSet(), path, src, 0); err != nil {
			t.Fatalf("fixture %s does not parse: %v", name, err)
		}
		paths = append(paths, path)
	}
	return cgoStubMetadata{pkgPath: {dir: dir, goFiles: paths}}
}

// cgoStubMetadata is a minimal MetadataSource over literal file lists, so
// the cgo fixtures need no go.mod/graph.Load.
type cgoStubMetadata map[string]cgoStubPkg

type cgoStubPkg struct {
	dir     string
	goFiles []string
}

func (m cgoStubMetadata) Package(pkgPath string) (string, []string, []string, bool) {
	p, ok := m[pkgPath]
	if !ok {
		return "", nil, nil, false
	}
	return p.dir, p.goFiles, nil, true
}
