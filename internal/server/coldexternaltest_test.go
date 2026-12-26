package server

import (
	"context"
	"testing"
	"time"

	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/check"
)

// While the index is being built, an external test sees what export_test.go
// declares, also through a package that imports the one under test.
func TestCheckedFile_ExportTestSymbolsDuringIndexBuild(t *testing.T) {
	const external = "package p_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/et/p\"\n\t\"example.com/et/util\"\n)\n\nfunc TestP(t *testing.T) {\n\t_ = p.Hidden().Peek()\n\t_ = util.Make().Peek()\n}\n"
	s, paths := newAnsweringServerOver(t, map[string]string{
		goModName:          "module example.com/et\n\ngo 1.23\n",
		"p/p.go":           "package p\n\ntype T struct{ n int }\n\nfunc New() *T { return &T{} }\n",
		"p/export_test.go": "package p\n\nfunc (t *T) Peek() int { return t.n }\n\nvar Hidden = New\n",
		"p/p_test.go":      external,
		"util/util.go":     "package util\n\nimport \"example.com/et/p\"\n\nfunc Make() *p.T { return p.New() }\n",
	})
	file := paths["p/p_test.go"]
	openDoc(t, s, file, external)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cf := s.checkedFile(ctx, uri.File(file), identPositionIn(t, file, []byte(external), "Peek", 1))
	if !cf.ok {
		t.Fatal("checkedFile: no result")
	}
	if cf.cp.Partial() {
		t.Error("the check left imports to the index")
	}
	for _, d := range check.Diagnostics(cf.cp, s.overlay) {
		t.Errorf("unexpected diagnostic: %s: %s", d.File, d.Message)
	}
}
