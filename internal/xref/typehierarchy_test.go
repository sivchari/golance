package xref

import (
	"context"
	"slices"
	"testing"
)

// assertNames reports an error unless got names exactly want.
func assertNames(t *testing.T, got []TypeHierarchyItemInfo, want ...string) {
	t.Helper()
	names := make([]string, len(got))
	for i, info := range got {
		names[i] = info.Name
	}
	slices.Sort(names)
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Errorf("got %v, want %v", names, want)
	}
}

// TestTypeHierarchy_GoplsMarkerFixture poses the queries of gopls's own marker
// test (gopls/internal/test/marker/testdata/typehierarchy/basic.txt): I has
// one method, J adds another and S implements both, and package b declares the
// same three again, so an answer must cross package boundaries.
func TestTypeHierarchy_GoplsMarkerFixture(t *testing.T) {
	root := writeFixture(t, map[string]string{
		"go.mod": "module example.com/typehier\n\ngo 1.23\n",
		"a/a.go": `package a

type I interface { F() }

type J interface { F(); G() }

type S int

func (S) F() {}
func (S) G() {}
`,
		"b/b.go": `package b

type BI interface { F() }

type BJ interface { F(); G() }

type BS int

func (BS) F() {}
func (BS) G() {}
`,
	})
	r, _ := newResolverForDir(t, root)
	ctx := context.Background()

	tests := []struct {
		name       string
		subtypes   []string
		supertypes []string
	}{
		{"S", nil, []string{"I", "J", "BI", "BJ"}},
		{"I", []string{"J", "S", "BI", "BJ", "BS"}, []string{"BI"}},
		{"J", []string{"S", "BJ", "BS"}, []string{"I", "BI", "BJ"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, line, col := at(t, root, "a/a.go", tt.name, 0)
			subs, err := r.Subtypes(ctx, path, line, col)
			if err != nil {
				t.Fatalf("Subtypes: %v", err)
			}
			assertNames(t, subs, tt.subtypes...)
			sups, err := r.Supertypes(ctx, path, line, col)
			if err != nil {
				t.Fatalf("Supertypes: %v", err)
			}
			assertNames(t, sups, tt.supertypes...)
		})
	}

	// An item says whether it is an interface and where it is declared.
	path, line, col := at(t, root, "a/a.go", "I", 0)
	subs, err := r.Subtypes(ctx, path, line, col)
	if err != nil {
		t.Fatalf("Subtypes(I): %v", err)
	}
	for _, info := range subs {
		if (info.Name == "J" && !info.IsInterface) || (info.Name == "S" && info.IsInterface) {
			t.Errorf("%s.IsInterface = %v", info.Name, info.IsInterface)
		}
		if info.Name == "S" {
			assertStrings(t, locationStrings(root, []Location{info.Location}), []string{"a/a.go:7"})
		}
	}
}

// TestTypeHierarchy_EmptyInterfaceReturnsNoResults mirrors
// TestImplementation_EmptyInterfaceReturnsNoResults: neither direction
// should enumerate the whole workspace against interface{}/any.
func TestTypeHierarchy_EmptyInterfaceReturnsNoResults(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/emptyiface\n\ngo 1.23\n")
	writeTestFile(t, dir, "empty/empty.go", `package empty

type Empty interface{}
`)
	writeTestFile(t, dir, "impl/impl.go", `package impl

type S struct{}
`)
	r, snap := newResolverForDir(t, dir)
	emptyFile := goFile(t, snap, "example.com/emptyiface/empty", "empty.go")

	line, col := identOccurrence(t, emptyFile, "Empty")
	subs, err := r.Subtypes(context.Background(), emptyFile, line, col)
	if err != nil {
		t.Fatalf("Subtypes(Empty): %v", err)
	}
	if len(subs) != 0 {
		t.Fatalf("Subtypes(Empty) = %+v, want none", subs)
	}
	sups, err := r.Supertypes(context.Background(), emptyFile, line, col)
	if err != nil {
		t.Fatalf("Supertypes(Empty): %v", err)
	}
	if len(sups) != 0 {
		t.Fatalf("Supertypes(Empty) = %+v, want none", sups)
	}
}

// TestTypeHierarchy_PromotedStructMethodSatisfiesInterface covers Subtypes
// finding an implementer that only satisfies the interface via struct
// embedding (promoted methods), mirroring
// TestImplementation_PromotedStructMethod's identical fixture shape for
// "Go to Implementations": Multi requires both A and Close; Base alone only
// has Close (so Base itself does not implement Multi), and Wrapper
// satisfies Multi by declaring A directly plus getting Close promoted from
// embedding base.Base.
func TestTypeHierarchy_PromotedStructMethodSatisfiesInterface(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/embedpromoted\n\ngo 1.23\n")
	writeTestFile(t, dir, "iface/iface.go", `package iface

type Multi interface {
	A() string
	Close() error
}
`)
	writeTestFile(t, dir, "base/base.go", `package base

// Base declares Close only; it does not implement iface.Multi on its own.
type Base struct{}

func (b Base) Close() error { return nil }
`)
	writeTestFile(t, dir, "wrapper/wrapper.go", `package wrapper

import "example.com/embedpromoted/base"

// Wrapper implements Multi: A directly, Close via embedding base.Base.
type Wrapper struct {
	base.Base
}

func (w Wrapper) A() string { return "a" }
`)
	r, snap := newResolverForDir(t, dir)
	ifaceFile := goFile(t, snap, "example.com/embedpromoted/iface", "iface.go")

	line, col := identOccurrence(t, ifaceFile, "Multi")
	got, err := r.Subtypes(context.Background(), ifaceFile, line, col)
	if err != nil {
		t.Fatalf("Subtypes(Multi): %v", err)
	}
	assertNames(t, got, "Wrapper")
}

// TestTypeHierarchy_GenericInterfaceDoesNotPanic documents golance's
// current behavior for a generic (uninstantiated) interface: like gopls's
// own TypeHierarchy ("TODO(adonovan): Support type hierarchy by
// signatures"), generics are not the primary supported case. Fingerprint
// confirmation is skipped for a generic query type (see Subtypes'/
// Supertypes' generic guard, mirroring implementingTypes' identical
// exclusion), falling back to a live types.Implements decode -- this pins
// that the fallback runs cleanly (no panic, no error) even though it may
// not find every instantiation-specific relationship.
func TestTypeHierarchy_GenericInterfaceDoesNotPanic(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/generichier\n\ngo 1.23\n")
	writeTestFile(t, dir, "p/p.go", `package p

type Container[T any] interface {
	Get() T
}

type Box[T any] struct{ v T }

func (b Box[T]) Get() T { return b.v }
`)
	r, snap := newResolverForDir(t, dir)
	pFile := goFile(t, snap, "example.com/generichier/p", "p.go")

	line, col := identOccurrence(t, pFile, "Container")
	if _, err := r.Subtypes(context.Background(), pFile, line, col); err != nil {
		t.Fatalf("Subtypes(Container): %v", err)
	}
	if _, err := r.Supertypes(context.Background(), pFile, line, col); err != nil {
		t.Fatalf("Supertypes(Container): %v", err)
	}
}

// TestTypeHierarchy_MethodPositionUnsupported covers preparing on a method
// name: gopls's own PrepareTypeHierarchy documents this as out of scope
// ("Allow methods too?" TODO in type_hierarchy.go), and golance's
// implementation likewise only supports index.KindType/KindInterface
// targets -- Supertypes/Subtypes on a method position must fail, not panic
// or silently return an empty result mistaken for "genuinely no relatives".
func TestTypeHierarchy_MethodPositionUnsupported(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/methodpos\n\ngo 1.23\n")
	writeTestFile(t, dir, "p/p.go", `package p

type S struct{}

func (S) F() {}
`)
	r, snap := newResolverForDir(t, dir)
	pFile := goFile(t, snap, "example.com/methodpos/p", "p.go")

	line, col := identOccurrence(t, pFile, "F")
	if _, err := r.Supertypes(context.Background(), pFile, line, col); err == nil {
		t.Fatal("Supertypes(F) = nil error, want an error for a method position")
	}
	if _, err := r.Subtypes(context.Background(), pFile, line, col); err == nil {
		t.Fatal("Subtypes(F) = nil error, want an error for a method position")
	}
}
