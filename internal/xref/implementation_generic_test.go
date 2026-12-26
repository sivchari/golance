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

const genericSource = `package a

import "context"

type Entry interface{ Key() string }

type Cache[E Entry] interface {
	Add(entry E)
	Len() int
	DeleteAll()
}

type Store interface{ List() []any }

type cache[E Entry] struct{ Store }

func (c *cache[E]) Add(entry E) {}
func (c *cache[E]) Len() int    { return 0 }
func (c *cache[E]) DeleteAll()  {}

type Lister interface{ List() []any }

type Other interface{ List(context.Context) error }

type Adder[T any] interface{ Add(T) }

type Strings struct{}

func (Strings) Add(string) {}

type Pair struct{}

func (Pair) Add(string, int) {}

type Set[T comparable] map[T]struct{}

func (Set[T]) Delete(items ...T) Set[T] { return nil }

type Deleter interface {
	Delete(ctx context.Context, n int) error
}

type Getter[T any] interface{ Get() T }

type Num struct{}

func (Num) Get() int { return 0 }

type Both[T any] interface {
	Adder[T]
	Getter[T]
}

type NumBoth struct{}

func (NumBoth) Add(int)  {}
func (NumBoth) Get() int { return 0 }

type Mismatch struct{}

func (Mismatch) Add(string)  {}
func (Mismatch) Get() int    { return 0 }

type adderGetter interface {
	Add(int)
	Get() int
}

func New[E Entry]() Cache[E] { return &cache[E]{} }

func Use(c Cache[Entry], g Getter[string], m metaObject) {
	c.DeleteAll()
	c.Len()
	_ = g.Get()
	_ = m.GetName()
}

type metaObject interface {
	GetName() string
	GetKind() string
}

type named interface{ GetName() string }

func Named(n named) { _ = n.GetName() }

type errer interface{ Err() error }

func Errs(e errer, ctx context.Context) {
	_ = e.Err()
	_ = ctx.Err()
}
`

var genericFixture = map[string]string{
	"go.mod": "module example.com/g\n\ngo 1.26\n",
	"a/a.go": genericSource,
}

func newFixtureResolver(t *testing.T, files map[string]string) (*Resolver, string) {
	t.Helper()
	root := writeFixture(t, files)
	_, snap, db, cas := newResolverAndStoreForDir(t, root)
	provider := depcheck.NewProvider(depcheck.NewGraphMetadataSource(snap), depcheck.Options{})
	return New(db, cas, snap, false, WithDependencies(provider), WithMethodSets(depindex.NewLazy(snap, os.ReadFile))), root
}

// genericPosition is the position of name, which starts where before ends in
// the generic fixture.
func genericPosition(t *testing.T, root, before, name string) (path string, line, col int) {
	t.Helper()
	i := strings.Index(genericSource, before+name)
	if i < 0 {
		t.Fatalf("fixture does not contain %q", before+name)
	}
	i += len(before)
	line = 1 + strings.Count(genericSource[:i], "\n")
	col = i - strings.LastIndexByte(genericSource[:i], '\n')
	return filepath.Join(root, "a", "a.go"), line, col
}

// inFixture renders the locations among locs that the fixture declares.
func inFixture(root string, locs []Location) []string {
	return slices.DeleteFunc(locationStrings(root, locs), func(s string) bool { return !strings.HasPrefix(s, "a/a.go:") })
}

// TestImplementation_Generics checks that signatures mentioning type
// parameters match any their instantiation could be, as gopls v0.24.0
// answers on this fixture.
func TestImplementation_Generics(t *testing.T) {
	r, root := newFixtureResolver(t, genericFixture)

	adders := []string{"a/a.go:15", "a/a.go:27", "a/a.go:49", "a/a.go:54", "a/a.go:59", "a/a.go:64", "a/a.go:7"}
	tests := []struct {
		label, before, name string
		want                []string
	}{
		{"method of a generic interface", "\t", "Add(entry E)", []string{"a/a.go:17"}},
		{"method of an unexported generic type", "func (c *cache[E]) ", "Add", []string{"a/a.go:25", "a/a.go:8"}},
		{"generic interface", "type ", "Cache", []string{"a/a.go:15"}},
		{"unexported generic type", "type ", "cache", []string{"a/a.go:13", "a/a.go:21", "a/a.go:25", "a/a.go:7"}},
		{"concrete type", "type ", "Strings", []string{"a/a.go:25"}},
		{"generic interface with one method", "type ", "Adder", adders},
		{"generic type whose signatures cannot unify", "type ", "Set", nil},
		{"method of it", "func (Set[T]) ", "Delete", nil},
		{"concrete type of one result", "type ", "Num", []string{"a/a.go:43"}},
		{"method of a generic result", "interface{ ", "Get() T", []string{"a/a.go:47", "a/a.go:57", "a/a.go:62", "a/a.go:66"}},
		{"embedded generic interfaces", "type ", "Both", []string{"a/a.go:54", "a/a.go:59", "a/a.go:64"}},
		{"type implementing them", "type ", "NumBoth", []string{"a/a.go:25", "a/a.go:43", "a/a.go:49", "a/a.go:64"}},
		{"method promoted into a generic type", "type ", "Store", []string{"a/a.go:15", "a/a.go:21"}},
	}
	for _, tt := range tests {
		t.Run(tt.label, func(t *testing.T) {
			path, line, col := genericPosition(t, root, tt.before, tt.name)
			locs, err := r.Implementation(context.Background(), path, line, col)
			if err != nil {
				t.Fatalf("Implementation: %v", err)
			}
			if got := inFixture(root, locs); !slices.Equal(got, tt.want) && len(got)+len(tt.want) > 0 {
				t.Errorf("Implementation = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestReferences_Generics checks that References on a method covers the
// methods corresponding to it through generic types, and through interfaces
// requiring less than its own.
func TestReferences_Generics(t *testing.T) {
	r, root := newFixtureResolver(t, genericFixture)

	tests := []struct {
		label, before, name string
		want                []string
	}{
		{"method of an unexported generic type", "func (c *cache[E]) ", "DeleteAll", []string{"a/a.go:19", "a/a.go:72"}},
		{"another", "func (c *cache[E]) ", "Len", []string{"a/a.go:18", "a/a.go:73"}},
		{"concrete method of a generic result", "func (Num) ", "Get", []string{"a/a.go:47", "a/a.go:74"}},
		{"interface method, and the narrower interface's", "\t", "GetName() string\n", []string{"a/a.go:75", "a/a.go:79", "a/a.go:85"}},
		{"dependency interface method, and the narrower interface's", "_ = ctx.", "Err", []string{"a/a.go:90", "a/a.go:91"}},
	}
	for _, tt := range tests {
		t.Run(tt.label, func(t *testing.T) {
			path, line, col := genericPosition(t, root, tt.before, tt.name)
			locs, err := r.References(context.Background(), path, line, col, true)
			if err != nil {
				t.Fatalf("References: %v", err)
			}
			if got := inFixture(root, locs); !slices.Equal(got, tt.want) {
				t.Errorf("References = %v, want %v", got, tt.want)
			}
		})
	}
}
