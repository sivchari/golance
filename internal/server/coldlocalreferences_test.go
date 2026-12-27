package server

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/store"
)

var localsModule = map[string]string{
	goModName: "module example.com/m\n\ngo 1.26\n",
	"p/p.go": `package p

import "strings"

type Number interface{ ~int | ~float64 }

func Sum[Elem Number](values []Elem) (total Elem) {
	for _, value := range values {
		total += value
	}
	return
}

func Walk(x any, words []string) (out string, err error) {
	const sep = ", "
	type pair struct{ key, value string }
	var pairs []pair
loop:
	for i, w := range words {
		switch kind := x.(type) {
		case int:
			_ = kind
		case string:
			out = kind + w
		default:
			_ = kind
		}
		if i > 3 {
			break loop
		}
		add := func(s string) {
			pairs = append(pairs, pair{key: s, value: w})
		}
		add(sep)
	}
	for _, found := range pairs {
		out = strings.Join([]string{out, found.key, found.value}, sep)
	}
	return out, err
}

type Box[Item any] struct{ held Item }

func (box *Box[Other]) Put(item Other) { box.held = item }

func Embed() {
	type inner struct{}
	type outer struct{ inner }
	var holder outer
	_ = holder.inner
	_, _ = holder, inner{}
	goto done
done:
}

var hook = func(n int) int { doubled := n * 2; return doubled }

type Callback func(code int) error

type Shape interface{ Area(scale int) int }
`,
	"p/p_test.go": `package p

import "testing"

func TestSum(t *testing.T) {
	got := Sum([]int{1})
	if got != 1 {
		t.Fatal(got)
	}
}
`,
	"p/x_test.go": `package p_test

import (
	"testing"

	"example.com/m/p"
)

func TestSumOutside(t *testing.T) {
	sum := p.Sum([]float64{1})
	if sum != 1 {
		t.Fatal(sum)
	}
}
`,
}

// coldQuery is a references request answered ahead of the index.
type coldQuery struct {
	file        string
	id          identifier
	includeDecl bool
	cold        protocol.LocationSlice
}

// askEveryIdentifier opens the files of module and asks for the references at
// each of their identifiers, returning what was answered ahead of the index.
func askEveryIdentifier(ctx context.Context, t *testing.T, s *Server, paths, module map[string]string) []coldQuery {
	t.Helper()
	var queries []coldQuery
	for _, name := range slices.Sorted(maps.Keys(module)) {
		if name == goModName {
			continue
		}
		path := paths[name]
		text, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		openDoc(t, s, path, string(text))
		for _, id := range identifiers(t, path, string(text)) {
			for _, includeDecl := range []bool{true, false} {
				locs, ok := s.coldReferences(ctx, uri.File(path), id.pos, includeDecl)
				if ok {
					queries = append(queries, coldQuery{file: path, id: id, includeDecl: includeDecl, cold: s.toLSPLocations(ctx, locs)})
				}
			}
		}
	}
	return queries
}

// indexWorkspace builds the index of s's workspace and opens it.
func indexWorkspace(t *testing.T, s *Server) {
	t.Helper()
	root := s.workspace().root
	dbPath := indexDBFile(root)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		t.Fatalf("mkdir index dir: %v", err)
	}
	cas, err := store.OpenCAS(casDir(root))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	buildTestIndexDB(t, s.workspace().snap, dbPath, cas)
	if s.openIndexAfterBuild(context.Background(), dbPath, nil, "", 0) {
		t.Fatal("openIndexAfterBuild locked = true, want false")
	}
	t.Cleanup(func() { _ = s.idx.Load().db.Close() })
}

// While the index is being built, references to what a function declares are
// answered from its file, and every answer given ahead of the index, at any
// identifier, is the index's.
func TestReferences_DuringIndexBuild_AgreeWithTheIndex(t *testing.T) {
	s, paths := newAnsweringServerOver(t, localsModule)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	queries := askEveryIdentifier(ctx, t, s, paths, localsModule)
	answered := map[string]bool{}
	for _, q := range queries {
		answered[q.id.name] = true
	}
	locals := []string{
		"Elem", "values", "total", "value", "x", "words", "out", "err", "sep", "pair", "pairs", "loop",
		"i", "w", "add", "s", "found", "Item", "box", "Other", "item", "inner", "outer", "holder", "done",
		"n", "doubled", "t", "got", "sum",
	}
	for _, name := range locals {
		if !answered[name] {
			t.Errorf("references to %s were left to the index", name)
		}
	}
	// The variable of a type switch is declared once per clause, which only
	// the index puts together.
	if answered["kind"] {
		t.Error("references to the variable of a type switch were answered ahead of the index")
	}

	indexWorkspace(t, s)
	for _, q := range queries {
		got, err := s.handleReferences(ctx, mustMarshal(t, &protocol.ReferenceParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(q.file)},
				Position:     q.id.pos,
			},
			Context: protocol.ReferenceContext{IncludeDeclaration: q.includeDecl},
		}))
		if err != nil {
			t.Fatalf("handleReferences(%s at %d:%d): %v", q.id.name, q.id.pos.Line+1, q.id.pos.Character+1, err)
		}
		after, ok := got.(protocol.LocationSlice)
		if !ok {
			t.Fatalf("handleReferences(%s) = %T, want protocol.LocationSlice", q.id.name, got)
		}
		if !slices.Equal(q.cold, after) {
			t.Errorf("references to %s at %s:%d:%d (declaration %t)\n during the build %v\n   with the index %v",
				q.id.name, filepath.Base(q.file), q.id.pos.Line+1, q.id.pos.Character+1, q.includeDecl, q.cold, after)
		}
	}
}
