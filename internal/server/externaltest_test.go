package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// TestExternalTestPackage covers navigation and rename across a package
// and its external _test variant. Compute's doc comment avoids triggering
// gopls's separate symbol-name rewrite during rename.
func TestExternalTestPackage(t *testing.T) {
	requireGopls(t)
	s, _, root := newTestServer(t)
	g := sharedGopls(t, root)

	fixtureDir := filepath.Join("exttestcheck", "basepkg")
	declFile := filepath.Join(root, fixtureDir, "basepkg.go")
	declPos := identPositionIn(t, declFile, mustReadFile(t, declFile), "Compute", 1)
	extFile := filepath.Join(root, fixtureDir, "basepkg_ext_test.go")
	extPos := identPositionIn(t, extFile, mustReadFile(t, extFile), "Compute", 1)

	t.Run("definition", func(t *testing.T) {
		result, err := s.handleDefinition(t.Context(), mustMarshal(t, &protocol.DefinitionParams{
			TextDocumentPositionParams: protocol.TextDocumentPositionParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(extFile)},
				Position:     extPos,
			},
		}))
		if err != nil {
			t.Fatalf("golance handleDefinition: %v", err)
		}
		golanceLocs := locsFromLSP(mustLocationSlice(t, result))

		goplsLocs := g.definition(t, extFile, extPos)

		if !locsEqualSet(golanceLocs, goplsLocs) {
			t.Errorf("definition mismatch:\n golance = [%s]\n gopls   = [%s]", locsString(golanceLocs), locsString(goplsLocs))
		}
		if len(golanceLocs) != 1 {
			t.Fatalf("golance definition returned %d location(s), want 1: %s", len(golanceLocs), locsString(golanceLocs))
		}
		if golanceLocs[0].file != declFile {
			t.Errorf("definition file = %s, want %s", golanceLocs[0].file, declFile)
		}
	})

	t.Run("references", func(t *testing.T) {
		cases := []struct {
			name string
			file string
			pos  protocol.Position
		}{
			{"from declaration", declFile, declPos},
			{"from external test file", extFile, extPos},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				result, err := s.handleReferences(t.Context(), mustMarshal(t, &protocol.ReferenceParams{
					TextDocumentPositionParams: protocol.TextDocumentPositionParams{
						TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(tc.file)},
						Position:     tc.pos,
					},
					Context: protocol.ReferenceContext{IncludeDeclaration: false},
				}))
				if err != nil {
					t.Fatalf("golance handleReferences: %v", err)
				}
				golanceLocs := locsFromLSP(mustLocationSlice(t, result))

				goplsLocs := g.references(t, tc.file, tc.pos)

				if !locsEqualSet(golanceLocs, goplsLocs) {
					t.Errorf("references mismatch:\n golance = [%s]\n gopls   = [%s]", locsString(golanceLocs), locsString(goplsLocs))
				}

				found := false
				for _, l := range golanceLocs {
					if l.file == extFile {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("golance references did not include the external test package's own call site %s: %s", extFile, locsString(golanceLocs))
				}
			})
		}
	})

	t.Run("rename compiles", func(t *testing.T) {
		const newName = "Recompute"
		golanceByRel := golanceRenameEdits(t, s, root, declFile, declPos, newName)

		extRel := filepath.Join(fixtureDir, "basepkg_ext_test.go")
		if _, ok := golanceByRel[extRel]; !ok {
			t.Fatalf("golance rename did not touch the external test package file %s; touched: %v", extRel, relKeys(golanceByRel))
		}

		goplsByRel := goplsRenameEditsLSP(t, g, root, declFile, declPos, newName)
		p := navPos{label: "external test package rename fixture"}
		compareRenameResults(t, &p, golanceByRel, goplsByRel)

		tmpRoot := t.TempDir()
		copyFixtureTree(t, root, tmpRoot)
		for rel, content := range golanceByRel {
			if err := os.WriteFile(filepath.Join(tmpRoot, rel), []byte(content), 0o600); err != nil {
				t.Fatalf("write %s: %v", rel, err)
			}
		}

		cmd := exec.CommandContext(t.Context(), "go", "test", "-run=^$", "-vet=all", "./exttestcheck/...")
		cmd.Dir = tmpRoot
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("compile and vet after golance rename: %v\n%s", err, out)
		}
	})
}
