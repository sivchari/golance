package langfeat_test

// This file holds DocumentSymbols against a real gopls (skipped if not on
// PATH). `gopls symbols` prints each symbol's name, kind and selection, and
// its children sorted by name.

import (
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
)

// goplsKindNames are what `gopls symbols` calls each kind.
var goplsKindNames = map[langfeat.SymbolKind]string{
	langfeat.SymbolFunc:      "Function",
	langfeat.SymbolMethod:    "Method",
	langfeat.SymbolType:      "Struct",
	langfeat.SymbolInterface: "Interface",
	langfeat.SymbolVar:       "Variable",
	langfeat.SymbolConst:     "Constant",
	langfeat.SymbolField:     "Field",
	langfeat.SymbolClass:     "Class",
}

// symbolLines renders syms as `gopls symbols` prints them.
func symbolLines(text []byte, syms []langfeat.Symbol) []string {
	line := func(s *langfeat.Symbol) string {
		startLine, startCol := lineCol(text, s.Selection.StartOffset)
		endLine, endCol := lineCol(text, s.Selection.EndOffset)
		return fmt.Sprintf("%s %s %d:%d-%d:%d", s.Name, goplsKindNames[s.Kind], startLine, startCol, endLine, endCol)
	}
	var out []string
	for i := range syms {
		out = append(out, line(&syms[i]))
		children := slices.Clone(syms[i].Children)
		slices.SortFunc(children, func(a, b langfeat.Symbol) int { return cmp.Compare(a.Name, b.Name) })
		for j := range children {
			out = append(out, "\t"+line(&children[j]))
		}
	}
	return out
}

// TestDocumentSymbols_GoplsParity covers structs with fields and embedded
// types, interfaces with methods and type sets, generic types, methods on
// value and pointer receivers, and const and var blocks.
func TestDocumentSymbols_GoplsParity(t *testing.T) {
	if _, err := exec.LookPath("gopls"); err != nil {
		t.Skip("gopls not on PATH")
	}

	for _, file := range []string{"iface.go", "wrapper.go", "funcs.go", "consts.go"} {
		t.Run(file, func(t *testing.T) {
			reader := overlay.New()
			cp, path := newCheckedPackage(t, reader, "auditfeat", file)
			text, err := reader.ReadFile(path)
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}

			syms, err := langfeat.DocumentSymbols(cp, path)
			if err != nil {
				t.Fatalf("DocumentSymbols: %v", err)
			}

			cmd := exec.Command("gopls", "symbols", path) //nolint:gosec // a fixture's path
			cmd.Env = append(os.Environ(), "GOCACHE="+t.TempDir())
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("gopls symbols %s: %v", path, err)
			}
			want := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
			if got := symbolLines(text, syms); !slices.Equal(got, want) {
				t.Errorf("DocumentSymbols =\n%s\ngopls has\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}
