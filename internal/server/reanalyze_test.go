package server

import (
	"context"
	"path/filepath"
	"testing"

	"go.lsp.dev/protocol"
)

// A comment added to a dependency moves its declarations and changes what the
// importer's analyzers report, but nothing the importer is checked against.
func TestReindex_DependencyCommentEdit_AnalyzesOpenImporterAgain(t *testing.T) {
	const src = "package m\n\nimport \"example.com/m/base\"\n\nfunc F() {\n\tbase.Old()\n}\n"
	s, log, root := newAnalysisServer(t, map[string]string{
		"a.go":         src,
		"base/base.go": "package base\n\n// Old does nothing.\nfunc Old() {}\n",
	})
	file := filepath.Join(root, "a.go")
	didOpenFile(t, s, file, src)
	log.await(t, file, "from the type-check", func(protocol.PublishDiagnosticsParams) bool { return true })
	waitAnalyzed(t, s)

	writeTempFile(t, filepath.Join(root, "base"), "base.go",
		"package base\n\n// Old does nothing.\n//\n// Deprecated: do nothing yourself.\nfunc Old() {}\n")
	if err := s.reindex(context.Background(), s.workspace(), s.idx.Load(), "example.com/m/base"); err != nil {
		t.Fatalf("reindex: %v", err)
	}

	log.await(t, file, "with the deprecation", hasSources("deprecated"))
}
