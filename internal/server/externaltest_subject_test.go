package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/check"
)

// An external test sees what export_test.go declares, also through a package
// that imports the one under test.
func TestCheckedFile_ExportTestSymbols(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir: %v", err)
	}
	writeModuleFile(t, root, "go.mod", "module example.com/et\n\ngo 1.23\n")
	writeModuleFile(t, root, "p/p.go", "package p\n\ntype T struct{ n int }\n\nfunc New() *T { return &T{} }\n")
	writeModuleFile(t, root, "p/export_test.go", "package p\n\nfunc (t *T) Peek() int { return t.n }\n\nvar Hidden = New\n")
	writeModuleFile(t, root, "p/p_test.go", "package p_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/et/p\"\n\t\"example.com/et/util\"\n)\n\nfunc TestP(t *testing.T) {\n\t_ = p.Hidden().Peek()\n\t_ = util.Make().Peek()\n}\n")
	writeModuleFile(t, root, "util/util.go", "package util\n\nimport \"example.com/et/p\"\n\nfunc Make() *p.T { return p.New() }\n")
	s := newTestServerAtRoot(t, root)

	file := filepath.Join(root, "p", "p_test.go")
	data, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	cf := s.checkedFile(context.Background(), uri.File(file), identPositionIn(t, file, data, "Peek", 1))
	if !cf.ok {
		t.Fatal("checkedFile: no result")
	}
	for _, d := range check.Diagnostics(cf.cp, s.overlay) {
		t.Errorf("unexpected diagnostic: %s: %s", filepath.Base(d.File), d.Message)
	}
}
