package langfeat_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"testing"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/langfeat"
)

// TestURLLinks pins what gopls links in a file's strings and comments, each
// as "linked text -> target".
func TestURLLinks(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want []string
	}{
		{
			name: "urls of comments and strings, strings first",
			src:  "// See https://go.dev/ref/spec.\nconst u = \"http://example.org/a?b=1\"\n",
			want: []string{"http://example.org/a?b=1 -> http://example.org/a?b=1", "https://go.dev/ref/spec -> https://go.dev/ref/spec"},
		},
		{
			name: "a host without a scheme",
			src:  "// Import golang.org/x/tools, or mail a@example.com.\n",
			want: []string{"golang.org/x/tools -> https://golang.org/x/tools", "a@example.com -> https://a@example.com"},
		},
		{
			name: "addresses",
			src:  "// Listen on 10.0.0.1:8080 and [::1]:80.\n",
			want: []string{"10.0.0.1:8080 -> https://10.0.0.1:8080", "[::1]:80 -> https://[::1]:80"},
		},
		{
			name: "issues, each its own",
			src:  "// Fixes golang/go#1 and argoproj/argo-cd#2.\n",
			want: []string{"golang/go#1 -> https://github.com/golang/go/issues/1", "argoproj/argo-cd#2 -> https://github.com/argoproj/argo-cd/issues/2"},
		},
		{
			name: "other schemes, import paths and prose are no links",
			src:  "import _ \"example.com/a\"\n\n// Sent by mailto:x@y.com or ftp://a.org. The end. a: b\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := "package p\n\n" + tt.src
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "/p/a.go", src, parser.ParseComments|parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("ParseFile: %v", err)
			}
			cp := check.FromSource("", "/p", fset, []*ast.File{f}, nil, nil, map[string][]byte{"/p/a.go": []byte(src)})
			links, err := langfeat.URLLinks(cp, "/p/a.go")
			if err != nil {
				t.Fatalf("URLLinks: %v", err)
			}
			var got []string
			for _, l := range links {
				got = append(got, src[l.Range.StartOffset:l.Range.EndOffset]+" -> "+l.Target)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("URLLinks = %q, want %q", got, tt.want)
			}
		})
	}
}
