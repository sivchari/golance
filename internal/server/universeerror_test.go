package server

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

const universeErrorMain = `package main

type E struct{}

func (E) Error() string { return "" }

type Other interface{ Error() string }

func use(err error) string {
	return err.Error()
}

func main() {}
`

// TestImplementation_UniverseError checks that implementation queries on the
// predeclared error and its method, which no package declares, list the
// types implementing it.
func TestImplementation_UniverseError(t *testing.T) {
	root := t.TempDir()
	writeModuleFile(t, root, "go.mod", "module example.com/p\n\ngo 1.26\n")
	file := writeModuleFile(t, root, "main.go", universeErrorMain)
	s := newTestServerAtRoot(t, root)
	openDoc(t, s, file, universeErrorMain)

	tests := []struct {
		label, before, name string
		want                []uint32
	}{
		{"method", "return err.", "Error", []uint32{4, 6}},
		{"type", "func use(err ", "error", []uint32{2, 6}},
	}
	for _, tt := range tests {
		t.Run(tt.label, func(t *testing.T) {
			line, col := lineColForByteOffset([]byte(universeErrorMain), strings.Index(universeErrorMain, tt.before+tt.name)+len(tt.before))
			result, err := s.handleImplementation(context.Background(), mustMarshal(t, &protocol.ImplementationParams{
				TextDocumentPositionParams: protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
					Position:     protocol.Position{Line: line - 1, Character: col - 1},
				},
			}))
			if err != nil {
				t.Fatalf("handleImplementation: %v", err)
			}
			var lines []uint32
			for _, loc := range implementationResultLocations(t, result) {
				if filepath.Base(loc.URI.FsPath()) == "main.go" {
					lines = append(lines, loc.Range.Start.Line)
				}
			}
			slices.Sort(lines)
			if !slices.Equal(lines, tt.want) {
				t.Errorf("lines = %v, want %v", lines, tt.want)
			}
		})
	}
}
