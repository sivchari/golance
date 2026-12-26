package server

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// A method's references include the calls its own package, test files
// included, makes through an interface declared elsewhere, but not those of
// other packages, as with gopls.
func TestHandleReferences_CallsThroughDependencyInterfaces(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir: %v", err)
	}
	writeModuleFile(t, root, "go.mod", "module example.com/ic\n\ngo 1.23\n")
	file := writeModuleFile(t, root, "p/p.go", `package p

import (
	"fmt"
	"io"
)

type T struct{}

func (T) String() string { return "" }

func (T) Read(b []byte) (int, error) { return 0, nil }

func Use(s fmt.Stringer, r io.Reader) {
	_ = s.String()
	_, _ = r.Read(nil)
	_ = T{}.String()
}

type other struct{}

func (other) String(int) string { return "" }
`)
	writeModuleFile(t, root, "p/p_test.go", `package p_test

import (
	"fmt"
	"testing"

	"example.com/ic/p"
)

func TestT(t *testing.T) {
	var s fmt.Stringer = p.T{}
	_ = s.String()
}
`)
	writeModuleFile(t, root, "p/in_test.go", `package p

import (
	"fmt"
	"testing"
)

func TestIn(t *testing.T) {
	var s fmt.Stringer = T{}
	_ = s.String()
}
`)
	writeModuleFile(t, root, "q/q.go", `package q

import (
	"fmt"

	"example.com/ic/p"
)

func Use(s fmt.Stringer) {
	_ = s.String()
	_ = p.T{}
}
`)
	s := newTestServerAtRoot(t, root)
	data, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}

	references := func(word string, occurrence int) []string {
		result, err := s.handleReferences(context.Background(), mustMarshal(t, &protocol.ReferenceParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
				Position:     identPositionIn(t, file, data, word, occurrence),
			},
			Context: protocol.ReferenceContext{IncludeDeclaration: true},
		}))
		if err != nil {
			t.Fatalf("handleReferences: %v", err)
		}
		locs, ok := result.(protocol.LocationSlice)
		if !ok {
			t.Fatalf("handleReferences: result = %#v", result)
		}
		var out []string
		for _, l := range locs {
			out = append(out, filepath.Base(l.URI.FsPath())+":"+strconv.Itoa(int(l.Range.Start.Line)+1))
		}
		sort.Strings(out)
		return out
	}

	tests := []struct {
		name       string
		word       string
		occurrence int
		want       []string
	}{
		{"from the declaration", "String", 1, []string{"in_test.go:10", "p.go:10", "p.go:15", "p.go:17"}},
		{"from a call", "String", 3, []string{"in_test.go:10", "p.go:10", "p.go:15", "p.go:17"}},
		{"a second method", "Read", 1, []string{"p.go:12", "p.go:16"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := references(tt.word, tt.occurrence)
			if len(got) != len(tt.want) {
				t.Fatalf("references = %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("references = %v, want %v", got, tt.want)
				}
			}
		})
	}
}
