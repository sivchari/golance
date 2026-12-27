package symbols

import (
	"context"
	"io/fs"
	"slices"
	"sync"
	"testing"
	"time"

	"go.lsp.dev/protocol"
)

const shapesSrc = `package shapes

type Square struct {
	Side  int
	inner struct{ depth int }
	*Base
}

type Base struct{}

func (s *Square) Area() int { return s.Side * s.Side }

func (s *Square) perimeter() int { return 4 * s.Side }

type Shape interface {
	Area() int
	fmt.Stringer
}

const MaxSides = 8

var defaultSquare Square

func NewSquare() *Square { return nil }
`

const depSrc = `package yaml

type Squarer struct{}

type hidden struct{}

func NewSquare() {}

func squareRoot() {}
`

// newShapes returns an Index over a workspace package and a dependency whose
// name is not the last element of its path.
func newShapes(t *testing.T, files map[string]string) *Index {
	t.Helper()
	x := New(func(path string) ([]byte, error) {
		src, ok := files[path]
		if !ok {
			return nil, fs.ErrNotExist
		}
		return []byte(src), nil
	})
	x.SetPackages([]Package{
		{Path: "example.com/shapes", Name: "shapes", Workspace: true, Files: []string{"/w/shapes.go"}},
		{Path: "gopkg.in/yaml.v3", Name: "yaml", Files: []string{"/d/yaml.go"}},
	})
	return x
}

func shapesFiles() map[string]string {
	return map[string]string{"/w/shapes.go": shapesSrc, "/d/yaml.go": depSrc}
}

func names(t *testing.T, x *Index, query string, limit int) []string {
	t.Helper()
	found, err := x.Search(context.Background(), query, limit)
	if err != nil {
		t.Fatalf("Search(%q): %v", query, err)
	}
	var out []string
	for i := range found {
		out = append(out, found[i].Name)
	}
	return out
}

func TestSearch_NamesAndOrder(t *testing.T) {
	x := newShapes(t, shapesFiles())
	tests := []struct {
		query string
		want  []string
	}{
		{"", nil},
		{"   ", nil},
		{"zzz", nil},
		// The whole segment first, then the workspace before the dependency,
		// and members after the type they belong to.
		{"square", []string{
			"Square", "NewSquare", "defaultSquare", "Square.Area", "Square.Side", "Square.*Base", "Square.inner",
			"Square.perimeter", "Square.inner.depth", "NewSquare", "Squarer", "squareRoot",
		}},
		{"sqarea", []string{"Square.Area", "Square.*Base"}},
		// A match reaching into the package is shown with as much of it.
		{"shapes.maxsides", []string{"shapes.MaxSides"}},
		{"example.com/shapes.maxsides", []string{"example.com/shapes.MaxSides"}},
		{"yaml.squarer", []string{"yaml.Squarer", "yaml.squareRoot"}},
		{"^example.com/shapes.Base", []string{"example.com/shapes.Base"}},
		{"'Side", []string{"MaxSides", "Square.Side"}},
		{"Root$", []string{"squareRoot"}},
		// As gopls, which shows a match of several terms fully qualified.
		{"'side max", []string{"example.com/shapes.MaxSides"}},
		{"shape.string", []string{"Shape.Stringer"}},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			if got := names(t, x, tt.query, 100); !slices.Equal(got, tt.want) {
				t.Errorf("Search(%q) = %v, want %v", tt.query, got, tt.want)
			}
		})
	}
}

func TestSearch_Limit(t *testing.T) {
	x := newShapes(t, shapesFiles())
	all := names(t, x, "square", 100)
	for limit := 1; limit < len(all); limit++ {
		if got := names(t, x, "square", limit); !slices.Equal(got, all[:limit]) {
			t.Errorf("limit %d: %v, want %v", limit, got, all[:limit])
		}
	}
}

func TestSearch_Symbol(t *testing.T) {
	x := newShapes(t, shapesFiles())
	tests := []struct {
		query string
		want  Symbol
	}{
		{"square.area", Symbol{Name: "Square.Area", Kind: protocol.SymbolKindMethod, Line: 10, Start: 17, End: 21}},
		{"shape.area", Symbol{Name: "Shape.Area", Kind: protocol.SymbolKindMethod, Line: 15, Start: 1, End: 5}},
		{"square.side", Symbol{Name: "Square.Side", Kind: protocol.SymbolKindField, Line: 3, Start: 1, End: 5}},
		{"square.*base", Symbol{Name: "Square.*Base", Kind: protocol.SymbolKindField, Line: 5, Start: 1, End: 6}},
		{"maxsides", Symbol{Name: "MaxSides", Kind: protocol.SymbolKindConstant, Line: 19, Start: 6, End: 14}},
		{"defaultsq", Symbol{Name: "defaultSquare", Kind: protocol.SymbolKindVariable, Line: 21, Start: 4, End: 17}},
		{"newsq", Symbol{Name: "NewSquare", Kind: protocol.SymbolKindFunction, Line: 23, Start: 5, End: 14}},
		{"^example.com/shapes.shape", Symbol{Name: "example.com/shapes.Shape", Kind: protocol.SymbolKindInterface, Line: 14, Start: 5, End: 10}},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			found, err := x.Search(context.Background(), tt.query, 1)
			if err != nil || len(found) != 1 {
				t.Fatalf("Search(%q) = %v, %v; want one symbol", tt.query, found, err)
			}
			tt.want.Container, tt.want.File = "example.com/shapes", "/w/shapes.go"
			if found[0] != tt.want {
				t.Errorf("Search(%q) = %+v, want %+v", tt.query, found[0], tt.want)
			}
		})
	}
}

func TestSearch_LineDirective(t *testing.T) {
	// The directives of generated files move what go/token calls a line.
	const src = "package shapes\n\n//line gen.y:900\nvar Ahead int\n\n//line gen.y:1\nvar Behind int\n\n//line gen.y:3\n\n\n\nvar Within int\n"
	x := newShapes(t, map[string]string{"/w/shapes.go": src, "/d/yaml.go": depSrc})
	for name, line := range map[string]uint32{"Ahead": 3, "Behind": 6, "Within": 12} {
		t.Run(name, func(t *testing.T) {
			found, err := x.Search(context.Background(), name, 1)
			want := Symbol{
				Name: name, Kind: protocol.SymbolKindVariable, Container: "example.com/shapes", File: "/w/shapes.go",
				Line: line, Start: 4, End: 4 + uint32(len(name)), //nolint:gosec // a short literal
			}
			if err != nil || len(found) != 1 || found[0] != want {
				t.Errorf("Search(%q) = %+v, %v; want %+v", name, found, err, want)
			}
		})
	}
}

func TestSearch_Changes(t *testing.T) {
	files := shapesFiles()
	x := newShapes(t, files)
	if got := names(t, x, "triangle", 10); got != nil {
		t.Fatalf("before the change: %v", got)
	}

	files["/w/shapes.go"] = "package shapes\n\ntype Triangle struct{}\n"
	x.Changed("/w/shapes.go")
	if got, want := names(t, x, "triangle", 10), []string{"Triangle"}; !slices.Equal(got, want) {
		t.Errorf("after the change: %v, want %v", got, want)
	}

	// A file that can no longer be read has nothing to offer.
	delete(files, "/w/shapes.go")
	x.Changed("/w/shapes.go")
	if got := names(t, x, "triangle", 10); got != nil {
		t.Errorf("after the removal: %v", got)
	}

	files["/w/more.go"] = "package shapes\n\nvar Circle int\n"
	x.SetPackages([]Package{{Path: "example.com/shapes", Name: "shapes", Workspace: true, Files: []string{"/w/more.go"}}})
	if got, want := names(t, x, "circle", 10), []string{"Circle"}; !slices.Equal(got, want) {
		t.Errorf("after the package list changed: %v, want %v", got, want)
	}
	if got := names(t, x, "squarer", 10); got != nil {
		t.Errorf("a file no longer listed: %v", got)
	}
}

// Declaring reads only what it looks at, the workspace's files outside tests,
// and leaves the rest to the next search.
func TestDeclaring_ReadsOnlyWorkspaceSources(t *testing.T) {
	var (
		mu   sync.Mutex
		read []string
	)
	x := New(func(path string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		read = append(read, path)
		return []byte(shapesFiles()[path]), nil
	})
	x.SetPackages([]Package{
		{Path: "example.com/shapes", Name: "shapes", Workspace: true, Files: []string{"/w/shapes.go", "/w/shapes_test.go"}},
		{Path: "gopkg.in/yaml.v3", Name: "yaml", Files: []string{"/d/yaml.go"}},
	})

	got, err := x.Declaring(context.Background(), "NewSquare")
	if want := []string{"example.com/shapes"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("Declaring = %v, %v, want %v", got, err, want)
	}
	if want := []string{"/w/shapes.go"}; !slices.Equal(read, want) {
		t.Errorf("Declaring read %v, want %v", read, want)
	}

	read = nil
	if got, want := names(t, x, "'squarer", 10), []string{"Squarer", "squareRoot"}; !slices.Equal(got, want) {
		t.Errorf("Search after it = %v, want %v", got, want)
	}
	slices.Sort(read)
	if want := []string{"/d/yaml.go", "/w/shapes_test.go"}; !slices.Equal(read, want) {
		t.Errorf("Search after it read %v, want %v", read, want)
	}
}

// An editor reports changes as it is typed into, so no report may wait for a
// search that is reading files.
func TestIndex_ReportsDoNotWaitForASearch(t *testing.T) {
	reading, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	x := New(func(string) ([]byte, error) {
		once.Do(func() {
			close(reading)
			<-release
		})
		return []byte("package p\n\nvar V int\n"), nil
	})
	packages := []Package{{Path: "example.com/p", Name: "p", Files: []string{"/w/p.go"}}}
	x.SetPackages(packages)
	searched := make(chan error, 1)
	go func() {
		_, err := x.Search(context.Background(), "v", 1)
		searched <- err
	}()
	<-reading

	reported := make(chan struct{})
	go func() {
		x.Changed("/w/p.go")
		x.SetPackages(packages)
		close(reported)
	}()
	select {
	case <-reported:
	case <-time.After(10 * time.Second):
		t.Error("a report waited for the search")
	}
	close(release)
	if err := <-searched; err != nil {
		t.Fatal(err)
	}
}
