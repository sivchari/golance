package server

import (
	"context"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// droppedClosureModule reaches members through types a dependency defines from
// another of its packages' types. A dependency is persisted, so what a later
// closure takes of it is decoded, with members of its own for such a type.
var droppedClosureModule = map[string]string{
	goModName:    "module example.com/dc\n\ngo 1.26\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ./dep\n",
	"dep/go.mod": "module example.com/dep\n\ngo 1.26\n",
	"dep/lib/lib.go": "package lib\n\ntype Opts struct{ «decl»Name string }\n\n" +
		"type Getter interface{ «idecl»Get() string }\n",
	"dep/mid/mid.go": "package mid\n\nimport \"example.com/dep/lib\"\n\ntype Config lib.Opts\n\nfunc New() Config { return Config{Name: \"n\"} }\n\n" +
		"type Source lib.Getter\n\nfunc Open() Source { return nil }\n",
	"main.go":        "package main\n\nimport \"example.com/dep/mid\"\n\nfunc main() {\n\tprintln(mid.New().Name, mid.Open().Get())\n}\n",
	"other/other.go": "package other\n\nimport \"example.com/dep/mid\"\n\nfunc F() {\n\tprintln(mid.New().«config»Name, mid.Open().«get»Get())\n}\n",
}

// A change elsewhere drops the closure while the index is being built. A check
// made before it, which is not made again, still leads to the declarations of
// the members it reaches.
func TestDefinition_DuringIndexBuild_AfterTheClosureWasDropped(t *testing.T) {
	files, marks := renameMarks(droppedClosureModule)
	s, paths := newAnsweringServerOver(t, files)
	m := &markedModule{s: s, paths: paths, files: files, marks: marks}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	drop := func() { s.workspace().depCache.invalidate([]string{"example.com/unrelated"}) }
	check := func(name string) {
		t.Helper()
		openDoc(t, s, paths[name], files[name])
		cf := s.checkedFile(ctx, uri.File(paths[name]), protocol.Position{})
		if !cf.ok || cf.cp.Partial() {
			t.Fatalf("checkedFile %s: ok=%t", name, cf.ok)
		}
	}
	check("main.go")
	// The dependency is persisted by the time this returns.
	if err := s.workspace().depCache.cold.current().Start([]string{"example.com/dep/mid"})(ctx); err != nil {
		t.Fatalf("wait for the closure: %v", err)
	}
	drop()
	check("other/other.go")
	drop()

	for _, tt := range []struct{ use, decl string }{{"config", "decl"}, {"get", "idecl"}} {
		result, err := s.handleDefinition(ctx, mustMarshal(t, &protocol.DefinitionParams{TextDocumentPositionParams: m.at(tt.use)}))
		if err != nil {
			t.Fatalf("handleDefinition(%s): %v", tt.use, err)
		}
		locations, ok := result.(protocol.LocationSlice)
		if !ok || len(locations) != 1 {
			t.Errorf("definition at %q = %v, want one location", tt.use, result)
			continue
		}
		got, want := m.where(t, locations[0].URI, locations[0].Range), m.marked(tt.decl)[0]
		if got != want {
			t.Errorf("definition at %q = %s, want %s", tt.use, got, want)
		}
	}
	if s.idx.Load() != nil {
		t.Fatal("an index was opened; the test is about the time without one")
	}
}
