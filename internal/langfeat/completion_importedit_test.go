package langfeat_test

import (
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

// TestUnimportedPackageItems_ImportGroups checks that accepting a package
// groups its import as goimports does: the standard library's apart from and
// ahead of the others'.
func TestUnimportedPackageItems_ImportGroups(t *testing.T) {
	for _, tt := range []struct {
		name, pkg, path, src, want string
	}{
		{
			name: "first of the standard library",
			pkg:  "strings",
			path: "strings",
			src:  "package sc\n\nimport (\n\t\"example.com/a\"\n)\n",
			want: "package sc\n\nimport (\n\t\"strings\"\n\n\t\"example.com/a\"\n)\n",
		},
		{
			name: "among the standard library's",
			pkg:  "strings",
			path: "strings",
			src:  "package sc\n\nimport (\n\t\"os\"\n\n\t\"example.com/a\"\n)\n",
			want: "package sc\n\nimport (\n\t\"os\"\n\t\"strings\"\n\n\t\"example.com/a\"\n)\n",
		},
		{
			name: "first of the others",
			pkg:  "a",
			path: "example.com/a",
			src:  "package sc\n\nimport (\n\t\"os\"\n)\n",
			want: "package sc\n\nimport (\n\t\"os\"\n\n\t\"example.com/a\"\n)\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			items := langfeat.UnimportedPackageItems("sc.go", []byte(tt.src), "", []langfeat.UnimportedPackageCandidate{{Name: tt.pkg, ImportPath: tt.path}})
			if len(items) != 1 || len(items[0].AdditionalTextEdits) != 1 {
				t.Fatalf("items = %+v, want one with one edit", items)
			}
			e := items[0].AdditionalTextEdits[0]
			if got := tt.src[:e.Range.StartOffset] + e.NewText + tt.src[e.Range.EndOffset:]; got != tt.want {
				t.Errorf("accepted:\n%q\nwant:\n%q", got, tt.want)
			}
		})
	}
}
