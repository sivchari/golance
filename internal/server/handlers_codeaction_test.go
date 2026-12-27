package server

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/graph"
	"go.lsp.dev/protocol"
)

// An undefined qualifier is offered one import, chosen as organizing imports
// chooses it and titled as gopls titles it, for all of its diagnostics.
func TestHandleCodeAction_AddImportForQualifier(t *testing.T) {
	const declares = "package yaml\n\nfunc Marshal() {}\n\nfunc Unmarshal() {}\n"
	tests := []struct {
		name  string
		files map[string]string
		qual  string
		uses  []string
		title string // empty for no action
		want  string
	}{
		{
			name: "the nearest package declaring every member",
			files: map[string]string{
				"cmd/near/yaml/y.go": "package yaml\n\nfunc Marshal() {}\n",
				"cmd/yaml/y.go":      declares,
				"far/yaml/y.go":      declares,
			},
			qual:  "yaml",
			uses:  []string{"yaml.Unmarshal()", "yaml.Marshal()"},
			title: `Add import:  "example.com/a/cmd/yaml"`,
			want:  `import "example.com/a/cmd/yaml"`,
		},
		{
			name: "what a sibling imports, under its name",
			files: map[string]string{
				"cmd/yaml/y.go": declares,
				"far/yaml/y.go": declares,
				"cmd/other.go":  "package cmd\n\nimport y \"example.com/a/far/yaml\"\n\nfunc Other() { y.Unmarshal() }\n",
			},
			qual:  "y",
			uses:  []string{"y.Marshal()"},
			title: `Add import: y "example.com/a/far/yaml"`,
			want:  `import y "example.com/a/far/yaml"`,
		},
		{
			name:  "the standard library over the workspace",
			files: map[string]string{"util/strings/s.go": "package strings\n\nfunc ToUpper(s string) string { return s }\n"},
			qual:  "strings",
			uses:  []string{`strings.ToUpper("a")`},
			title: `Add import:  "strings"`,
			want:  `import "strings"`,
		},
		{
			name:  "a name the path does not tell",
			files: map[string]string{"server/s.go": "package srv\n\nfunc Serve() {}\n"},
			qual:  "srv",
			uses:  []string{"srv.Serve()"},
			title: `Add import: srv "example.com/a/server"`,
			want:  `import srv "example.com/a/server"`,
		},
		{
			name:  "no package declaring the member",
			files: map[string]string{"cmd/yaml/y.go": declares},
			qual:  "yaml",
			uses:  []string{"yaml.Nothing()"},
		},
		{
			name: "one only the module cache has",
			qual: "lone",
			uses: []string{"lone.New()"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			modCache := t.TempDir()
			writeTempModule(t, filepath.Join(modCache, "example.org", "lone@v1.0.0"), "example.org/lone", "package lone\n\nfunc New() {}\n")
			t.Setenv("GOMODCACHE", modCache)
			src := "package cmd\n\nfunc Run() {\n\t" + strings.Join(tt.uses, "\n\t") + "\n}\n"
			files := map[string]string{"cmd/run.go": src}
			maps.Copy(files, tt.files)
			s, root := newActionServer(t, files, codeActionClient{})
			t.Chdir(root)
			path := filepath.Join(root, "cmd", "run.go")

			var diags []protocol.Diagnostic
			for _, use := range tt.uses {
				i := strings.Index(src, use)
				rng, ok := offsetRangeToLSP([]byte(src), i, i+len(tt.qual))
				if !ok {
					t.Fatalf("no range for %q", use)
				}
				diags = append(diags, protocol.Diagnostic{Range: rng, Message: protocol.String("undefined: " + tt.qual)})
			}
			actions := codeActionsAt(t, s, path, diags[0].Range, protocol.CodeActionContext{
				Diagnostics: diags, Only: []protocol.CodeActionKind{protocol.CodeActionKindQuickFix},
			})
			actions = slices.DeleteFunc(actions, func(a protocol.CodeAction) bool { return !strings.HasPrefix(a.Title, "Add import: ") })
			if tt.title == "" {
				if len(actions) != 0 {
					t.Errorf("got %d add-import actions, first %q, want none", len(actions), actions[0].Title)
				}
				return
			}
			if len(actions) != 1 {
				t.Fatalf("got %d add-import actions, want 1", len(actions))
			}
			action := actionTitled(t, actions, tt.title)
			if got := len(action.Diagnostics); got != len(diags) {
				t.Errorf("the action resolves %d diagnostics, want %d", got, len(diags))
			}
			applyWorkspaceEdit(t, root, action.Edit)
			text, err := os.ReadFile(filepath.Clean(path))
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			if !strings.Contains(string(text), tt.want) {
				t.Errorf("fixed file = %q, want it to hold %q", text, tt.want)
			}
		})
	}
}

// The import fix offers the packages of the workspace that can be imported and
// declare the name at package level outside their tests, and needs no index to
// know them.
func TestAddImportFixes_OffersDeclaringPackages(t *testing.T) {
	root := t.TempDir()
	writeModuleFile(t, root, "go.mod", "module example.com/imp\n\ngo 1.26\n")
	writeModuleFile(t, root, "dep/dep.go", "package dep\n\nfunc New() {}\n")
	writeModuleFile(t, root, "near/near.go", "package near\n\ntype T struct{}\n\nfunc (T) New() {}\n\nfunc NewT() {}\n")
	writeModuleFile(t, root, "near/near_test.go", "package near\n\nfunc New() {}\n")
	writeModuleFile(t, root, "near/internal/hidden/hidden.go", "package hidden\n\nfunc New() {}\n")
	// More commands than a symbol search returns, all sorting before dep, each
	// declaring the name where it cannot be imported.
	for i := range workspaceSymbolLimit {
		writeModuleFile(t, root, fmt.Sprintf("cmd/c%03d/main.go", i), "package main\n\nfunc New() {}\n\nfunc main() {}\n")
	}
	path := writeModuleFile(t, root, "main.go", "package main\n\nfunc main() { New() }\n")
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	s := newWorkspaceOnlyServerAt(t, root, snap)
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// A canceled request parses nothing, so it has no candidates to offer.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if got := s.addImportFixes(canceled, path, text, bytes.Index(text, []byte("New")), "New"); got != nil {
		t.Errorf("addImportFixes of a canceled request = %v, want nil", got)
	}

	var titles []string
	for _, a := range s.addImportFixes(t.Context(), path, text, bytes.Index(text, []byte("New")), "New") {
		titles = append(titles, a.Title)
	}
	if want := []string{`Import "example.com/imp/dep" as dep`}; !slices.Equal(titles, want) {
		t.Errorf("addImportFixes offers %v, want %v", titles, want)
	}
}
