package xref

import (
	"context"
	"path/filepath"
	"testing"
)

// TestReferences_EmbeddedFieldIdentifierIsTheField covers the identifier of
// an embedded field, which is both a use of the type and the definition of a
// field: a references query there asks about the field, as it does anywhere
// else the field is named.
func TestReferences_EmbeddedFieldIdentifierIsTheField(t *testing.T) {
	root := writeFixture(t, map[string]string{
		"go.mod":     "module example.com/em\n\ngo 1.23\n",
		"base/b.go":  "package base\n\ntype Base struct{}\n\nvar _ Base\n",
		"use/use.go": "package use\n\nimport \"example.com/em/base\"\n\ntype S struct {\n\tbase.Base\n}\n\nfunc f(s S) base.Base {\n\treturn s.Base\n}\n\nvar _ = S{Base: base.Base{}}\n",
	})
	r, _ := newResolverForDir(t, root)
	use := filepath.Join(root, "use", "use.go")
	embedded := identOccurrences(t, use, "Base")[0]

	locs, err := r.References(context.Background(), use, embedded.Line, embedded.Column, true)
	if err != nil {
		t.Fatalf("References: %v", err)
	}
	assertStrings(t, locationStrings(root, locs), []string{"use/use.go:10", "use/use.go:13", "use/use.go:6"})

	// The type's own references still include the embedded identifier.
	base := filepath.Join(root, "base", "b.go")
	line, col := identOccurrence(t, base, "Base")
	locs, err = r.References(context.Background(), base, line, col, false)
	if err != nil {
		t.Fatalf("References(type): %v", err)
	}
	assertStrings(t, locationStrings(root, locs), []string{"base/b.go:5", "use/use.go:13", "use/use.go:6", "use/use.go:9"})
}
