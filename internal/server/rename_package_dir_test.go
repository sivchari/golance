package server

import (
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// packageDirFiles is a package whose build and tests read what its directory
// holds besides Go files.
var packageDirFiles = map[string]string{
	"p/p.go": `package p

import "embed"

//go:embed static conf/*.yaml
var Files embed.FS
`,
	"p/p_test.go": `package p_test

import (
	"os"
	"testing"

	"example.com/a/p"
)

func TestFiles(t *testing.T) {
	for _, name := range []string{"static/a.txt", "conf/c.yaml"} {
		if _, err := p.Files.ReadFile(name); err != nil {
			t.Error(err)
		}
	}
	for _, name := range []string{"testdata/golden.txt", "testdata/mod/go.mod", "_fixtures/f.txt", "plain/data.json", "../shared/s.txt"} {
		if _, err := os.Stat(name); err != nil {
			t.Error(err)
		}
	}
}
`,
	"p/static/a.txt":        "a\n",
	"p/conf/c.yaml":         "c: 1\n",
	"p/testdata/golden.txt": "g\n",
	"p/testdata/mod/go.mod": "module example.com/mod\n",
	"p/testdata/broken.go":  "this is not Go\n",
	"p/_fixtures/f.txt":     "f\n",
	"p/plain/data.json":     "{}\n",
	"p/sub/sub.go":          "package sub\n",
	"shared/s.txt":          "s\n",
}

// renamePackageOf renames the package declared by p/p.go of files to newName,
// for a client of the capabilities of client.
func renamePackageOf(t *testing.T, files map[string]string, client codeActionClient, newName string) (string, *protocol.WorkspaceEdit, error) {
	t.Helper()
	s, root := newActionServer(t, files, client)
	file := filepath.Join(root, "p", "p.go")
	result, err := s.handleRename(context.Background(), mustMarshal(t, &protocol.RenameParams{
		TextDocumentPositionParams: protocol.TextDocumentPositionParams{
			TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(file)},
			Position:     identPositionIn(t, file, mustReadFile(t, file), "p", 1),
		},
		NewName: newName,
	}))
	edit, _ := result.(*protocol.WorkspaceEdit)
	if err == nil && edit == nil {
		t.Fatalf("rename = %#v, want a WorkspaceEdit", result)
	}
	return root, edit, err
}

func goCommand(t *testing.T, root string, args ...string) {
	t.Helper()
	cmd := exec.Command("go", args...) //nolint:gosec // the arguments are the test's own
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("go %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

var movingClient = codeActionClient{documentChanges: true, renameFile: true, deleteFile: true}

func TestHandleRename_PackageDirectory(t *testing.T) {
	for _, tt := range []struct{ name, newName, dir string }{
		{name: "beside", newName: "q", dir: "q"},
		{name: "deeper", newName: "example.com/a/deep/q", dir: "deep/q"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			files := maps.Clone(packageDirFiles)
			// Reading a file outside the directory survives a move only at
			// the same depth.
			if tt.dir != "q" {
				files["p/p_test.go"] = strings.Replace(files["p/p_test.go"], `, "../shared/s.txt"`, "", 1)
			}
			root, edit, err := renamePackageOf(t, files, movingClient, tt.newName)
			if err != nil {
				t.Fatal(err)
			}
			applyMove(t, edit)
			goCommand(t, root, "vet", "./...")
			goCommand(t, root, "test", "./...")
			for _, name := range []string{"testdata/golden.txt", "static/a.txt", "_fixtures/f.txt"} {
				if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(tt.dir), name)); err != nil {
					t.Errorf("did not move: %v", err)
				}
			}
			if _, err := os.Stat(filepath.Join(root, "p", "sub", "sub.go")); err != nil {
				t.Errorf("a subpackage moved: %v", err)
			}
		})
	}
}

func TestHandleRename_PackageDirectoryRefused(t *testing.T) {
	tests := []struct {
		name, newName, refusal string
		files                  map[string]string
	}{
		{
			name: "embeds from a subpackage's directory", refusal: "embeds",
			files: map[string]string{
				"p/e.go":        "package p\n\nimport _ \"embed\"\n\n//go:embed sub/sub.txt\nvar sub string\n",
				"p/sub/sub.txt": "s\n",
			},
		},
		{
			name: "a parent embeds it", refusal: "embeds",
			files: map[string]string{"root.go": "package root\n\nimport \"embed\"\n\n//go:embed all:p\nvar P embed.FS\n"},
		},
		{
			name: "a test reads a subpackage's directory", refusal: "would no longer find",
			files: map[string]string{
				"p/r_test.go":   "package p\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestR(t *testing.T) { _, _ = os.ReadFile(\"sub/sub.txt\") }\n",
				"p/sub/sub.txt": "s\n",
			},
		},
		{
			name: "another test reads its testdata", refusal: "would no longer find",
			files: map[string]string{
				"other/o_test.go": "package other\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestO(t *testing.T) { _, _ = os.ReadFile(\"../p/testdata/golden.txt\") }\n",
			},
		},
		{
			name: "a test reads out of it from another depth", newName: "example.com/a/deep/q", refusal: "would no longer find",
		},
		{
			name: "a package under testdata is imported", refusal: "imports",
			files: map[string]string{
				"p/testdata/lib/lib.go": "package lib\n",
				"use/use.go":            "package use\n\nimport _ \"example.com/a/p/testdata/lib\"\n",
			},
		},
		{
			name: "a go.mod replacement", refusal: "go.mod replaces",
			files: map[string]string{
				"go.mod": "module example.com/a\n\ngo 1.26\n\nreplace example.com/mod => ./p/testdata/mod\n",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := maps.Clone(packageDirFiles)
			maps.Copy(files, tt.files)
			// newActionServer writes the go.mod itself, before files.
			newName := tt.newName
			if newName == "" {
				newName = "q"
			}
			_, edit, err := renamePackageOf(t, files, movingClient, newName)
			if err == nil || !strings.Contains(err.Error(), tt.refusal) {
				t.Errorf("rename = %v, %v, want a refusal about %q", edit, err, tt.refusal)
			}
		})
	}
}

func TestHandleRename_PackageDelete(t *testing.T) {
	files := map[string]string{"p/p.go": "package p\n"}
	for _, deletes := range []bool{false, true} {
		t.Run(map[bool]string{false: "without the capability", true: "with it"}[deletes], func(t *testing.T) {
			client := movingClient
			client.deleteFile = deletes
			_, edit, err := renamePackageOf(t, files, client, "q")
			if err != nil {
				t.Fatal(err)
			}
			got := slices.ContainsFunc(edit.DocumentChanges, func(c protocol.DocumentChange) bool {
				_, ok := c.(*protocol.DeleteFile)
				return ok
			})
			if got != deletes {
				t.Errorf("a delete is sent: %v, want %v", got, deletes)
			}
		})
	}
}
