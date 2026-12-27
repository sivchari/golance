package xref

import (
	"context"
	"testing"
)

// TestDefinitionAndReferences_StructFieldType covers a cross-package interface
// used as a struct field's type: its definition, the field among its
// references, and the call through the field among its method's.
func TestDefinitionAndReferences_StructFieldType(t *testing.T) {
	root := writeFixture(t, map[string]string{
		"go.mod": "module example.com/typepos\n\ngo 1.23\n",
		"repo/repo.go": `package repo

type Store interface {
	Get(id int) string
}
`,
		"usecase/usecase.go": `package usecase

import "example.com/typepos/repo"

type U struct {
	s repo.Store
}

func (u *U) Call() string {
	return u.s.Get(1)
}
`,
	})
	r, _ := newResolverForDir(t, root)
	ctx := context.Background()

	path, line, col := at(t, root, "usecase/usecase.go", "Store", 0)
	locs, err := r.Definition(ctx, path, line, col)
	if err != nil {
		t.Fatalf("Definition(field type Store): %v", err)
	}
	assertStrings(t, locationStrings(root, locs), []string{"repo/repo.go:3"})

	for name, want := range map[string]string{"Store": "usecase/usecase.go:6", "Get": "usecase/usecase.go:10"} {
		path, line, col := at(t, root, "repo/repo.go", name, 0)
		refs, err := r.References(ctx, path, line, col, false)
		if err != nil {
			t.Fatalf("References(%s): %v", name, err)
		}
		assertStrings(t, locationStrings(root, refs), []string{want})
	}
}

// TestDefinition_FieldTypeSameNameAsEnclosingType pins a field type whose name
// collides with the enclosing struct's own name.
func TestDefinition_FieldTypeSameNameAsEnclosingType(t *testing.T) {
	root := writeFixture(t, map[string]string{
		"go.mod": "module example.com/typepos3\n\ngo 1.23\n",
		"repository/repository.go": `package repository

type Contract struct {
	ID string
}
`,
		"usecase/usecase.go": `package usecase

import "example.com/typepos3/repository"

type Contract struct {
	contractRepo repository.Contract
}
`,
	})
	r, _ := newResolverForDir(t, root)

	// The first occurrence is the enclosing struct's own name.
	path, line, col := at(t, root, "usecase/usecase.go", "Contract", 1)
	locs, err := r.Definition(context.Background(), path, line, col)
	if err != nil {
		t.Fatalf("Definition(field type Contract) at %d:%d: %v", line, col, err)
	}
	assertStrings(t, locationStrings(root, locs), []string{"repository/repository.go:3"})
}

// TestDefinition_VariousTypePositions pins type references in a pointer field,
// embedded fields of the same and another package, parameters, results, an
// interface's method signature and a generic instantiation.
func TestDefinition_VariousTypePositions(t *testing.T) {
	root := writeFixture(t, map[string]string{
		"go.mod": "module example.com/typepos4\n\ngo 1.23\n",
		"repo/repo.go": `package repo

type Store interface {
	Get(id int) string
}

type Impl struct {
	Field int
}

func (Impl) Get(id int) string { return "" }

type Box[T any] struct {
	V T
}
`,
		"usecase/usecase.go": `package usecase

import "example.com/typepos4/repo"

type PtrField struct {
	s *repo.Store
}

type Local struct{}

type Embed struct {
	Local
	repo.Impl
}

func TakesParam(s repo.Store) repo.Store {
	return s
}

type IfaceParam interface {
	Do(s repo.Store) repo.Store
}

type GenericField struct {
	B repo.Box[int]
}
`,
	})
	r, snap := newResolverForDir(t, root)
	usecaseFile := goFile(t, snap, "example.com/typepos4/usecase", "usecase.go")

	for name, decl := range map[string]string{
		"Store": "repo/repo.go:3",
		"Impl":  "repo/repo.go:7",
		"Box":   "repo/repo.go:13",
		"Local": "usecase/usecase.go:9",
	} {
		for _, occ := range identOccurrences(t, usecaseFile, name) {
			locs, err := r.Definition(context.Background(), usecaseFile, occ.Line, occ.Column)
			if err != nil {
				t.Errorf("Definition(%s at %d:%d): %v", name, occ.Line, occ.Column, err)
				continue
			}
			assertStrings(t, locationStrings(root, locs), []string{decl})
		}
	}
}
