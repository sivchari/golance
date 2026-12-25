package check

import (
	"context"
	"fmt"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/depexport"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/typecheck"
)

// benchFuncsPerFile sizes each generated file of BenchmarkEngine_EditToResult
// to roughly 200 lines.
const benchFuncsPerFile = 20

// writeBenchModule writes a one-package module of files source files into a
// temporary directory and returns its root and the files' paths.
func writeBenchModule(b *testing.B, files int) (root string, paths []string) {
	b.Helper()
	root = b.TempDir()
	write := func(name, text string) string {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			b.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			b.Fatalf("write %s: %v", path, err)
		}
		return path
	}
	write("go.mod", "module example.com/bench\n\ngo 1.26\n")
	for i := range files {
		var sb strings.Builder
		sb.WriteString("package pkg\n\nimport (\n\t\"errors\"\n\t\"fmt\"\n\t\"strings\"\n)\n")
		for j := range benchFuncsPerFile {
			fmt.Fprintf(&sb, `
// F%[1]d_%[2]d formats in.
func F%[1]d_%[2]d(in []string) (string, error) {
	if len(in) == 0 {
		return "", errors.New("empty")
	}
	out := strings.Join(in, ",")
	return fmt.Sprintf("%%s:%%d", out, len(in)), nil
}
`, i, j)
		}
		paths = append(paths, write(fmt.Sprintf("pkg/f%03d.go", i), sb.String()))
	}
	return root, paths
}

// BenchmarkEngine_EditToResult measures one editor keystroke end to end at
// the engine level: overlay change, Invalidate, and the OnResult call that
// reflects it.
func BenchmarkEngine_EditToResult(b *testing.B) {
	for _, files := range []int{3, 30} {
		b.Run(fmt.Sprintf("files=%d", files), func(b *testing.B) {
			root, paths := writeBenchModule(b, files)
			snap, err := graph.Load(graph.Options{Dir: root}, "./...")
			if err != nil {
				b.Fatalf("graph.Load: %v", err)
			}
			ov := overlay.New()
			depFset := token.NewFileSet()
			depCache := typecheck.NewCache()
			depMeta := depcheck.NewGraphMetadataSource(snap)
			depExp := depexport.NewCache(nil, depMeta, depcheck.NewProvider(depMeta, depcheck.Options{}), depexport.Options{})
			imp := Importer(func(context.Context) types.ImporterFrom {
				return typecheck.NewImporter(depFset, nil, depExp, depCache)
			})
			results := make(chan *Result, 16)
			e := New(NewGraphSource(snap, ov), ov, imp, Options{OnResult: func(r *Result) { results <- r }})
			b.Cleanup(func() {
				e.Stop()
				e.Wait()
			})

			path := paths[0]
			text, err := os.ReadFile(filepath.Clean(path))
			if err != nil {
				b.Fatalf("read: %v", err)
			}
			ov.DidOpen(&protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{URI: uri.File(path), LanguageID: "go", Version: 1, Text: string(text)}})
			if _, err := e.Get(context.Background(), path); err != nil {
				b.Fatalf("Get: %v", err)
			}
			<-results

			version := int32(1)
			for b.Loop() {
				version++
				edited := fmt.Sprintf("%s\nvar edit%d = %d\n", text, version, version)
				if err := ov.DidChange(&protocol.DidChangeTextDocumentParams{
					TextDocument: protocol.VersionedTextDocumentIdentifier{
						TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: uri.File(path)},
						Version:                version,
					},
					ContentChanges: []protocol.TextDocumentContentChangeEvent{&protocol.TextDocumentContentChangeWholeDocument{Text: edited}},
				}); err != nil {
					b.Fatalf("DidChange: %v", err)
				}
				e.Invalidate(filepath.Dir(path))
				<-results
			}
		})
	}
}
