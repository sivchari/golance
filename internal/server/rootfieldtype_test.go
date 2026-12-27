package server

import (
	"context"
	"path/filepath"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
)

// newRootFieldTypeServer builds the regression workspace for a struct field
// typed as an interface declared in another ROOT (workspace) package —
// testdata/rootfieldtype/usecase.U.s is a repository.Store field, and
// U.Call invokes it through the interface (u.s.Get(1)). Both repository and
// usecase are root packages, so the facts index covers both.
func newRootFieldTypeServer(t *testing.T) (s *Server, usecaseFile, repositoryFile string) {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("testdata", "rootfieldtype"))
	if err != nil {
		t.Fatalf("abs testdata root: %v", err)
	}
	s, _ = newIndexedServerAt(t, graph.Options{Dir: root})
	usecaseFile = filepath.Join(root, "usecase", "usecase.go")
	repositoryFile = filepath.Join(root, "repository", "repository.go")
	return s, usecaseFile, repositoryFile
}

// The interface type of a struct field has its definition in the package that
// declares it.
func TestHandleDefinition_FieldTypeInterface(t *testing.T) {
	s, usecaseFile, repositoryFile := newRootFieldTypeServer(t)

	pos := identPositionIn(t, usecaseFile, mustReadFile(t, usecaseFile), "Store", 1)
	locs := definitionAtFile(t, s, usecaseFile, pos)
	if len(locs) != 1 || locs[0].URI.FsPath() != repositoryFile {
		t.Errorf("definition of the field type = %+v, want a location in %s", locs, repositoryFile)
	}
}

// TestFactsIndexDeclaration_FieldTypeFastPath verifies dependencyDefinition
// resolves a struct field's interface type through factsIndexDeclaration --
// an O(1) facts index read -- rather than depcheck.Decl's much slower
// source-check of the whole target root package: phaseTimer's dominant
// phase must be "facts.Decl", never "depcheck.Decl", proving the source-check
// path was never reached.
func TestFactsIndexDeclaration_FieldTypeFastPath(t *testing.T) {
	s, usecaseFile, repositoryFile := newRootFieldTypeServer(t)
	pos := identPositionIn(t, usecaseFile, mustReadFile(t, usecaseFile), "Store", 1)

	cf := s.checkedFile(context.Background(), uri.File(usecaseFile), pos)
	if !cf.ok {
		t.Fatalf("checkedFile(usecase.go): not ok")
	}

	ctx, pt := withPhaseTimer(context.Background())
	loc, ok := s.dependencyDefinition(ctx, cf)
	if !ok {
		t.Fatalf("dependencyDefinition(Store field type): ok = false, want true")
	}
	if loc.File != repositoryFile {
		t.Errorf("dependencyDefinition(Store field type) = %+v, want a location in %s", loc, repositoryFile)
	}

	if name, _ := pt.dominant(); name != "facts.Decl" {
		t.Errorf("dominant phase = %q, want %q (depcheck.Decl must never engage for a root-package target the facts index already answers)", name, "facts.Decl")
	}
}

// TestHandleReferences_InterfaceFieldTypeAndMethodCallSite verifies
// References finds both a field-type use of an interface and a call site
// reached through a field of that interface type.
func TestHandleReferences_InterfaceFieldTypeAndMethodCallSite(t *testing.T) {
	s, usecaseFile, repositoryFile := newRootFieldTypeServer(t)

	for _, name := range []string{"Store", "Get"} {
		t.Run(name, func(t *testing.T) {
			result, err := s.handleReferences(context.Background(), mustMarshal(t, &protocol.ReferenceParams{
				TextDocumentPositionParams: protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(repositoryFile)},
					Position:     identPositionIn(t, repositoryFile, mustReadFile(t, repositoryFile), name, 1),
				},
			}))
			if err != nil {
				t.Fatalf("handleReferences: %v", err)
			}
			locs, ok := result.(protocol.LocationSlice)
			if !ok || len(locs) != 1 || locs[0].URI.FsPath() != usecaseFile {
				t.Errorf("handleReferences = %#v, want the one use in %s", result, usecaseFile)
			}
		})
	}
}
