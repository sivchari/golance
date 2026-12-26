package server

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

var packageRenameFiles = map[string]string{
	"waves/doc.go":   "// Package waves waits.\npackage waves\n",
	"waves/waves.go": "package waves\n\nfunc Wave() int { return 1 }\n",
	"waves/waves_test.go": `package waves_test

import (
	"testing"

	"example.com/a/waves"
)

func TestWave(t *testing.T) { _ = waves.Wave() }
`,
	"waves/sub/sub.go": "package sub\n",
	"plain/plain.go":   "package plain\n\nimport \"example.com/a/waves\"\n\nvar _ = waves.Wave()\n",
	"alias/alias.go":   "package alias\n\nimport w \"example.com/a/waves\"\n\nvar _ = w.Wave()\n",
	// The new name is taken here, so the import is given another.
	"taken/taken.go": "package taken\n\nimport \"example.com/a/waves\"\n\nvar tides = 1\n\nvar _ = waves.Wave() + tides\n",
}

// applyMove writes the text edits of edit and performs its file operations.
func applyMove(t *testing.T, edit *protocol.WorkspaceEdit) {
	t.Helper()
	for _, change := range edit.DocumentChanges {
		var err error
		switch change := change.(type) {
		case *protocol.TextDocumentEdit:
			edits := make([]protocol.TextEdit, 0, len(change.Edits))
			for _, e := range change.Edits {
				te, ok := e.(*protocol.TextEdit)
				if !ok {
					t.Fatalf("unexpected edit %T", e)
				}
				edits = append(edits, *te)
			}
			applyFileEdits(t, change.TextDocument.URI.FsPath(), edits)
		case *protocol.RenameFile:
			if err = os.MkdirAll(filepath.Dir(change.NewURI.FsPath()), 0o750); err == nil {
				err = os.Rename(change.OldURI.FsPath(), change.NewURI.FsPath())
			}
		case *protocol.DeleteFile:
			err = os.Remove(change.URI.FsPath())
		default:
			t.Fatalf("unexpected change %T", change)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestHandleRename_Package(t *testing.T) {
	tests := []struct {
		name, newName, dir, refusal string
	}{
		{name: "a name", newName: "tides", dir: "tides"},
		{name: "a path", newName: "example.com/a/internal/tides", dir: "internal/tides"},
		{name: "a taken directory", newName: "plain", refusal: "not empty"},
		{name: "another module", newName: "example.org/tides", refusal: "not a path of module"},
		{name: "main", newName: "main", refusal: "not a valid package name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, root := newActionServer(t, packageRenameFiles, codeActionClient{documentChanges: true, renameFile: true})
			file := filepath.Join(root, "waves", "waves.go")
			at := protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
				Position:     protocol.Position{Line: 0, Character: 9},
			}
			prepared, err := s.handlePrepareRename(context.Background(), mustMarshal(t, &protocol.PrepareRenameParams{TextDocumentPositionParams: at}))
			if p, ok := prepared.(*protocol.PrepareRenamePlaceholder); err != nil || !ok || p.Placeholder != "example.com/a/waves" {
				t.Fatalf("prepare rename = %#v, %v, want the package path", prepared, err)
			}
			result, err := s.handleRename(context.Background(), mustMarshal(t, &protocol.RenameParams{TextDocumentPositionParams: at, NewName: tt.newName}))
			if tt.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), tt.refusal) {
					t.Fatalf("rename to %s = %v, %v, want a refusal about %q", tt.newName, result, err, tt.refusal)
				}
				return
			}
			edit, ok := result.(*protocol.WorkspaceEdit)
			if err != nil || !ok {
				t.Fatalf("rename = %#v, %v, want a WorkspaceEdit", result, err)
			}
			applyMove(t, edit)
			checkMoved(t, root, tt.dir)
		})
	}
}

// checkMoved verifies that the module at root builds with the package of
// packageRenameFiles now in dir.
func checkMoved(t *testing.T, root, dir string) {
	t.Helper()
	for _, name := range []string{dir + "/waves.go", dir + "/doc.go", dir + "/waves_test.go", "waves/sub/sub.go"} {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(name))); err != nil {
			t.Errorf("missing %s: %v", name, err)
		}
	}
	cmd := exec.Command("go", "vet", "./...")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("the result does not build: %v\n%s", err, out)
	}
	if got := string(mustReadFile(t, filepath.Join(root, "alias", "alias.go"))); !strings.Contains(got, "w.Wave()") {
		t.Errorf("an alias was not kept:\n%s", got)
	}
	if got := string(mustReadFile(t, filepath.Join(root, "taken", "taken.go"))); !strings.Contains(got, "tides1 \"") {
		t.Errorf("a clash was not avoided:\n%s", got)
	}
}
