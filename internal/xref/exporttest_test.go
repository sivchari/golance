package xref

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/store"
)

// exportTestFixture has the export_test.go idiom, and util, which imports p
// and so must be seen, from p's external test, built against p with its test
// files.
var exportTestFixture = map[string]string{
	"go.mod": "module example.com/et\n\ngo 1.23\n",
	"p/p.go": `package p

type T struct{ n int }

func New() *T { return &T{} }
`,
	"p/export_test.go": `package p

func (t *T) Peek() int { return t.n }

var Hidden = New
`,
	"p/p_test.go": `package p_test

import (
	"testing"

	"example.com/et/p"
	"example.com/et/util"
)

func TestP(t *testing.T) {
	_ = p.Hidden().Peek()
	_ = util.Make().Peek()
}
`,
	"util/util.go": `package util

import "example.com/et/p"

func Make() *p.T { return p.New() }
`,
}

func TestReferences_ExportTestSymbols(t *testing.T) {
	root := writeFixture(t, exportTestFixture)
	r, _ := newResolverForDir(t, root)
	export := filepath.Join(root, "p", "export_test.go")

	tests := []struct {
		ident string
		want  []string
	}{
		{"Peek", []string{"p/export_test.go:3", "p/p_test.go:11", "p/p_test.go:12"}},
		{"Hidden", []string{"p/export_test.go:5", "p/p_test.go:11"}},
	}
	for _, tt := range tests {
		t.Run(tt.ident, func(t *testing.T) {
			line, col := identOccurrence(t, export, tt.ident)
			locs, err := r.References(context.Background(), export, line, col, true)
			if err != nil {
				t.Fatalf("References: %v", err)
			}
			assertStrings(t, locationStrings(root, locs), tt.want)
		})
	}

	use := filepath.Join(root, "p", "p_test.go")
	line, col := identOccurrence(t, use, "Hidden")
	locs, err := r.Definition(context.Background(), use, line, col)
	if err != nil {
		t.Fatalf("Definition: %v", err)
	}
	assertStrings(t, locationStrings(root, locs), []string{"p/export_test.go:5"})
}

// An edit to export_test.go changes what the external test sees without
// changing any export data.
func TestReferences_ExportTestSymbolAddedLater(t *testing.T) {
	root := writeFixture(t, map[string]string{
		"go.mod":           "module example.com/later\n\ngo 1.23\n",
		"p/p.go":           "package p\n\nfunc New() int { return 0 }\n",
		"p/export_test.go": "package p\n",
		"p/p_test.go":      "package p_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/later/p\"\n)\n\nfunc TestP(t *testing.T) { _ = p.Added }\n",
	})
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	db, err := store.Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cas, err := store.OpenCAS(filepath.Join(t.TempDir(), "cas"))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	ctx := context.Background()
	if _, err := index.Build(ctx, snap, db, cas, &index.Options{}); err != nil {
		t.Fatalf("index.Build: %v", err)
	}

	export := filepath.Join(root, "p", "export_test.go")
	if err := os.WriteFile(export, []byte("package p\n\nvar Added = New\n"), 0o600); err != nil {
		t.Fatalf("write %s: %v", export, err)
	}
	if _, err := index.ReindexPackages(ctx, snap, db, cas, []string{"example.com/later/p"}, os.ReadFile, &index.Options{}); err != nil {
		t.Fatalf("index.Reindex: %v", err)
	}

	line, col := identOccurrence(t, export, "Added")
	locs, err := New(db, cas, snap, false).References(ctx, export, line, col, true)
	if err != nil {
		t.Fatalf("References: %v", err)
	}
	assertStrings(t, locationStrings(root, locs), []string{"p/export_test.go:3", "p/p_test.go:9"})
}
