package xref

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/depindex"
)

var dependencyFixture = map[string]string{
	"go.mod":     "module example.com/w\n\ngo 1.23\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ./dep\n",
	"dep/go.mod": "module example.com/dep\n\ngo 1.23\n",
	"dep/dep.go": `package dep

type Namer interface{ Name() string }

func New() *Thing { return &Thing{} }

type Thing struct{ Field int }

func (t *Thing) Name() string { _ = t.Field; return "" }

func Use() { _ = New().Field }

type Runner interface{ Run(x int) }

type Failure struct{}

func (Failure) Error() string { return "" }

type Request struct{}

type TypedRec[R comparable] interface{ Reconcile(R) error }

type TypedController[R comparable] interface {
	TypedRec[R]
	Watch(source string) error
}

type Controller = TypedController[Request]

type Worker[R comparable] struct{}

func (*Worker[R]) Reconcile(R) error { return nil }
func (*Worker[R]) Watch(string) error { return nil }

type Value[T any] interface{ Get() (T, string, error) }
`,
	"dep/local.go": `package dep

type Item int
type Flusher[T any] struct{}

func (*Flusher[T]) Flush(T, Item) {}

func first() {
	type local interface {
		Flush(string, Item)
	}
	var _ local = (*Flusher[string])(nil)
	type Item int
	type wrong interface{ Flush(string, Item) }
}

func second() {
	type local interface {
		Flush(string, Item)
	}
	type wrapper struct{ *Flusher[string] }
	var _ local = wrapper{}
}
`,
	"w.go": `package w

import "example.com/dep"

var _ = dep.New()

type Impl struct{}

func (Impl) Run(count int) {}

var _ dep.Runner = Impl{}

func f(t *dep.Thing) int {
	var n dep.Namer = t
	_ = n.Name()
	_ = Mine{}.Name()
	return t.Field
}

type Mine struct{}

func (Mine) Name() string { return "" }

type Named interface{ Name() string }

type Fake struct{ dep.Controller }

// Embeds has its Name method from the dependency alone.
type Embeds struct{ *dep.Thing }

type Lister struct{}

func (Lister) Get(limit int) []string { return nil }

type Store struct{}

func (Store) Get() (int, string, error) { return 0, "", nil }

func flush(f *dep.Flusher[string]) { f.Flush("", 0) }
`,
}

func newDependencyResolver(t *testing.T) (*Resolver, string) {
	t.Helper()
	root := writeFixture(t, dependencyFixture)
	_, snap, db, cas := newResolverAndStoreForDir(t, root)
	provider := depcheck.NewProvider(depcheck.NewGraphMetadataSource(snap), depcheck.Options{})
	r := New(db, cas, snap, false, WithDependencies(provider), WithMethodSets(depindex.NewLazy(snap, os.ReadFile)))
	return r, root
}

// at returns the position of the nth (from 0) occurrence of name in file.
func at(t *testing.T, root, file, name string, nth int) (path string, line, col int) {
	t.Helper()
	path = filepath.Join(root, filepath.FromSlash(file))
	p := identOccurrences(t, path, name)[nth]
	return path, p.Line, p.Column
}

// withoutBuiltin drops the toolchain's builtin.go from rendered locations,
// returning whether it was there.
func withoutBuiltin(locs []string) ([]string, bool) {
	out := slices.DeleteFunc(slices.Clone(locs), func(s string) bool { return strings.HasPrefix(s, "builtin/builtin.go:") })
	return out, len(out) != len(locs)
}

func TestReferences_DependencySymbols(t *testing.T) {
	r, root := newDependencyResolver(t)
	tests := []struct {
		label, file, name string
		nth               int
		want              []string
	}{
		{"function", "w.go", "New", 0, []string{"dep/dep.go:11", "dep/dep.go:5", "w.go:5"}},
		{"field", "w.go", "Field", 0, []string{"dep/dep.go:11", "dep/dep.go:7", "dep/dep.go:9", "w.go:17"}},
		{"interface method and its implementers", "w.go", "Name", 0, []string{"dep/dep.go:3", "w.go:15", "w.go:16"}},
		{"cursor in the dependency", "dep/dep.go", "New", 1, []string{"dep/dep.go:11", "dep/dep.go:5", "w.go:5"}},
	}
	for _, tt := range tests {
		path, line, col := at(t, root, tt.file, tt.name, tt.nth)
		locs, err := r.References(context.Background(), path, line, col, true)
		if err != nil {
			t.Errorf("%s: References: %v", tt.label, err)
			continue
		}
		if got := locationStrings(root, locs); !slices.Equal(got, tt.want) {
			t.Errorf("%s: %v, want %v", tt.label, got, tt.want)
		}
	}
}

func TestImplementation_AcrossDependencies(t *testing.T) {
	r, root := newDependencyResolver(t)
	tests := []struct {
		label, file, name string
		nth               int
		want              []string
		builtin           bool
	}{
		{"dependency interface", "w.go", "Namer", 0, []string{"dep/dep.go:7", "w.go:20", "w.go:24", "w.go:29"}, false},
		{"dependency interface method", "w.go", "Name", 0, []string{"dep/dep.go:9", "w.go:22", "w.go:24"}, false},
		{"dependency type", "w.go", "Thing", 0, []string{"dep/dep.go:3", "w.go:24"}, false},
		{"workspace interface", "w.go", "Named", 0, []string{"dep/dep.go:3", "dep/dep.go:7", "w.go:20", "w.go:29"}, false},
		{"workspace type", "w.go", "Impl", 0, []string{"dep/dep.go:13"}, false},
		{"workspace method", "w.go", "Run", 0, []string{"dep/dep.go:13"}, false},
		{"cursor in the dependency", "dep/dep.go", "Runner", 0, []string{"w.go:7"}, false},
		{"alias of a generic interface", "w.go", "Controller", 0, []string{"dep/dep.go:23", "dep/dep.go:30", "w.go:26"}, false},
		{"error implementation", "dep/dep.go", "Failure", 0, nil, true},
		// A generic method's types may be anything, but not their number.
		{"shape of a generic interface", "w.go", "Store", 0, []string{"dep/dep.go:35"}, false},
		{"other shape than a generic interface", "w.go", "Lister", 0, nil, false},
		{"dependency type finds local interfaces", "w.go", "Flusher", 0, []string{"dep/local.go:18", "dep/local.go:9"}, false},
		{"dependency method finds local interface methods", "w.go", "Flush", 0, []string{"dep/local.go:10", "dep/local.go:19"}, false},
		{"local interface finds types with pointer or promoted methods", "dep/local.go", "local", 0, []string{"dep/local.go:18", "dep/local.go:21", "dep/local.go:4"}, false},
	}
	for _, tt := range tests {
		path, line, col := at(t, root, tt.file, tt.name, tt.nth)
		locs, err := r.Implementation(context.Background(), path, line, col)
		if err != nil {
			t.Errorf("%s: Implementation: %v", tt.label, err)
			continue
		}
		got, builtin := withoutBuiltin(locationStrings(root, locs))
		if !slices.Equal(got, tt.want) && len(got)+len(tt.want) > 0 {
			t.Errorf("%s: %v, want %v", tt.label, got, tt.want)
		}
		if builtin != tt.builtin {
			t.Errorf("%s: builtin error reported = %v, want %v", tt.label, builtin, tt.builtin)
		}
	}
}
