package check

import (
	"context"
	"go/types"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/overlay"
)

// TestEngine_Get_OpenDocumentsKeepTheirPackages asserts that a package the
// editor has a document of is not evicted to make room for another, up to
// Options.MaxOpen packages and Options.MaxOpenBytes of source: switching
// between open files must not check their packages again.
func TestEngine_Get_OpenDocumentsKeepTheirPackages(t *testing.T) {
	tests := []struct {
		name     string
		maxOpen  int
		maxBytes int
		want     int64
	}{
		{name: "both kept", maxOpen: 2, want: 2},
		{name: "more open packages than MaxOpen", maxOpen: 1, want: 3},
		{name: "more open source than MaxOpenBytes", maxOpen: 2, maxBytes: 1, want: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var checks int64
			hook := func(imp Importer) Importer {
				return func(ctx context.Context) types.ImporterFrom {
					atomic.AddInt64(&checks, 1)
					return imp(ctx)
				}
			}
			ov := overlay.New()
			e, root := newTestEngineWithImporterHook(t, ov, Options{MaxLRU: 1, MaxOpen: tt.maxOpen, MaxOpenBytes: tt.maxBytes}, hook)
			first := filepath.Join(root, "basic", "basic.go")
			second := filepath.Join(root, "lru", "pkg1", "pkg1.go")
			for _, path := range []string{first, second} {
				text, err := os.ReadFile(filepath.Clean(path))
				if err != nil {
					t.Fatalf("ReadFile: %v", err)
				}
				ov.DidOpen(&protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{URI: uri.File(path), Text: string(text)}})
			}

			for _, path := range []string{first, second, first} {
				if _, err := e.Get(context.Background(), path); err != nil {
					t.Fatalf("Get(%s): %v", path, err)
				}
			}

			if got := atomic.LoadInt64(&checks); got != tt.want {
				t.Errorf("checks = %d, want %d", got, tt.want)
			}
		})
	}
}
