package langfeat_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/depexport"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/typecheck"
)

const fileCheckEdited = `// Package p is checked twice.
package p

import (
	"fmt"
	"strings"
)

// Greet greets name.
func Greet(name string) string {
	parts := []string{name}
	var s Shape = Square{Side: 2}
	_ = s.Area()
	total := Sum(1, limit)
	list := List[int]{}
	list.Push(total)
	msg := fmt.Sprintf("%s %d", strings.Join(parts, ","), total)
	for i, p := range parts {
		_, _ = i, p
	}
	sq := Square{}
	_ = sq.Side
	return msg
}

const limit = 3
`

const fileCheckOther = `package p

import (
	"fmt"
	"strings"
)

// Shape has an area.
type Shape interface{ Area() int }

// Square is a Shape.
type Square struct {
	Side, Depth int
}

// Area returns the area.
func (q Square) Area() int { return q.Side * q.Side }

// Volume returns the volume.
func (q Square) Volume() int { return q.Area() * q.Depth }

// List is a generic list.
type List[T any] struct{ items []T }

// Push appends v.
func (l *List[T]) Push(v T) { l.items = append(l.items, v) }

// Sum adds a and b.
func Sum(a, b int) int { return a + b }

// Use refers to what completion ranks by.
func Use() {
	fmt.Println(strings.ToUpper("a"), strings.ToUpper("b"), strings.ToUpper("c"))
	fmt.Println(Sum(1, 2), Sum(3, 4), Square{}.Volume(), Square{Depth: 1}.Depth)
	var s Square
	_, _, _ = s.Depth, s.Volume(), s.Volume()
}
`

// prefetchGate is an importer that holds a check of a whole unit, the only one
// that prefetches its imports, while the gate is closed.
type prefetchGate struct {
	types.ImporterFrom
	closed func() <-chan struct{}
}

func (g prefetchGate) Prefetch(ctx context.Context, _ []string) {
	select {
	case <-g.closed():
	case <-ctx.Done():
	}
}

// newFileCheckEngine writes the two-file package and returns an engine over it
// whose checks of the whole unit can be held.
func newFileCheckEngine(t *testing.T) (e *check.Engine, ov *overlay.Overlay, edited string, hold func() (release func())) {
	t.Helper()
	root := t.TempDir()
	for name, text := range map[string]string{
		"go.mod": "module example.com/p\n\ngo 1.26\n",
		"a.go":   fileCheckEdited,
		"b.go":   fileCheckOther,
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	ov = overlay.New()
	depFset := token.NewFileSet()
	depCache := typecheck.NewCache()
	depMeta := depcheck.NewGraphMetadataSource(snap)
	depExp := depexport.NewCache(testCAS, depMeta, depcheck.NewProvider(depMeta, depcheck.Options{}), depexport.Options{})

	var mu sync.Mutex
	gate := make(chan struct{})
	close(gate)
	closed := func() <-chan struct{} {
		mu.Lock()
		defer mu.Unlock()
		return gate
	}
	hold = func() func() {
		mu.Lock()
		defer mu.Unlock()
		held := make(chan struct{})
		gate = held
		return sync.OnceFunc(func() { close(held) })
	}
	e = check.New(check.NewGraphSource(snap, ov), ov, func(context.Context) types.ImporterFrom {
		return prefetchGate{ImporterFrom: typecheck.NewImporter(depFset, nil, depExp, depCache), closed: closed}
	}, check.Options{Limits: &check.Limits{EarlyBytes: 1}})
	t.Cleanup(func() {
		e.Stop()
		e.Wait()
	})
	return e, ov, filepath.Join(root, "a.go"), hold
}

// answers renders what the requests answered from a file check say about every
// position of path, keyed by request and position. A position completion
// cannot rank from ranked, and so answers from the whole package, has no
// completion entry.
func answers(t *testing.T, ranked, file *check.CheckedPackage, path string) map[string]string {
	t.Helper()
	text, ok := file.FileText(path)
	if !ok {
		t.Fatalf("FileText(%s): not found", path)
	}
	render := func(v any, err error) string {
		if err != nil {
			return "error: " + err.Error()
		}
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		return string(b)
	}
	out := make(map[string]string)
	for offset := range len(text) + 1 {
		hover, err := langfeat.Hover(file, path, offset)
		if hover != nil {
			// Its type is another check's; the fields made from it are compared.
			c := *hover
			c.Object = nil
			hover = &c
		}
		out[fmt.Sprintf("hover at %d", offset)] = render(hover, err)
		sig, err := langfeat.SignatureHelp(file, path, offset)
		out[fmt.Sprintf("signature help at %d", offset)] = render(sig, err)
		same, err := langfeat.SamePackageDefinition(file, path, offset)
		out[fmt.Sprintf("definition at %d", offset)] = render(same, err)
		name, err := langfeat.PackageNameDefinition(file, path, offset)
		out[fmt.Sprintf("package name definition at %d", offset)] = render(name, err)
		builtin, err := langfeat.BuiltinDefinition(file, path, offset)
		out[fmt.Sprintf("builtin definition at %d", offset)] = render(builtin, err)
		pkgPath, objPath, ok := langfeat.DependencyDefinitionTarget(file, path, offset)
		out[fmt.Sprintf("dependency definition at %d", offset)] = fmt.Sprintf("%s %s %v", pkgPath, objPath, ok)
		typeDefs, err := langfeat.TypeDefinitions(file, path, offset)
		out[fmt.Sprintf("type definition at %d", offset)] = render(typeDefs, err)
		highlights, err := langfeat.DocumentHighlight(file, path, offset)
		out[fmt.Sprintf("highlight at %d", offset)] = render(highlights, err)
		out[fmt.Sprintf("on identifier at %d", offset)] = fmt.Sprint(langfeat.OnIdentifier(file, path, offset))
		list, err := langfeat.CompletionWithOptions(context.Background(), ranked, text, path, offset, langfeat.CompletionOptions{DeepBudget: time.Minute})
		if !errors.Is(err, langfeat.ErrNeedsWholePackage) {
			out[fmt.Sprintf("completion at %d", offset)] = render(list, err)
		}
	}
	tokens, err := langfeat.SemanticTokens(file, path, text)
	out["semantic tokens"] = render(tokens, err)
	enabled := map[langfeat.HintKind]bool{
		langfeat.AssignVariableTypes: true, langfeat.ParameterNames: true, langfeat.RangeVariableTypes: true,
		langfeat.CompositeLiteralFields: true, langfeat.CompositeLiteralTypes: true, langfeat.ConstantValues: true,
		langfeat.FunctionTypeParameters: true,
	}
	hints, err := langfeat.InlayHints(file, path, 0, len(text), enabled)
	out["inlay hints"] = render(hints, err)
	return out
}

// compareAnswers asserts that got, from a file check of a file of size bytes,
// says what want, from the whole check, does.
func compareAnswers(t *testing.T, got, want map[string]string, size int) {
	t.Helper()
	completions, differs := 0, false
	for key, answer := range got {
		if strings.HasPrefix(key, "completion") {
			completions++
		}
		// The first difference is enough to read.
		if answer != want[key] && !differs {
			differs = true
			t.Errorf("%s from the file check:\n%s\nfrom the whole check:\n%s", key, answer, want[key])
		}
	}
	// A few positions offer what a generic instance declares, which only the
	// whole package ranks.
	if completions < size*9/10 {
		t.Errorf("completion answered from the file check at %d of %d positions", completions, size+1)
	}
}

// TestFileCheck_AnswersAsTheWholeCheck asserts that hover, signature help,
// completion, definition, type definition, highlight, semantic tokens and
// inlay hints read the same from a check of the edited file as from the check
// of its package, at every position.
func TestFileCheck_AnswersAsTheWholeCheck(t *testing.T) {
	tests := []struct {
		name string
		// line is typed at the end of Greet, after its return unless
		// beforeReturn: nothing follows it there that the parser would take for
		// the rest of an unfinished line.
		line         string
		beforeReturn bool
	}{
		{name: "statement", line: "_ = Sum(total, len(msg))"},
		{name: "package member", line: "_ = strings."},
		{name: "field and method", line: "sq."},
		{name: "call being typed", line: "_ = Sum(total, )"},
		{name: "bare prefix", line: "S"},
		{name: "selector before return", line: "sq.", beforeReturn: true},
		{name: "generic instance used twice", line: "list.Push(len(list.items))\n\t_, _ = list.items, List[int]{}.items"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, ov, path, hold := newFileCheckEngine(t)
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if _, err := e.Get(ctx, path); err != nil {
				t.Fatalf("Get: %v", err)
			}

			release := hold()
			defer release()
			typed := "\treturn msg\n\t" + tt.line + "\n"
			if tt.beforeReturn {
				typed = "\t" + tt.line + "\n\treturn msg\n"
			}
			text := strings.Replace(fileCheckEdited, "\treturn msg\n", typed, 1)
			ov.DidOpen(&protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{URI: uri.File(path), Text: text}})
			ranked, err := e.GetRanked(ctx, path)
			if err != nil {
				t.Fatalf("GetRanked: %v", err)
			}
			file, err := e.GetFile(ctx, path)
			if err != nil {
				t.Fatalf("GetFile: %v", err)
			}
			if !ranked.FileOnly() || !file.FileOnly() {
				t.Fatalf("FileOnly = %v, %v, want checks of the file", ranked.FileOnly(), file.FileOnly())
			}
			got := answers(t, ranked, file, path)

			release()
			whole, err := e.Get(ctx, path)
			if err != nil || whole.FileOnly() {
				t.Fatalf("Get after release: FileOnly or err = %v", err)
			}
			want := answers(t, whole, whole, path)

			compareAnswers(t, got, want, len(text))
		})
	}
}
