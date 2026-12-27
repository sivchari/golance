package server

import (
	"context"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// unimportedTypedModule reaches a field and an interface method of a
// dependency's package through types another package defines from them, both
// of a type the dependency declares.
var unimportedTypedModule = map[string]string{
	goModName:    "module example.com/uf\n\ngo 1.26\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ./dep\n",
	"dep/go.mod": "module example.com/dep\n\ngo 1.26\n",
	"dep/lib/lib.go": "package lib\n\ntype «type»Unit int\n\ntype Opts struct{ Size Unit }\n\n" +
		"type Getter interface{ Get() Unit }\n",
	"dep/mid/mid.go": "package mid\n\nimport \"example.com/dep/lib\"\n\ntype Config lib.Opts\n\nfunc New() Config { return Config{} }\n\n" +
		"type Source lib.Getter\n\nfunc Open() Source { return nil }\n",
	"main.go": "package main\n\nimport \"example.com/dep/mid\"\n\nfunc main() {\n\tprintln(mid.New().«field»Size, mid.Open().«method»Get())\n}\n",
}

// The type of a member reached through a package the file does not import is
// declared where that member's package declares it.
func TestHandleTypeDefinition_MemberOfUnimportedPackage(t *testing.T) {
	files, marks := renameMarks(unimportedTypedModule)
	for _, setup := range []struct {
		name   string
		server func(t *testing.T) (*Server, map[string]string)
	}{
		{"indexed at once", func(t *testing.T) (*Server, map[string]string) { return newIndexedServerOver(t, files) }},
		{"main reindexed alone", func(t *testing.T) (*Server, map[string]string) { return newReindexedServerOver(t, files) }},
	} {
		t.Run(setup.name, func(t *testing.T) {
			s, paths := setup.server(t)
			openDoc(t, s, paths["main.go"], files["main.go"])
			want := marks["type"]
			for _, use := range []string{"field", "method"} {
				result, err := s.handleTypeDefinition(context.Background(), mustMarshal(t, &protocol.TypeDefinitionParams{
					TextDocumentPositionParams: protocol.TextDocumentPositionParams{
						TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(paths["main.go"])},
						Position:     marks[use].pos,
					},
				}))
				if err != nil {
					t.Fatalf("handleTypeDefinition(%s): %v", use, err)
				}
				locations, ok := result.(protocol.LocationSlice)
				if !ok || len(locations) != 1 {
					t.Errorf("type definition of the %s = %v, want one location", use, result)
				} else if got := locations[0]; !sameFile(t, got.URI.FsPath(), paths[want.file]) || got.Range.Start != want.pos {
					t.Errorf("type definition of the %s = %s:%v, want %s:%v", use, got.URI.FsPath(), got.Range.Start, want.file, want.pos)
				}
			}
		})
	}
}
