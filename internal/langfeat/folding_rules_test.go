package langfeat_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"testing"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/langfeat"
)

// TestFoldingRanges_Shapes pins what gopls folds, in "line:col-line:col kind"
// with 1-based byte columns.
func TestFoldingRanges_Shapes(t *testing.T) {
	tests := []struct {
		name string
		src  string
		opts []langfeat.FoldingOption
		want []string
	}{
		{
			name: "block ends before the closing brace",
			src:  "package p\n\nfunc F() {\n\tprintln()\n}\n",
			want: []string{"3:11-5:1 "},
		},
		{
			name: "block folding lines keeps the closing brace's line",
			src:  "package p\n\nfunc F() {\n\tprintln()\n}\n",
			opts: []langfeat.FoldingOption{langfeat.LineFoldingOnly()},
			want: []string{"3:11-4:11 "},
		},
		{
			name: "struct body",
			src:  "package p\n\ntype S struct {\n\tA int\n}\n",
			want: []string{"3:16-5:1 "},
		},
		{
			name: "a //line directive, as generated files have, moves no fold",
			src:  "package p\n\n//line gen.y:900\nfunc F() {\n\tprintln(1,\n\t\t2)\n}\n",
			opts: []langfeat.FoldingOption{langfeat.LineFoldingOnly()},
			want: []string{"4:11-6:5 "},
		},
		{
			name: "call and composite literal arguments",
			src:  "package p\n\nvar x = append([]int{\n\t1,\n},\n\t2)\n",
			want: []string{"3:16-6:3 ", "3:22-5:1 "},
		},
		{
			name: "call folding lines",
			src:  "package p\n\nvar x = max(\n\t1,\n\t2,\n)\n",
			opts: []langfeat.FoldingOption{langfeat.LineFoldingOnly()},
			want: []string{"3:13-5:4 "},
		},
		{
			name: "nothing but the closing line to hide",
			src:  "package p\n\nvar x = max(1,\n\t2)\n",
			opts: []langfeat.FoldingOption{langfeat.LineFoldingOnly()},
			want: nil,
		},
		{
			name: "empty brackets",
			src:  "package p\n\nvar x = []int{}\n",
			want: nil,
		},
		{
			name: "parameter, result and type parameter lists",
			src:  "package p\n\nfunc F[\n\tT any,\n](\n\ta T,\n) (\n\tint,\n) {\n\treturn 0\n}\n",
			want: []string{"3:8-5:1 ", "5:3-7:1 ", "7:4-9:1 ", "9:4-11:1 "},
		},
		{
			name: "case and comm clauses fold after their colon",
			src:  "package p\n\nfunc F(c chan int) {\n\tswitch {\n\tcase true:\n\t\tprintln()\n\t}\n\tselect {\n\tcase <-c:\n\t\tprintln()\n\tdefault:\n\t}\n}\n",
			want: []string{"3:8-3:18 ", "3:21-13:1 ", "4:10-7:2 ", "5:12-6:12 ", "8:10-12:2 ", "9:11-10:12 "},
		},
		{
			name: "parenthesized declarations",
			src:  "package p\n\nimport (\n\t\"fmt\"\n)\n\nconst (\n\ta = 1\n)\n\nvar (\n\t_ = fmt.Sprint\n)\n\ntype (\n\tb int\n)\n",
			want: []string{"3:9-5:1 imports", "7:8-9:1 ", "11:6-13:1 ", "15:7-17:1 "},
		},
		{
			name: "raw string",
			src:  "package p\n\nvar x = `a\nb`\n",
			opts: []langfeat.FoldingOption{langfeat.LineFoldingOnly()},
			want: []string{"3:9-4:3 "},
		},
		{
			name: "line comments fold from the first one's end",
			src:  "// Package p is here.\n// Second.\npackage p\n",
			want: []string{"1:22-2:11 comment"},
		},
		{
			name: "block comment folds from its first line's end",
			src:  "package p\n\n/* first\nsecond */\n",
			want: []string{"3:9-4:10 comment"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "/p/a.go", tt.src, parser.ParseComments|parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("ParseFile: %v", err)
			}
			cp := check.FromSource("", "/p", fset, []*ast.File{f}, nil, nil, map[string][]byte{"/p/a.go": []byte(tt.src)})
			ranges, err := langfeat.FoldingRanges(cp, "/p/a.go", tt.opts...)
			if err != nil {
				t.Fatalf("FoldingRanges: %v", err)
			}
			var got []string
			for _, r := range ranges {
				startLine, startCol := lineCol([]byte(tt.src), r.Range.StartOffset)
				endLine, endCol := lineCol([]byte(tt.src), r.Range.EndOffset)
				kind := map[langfeat.FoldingKind]string{langfeat.FoldComment: "comment", langfeat.FoldImports: "imports"}[r.Kind]
				got = append(got, fmt.Sprintf("%d:%d-%d:%d %s", startLine, startCol, endLine, endCol, kind))
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("FoldingRanges = %q, want %q", got, tt.want)
			}
		})
	}
}
