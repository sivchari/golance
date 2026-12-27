package langfeat_test

import (
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
)

// TestStatementDefinition pins where gopls goes from the keyword of a
// statement: "|" is the position, "«»" the target.
func TestStatementDefinition(t *testing.T) {
	tests := []struct{ name, body string }{
		{name: "return", body: "func f() «(n int, err error)» {\n\tretu|rn\n}"},
		{name: "return of a function literal", body: "func f() {\n\t_ = func() «int» { |return 1 }\n}"},
		{name: "return without results", body: "func f() {\n\tret|urn\n}"},
		{name: "a returned operand", body: "func f() int {\n\tx := 1\n\treturn |x\n}"},
		{name: "after a returned operand", body: "func f() (int, int) {\n\treturn len(\"a\")|, 2\n}"},
		{name: "break", body: "func f() {\n\tfor {\n\t\tbre|ak\n\t«}»\n}"},
		{name: "break in a switch", body: "func f() {\n\tfor {\n\t\tswitch {\n\t\tdefault:\n\t\t\t|break\n\t\t«}»\n\t}\n}"},
		{name: "continue in a select", body: "func f() {\n\t«for» {\n\t\tselect {\n\t\tdefault:\n\t\t\tcontin|ue\n\t\t}\n\t}\n}"},
		{name: "break of a label", body: "func f() {\nouter:\n\tfor {\n\t\tfor {\n\t\t\tbr|eak outer\n\t\t}\n\t«}»\n}"},
		{name: "continue of a label", body: "func f() {\nouter:\n\t«for» {\n\t\tfor {\n\t\t\t|continue outer\n\t\t}\n\t}\n}"},
		{name: "goto", body: "func f() {\n\tgo|to done\n«done»:\n}"},
		{name: "fallthrough", body: "func f() {\n\tswitch {\n\tcase true:\n\t\tfall|through\n\tdefault:\n\t}\n}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			marked := "package statement\n\n" + tt.body + "\n"
			src := strings.NewReplacer("«", "", "»", "").Replace(strings.Replace(marked, "|", "", 1))
			offset := strings.Index(strings.NewReplacer("«", "", "»", "").Replace(marked), "|")
			want := ""
			if _, after, ok := strings.Cut(marked, "«"); ok {
				want, _, _ = strings.Cut(after, "»")
			}
			start := strings.Index(strings.Replace(marked, "|", "", 1), "«")

			cp, path := newCheckedPackageOverlay(t, overlay.New(), "statement", "s.go", src)
			info, err := langfeat.StatementDefinition(cp, path, offset)
			if err != nil {
				t.Fatalf("StatementDefinition: %v", err)
			}
			var got string
			at := -1
			if info != nil {
				got, at = src[info.Range.StartOffset:info.Range.EndOffset], info.Range.StartOffset
			}
			if got != want || at != start {
				t.Errorf("StatementDefinition = %q at %d, want %q at %d", got, at, want, start)
			}
		})
	}
}
