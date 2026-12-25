package server

import (
	"context"
	"path/filepath"
	"testing"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/graph"
)

// TestRevalidateGraph_GoVersionChangeRechecksOpenFiles covers editing the go
// line of go.mod, which changes what an open file may use but none of its
// content.
func TestRevalidateGraph_GoVersionChangeRechecksOpenFiles(t *testing.T) {
	const src = "package m\n\nfunc F() {\n\tfor range 10 {\n\t}\n}\n"
	s, log, root := newAnalysisServer(t, map[string]string{
		goModName: "module example.com/m\n\ngo 1.21\n",
		"a.go":    src,
	})
	file := filepath.Join(root, "a.go")
	didOpenFile(t, s, file, src)
	log.await(t, file, "with the version error", func(p protocol.PublishDiagnosticsParams) bool {
		return len(p.Diagnostics) == 1
	})
	waitAnalyzed(t, s)

	writeTempFile(t, root, goModName, "module example.com/m\n\ngo 1.22\n")
	s.revalidateGraph(graph.Options{Dir: root}, []string{"./..."})

	log.await(t, file, "without the version error", func(p protocol.PublishDiagnosticsParams) bool {
		return len(p.Diagnostics) == 0
	})
}

// TestEngineImporter_UnsavedDependencyHasModuleGoVersion covers the check of
// a dependency from its unsaved content, which is configured like any other.
func TestEngineImporter_UnsavedDependencyHasModuleGoVersion(t *testing.T) {
	const importer = "package b\n\nimport \"example.com/m/a\"\n\nvar _ = a.Added\n"
	const after = "package a\n\nconst Added = 1\n"
	s, log, root := newAnalysisServer(t, map[string]string{"a/a.go": "package a\n", "b/b.go": importer})
	aPath, bPath := filepath.Join(root, "a", "a.go"), filepath.Join(root, "b", "b.go")
	didOpenFile(t, s, aPath, "package a\n")
	didOpenFile(t, s, bPath, importer)
	didChangeFile(t, s, aPath, 2, after)
	log.await(t, bPath, "without errors", hasSources())

	cp, err := s.workspace().engine.Get(context.Background(), bPath)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	imports := cp.Package().Imports()
	if len(imports) != 1 || imports[0].GoVersion() != "go1.26" {
		t.Errorf("imports = %v, want a checked with go1.26", imports)
	}
}
