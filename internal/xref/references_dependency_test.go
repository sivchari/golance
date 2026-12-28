package xref

import (
	"slices"
	"testing"
)

// With no dependency provider, the resolver can only return workspace uses.
func TestReferences_DependencySymbol(t *testing.T) {
	r, snap := newTestResolver(t)
	first := goFile(t, snap, "example.com/xrefmod/depuse1", "depuse1.go")
	second := goFile(t, snap, "example.com/xrefmod/depuse2", "depuse2.go")
	const name = "TrimSpace"
	line, col := identOccurrence(t, first, name)
	got, err := r.References(t.Context(), first, line, col, true)
	if err != nil {
		t.Fatal(err)
	}

	var want []Location
	for _, file := range []string{first, second} {
		for _, pos := range identOccurrences(t, file, name) {
			l, c, err := toUint32Pos(pos.Line, pos.Column)
			if err != nil {
				t.Fatal(err)
			}
			want = append(want, Location{File: file, Line: l, Col: c, EndCol: c + uint32(len(name))})
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("References = %v, want %v", got, want)
	}

	without, err := r.References(t.Context(), first, line, col, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, without) {
		t.Errorf("References with declaration = %v, without = %v", got, without)
	}
}
