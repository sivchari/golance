package server

import (
	"os"
	"path/filepath"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/rpc"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestDeprecatedIn asserts that a file that cannot change, as one of the
// module cache, is read once, and any other again once it has changed.
func TestDeprecatedIn(t *testing.T) {
	const deprecated = "package a\n\n// Old is old.\n//\n// Deprecated: gone.\nfunc Old() {}\n"
	fixed := t.TempDir()
	saved := immutableDir
	immutableDir = func(dir string) bool { return dir == fixed }
	t.Cleanup(func() { immutableDir = saved })
	s := New(rpc.NewServer(rpc.WithLogger(newTestLogger(t))), Options{Logger: newTestLogger(t)})

	tests := []struct {
		name, dir string
		want      bool // still deprecated after the file has changed
	}{
		{name: "cannot change", dir: fixed, want: true},
		{name: "can change", dir: t.TempDir(), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(tt.dir, "a.go")
			writeFile(t, file, deprecated)
			if !s.deprecatedIn(file)["Old"] {
				t.Fatal(`deprecatedIn lacks "Old"`)
			}
			writeFile(t, file, "package a\n")
			if got := s.deprecatedIn(file)["Old"]; got != tt.want {
				t.Errorf(`deprecatedIn has "Old" = %v after the change, want %v`, got, tt.want)
			}
		})
	}
}

// TestGoModCache asserts that the go.mod above a directory is read once per
// load of the workspace, and as the editor holds it while it is open.
func TestGoModCache(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "x", "y")
	above := filepath.Join(root, "go.mod")
	writeFile(t, above, "module a\n")
	files := overlay.New()
	var loaded goModCache

	steps := []struct {
		name   string
		change func()
		cache  *goModCache
		want   string
	}{
		{name: "found above", change: func() {}, cache: &loaded, want: "module a\n"},
		{name: "changed on disk", change: func() { writeFile(t, above, "module b\n") }, cache: &loaded, want: "module a\n"},
		{name: "loaded again", change: func() {}, cache: &goModCache{}, want: "module b\n"},
		{name: "edited in the editor", change: func() {
			files.DidOpen(&protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{URI: uri.File(above), Text: "module c\n"}})
		}, cache: &loaded, want: "module c\n"},
		{name: "closed", change: func() {
			files.DidClose(&protocol.DidCloseTextDocumentParams{TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(above)}})
		}, cache: &loaded, want: "module a\n"},
		{name: "without a cache", change: func() {}, want: "module b\n"},
	}
	for _, step := range steps {
		step.change()
		if got := string(step.cache.above(files, dir)); got != step.want {
			t.Fatalf("%s: above = %q, want %q", step.name, got, step.want)
		}
	}
}
