package rename

import (
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/graph"
)

// A package is checked with the Go version its module declares, as the check
// engine checks it.
func TestLoad_ChecksWithTheModuleGoVersion(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	for name, content := range map[string]string{
		"go.mod": "module example.com/old\n\ngo 1.21\n",
		"old.go": "package old\n\nfunc Count() (n int) {\n\tfor range 10 {\n\t\tn++\n\t}\n\treturn n\n}\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	src := &Source{Snapshot: snap, ReadFile: os.ReadFile, GoVersion: func(string) string { return "go1.21" }}

	prog, err := load(t.Context(), src, scan(src), map[string]bool{"example.com/old": true}, &selection{all: true})
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if len(prog.units) == 0 {
		t.Fatal("nothing was checked")
	}
	for _, u := range prog.units {
		if got := u.types.GoVersion(); got != "go1.21" {
			t.Errorf("GoVersion of %s = %q, want go1.21", u.path, got)
		}
		if !slices.ContainsFunc(u.errs, func(e types.Error) bool { return strings.Contains(e.Msg, "go1.22") }) {
			t.Errorf("%s: errors = %v, want range over an int refused before go1.22", u.path, u.errs)
		}
	}
}
