package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
)

// Which package organizing imports adds for a name several packages have, as
// gopls chooses it: the file's siblings' import, then the standard library's,
// then the one the workspace's import graph has.
func TestHandleCodeAction_OrganizeImportsChoosesAmongPackagesOfOneName(t *testing.T) {
	const goMod = "module example.com/a\n\ngo 1.26\n\nrequire example.com/ext v0.0.0\n\nreplace example.com/ext => ./ext\n"
	tests := []struct {
		name  string
		files map[string]string
		file  string
		want  string
	}{
		{
			name: "a package of the workspace over one only required",
			files: map[string]string{
				"util/argocd/argocd.go": "package service\n\nfunc New() {}\n",
				"ext/service/s.go":      "package service\n\nfunc New() {}\n",
				"cmd/run.go":            "package cmd\n\nfunc Run() { service.New() }\n",
			},
			file: "cmd/run.go",
			want: `import service "example.com/a/util/argocd"`,
		},
		{
			name: "a dependency in use over one that is not",
			files: map[string]string{
				"ext/assert/assert.go":   "package assert\n\nfunc Equal() {}\n",
				"ext/zz/kit/assert/a.go": "package assert\n\nfunc Equal() {}\n",
				"user/user.go":           "package user\n\nimport \"example.com/ext/zz/kit/assert\"\n\nfunc U() { assert.Equal() }\n",
				"cmd/run.go":             "package cmd\n\nfunc Run() { assert.Equal() }\n",
			},
			file: "cmd/run.go",
			want: `import "example.com/ext/zz/kit/assert"`,
		},
		{
			name: "what a sibling file imports",
			files: map[string]string{
				"util/argocd/argocd.go": "package service\n\nfunc New() {}\n",
				"ext/service/s.go":      "package service\n\nfunc New() {}\n",
				"cmd/other.go":          "package cmd\n\nimport \"example.com/ext/service\"\n\nfunc Other() { service.New() }\n",
				"cmd/run.go":            "package cmd\n\nfunc Run() { service.New() }\n",
			},
			file: "cmd/run.go",
			want: `import "example.com/ext/service"`,
		},
		{
			name: "the standard library over the workspace",
			files: map[string]string{
				"util/strings/s.go": "package strings\n\nfunc ToUpper(s string) string { return s }\n",
				"cmd/run.go":        "package cmd\n\nfunc Run() { strings.ToUpper(\"a\") }\n",
			},
			file: "cmd/run.go",
			want: `import "strings"`,
		},
		{
			name: "only a package that has every name the file uses",
			files: map[string]string{
				"util/argocd/argocd.go": "package service\n\nfunc New() {}\n",
				"util/full/full.go":     "package service\n\nfunc New() {}\n\nfunc Stop() {}\n",
				"cmd/run.go":            "package cmd\n\nfunc Run() {\n\tservice.New()\n\tservice.Stop()\n}\n",
			},
			file: "cmd/run.go",
			want: `import service "example.com/a/util/full"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string]string{"go.mod": goMod, "ext/go.mod": "module example.com/ext\n\ngo 1.26\n"}
			for name, content := range tt.files {
				files[name] = content
			}
			s, root := newActionServer(t, files, codeActionClient{})
			path := filepath.Join(root, filepath.FromSlash(tt.file))
			actions := codeActionsAt(t, s, path, protocol.Range{}, protocol.CodeActionContext{
				Only: []protocol.CodeActionKind{protocol.CodeActionKindSourceOrganizeImports},
			})
			applyWorkspaceEdit(t, root, actionTitled(t, actions, "Organize imports").Edit)
			text, err := os.ReadFile(filepath.Clean(path))
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			if !strings.Contains(string(text), tt.want) {
				t.Errorf("organized file = %q, want it to hold %q", text, tt.want)
			}
		})
	}
}
