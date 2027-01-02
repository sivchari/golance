package server

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// coldFieldsModule declares fields in p and names them from packages that import
// p, from one that reaches them only through another, and from tests.
var coldFieldsModule = map[string]string{
	goModName: `module example.com/m

go 1.26

require example.com/dep v0.0.0

replace example.com/dep => ./dep
`,
	"dep/go.mod": "module example.com/dep\n\ngo 1.26\n",
	"dep/dep.go": `package dep

type Remote struct{ Far int }

func Read(v Remote) int { return v.Far }

func read(v Remote) int { return Read(v) }
`,
	"p/p.go": `package p

import "example.com/dep"

type Base struct{ Promoted int }

type Object struct {
	Base
	Title  string
	Nested struct{ Depth int }
	hidden int
	dep.Remote
}

type Again Object

type Pair[K comparable, V any] struct {
	Key   K
	Value V
}

type Left struct{ Twin int }; type Right struct{ Twin int }

var Anonymous struct{ Loose int }

var table = []struct{ Row int }{{Row: 1}}

func New() *Object {
	o := &Object{Title: "new", hidden: 1}
	o.Promoted = o.hidden
	o.Nested.Depth = 2
	o.Far = dep.Read(o.Remote)
	Anonymous.Loose = table[0].Row
	return o
}

func Sides() int { return Left{Twin: 1}.Twin + Right{Twin: 2}.Twin }

func Local() int {
	var v struct{ Inner int }
	v.Inner = 1
	return v.Inner
}
`,
	"p/p_test.go": `package p

import "testing"

func TestNew(t *testing.T) {
	if New().Title != "new" {
		t.Fatal(New().hidden)
	}
}
`,
	"p/x_test.go": `package p_test

import (
	"testing"

	"example.com/m/p"
)

func TestOutside(t *testing.T) {
	if p.New().Title == "" || p.New().Nested.Depth == 0 {
		t.Fatal(p.Again{Title: "again"}.Promoted)
	}
}
`,
	"r/r.go": `package r

import (
	"example.com/dep"
	"example.com/m/p"
)

type Defined p.Object

func Get() *p.Object { return p.New() }

func Ints() p.Pair[int, string] { return p.Pair[int, string]{Key: 1, Value: "one"} }

func Use(a p.Again, d Defined) (string, int) {
	ints := Ints()
	var words p.Pair[string, bool]
	words.Key = ints.Value
	far := dep.Remote{Far: 1}
	return a.Title + d.Title + words.Key, far.Far + ints.Key + d.Promoted + p.Anonymous.Loose
}
`,
	"q/q.go": `package q

import "example.com/m/r"

func Indirect() string {
	o := r.Get()
	o.Nested.Depth++
	o.Far++
	return o.Title
}
`,
	"e/e.go": `package e

import "example.com/m/p"

func Broken() string {
	var n int = "not one"
	o := p.New()
	o.Base = p.Base{Promoted: n}
	return o.Title + o.Missing
}
`,
	"s/s.go": "package s\n\n// S is not about p.\nconst S = 1\n",
	"s/x_test.go": `package s_test

import (
	"testing"

	"example.com/m/r"
)

func TestGet(t *testing.T) {
	if r.Get().Title == "" {
		t.Fatal(r.Get().Promoted)
	}
}
`,
}

// While the index is being built, references to a field are answered by
// checking the packages that can name it, and every answer given ahead of the
// index, at any identifier, is the index's.
func TestReferences_DuringIndexBuild_OfFieldsAgreeWithTheIndex(t *testing.T) {
	s, paths := newAnsweringServerOver(t, coldFieldsModule)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// The index holds the workspace's Go files, not those of the other module.
	sources := maps.Clone(coldFieldsModule)
	maps.DeleteFunc(sources, func(name, _ string) bool { return filepath.Ext(name) != ".go" || filepath.Dir(name) == "dep" })
	queries := askEveryIdentifier(ctx, t, s, paths, sources)
	answered := map[string]bool{}
	for _, q := range queries {
		answered[q.id.name] = true
	}
	// Base is an embedded field, Inner one of a local struct, and e has type
	// errors, as the index does too.
	for _, name := range []string{"Base", "Inner", "Promoted", "Title", "Nested", "Depth", "hidden", "Key", "Value", "Loose", "Twin", "Read", "Far"} {
		if !answered[name] {
			t.Errorf("references to %s were left to the index", name)
		}
	}
	indexWorkspace(t, s)
	for _, q := range queries {
		got, err := overUnsaved((*Server).handleReferences)(s, ctx, mustMarshal(t, &protocol.ReferenceParams{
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
	s.unsavedIdx.mu.Lock()
	defer s.unsavedIdx.mu.Unlock()
	if n := len(s.unsavedIdx.built); n != 0 {
		t.Errorf("%d packages' facts built for the build are kept once the index has read everything", n)
	}
}

func TestContainsGoIdentifier(t *testing.T) {
	for _, tc := range []struct {
		source string
		want   bool
	}{
		{`var _ = v.Far`, true},
		{`var _ = Farther + PréFar + "Far" // Far`, false},
		{`var _ = "unterminated Far`, true},
	} {
		if got := containsGoIdentifier([]byte(tc.source), "Far"); got != tc.want {
			t.Errorf("containsGoIdentifier(%q, Far) = %t, want %t", tc.source, got, tc.want)
		}
	}
}

func TestReferences_DuringIndexBuild_IncompleteDependencyWaitsForIndex(t *testing.T) {
	const source = "package p\n\nimport \"example.com/dep\"\n\nvar n = dep.Read(dep.Remote{})\n"
	s, paths := newAnsweringServerOver(t, map[string]string{
		goModName:    coldFieldsModule[goModName],
		"dep/go.mod": coldFieldsModule["dep/go.mod"],
		"dep/dep.go": coldFieldsModule["dep/dep.go"] + "\nfunc broken() { missing() }\n",
		"p/p.go":     source,
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	file := paths["p/p.go"]
	u := uri.File(file)
	openDoc(t, s, file, source)
	pos := identPositionIn(t, file, []byte(source), "Read", 1)
	if _, _, ok := s.coldReferenceTarget(ctx, u, pos); !ok {
		t.Fatal("the workspace check did not resolve the imported function")
	}
	if got, ok := s.coldReferences(ctx, u, pos, true); ok {
		t.Fatalf("references to the incomplete dependency were answered ahead of the index: %v", got)
	}

	indexWorkspace(t, s)
	got, err := overUnsaved((*Server).handleReferences)(s, ctx, mustMarshal(t, &protocol.ReferenceParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: u},
			Position:     pos,
		},
		Context: protocol.ReferenceContext{IncludeDeclaration: true},
	}))
	if locs, ok := got.(protocol.LocationSlice); err != nil || !ok || len(locs) != 3 {
		t.Fatalf("indexed references = %v, %v; want the declaration and two uses", got, err)
	}
}

// A check still held of an importing package has the lines the declaring one
// had when it was imported, which may since be another field's.
func TestReferences_DuringIndexBuild_OfFieldsAfterTheirLinesMoved(t *testing.T) {
	const declarations = "type A struct{ Name int }\n\n\n\ntype B struct{ Name int }\n"
	s, paths := newAnsweringServerOver(t, map[string]string{
		goModName: "module example.com/m\n\ngo 1.26\n",
		"p/p.go":  "package p\n\n" + declarations,
		"q/q.go":  "package q\n\nimport \"example.com/m/p\"\n\nfunc Sum(a p.A, b p.B) int {\n\treturn a.Name +\n\t\tb.Name\n}\n",
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	user, declaring := paths["q/q.go"], paths["p/p.go"]
	text, err := os.ReadFile(filepath.Clean(user))
	if err != nil {
		t.Fatalf("read %s: %v", user, err)
	}
	openDoc(t, s, user, string(text))
	openDoc(t, s, declaring, "package p\n\n"+declarations)
	// references answers for the nth Name of q.go, as file and line.
	references := func(nth int) []string {
		locs, ok := s.coldReferences(ctx, uri.File(user), identPositionIn(t, user, text, "Name", nth), true)
		if !ok {
			return nil
		}
		var lines []string
		for _, loc := range locs {
			lines = append(lines, fmt.Sprintf("%s:%d", filepath.Base(loc.File), loc.Line))
		}
		return lines
	}
	if got, want := references(1), []string{"p.go:3", "q.go:6"}; !slices.Equal(got, want) {
		t.Fatalf("references to A.Name = %v, want %v", got, want)
	}
	// Four lines more put A.Name where B.Name was.
	changeDoc(t, s, declaring, 2, "package p\n\n\n\n\n\n"+declarations)
	for i, want := range [][]string{{"p.go:7", "q.go:6"}, {"p.go:11", "q.go:7"}} {
		if got := references(i + 1); !slices.Equal(got, want) {
			t.Errorf("references to Name %d after the lines moved = %v, want %v", i+1, got, want)
		}
	}
}
