package langfeat_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

// TestUnimportedSymbolItems_AfterTheDot checks that a member is offered with
// its import while nothing follows the selector's dot, where the file does
// not parse.
func TestUnimportedSymbolItems_AfterTheDot(t *testing.T) {
	cases := []struct {
		name, header, want string
	}{
		{"no imports", "package sc\n", "package sc\n\nimport \"math/rand/v2\"\n"},
		{"beside one", "package sc\n\nimport \"fmt\" // print\n", "\"math/rand/v2\""},
	}
	candidate := langfeat.UnimportedPackageCandidate{Name: "rand", ImportPath: "math/rand/v2"}
	symbols := []langfeat.UnimportedSymbol{{Name: "IntN", Kind: langfeat.KindFunc, Params: []string{"n int"}}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const body = "\nfunc f() {\n\trand.\n}\n"
			text := []byte(tc.header + body)
			offset := bytes.Index(text, []byte("rand.")) + len("rand.")
			items := langfeat.UnimportedSymbolItems("sc.go", text, offset, "", candidate, symbols, snippetOpts)
			if len(items) != 1 || len(items[0].AdditionalTextEdits) != 1 {
				t.Fatalf("items = %+v, want IntN with its import", items)
			}
			if want := "IntN(${1:n int})"; items[0].InsertText != want {
				t.Errorf("InsertText = %q, want %q", items[0].InsertText, want)
			}
			edit := items[0].AdditionalTextEdits[0]
			got := string(text[:edit.Range.StartOffset]) + edit.NewText + string(text[edit.Range.EndOffset:])
			if !strings.Contains(got, tc.want) || !strings.HasSuffix(got, body) || strings.Contains(got, "rand \"") {
				t.Errorf("after the import edit: %q", got)
			}
		})
	}
}
