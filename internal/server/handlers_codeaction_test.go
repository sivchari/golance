package server

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"testing"

	"github.com/sivchari/golance/internal/graph"
)

// The import fix offers the packages of the workspace that can be imported and
// declare the name at package level outside their tests, and needs no index to
// know them.
func TestAddImportFixes_OffersDeclaringPackages(t *testing.T) {
	root := t.TempDir()
	writeModuleFile(t, root, "go.mod", "module example.com/imp\n\ngo 1.26\n")
	writeModuleFile(t, root, "dep/dep.go", "package dep\n\nfunc New() {}\n")
	writeModuleFile(t, root, "near/near.go", "package near\n\ntype T struct{}\n\nfunc (T) New() {}\n\nfunc NewT() {}\n")
	writeModuleFile(t, root, "near/near_test.go", "package near\n\nfunc New() {}\n")
	writeModuleFile(t, root, "near/internal/hidden/hidden.go", "package hidden\n\nfunc New() {}\n")
	// More commands than a symbol search returns, all sorting before dep, each
	// declaring the name where it cannot be imported.
	for i := range workspaceSymbolLimit {
		writeModuleFile(t, root, fmt.Sprintf("cmd/c%03d/main.go", i), "package main\n\nfunc New() {}\n\nfunc main() {}\n")
	}
	path := writeModuleFile(t, root, "main.go", "package main\n\nfunc main() { New() }\n")
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	s := newWorkspaceOnlyServerAt(t, root, snap)
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// A canceled request parses nothing, so it has no candidates to offer.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if got := s.addImportFixes(canceled, path, text, bytes.Index(text, []byte("New")), "New"); got != nil {
		t.Errorf("addImportFixes of a canceled request = %v, want nil", got)
	}

	var titles []string
	for _, a := range s.addImportFixes(t.Context(), path, text, bytes.Index(text, []byte("New")), "New") {
		titles = append(titles, a.Title)
	}
	if want := []string{`Import "example.com/imp/dep" as dep`}; !slices.Equal(titles, want) {
		t.Errorf("addImportFixes offers %v, want %v", titles, want)
	}
}
