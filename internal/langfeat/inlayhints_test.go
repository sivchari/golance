package langfeat_test

import (
	"math"
	"slices"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
)

// wholeFile is a byte offset range wide enough to cover any testdata file
// used in this package, for tests that do not exercise range filtering.
const wholeFile = math.MaxInt32

// hintsOfKind returns the subset of hints whose Kind is kind, in the order
// InlayHints returned them (source order).
func hintsOfKind(hints []langfeat.Hint, kind langfeat.HintKind) []langfeat.Hint {
	var out []langfeat.Hint
	for _, h := range hints {
		if h.Kind == kind {
			out = append(out, h)
		}
	}
	return out
}

// TestInlayHints_Fixtures pins the labels of one kind in a file of the inlay
// fixture.
func TestInlayHints_Fixtures(t *testing.T) {
	tests := []struct {
		name string
		file string
		kind langfeat.HintKind
		want []string
	}{
		{
			// addNamed(x, y) gets none: both arguments are named as their
			// parameters.
			name: "parameter names",
			file: "params.go",
			kind: langfeat.ParameterNames,
			want: []string{"x:", "y:", "prefix:", "nums...:"},
		},
		{
			// Point{1, 2} and the elided elements of a []Point and a []*Point.
			name: "unkeyed struct fields",
			file: "composite.go",
			kind: langfeat.CompositeLiteralFields,
			want: []string{"X:", "Y:", "X:", "Y:", "X:", "Y:", "X:", "Y:"},
		},
		{
			// Only the elided types: Point{1, 2} names its own.
			name: "elided composite literal types",
			file: "composite.go",
			kind: langfeat.CompositeLiteralTypes,
			want: []string{"Point", "Point", "&Point"},
		},
		{
			// A constant already written as a literal gets none.
			name: "constant values",
			file: "consts.go",
			kind: langfeat.ConstantValues,
			want: []string{"= 0", "= 1", "= 2"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cp, path := newCheckedPackage(t, overlay.New(), "inlay", tt.file)
			hints, err := langfeat.InlayHints(cp, path, 0, wholeFile, langfeat.ResolveHints(nil))
			if err != nil {
				t.Fatalf("InlayHints: %v", err)
			}
			var got []string
			for _, h := range hintsOfKind(hints, tt.kind) {
				got = append(got, h.Label)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("labels = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestInlayHints_DisabledKindIsOmitted(t *testing.T) {
	reader := overlay.New()
	cp, path := newCheckedPackage(t, reader, "inlay", "params.go")

	enabled := langfeat.ResolveHints(map[string]bool{"parameterNames": false})
	hints, err := langfeat.InlayHints(cp, path, 0, wholeFile, enabled)
	if err != nil {
		t.Fatalf("InlayHints: %v", err)
	}

	if got := hintsOfKind(hints, langfeat.ParameterNames); len(got) != 0 {
		t.Errorf("parameterNames hints = %+v, want none (disabled)", got)
	}
	if got := hintsOfKind(hints, langfeat.AssignVariableTypes); len(got) != 6 {
		t.Errorf("assignVariableTypes hints = %+v, want 6 (unaffected by disabling parameterNames)", got)
	}
}

func TestInlayHints_ResolveHints(t *testing.T) {
	allOn := langfeat.ResolveHints(nil)
	for _, k := range langfeat.AllHintKinds {
		if !allOn[k] {
			t.Errorf("ResolveHints(nil)[%s] = false, want true (every kind on by default)", k)
		}
	}

	partial := langfeat.ResolveHints(map[string]bool{"parameterNames": false, "constantValues": true})
	if partial[langfeat.ParameterNames] {
		t.Error("ResolveHints: parameterNames should be disabled when explicitly set to false")
	}
	if !partial[langfeat.ConstantValues] {
		t.Error("ResolveHints: constantValues should stay enabled when explicitly set to true")
	}
	if !partial[langfeat.AssignVariableTypes] {
		t.Error("ResolveHints: assignVariableTypes should default on when not mentioned")
	}
}

func TestInlayHints_RangeFiltersHints(t *testing.T) {
	reader := overlay.New()
	cp, path := newCheckedPackage(t, reader, "inlay", "inlay.go")
	text, err := reader.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	full, err := langfeat.InlayHints(cp, path, 0, wholeFile, langfeat.ResolveHints(nil))
	if err != nil {
		t.Fatalf("InlayHints (full range): %v", err)
	}
	if len(full) != 2 {
		t.Fatalf("InlayHints (full range) = %+v, want 2 hints", full)
	}

	// Narrow the range to end right before the "y := ..." statement, so
	// only the "x := 1" hint should survive.
	end := mustIndex(t, text, `y := "hello"`)
	narrowed, err := langfeat.InlayHints(cp, path, 0, end, langfeat.ResolveHints(nil))
	if err != nil {
		t.Fatalf("InlayHints (narrowed range): %v", err)
	}
	if len(narrowed) != 1 || narrowed[0].Label != "int" {
		t.Errorf("InlayHints (narrowed range) = %+v, want exactly the %q hint", narrowed, "int")
	}
}
