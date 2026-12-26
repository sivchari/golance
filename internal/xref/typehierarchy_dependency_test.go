package xref

import (
	"context"
	"testing"
)

// The hierarchy of a type crosses into the dependencies in both directions,
// and can start in one, as gopls's does.
func TestTypeHierarchy_AcrossDependencies(t *testing.T) {
	r, root := newDependencyResolver(t)
	tests := []struct {
		label, file, name string
		sub               bool
		want              []string
	}{
		{"subtypes of a workspace interface", "w.go", "Named", true, []string{"Embeds", "Mine", "Namer", "Thing"}},
		{"subtypes of a dependency interface", "w.go", "Namer", true, []string{"Embeds", "Mine", "Named", "Thing"}},
		{"subtypes from the dependency's file", "dep/dep.go", "Namer", true, []string{"Embeds", "Mine", "Named", "Thing"}},
		{"supertypes of a workspace type", "w.go", "Mine", false, []string{"Named", "Namer"}},
		{"supertypes only in a dependency", "w.go", "Impl", false, []string{"Runner"}},
		{"supertypes of a workspace interface", "w.go", "Named", false, []string{"Namer"}},
		{"supertypes of a dependency type", "w.go", "Thing", false, []string{"Named", "Namer"}},
	}
	for _, tt := range tests {
		t.Run(tt.label, func(t *testing.T) {
			path, line, col := at(t, root, tt.file, tt.name, 0)
			query := r.Supertypes
			if tt.sub {
				query = r.Subtypes
			}
			got, err := query(context.Background(), path, line, col)
			if err != nil {
				t.Fatalf("%s: %v", tt.label, err)
			}
			assertNames(t, got, tt.want...)
		})
	}
}
