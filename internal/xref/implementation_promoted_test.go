package xref

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/depindex"
)

var promotedFixture = map[string]string{
	"go.mod":     "module example.com/w\n\ngo 1.23\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ./dep\n",
	"dep/go.mod": "module example.com/dep\n\ngo 1.23\n",
	"dep/dep.go": `package dep

type Ctx interface {
	Deadline()
	Done()
}

type valueCtx struct{ Ctx }

type Own interface{ Zap() }

type ownImpl struct{ Own }

var _ = valueCtx{}
var _ = ownImpl{}

type Base struct{}

func (Base) Run() {}

type Both interface {
	Run()
	Extra()
}
`,
	"d/d.go": `package d

import "example.com/dep"

type R interface {
	Run()
	More()
}

type T struct{ dep.Base }

func (T) More()  {}
func (T) Extra() {}

func Use(r R, b dep.Both) {
	r.Run()
	b.Run()
}
`,
	"a/a.go": `package a

import "example.com/dep"

type I interface {
	Make()
	Name()
}

type S struct{ I }

type C struct{}

func (C) Make() {}
func (C) Name() {}

type Mine interface{ Yield() }

type mine struct{ Mine }

var _ = mine{}

func Use(i I, m Mine, c dep.Ctx, o dep.Own) {
	i.Make()
	m.Yield()
	c.Deadline()
	o.Zap()
}

func Call() { C{}.Make() }
`,
	"b/b.go": `package b

import (
	"example.com/dep"
	"example.com/w/a"
)

type W struct{ a.I }

type K interface {
	Make()
	Name()
	Put()
}

type Wrap struct{ dep.Ctx }

type Impl struct{}

func (Impl) Deadline() {}
func (Impl) Done()     {}
`,
}

func newPromotedResolver(t *testing.T) (*Resolver, string) {
	t.Helper()
	root := writeFixture(t, promotedFixture)
	_, snap, db, cas := newResolverAndStoreForDir(t, root)
	provider := depcheck.NewProvider(depcheck.NewGraphMetadataSource(snap), depcheck.Options{})
	return New(db, cas, snap, false, WithDependencies(provider), WithMethodSets(depindex.NewLazy(snap, os.ReadFile))), root
}

// TestReferences_EmbeddedInterfaceMethod checks that types embedding an
// interface do not keep References on its method from the implementers' call
// sites.
func TestReferences_EmbeddedInterfaceMethod(t *testing.T) {
	r, root := newPromotedResolver(t)
	path, line, col := at(t, root, "a/a.go", "Make", 0)
	locs, err := r.References(context.Background(), path, line, col, true)
	if err != nil {
		t.Fatalf("References: %v", err)
	}
	want := []string{"a/a.go:24", "a/a.go:30", "a/a.go:6"}
	if got := locationStrings(root, locs); !slices.Equal(got, want) {
		t.Errorf("References = %v, want %v", got, want)
	}
}

// TestImplementation_PromotedQueriedMethod checks that a query on an
// interface method reports the method's own declaration exactly when a type
// of another package has it by embedding, as gopls does.
func TestImplementation_PromotedQueriedMethod(t *testing.T) {
	r, root := newPromotedResolver(t)

	tests := []struct {
		label, file, name string
		nth               int
		want              []string
	}{
		{"declaration, embedded elsewhere", "a/a.go", "Make", 0, []string{"a/a.go:14", "a/a.go:6", "b/b.go:11"}},
		{"use, embedded elsewhere", "a/a.go", "Make", 2, []string{"a/a.go:14", "a/a.go:6", "b/b.go:11"}},
		{"embedded in its own package only", "a/a.go", "Yield", 1, nil},
		{"dependency method, embedded elsewhere", "a/a.go", "Deadline", 0, []string{"b/b.go:20", "dep/dep.go:4"}},
		{"dependency method, embedded in its own package only", "a/a.go", "Zap", 0, nil},
		{"workspace interface, method promoted from a dependency", "d/d.go", "Run", 1, []string{"dep/dep.go:19"}},
		{"dependency interface, method promoted from a dependency", "d/d.go", "Run", 2, []string{"dep/dep.go:19"}},
	}
	for _, tt := range tests {
		path, line, col := at(t, root, tt.file, tt.name, tt.nth)
		locs, err := r.Implementation(context.Background(), path, line, col)
		if err != nil {
			t.Errorf("%s: Implementation: %v", tt.label, err)
			continue
		}
		if got := locationStrings(root, locs); !slices.Equal(got, tt.want) && len(got)+len(tt.want) > 0 {
			t.Errorf("%s: %v, want %v", tt.label, got, tt.want)
		}
	}
}
