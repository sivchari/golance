package server

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
)

// Every way an import is written puts those of the local setting after the
// others, and no longer once the setting is gone.
func TestLocalSetting_GroupsImports(t *testing.T) {
	// core sorts before dep, so only the setting puts it last.
	const grouped = "\t\"example.com/a/dep\"\n\n\t\"example.com/a/core\"\n"
	s, root := newActionServer(t, map[string]string{
		"core/core.go":  "package core\n\ntype T struct{}\n\nfunc New() int { return 0 }\n",
		"dep/dep.go":    "package dep\n\nimport \"example.com/a/core\"\n\ntype S struct{ F core.T }\n",
		"organize/a.go": "package app\n",
		"add/a.go":      "package app\n",
		"complete/a.go": "package app\n",
		"refactor/a.go": "package app\n",
		"unset/a.go":    "package app\n",
	}, codeActionClient{})
	s.setCompletionClient(snippetClient())
	s.completions.stdWait = time.Minute
	s.applyInitializationOptions(protocol.LSPAny(`{"local": "example.com/a/core", "completeFunctionCalls": false}`))
	var path string // the file of the running subtest

	// edited opens src, its "<>" marking the cursor, applies what fix returns
	// there and returns the result.
	edited := func(t *testing.T, src string, fix func(t *testing.T, at protocol.Position)) string {
		t.Helper()
		offset := strings.Index(src, "<>")
		src = strings.Replace(src, "<>", "", 1)
		rng, ok := offsetRangeToLSP([]byte(src), offset, offset)
		if !ok {
			t.Fatal("no position for the cursor")
		}
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		openDoc(t, s, path, src)
		fix(t, rng.Start)
		out, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		return string(out)
	}
	// action applies the action whose title starts with title. missing is
	// reported undefined at the cursor, if not empty.
	action := func(kind protocol.CodeActionKind, title, missing string) func(*testing.T, protocol.Position) {
		return func(t *testing.T, at protocol.Position) {
			t.Helper()
			ctx := protocol.CodeActionContext{Only: []protocol.CodeActionKind{kind}}
			if missing != "" {
				end := protocol.Position{Line: at.Line, Character: at.Character + uint32(len("core"))}
				ctx.Diagnostics = []protocol.Diagnostic{{Range: protocol.Range{Start: at, End: end}, Message: protocol.String("undefined: " + missing)}}
			}
			actions := codeActionsAt(t, s, path, protocol.Range{Start: at, End: at}, ctx)
			i := slices.IndexFunc(actions, func(a protocol.CodeAction) bool { return strings.HasPrefix(a.Title, title) })
			if i < 0 {
				t.Fatalf("no action titled %q", title)
			}
			chosen := &actions[i]
			if chosen.Edit == nil {
				var err error
				if chosen, err = resolveAction(s, chosen); err != nil {
					t.Fatalf("resolve %q: %v", title, err)
				}
			}
			applyWorkspaceEdit(t, root, chosen.Edit)
		}
	}
	complete := func(t *testing.T, at protocol.Position) {
		t.Helper()
		items, _ := completionAt(t, s, path, at)
		item := itemLabeled(t, items, "New")
		edit, ok := item.TextEdit.(*protocol.InsertReplaceEdit)
		// Without completeFunctionCalls an item writes the name alone.
		if !ok || edit.NewText != "New" {
			t.Fatalf("TextEdit = %+v, want New", item.TextEdit)
		}
		applyFileEdits(t, path, append([]protocol.TextEdit{{Range: edit.Replace, NewText: edit.NewText}}, item.AdditionalTextEdits...))
	}

	tests := []struct {
		dir, src string
		fix      func(*testing.T, protocol.Position)
	}{
		{
			dir: "organize",
			src: "package app\n\nimport (\n\t\"example.com/a/core\"\n\t\"example.com/a/dep\"\n)\n\n<>var _, _ = core.New, dep.S{}\n",
			fix: action(protocol.CodeActionKindSourceOrganizeImports, "Organize", ""),
		},
		{
			dir: "add",
			src: "package app\n\nimport \"example.com/a/dep\"\n\nvar _, _ = <>core.New, dep.S{}\n",
			fix: action(protocol.CodeActionKindQuickFix, "Add import", "core"),
		},
		{
			dir: "complete",
			src: "package app\n\nimport \"example.com/a/dep\"\n\nvar _, _ = core.N<>, dep.S{}\n",
			fix: complete,
		},
		{
			dir: "refactor",
			src: "package app\n\nimport \"example.com/a/dep\"\n\nvar _ = dep.S{<>}\n",
			fix: action(protocol.CodeActionKindRefactorRewrite, "Fill ", ""),
		},
	}
	for _, tt := range tests {
		t.Run(tt.dir, func(t *testing.T) {
			path = filepath.Join(root, tt.dir, "a.go")
			if got := edited(t, tt.src, tt.fix); !strings.Contains(got, grouped) {
				t.Errorf("file =\n%s\nwant it to hold\n%s", got, grouped)
			}
		})
	}

	// goimports keeps the prefix in a variable of its package.
	t.Run("unset afterwards", func(t *testing.T) {
		s.applyInitializationOptions(nil)
		path = filepath.Join(root, "unset", "a.go")
		const one = "\t\"example.com/a/core\"\n\t\"example.com/a/dep\"\n"
		src := "package app\n\nimport (\n\t\"example.com/a/dep\"\n\t\"example.com/a/core\"\n)\n\n<>var _, _ = core.New, dep.S{}\n"
		if got := edited(t, src, action(protocol.CodeActionKindSourceOrganizeImports, "Organize", "")); !strings.Contains(got, one) {
			t.Errorf("file =\n%s\nwant one group\n%s", got, one)
		}
	})
}
