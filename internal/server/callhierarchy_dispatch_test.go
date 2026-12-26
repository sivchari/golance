package server

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

const sinkSource = `package p

import "io"

type Sink struct{}

func (Sink) Write(p []byte) (int, error) { return len(p), nil }

func direct() { Sink{}.Write(nil) }

func throughDependency() {
	var w io.Writer = Sink{}
	w.Write(nil)
}

func message(err error) string { return err.Error() }
`

func newSinkServer(t *testing.T) (*Server, string) {
	t.Helper()
	s, root := newActionServer(t, map[string]string{"p/p.go": sinkSource}, codeActionClient{})
	return s, filepath.Join(root, "p", "p.go")
}

// A call made through a dependency's interface is a call of the method.
func TestHandleIncomingCalls_ThroughDependencyInterface(t *testing.T) {
	s, file := newSinkServer(t)
	item := preparedItem(t, s, file, identPositionIn(t, file, mustReadFile(t, file), "Write", 1))

	calls := incomingCallsFor(t, s, &item)
	got := make([]string, len(calls))
	for i := range calls {
		got[i] = calls[i].From.Name
	}
	slices.Sort(got)
	if want := []string{"direct", "throughDependency"}; !slices.Equal(got, want) {
		t.Errorf("callers = %v, want %v", got, want)
	}
}

func TestHandlePrepareCallHierarchy_Builtin(t *testing.T) {
	s, file := newSinkServer(t)
	tests := []struct {
		name       string
		occurrence int
	}{
		{"len", 1},
		{"Error", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := s.handlePrepareCallHierarchy(context.Background(), mustMarshal(t, &protocol.CallHierarchyPrepareParams{
				TextDocumentPositionParams: protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
					Position:     identPositionIn(t, file, mustReadFile(t, file), tt.name, tt.occurrence),
				},
			}))
			if err != nil {
				t.Fatal(err)
			}
			items, ok := result.([]protocol.CallHierarchyItem)
			if !ok || len(items) != 1 {
				t.Fatalf("items = %#v, want one", result)
			}
			got := items[0]
			if got.Name != tt.name || filepath.Base(got.URI.FsPath()) != "builtin.go" || detailOfCall(&got) != "builtin.go" {
				t.Errorf("item = %q %q in %s, want %q in builtin.go", got.Name, detailOfCall(&got), got.URI.FsPath(), tt.name)
			}
		})
	}
}

func detailOfCall(item *protocol.CallHierarchyItem) string {
	if item.Detail == nil {
		return ""
	}
	return *item.Detail
}

// An external test package is called by the path gopls gives it, not by the
// name golance keeps it under.
func TestHandleIncomingCalls_FromExternalTest(t *testing.T) {
	s, root := newActionServer(t, map[string]string{
		"p/p.go":        "package p\n\nfunc Run() {}\n",
		"p/ext_test.go": "package p_test\n\nimport \"example.com/a/p\"\n\nfunc use() { p.Run() }\n",
	}, codeActionClient{})
	file := filepath.Join(root, "p", "p.go")
	item := preparedItem(t, s, file, identPositionIn(t, file, mustReadFile(t, file), "Run", 1))

	const want = "example.com/a/p_test • ext_test.go"
	calls := incomingCallsFor(t, s, &item)
	if len(calls) != 1 || detailOfCall(&calls[0].From) != want {
		t.Fatalf("callers = %+v, want one of detail %q", calls, want)
	}
	testFile := filepath.Join(root, "p", "ext_test.go")
	caller := preparedItem(t, s, testFile, identPositionIn(t, testFile, mustReadFile(t, testFile), "use", 1))
	if got := detailOfCall(&caller); got != want {
		t.Errorf("prepared detail = %q, want %q", got, want)
	}
}
