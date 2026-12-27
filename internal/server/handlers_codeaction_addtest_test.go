package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
)

const addTestSource = "package p\n\nimport \"context\"\n\nfunc Add(ctx context.Context, a int) int { return a }\n"

// addTestServer serves addTestSource, open, and testFile if not "".
func addTestServer(t *testing.T, testFile string, client codeActionClient) (s *Server, root string) {
	t.Helper()
	files := map[string]string{"p/p.go": addTestSource}
	if testFile != "" {
		files["p/p_test.go"] = testFile
	}
	s, root = newActionServer(t, files, client)
	openDoc(t, s, filepath.Join(root, "p", "p.go"), addTestSource)
	return s, root
}

func addTestActions(t *testing.T, s *Server, root string) []protocol.CodeAction {
	t.Helper()
	path := filepath.Join(root, "p", "p.go")
	all := codeActionsAt(t, s, path, spanOf(t, path, "func Add"), protocol.CodeActionContext{Only: []protocol.CodeActionKind{"source"}})
	var out []protocol.CodeAction
	for i := range all {
		if all[i].Title == "Add test for Add" {
			out = append(out, all[i])
		}
	}
	return out
}

func readTestFile(t *testing.T, root string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Clean(filepath.Join(root, "p", "p_test.go")))
	if err != nil {
		t.Fatalf("read the test file: %v", err)
	}
	return string(content)
}

func TestHandleCodeAction_AddTest(t *testing.T) {
	s, root := addTestServer(t, "", codeActionClient{documentChanges: true, createFile: true})
	actions := addTestActions(t, s, root)
	if len(actions) != 1 {
		t.Fatalf("got %d actions, want 1", len(actions))
	}
	// applyWorkspaceEdit compiles what results, the new file included.
	applyWorkspaceEdit(t, root, actions[0].Edit)
	if got := readTestFile(t, root); !strings.Contains(got, "p.Add(t.Context(), tt.a)") {
		t.Errorf("p_test.go:\n%s", got)
	}
}

func TestHandleCodeAction_AddTestToAnUnsavedTestFile(t *testing.T) {
	const unsaved = "package p_test\n\nimport \"testing\"\n\nfunc TestAdd(*testing.T) {}\n"
	// The file exists, so a client that cannot create files takes the edit.
	s, root := addTestServer(t, "package p_test\n", codeActionClient{documentChanges: true})
	testPath := filepath.Join(root, "p", "p_test.go")
	openDoc(t, s, testPath, unsaved)

	actions := addTestActions(t, s, root)
	if len(actions) != 1 {
		t.Fatalf("got %d actions, want 1", len(actions))
	}
	// The edit is against what the editor holds.
	writeTempFile(t, filepath.Dir(testPath), "p_test.go", unsaved)
	applyWorkspaceEdit(t, root, actions[0].Edit)
	got := readTestFile(t, root)
	for _, want := range []string{"func TestAdd(*testing.T) {}", "func TestAdd2(t *testing.T)"} {
		if !strings.Contains(got, want) {
			t.Errorf("p_test.go lacks %q:\n%s", want, got)
		}
	}
}

func TestHandleCodeAction_AddTestNeedsFileCreation(t *testing.T) {
	s, root := addTestServer(t, "", codeActionClient{documentChanges: true})
	if actions := addTestActions(t, s, root); len(actions) != 0 {
		t.Errorf("offered %d actions to a client that cannot create the file", len(actions))
	}
}

func TestHandleCodeAction_AddTestResolve(t *testing.T) {
	s, root := addTestServer(t, "", codeActionClient{documentChanges: true, createFile: true, resolve: true})
	actions := addTestActions(t, s, root)
	if len(actions) != 1 || actions[0].Edit != nil {
		t.Fatalf("got %+v, want one action to resolve", actions)
	}
	resolved, err := resolveAction(s, &actions[0])
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	applyWorkspaceEdit(t, root, resolved.Edit)
	if got := readTestFile(t, root); !strings.Contains(got, "func TestAdd(t *testing.T)") {
		t.Errorf("p_test.go:\n%s", got)
	}
}
