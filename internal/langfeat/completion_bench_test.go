package langfeat_test

import (
	"context"
	"fmt"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/typecheck"
)

const (
	benchFiles        = 20
	benchDeclsPerFile = 50 // each a type, a method, a func, a var and a const
)

// writeLargePackage writes a module of one package declaring several
// thousand objects and returns its directory.
func writeLargePackage(b *testing.B) string {
	b.Helper()
	root := b.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
			b.Fatalf("write %s: %v", name, err)
		}
	}
	write("go.mod", "module example.com/large\n\ngo 1.26\n")
	for f := range benchFiles {
		var sb strings.Builder
		sb.WriteString("package large\n\n")
		for d := range benchDeclsPerFile {
			n := f*benchDeclsPerFile + d
			fmt.Fprintf(&sb, "type Record%d struct {\n\tName string\n\tCount int\n\tNext *Record%d\n}\n\n", n, n)
			fmt.Fprintf(&sb, "func (r *Record%d) Handle(n int) string { return r.Name }\n\n", n)
			fmt.Fprintf(&sb, "func NewRecord%d(name string) *Record%d { return &Record%d{Name: name} }\n\n", n, n, n)
			fmt.Fprintf(&sb, "var defaultRecord%d = NewRecord%d(%q)\n\n", n, n, "x")
			fmt.Fprintf(&sb, "const limit%d = %d\n\n", n, n)
		}
		write(fmt.Sprintf("f%d.go", f), sb.String())
	}
	var sb strings.Builder
	sb.WriteString("package large\n\ntype Wide struct {\n")
	for i := range 200 {
		fmt.Fprintf(&sb, "\tField%d *Record%d\n", i, i)
	}
	sb.WriteString("}\n")
	write("wide.go", sb.String())
	return root
}

// BenchmarkCompletion_LargePackage measures one completion request in a
// package of several thousand objects, reporting the 95th percentile.
func BenchmarkCompletion_LargePackage(b *testing.B) {
	root := writeLargePackage(b)
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		b.Fatalf("graph.Load: %v", err)
	}
	importer := func(context.Context) types.ImporterFrom {
		return typecheck.NewImporter(token.NewFileSet(), nil, nil, typecheck.NewCache())
	}

	cases := []struct{ name, body string }{
		{"statement", "\t<>\n"},
		{"prefix", "\tNewRec<>\n"},
		{"expected_type", "\tvar s string = <>\n\t_ = s\n"},
		{"selector", "\tw.Fie<>\n"},
		{"deep", "\tvar n int = w.<>\n\t_ = n\n"},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			src := "package large\n\nfunc scratch(w *Wide, name string) {\n\tcount := len(name)\n\t_ = count\n" + tc.body + "}\n"
			offset := strings.Index(src, cursorMarker)
			src = src[:offset] + src[offset+len(cursorMarker):]
			path := filepath.Join(root, "zz_scratch.go")
			reader := overlay.New()
			reader.DidOpen(&protocol.DidOpenTextDocumentParams{
				TextDocument: protocol.TextDocumentItem{URI: uri.File(path), Text: src},
			})
			engine := check.New(check.NewGraphSource(snap, reader), reader, importer, check.Options{})
			defer engine.Stop()
			cp, err := engine.Get(context.Background(), path)
			if err != nil {
				b.Fatalf("Get: %v", err)
			}
			opts := langfeat.CompletionOptions{Snippets: true, Placeholders: true, Postfix: true}

			var took []time.Duration
			for b.Loop() {
				start := time.Now()
				list, err := langfeat.CompletionWithOptions(context.Background(), cp, []byte(src), path, offset, opts)
				took = append(took, time.Since(start))
				if err != nil || len(list.Items) == 0 {
					b.Fatalf("completion: %d items, err %v", len(list.Items), err)
				}
			}
			slices.Sort(took)
			b.ReportMetric(float64(took[len(took)*95/100].Microseconds())/1000, "p95-ms")
		})
	}
}
