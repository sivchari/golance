package server

import (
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
