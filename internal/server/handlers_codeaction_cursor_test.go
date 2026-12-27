package server

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/langfeat"
)

// A request is made on every cursor move, so what it costs is pinned by what
// it does rather than by how long that takes on the machine running the test.

// largeActionFiles is a package of one file holding funcs functions beside a
// call within the package and one into another.
func largeActionFiles(funcs int) map[string]string {
	var b strings.Builder
	b.WriteString("package p\n\nimport (\n\t\"strings\"\n\n\t\"example.com/a/q\"\n)\n\ntype T struct{ A, B int }\n")
	b.WriteString("\nfunc helper(s string) string { return s + \"!\" }\n\nfunc useHelper(s string) string { return helper(q.Join(s, \"y\")) }\n")
	for i := range funcs {
		fmt.Fprintf(&b, "\nfunc F%d(s string, n int) string {\n\tv := T{A: n}\n\tfor i := range n {\n\t\tif i > v.A {\n\t\t\ts += strings.Repeat(\"x\", i)\n\t\t} else {\n\t\t\ts = strings.TrimSpace(s)\n\t\t}\n\t}\n\treturn s\n}\n", i)
	}
	return map[string]string{"p/p.go": b.String(), "q/q.go": "package q\n\nfunc Join(a, b string) string { return a + b }\n"}
}

// The calls of largeActionFiles.
const (
	localCall   = "helper(q.Join(s, \"y\"))"
	foreignCall = "q.Join(s, \"y\")"
)

func largeActionServer(t testing.TB, funcs int) (*Server, string) {
	t.Helper()
	s, root := newActionServer(t, largeActionFiles(funcs), codeActionClient{resolve: true, documentChanges: true, createFile: true})
	return s, filepath.Join(root, "p", "p.go")
}

var (
	cursorMove = protocol.CodeActionContext{TriggerKind: protocol.CodeActionTriggerKindAutomatic}
	invoked    = protocol.CodeActionContext{TriggerKind: protocol.CodeActionTriggerKindInvoked}
)

// workDone counts what a server does for code action requests.
type workDone struct {
	planned int
	loaded  []string
}

func countWork(s *Server) *workDone {
	done := &workDone{}
	plan, load := s.planRefactorings, s.loadPackage
	s.planRefactorings = func(q *langfeat.ActionQuery) ([]langfeat.Refactoring, error) {
		done.planned++
		return plan(q)
	}
	s.loadPackage = func(ctx context.Context, ws *workspace, pkgPath string) (*check.CheckedPackage, error) {
		done.loaded = append(done.loaded, pkgPath)
		return load(ctx, ws, pkgPath)
	}
	return done
}

func TestHandleCodeAction_ACursorMovePlansNothing(t *testing.T) {
	s, path := largeActionServer(t, 1)
	done := countWork(s)
	at := spanOf(t, path, foreignCall)

	if got := codeActionsAt(t, s, path, at, cursorMove); len(got) != 0 {
		t.Errorf("a cursor move offers %d actions without a diagnostic", len(got))
	}
	if done.planned != 0 || len(done.loaded) != 0 {
		t.Errorf("a cursor move planned %d times and loaded %q", done.planned, done.loaded)
	}

	// The counts do see the work of a request that asks for refactorings:
	// inlining is planned while listing, which reads the callee's package.
	offered := codeActionsAt(t, s, path, at, invoked)
	if !slices.ContainsFunc(offered, func(a protocol.CodeAction) bool { return strings.HasPrefix(a.Title, "Inline call") }) {
		t.Error("inlining is not offered")
	}
	if done.planned != 1 || !slices.Equal(done.loaded, []string{"example.com/a/q"}) {
		t.Errorf("listing planned %d times and loaded %q", done.planned, done.loaded)
	}

	done.loaded = nil
	codeActionsAt(t, s, path, spanOf(t, path, localCall), invoked)
	if slices.ContainsFunc(done.loaded, func(p string) bool { return p != "example.com/a/q" && p != "example.com/a/p" }) {
		t.Errorf("a call within the package loaded %q", done.loaded)
	}
}

func TestHandleCodeAction_ACursorMoveCostsTheSameOnALargeFile(t *testing.T) {
	allocations := func(funcs int) float64 {
		s, path := largeActionServer(t, funcs)
		at := spanOf(t, path, foreignCall)
		codeActionsAt(t, s, path, at, invoked) // check the package once
		raw := mustMarshal(t, &protocol.CodeActionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
			Range:        at,
			Context:      cursorMove,
		})
		return testing.AllocsPerRun(20, func() {
			if _, err := s.handleCodeAction(context.Background(), raw); err != nil {
				t.Errorf("handleCodeAction: %v", err)
			}
		})
	}
	// Parsing or walking the file takes thousands of allocations more for
	// the larger one; reading it takes as many for both.
	small, large := allocations(1), allocations(600)
	if large > 2*small {
		t.Errorf("a cursor move allocates %.0f times with 1 function and %.0f with 600", small, large)
	}
}

// BenchmarkHandleCodeAction_LargeFile reports how long code action requests
// take on a file of about 100 KiB.
func BenchmarkHandleCodeAction_LargeFile(b *testing.B) {
	for _, tc := range []struct {
		name, at string
		ctx      protocol.CodeActionContext
	}{
		{"cursor move", "strings.Repeat(\"x\", i)", cursorMove},
		{"refactorings", "strings.Repeat(\"x\", i)", protocol.CodeActionContext{Only: []protocol.CodeActionKind{"refactor"}}},
		{"everything", "strings.Repeat(\"x\", i)", invoked},
		{"call within the package", localCall, invoked},
		{"call into another package", foreignCall, invoked},
	} {
		b.Run(tc.name, func(b *testing.B) {
			s, path := largeActionServer(b, 600)
			raw := mustMarshal(b, &protocol.CodeActionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
				Range:        spanOf(b, path, tc.at),
				Context:      tc.ctx,
			})
			var took []time.Duration
			for b.Loop() {
				start := time.Now()
				if _, err := s.handleCodeAction(context.Background(), raw); err != nil {
					b.Fatalf("handleCodeAction: %v", err)
				}
				took = append(took, time.Since(start))
			}
			slices.Sort(took)
			b.ReportMetric(float64(took[len(took)*95/100].Microseconds())/1000, "p95-ms")
		})
	}
}
