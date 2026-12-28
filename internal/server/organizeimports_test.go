package server

import (
	"log"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
	goimports "golang.org/x/tools/imports"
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

// Organizing imports adds packages of the standard library, of the import
// graph and of the required modules. x/tools is never asked to search the
// module cache, so a name none of them has stays undeclared, where gopls
// would import a module go.mod does not require.
func TestHandleCodeAction_OrganizeImportsAddsOnlyWhatTheBuildHas(t *testing.T) {
	const goMod = "module example.com/a\n\ngo 1.26\n\nrequire example.com/ext v0.0.0\n\nreplace example.com/ext => ./ext\n"
	graphPackages := map[string]string{
		"ext/service/s.go":      "package service\n\nfunc New() {}\n\nfunc Stop() {}\n",
		"util/argocd/argocd.go": "package service\n\nfunc New() {}\n\nfunc Stop() {}\n",
	}
	tests := []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{
			name:  "decided by the graph",
			files: map[string]string{"cmd/run.go": "package cmd\n\nfunc Run() { service.New() }\n"},
			want:  []string{`service "example.com/a/util/argocd"`},
		},
		{
			name:  "one of the graph and one of the standard library",
			files: map[string]string{"cmd/run.go": "package cmd\n\nfunc Run() { service.New(); strings.ToUpper(\"a\") }\n"},
			want:  []string{`service "example.com/a/util/argocd"`, `"strings"`},
		},
		{
			name: "what a sibling imports for another symbol",
			files: map[string]string{
				"cmd/other.go": "package cmd\n\nimport \"example.com/ext/service\"\n\nfunc Other() { service.New() }\n",
				"cmd/run.go":   "package cmd\n\nfunc Run() { service.Stop() }\n",
			},
			want: []string{`"example.com/ext/service"`},
		},
		{
			name:  "one of the graph beside one only the module cache has",
			files: map[string]string{"cmd/run.go": "package cmd\n\nfunc Run() { service.New(); lone.New() }\n"},
			want:  []string{`service "example.com/a/util/argocd"`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			modCache := t.TempDir()
			writeTempModule(t, filepath.Join(modCache, "example.org", "lone@v1.0.0"), "example.org/lone", "package lone\n\nfunc New() {}\n")
			t.Setenv("GOMODCACHE", modCache)
			files := map[string]string{"go.mod": goMod, "ext/go.mod": "module example.com/ext\n\ngo 1.26\n"}
			maps.Copy(files, graphPackages)
			maps.Copy(files, tt.files)
			s, root := newActionServer(t, files, codeActionClient{})
			// An editor starts the server in the workspace, whose modules are
			// those x/tools would search.
			t.Chdir(root)
			path := filepath.Join(root, "cmd", "run.go")

			var logged lockedBuffer
			previous := log.Writer()
			log.SetOutput(&logged)
			goimports.Debug = true
			actions := codeActionsAt(t, s, path, protocol.Range{}, protocol.CodeActionContext{
				Only: []protocol.CodeActionKind{protocol.CodeActionKindSourceOrganizeImports},
			})
			goimports.Debug = false
			log.SetOutput(previous)

			if calls := strings.Count(logged.String(), "fixImports(filename="); calls != 0 {
				t.Errorf("x/tools organized the imports %d times, want 0", calls)
			}
			applyFileEdits(t, path, actionTitled(t, actions, "Organize imports").Edit.Changes[uri.File(path)])
			text, err := os.ReadFile(filepath.Clean(path))
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			for _, want := range tt.want {
				if !strings.Contains(string(text), want) {
					t.Errorf("organized file = %q, want it to hold %q", text, want)
				}
			}
			if strings.Contains(string(text), "example.org/lone") {
				t.Errorf("organized file = %q, imports a module go.mod does not require", text)
			}
		})
	}
}

func writeTempModule(t *testing.T, dir, path, source string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeTempFile(t, dir, "go.mod", "module "+path+"\n\ngo 1.26\n")
	writeTempFile(t, dir, "lib.go", source)
}

// A file's import is known by the name of its package, which its path need
// not tell, so that no second package of that name is added.
func TestHandleCodeAction_OrganizeImportsKeepsAnImportNamedOtherwiseThanItsPath(t *testing.T) {
	const run = "package cmd\n\nimport \"example.com/a/util/argocd\"\n\nfunc Run() { service.New() }\n"
	s, root := newActionServer(t, map[string]string{
		"util/argocd/argocd.go":  "package service\n\nfunc New() {}\n",
		"cmd/zz/service/s.go":    "package service\n\nfunc New() {}\n",
		"cmd/zz/service/in/i.go": "package in\n",
		"cmd/run.go":             run,
	}, codeActionClient{})
	// An editor starts the server in the workspace, where x/tools reads the
	// name of an imported package.
	t.Chdir(root)
	path := filepath.Join(root, "cmd", "run.go")
	for _, action := range codeActionsAt(t, s, path, protocol.Range{}, protocol.CodeActionContext{
		Only: []protocol.CodeActionKind{protocol.CodeActionKindSourceOrganizeImports},
	}) {
		for _, edits := range action.Edit.Changes {
			applyFileEdits(t, path, edits)
		}
	}
	text, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	// As with goimports, the name the path does not tell is written out.
	if want := strings.Replace(run, "import ", "import service ", 1); string(text) != want {
		t.Errorf("organized file = %q, want %q", text, want)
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
		{
			name: "of two the workspace imports, the one more of it imports",
			files: map[string]string{
				"ext/yaml/y.go":    "package yaml\n\nfunc Marshal() {}\n",
				"ext/zz/yaml/y.go": "package yaml\n\nfunc Marshal() {}\n",
				"one/one.go":       "package one\n\nimport \"example.com/ext/yaml\"\n\nfunc O() { yaml.Marshal() }\n",
				"two/two.go":       "package two\n\nimport \"example.com/ext/zz/yaml\"\n\nfunc T() { yaml.Marshal() }\n",
				"three/three.go":   "package three\n\nimport \"example.com/ext/zz/yaml\"\n\nfunc T() { yaml.Marshal() }\n",
				"cmd/run.go":       "package cmd\n\nfunc Run() { yaml.Marshal() }\n",
			},
			file: "cmd/run.go",
			want: `import "example.com/ext/zz/yaml"`,
		},
		{
			name: "a dependency the workspace imports over a nearer one it does not",
			files: map[string]string{
				"go.mod":               goMod + "\nrequire example.com/near v0.0.0\n\nreplace example.com/near => ./cmd/near\n",
				"cmd/near/go.mod":      "module example.com/near\n\ngo 1.26\n",
				"cmd/near/yaml/y.go":   "package yaml\n\nfunc Marshal() {}\n",
				"cmd/near/helper/h.go": "package helper\n\nimport \"example.com/near/yaml\"\n\nfunc H() { yaml.Marshal() }\n",
				"ext/yaml/y.go":        "package yaml\n\nfunc Marshal() {}\n",
				"user/user.go":         "package user\n\nimport (\n\t\"example.com/ext/yaml\"\n\t\"example.com/near/helper\"\n)\n\nfunc U() {\n\tyaml.Marshal()\n\thelper.H()\n}\n",
				"cmd/run.go":           "package cmd\n\nfunc Run() { yaml.Marshal() }\n",
			},
			file: "cmd/run.go",
			want: `import "example.com/ext/yaml"`,
		},
		{
			name: "not one the file already imports under another name",
			files: map[string]string{
				"ext/yaml/y.go":    "package yaml\n\nfunc Marshal() {}\n",
				"ext/zz/yaml/y.go": "package yaml\n\nfunc Marshal() {}\n",
				"one/one.go":       "package one\n\nimport \"example.com/ext/yaml\"\n\nfunc O() { yaml.Marshal() }\n",
				"two/two.go":       "package two\n\nimport \"example.com/ext/yaml\"\n\nfunc T() { yaml.Marshal() }\n",
				"three/three.go":   "package three\n\nimport \"example.com/ext/zz/yaml\"\n\nfunc T() { yaml.Marshal() }\n",
				"cmd/run.go":       "package cmd\n\nimport extyaml \"example.com/ext/yaml\"\n\nfunc Run() {\n\textyaml.Marshal()\n\tyaml.Marshal()\n}\n",
			},
			file: "cmd/run.go",
			want: `"example.com/ext/zz/yaml"`,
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
