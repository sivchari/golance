package server

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// As in gopls, the packages organizing imports chooses among declare what the
// editor has of them, saved or not.
func TestHandleCodeAction_OrganizeImportsSeesUnsavedDeclarations(t *testing.T) {
	const (
		empty    = "package util\n"
		declares = "package util\n\nfunc NewThing() {}\n"
	)
	tests := []struct {
		name          string
		saved, edited map[string]string
		want          string
	}{
		{
			name:   "declared",
			saved:  map[string]string{"a/util/u.go": empty},
			edited: map[string]string{"a/util/u.go": declares},
			want:   `import "example.com/a/a/util"`,
		},
		{
			name:   "removed",
			saved:  map[string]string{"a/util/u.go": declares, "z/util/u.go": declares},
			edited: map[string]string{"a/util/u.go": empty},
			want:   `import "example.com/a/z/util"`,
		},
		{
			name:   "declared in a file with a syntax error",
			saved:  map[string]string{"a/util/u.go": empty},
			edited: map[string]string{"a/util/u.go": declares + "\nfunc (\n"},
			want:   `import "example.com/a/a/util"`,
		},
		{
			name:   "declared in a file not yet saved",
			saved:  map[string]string{"a/util/u.go": empty},
			edited: map[string]string{"a/util/more.go": declares},
			want:   `import "example.com/a/a/util"`,
		},
		{
			name:  "a file not yet saved that the build excludes",
			saved: map[string]string{"a/util/u.go": empty, "z/util/u.go": declares},
			edited: map[string]string{
				"a/util/more.go": "//go:build ignore\n\n" + declares,
				"a/util/x.go":    "package other\n\nfunc NewThing() {}\n",
			},
			want: `import "example.com/a/z/util"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string]string{"cmd/run.go": "package cmd\n\nfunc Run() { util.NewThing() }\n"}
			maps.Copy(files, tt.saved)
			s, root := newActionServer(t, files, codeActionClient{})
			for name, content := range tt.edited {
				openDoc(t, s, filepath.Join(root, filepath.FromSlash(name)), content)
			}
			path := filepath.Join(root, "cmd", "run.go")
			actions := codeActionsAt(t, s, path, protocol.Range{}, protocol.CodeActionContext{
				Only: []protocol.CodeActionKind{protocol.CodeActionKindSourceOrganizeImports},
			})
			// The files on disk do not build: what the editor has is unsaved.
			applyFileEdits(t, path, actionTitled(t, actions, "Organize imports").Edit.Changes[uri.File(path)])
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
