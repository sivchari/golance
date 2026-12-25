package server

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// A type error may be fixed by an analyzer, a refactoring and a fix made from
// the syntax alone, and the list must not offer the same thing twice.
func TestAnalysis_OneQuickFixPerResult(t *testing.T) {
	tests := []struct {
		name string
		src  string
		// want is what every offered result still contains.
		want string
		// titles are the quick fixes left once the analyzers have reported.
		titles []string
	}{
		{
			name: "no new variables", src: "package m\n\nfunc F() {\n\tx := 1\n\tx := 2\n\t_ = x\n}\n",
			want: "x = 2", titles: []string{"Change ':=' to '='"},
		},
		{
			name: "no new range variables", src: "package m\n\nfunc F(s []int) {\n\tvar i int\n\tfor i := range s {\n\t\t_ = i\n\t}\n\tfor _ := range s {\n\t}\n\t_ = i\n}\n",
			want: "for _ = range s", titles: []string{"Change ':=' to '='"},
		},
		{
			name: "too many return values", src: "package m\n\nfunc F() {\n\treturn 1\n}\n",
			want: "\treturn\n", titles: []string{"Delete return values"},
		},
		{
			name: "returned call", src: "package m\n\nfunc g() int { return 1 }\n\nfunc F() {\n\treturn g()\n}\n",
			want: "\tg()\n\treturn\n", titles: []string{"Delete return values"},
		},
		{
			name: "unused variable", src: "package m\n\nfunc F() {\n\tx := 1\n}\n",
			want: "func F() {\n}\n", titles: []string{"Remove variable x"},
		},
		{
			name: "unused declaration", src: "package m\n\nfunc F() {\n\tvar x int\n}\n",
			want: "func F() {\n}\n", titles: []string{"Remove variable x"},
		},
		{
			name: "unused result of a call", src: "package m\n\nfunc g() int { return 1 }\n\nfunc F() {\n\tx := g()\n}\n",
			want: "\t_ = g()\n", titles: []string{"Remove variable x"},
		},
		{
			name: "unused variable assigned again", src: "package m\n\nfunc F() {\n\tx := 1\n\tx = 2\n}\n",
			want: "\t_ = 1\n\t_ = 2\n", titles: []string{"Remove variable x"},
		},
		{
			name: "returned receive", src: "package m\n\nfunc F(c chan int) {\n\treturn <-c\n}\n",
			want: "<-c",
		},
	}
	for _, tt := range tests {
		for _, resolve := range []bool{false, true} {
			name := tt.name
			if resolve {
				name += " resolved later"
			}
			t.Run(name, func(t *testing.T) {
				s, log, root := newAnalysisServer(t, map[string]string{"a.go": tt.src})
				s.actionClient.Store(&codeActionClient{resolve: resolve})
				file := filepath.Join(root, "a.go")
				didOpenFile(t, s, file, tt.src)
				got := log.await(t, file, "with the type error", hasSources("compiler"))
				awaitAnalysis(t, s, file)

				actions := codeActions(t, s, file, got.Diagnostics)
				var titles []string
				for i := range actions {
					titles = append(titles, actions[i].Title)
					if result := quickFixResult(t, s, file, []byte(tt.src), &actions[i]); !strings.Contains(result, tt.want) {
						t.Errorf("%q leaves %q, want it to contain %q", actions[i].Title, result, tt.want)
					}
				}
				if !slices.Equal(titles, tt.titles) {
					t.Errorf("titles = %q, want %q", titles, tt.titles)
				}
			})
		}
	}
}

// awaitAnalysis waits until the analyzers have run over file's package.
func awaitAnalysis(t *testing.T, s *Server, file string) {
	t.Helper()
	analyzed := func() bool {
		s.analyzers.mu.Lock()
		defer s.analyzers.mu.Unlock()
		for _, u := range s.analyzers.units {
			if slices.Contains(u.files, file) {
				return u.doneHash != ""
			}
		}
		return false
	}
	deadline := time.After(publishWait)
	for !analyzed() {
		select {
		case <-time.After(10 * time.Millisecond):
		case <-deadline:
			t.Fatal("the package was not analyzed")
		}
	}
}

// quickFixResult returns the content of file after action, resolving it first
// if it carries no edit.
func quickFixResult(t *testing.T, s *Server, file string, src []byte, action *protocol.CodeAction) string {
	t.Helper()
	edit := action.Edit
	if edit == nil {
		res, err := s.handleCodeActionResolve(context.Background(), mustMarshal(t, action))
		if err != nil {
			t.Fatalf("resolve %q: %v", action.Title, err)
		}
		resolved, ok := res.(*protocol.CodeAction)
		if !ok {
			t.Fatalf("resolve returned %T", res)
		}
		edit = resolved.Edit
	}
	edits := edit.Changes[uri.File(file)]
	for _, change := range edit.DocumentChanges {
		doc, ok := change.(*protocol.TextDocumentEdit)
		if !ok {
			t.Fatalf("%q changes %T", action.Title, change)
		}
		for _, e := range doc.Edits {
			text, ok := e.(*protocol.TextEdit)
			if !ok {
				t.Fatalf("%q has an edit of type %T", action.Title, e)
			}
			edits = append(edits, *text)
		}
	}
	return applyTextEdits(t, src, edits)
}
