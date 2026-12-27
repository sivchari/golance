package server

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/xref"
	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// unimportedFieldModule is a workspace whose package main reaches lib's struct
// field and interface method through types defined from lib's, without
// importing lib: ones mid declares, and ones of lib's that are not the first in
// scope order.
var unimportedFieldModule = map[string]string{
	goModName:        "module example.com/uf\n\ngo 1.26\n",
	"lib/counter.go": "package lib\n\ntype CounterOpts Opts\n",
	"lib/gauge.go":   "package lib\n\ntype GaugeOpts Opts\n",
	"lib/metric.go":  "package lib\n\ntype Opts struct{ «decl»Name string }\n\ntype Getter interface{ «idecl»Get() string }\n\ntype Reader Getter\n",
	"mid/mid.go": "package mid\n\nimport \"example.com/uf/lib\"\n\n// Config is defined from the struct of lib.\ntype Config lib.Opts\n\n" +
		"func New() Config { return Config{«mid»Name: \"n\"} }\n\nfunc Gauge() lib.GaugeOpts { return lib.GaugeOpts{} }\n\n" +
		"// Source is defined from the interface of lib.\ntype Source lib.Getter\n\nfunc Open() Source { return nil }\n\n" +
		"func Read() lib.Reader { return nil }\n",
	"main.go": "package main\n\nimport \"example.com/uf/mid\"\n\nfunc main() {\n\tprintln(mid.New().«config»Name, mid.Gauge().«gauge»Name, mid.Open().«get»Get())\n\tprintln(mid.Read().«read»Get())\n}\n",
}

// newReindexedServerOver is newIndexedServerOver whose index was built before
// main.go held more than its package clause, then brought up to date: its
// package alone is checked again, against the others' export data, so nothing
// decodes a package it does not import itself.
func newReindexedServerOver(t *testing.T, module map[string]string) (s *Server, paths map[string]string) {
	t.Helper()
	const rel = "main.go"
	dir := t.TempDir()
	paths = make(map[string]string, len(module))
	for name, content := range module {
		paths[name] = writeModuleFile(t, dir, name, content)
	}
	writeModuleFile(t, dir, rel, "package main\n\nfunc main() {}\n")

	db, err := store.Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("db.Close: %v", err)
		}
	})
	cas, err := store.OpenCAS(filepath.Join(t.TempDir(), "cas"))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	relative := RelativeIndexPaths(dir)
	build := func() *graph.Snapshot {
		snap, err := graph.Load(graph.Options{Dir: dir}, "./...")
		if err != nil {
			t.Fatalf("graph.Load: %v", err)
		}
		if _, err := index.Build(context.Background(), snap, db, cas, withSharedDepCAS(t, &index.Options{RelativePaths: relative})); err != nil {
			t.Fatalf("index.Build: %v", err)
		}
		return snap
	}
	build()
	writeModuleFile(t, dir, rel, module[rel])
	snap := build()

	s = New(rpc.NewServer(rpc.WithLogger(newTestLogger(t))), Options{Logger: newTestLogger(t)})
	s.depExportCAS = cas // isolated from the machine-global cache
	s.setWorkspace(dir, snap)
	stopWorkspaceEngineOnCleanup(t, s)
	s.idx.Store(&indexState{db: db, cas: cas, resolver: xref.New(db, cas, snap, relative)})
	return s, paths
}

// markedModule is a server over a module with marked positions.
type markedModule struct {
	s            *Server
	paths, files map[string]string
	marks        map[string]struct {
		file string
		pos  protocol.Position
	}
}

// at is the position marked label.
func (m *markedModule) at(label string) protocol.TextDocumentPositionParams {
	return protocol.TextDocumentPositionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(m.paths[m.marks[label].file])},
		Position:     m.marks[label].pos,
	}
}

// where renders a location as file:line:character, relative to the module.
func (m *markedModule) where(t *testing.T, u uri.URI, r protocol.Range) string {
	t.Helper()
	rel, err := filepath.Rel(filepath.Dir(m.paths[goModName]), u.FsPath())
	if err != nil {
		t.Fatalf("location outside the module: %v", err)
	}
	return fmt.Sprintf("%s:%d:%d", filepath.ToSlash(rel), r.Start.Line, r.Start.Character)
}

// marked renders the positions marked labels as where does, sorted.
func (m *markedModule) marked(labels ...string) []string {
	want := make([]string, len(labels))
	for i, label := range labels {
		want[i] = fmt.Sprintf("%s:%d:%d", m.marks[label].file, m.marks[label].pos.Line, m.marks[label].pos.Character)
	}
	slices.Sort(want)
	return want
}

// checkNavigation compares references and definition at label with uses, the
// declaration first.
func (m *markedModule) checkNavigation(t *testing.T, label string, uses []string) {
	t.Helper()
	openDoc(t, m.s, m.paths[m.marks[label].file], m.files[m.marks[label].file])

	for _, query := range []struct {
		name string
		ask  func() (any, error)
		want []string
	}{
		{"references", func() (any, error) {
			return m.s.handleReferences(context.Background(), mustMarshal(t, &protocol.ReferenceParams{
				TextDocumentPositionParams: m.at(label),
				Context:                    protocol.ReferenceContext{IncludeDeclaration: true},
			}))
		}, m.marked(uses...)},
		{"definition", func() (any, error) {
			return m.s.handleDefinition(context.Background(), mustMarshal(t, &protocol.DefinitionParams{TextDocumentPositionParams: m.at(label)}))
		}, m.marked(uses[0])},
	} {
		result, err := query.ask()
		if err != nil {
			t.Fatalf("%s: %v", query.name, err)
		}
		locations, ok := result.(protocol.LocationSlice)
		if !ok {
			t.Fatalf("%s result = %T, want protocol.LocationSlice", query.name, result)
		}
		got := make([]string, len(locations))
		for i := range locations {
			got[i] = m.where(t, locations[i].URI, locations[i].Range)
		}
		slices.Sort(got)
		if !slices.Equal(got, query.want) {
			t.Errorf("%s = %v, want %v", query.name, got, query.want)
		}
	}
}

// checkHighlight compares what is highlighted in main.go at label with uses.
func (m *markedModule) checkHighlight(t *testing.T, label string, uses []string) {
	t.Helper()
	openDoc(t, m.s, m.paths["main.go"], m.files["main.go"])
	result, err := m.s.handleDocumentHighlight(context.Background(), mustMarshal(t, &protocol.DocumentHighlightParams{
		TextDocumentPositionParams: m.at(label),
	}))
	if err != nil {
		t.Fatalf("handleDocumentHighlight: %v", err)
	}
	highlights, ok := result.([]protocol.DocumentHighlight)
	if !ok {
		t.Fatalf("handleDocumentHighlight result = %T, want []protocol.DocumentHighlight", result)
	}
	got := make([]string, len(highlights))
	for i := range highlights {
		got[i] = m.where(t, uri.File(m.paths["main.go"]), highlights[i].Range)
	}
	slices.Sort(got)
	if want := m.marked(uses...); !slices.Equal(got, want) {
		t.Errorf("highlights = %v, want %v", got, want)
	}
}

// check asks about every use of the field and of the method.
func (m *markedModule) check(t *testing.T) {
	t.Helper()
	field := []string{"decl", "mid", "config", "gauge"}
	// Every copy of the interface is the one method, from any of its uses.
	// gopls answers so from a use through Reader, and leaves that use out from
	// the declaration.
	method := []string{"idecl", "get", "read"}
	for _, tt := range []struct {
		label string
		uses  []string // the declaration first
	}{
		{"config", field},
		{"gauge", field},
		{"decl", field},
		{"mid", field},
		{"get", method},
		{"read", method},
		{"idecl", method},
	} {
		t.Run(tt.label, func(t *testing.T) { m.checkNavigation(t, tt.label, tt.uses) })
	}
	// Highlight takes the method of one copy of the interface at a time, as
	// gopls does.
	for _, tt := range []struct {
		label string
		uses  []string
	}{
		{"config", []string{"config", "gauge"}},
		{"gauge", []string{"config", "gauge"}},
		{"get", []string{"get"}},
		{"read", []string{"read"}},
	} {
		t.Run("highlight "+tt.label, func(t *testing.T) { m.checkHighlight(t, tt.label, tt.uses) })
	}
}

// TestReferences_FieldOfUnimportedPackage checks that a field reached from a
// package that does not import its declaring package is the declared field:
// references and definition from any of its uses answer as from the
// declaration, and highlight covers both of main's uses of the field.
func TestReferences_FieldOfUnimportedPackage(t *testing.T) {
	files, marks := renameMarks(unimportedFieldModule)
	t.Run("indexed at once", func(t *testing.T) {
		s, paths := newIndexedServerOver(t, files)
		(&markedModule{s: s, paths: paths, files: files, marks: marks}).check(t)
	})
	t.Run("main reindexed alone", func(t *testing.T) {
		s, paths := newReindexedServerOver(t, files)
		(&markedModule{s: s, paths: paths, files: files, marks: marks}).check(t)
	})
}

// TestRename_FieldOfUnimportedPackage checks that renaming such a field renames
// it where its declaring package is not imported too, from the declaration and
// from a use.
func TestRename_FieldOfUnimportedPackage(t *testing.T) {
	requireGopls(t)
	for _, tt := range []struct{ name, label string }{
		{"from the declaration", "decl"},
		{"from a use through another package's type", "config"},
		{"from a use through the declaring package's type", "gauge"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			renamed := renamedCopy(t, unimportedFieldModule, tt.label, "Title")
			vetModule(t, renamed)
			assertSameAsGopls(t, unimportedFieldModule, "decl", "Title", renamed)
		})
		t.Run(tt.name+", main reindexed alone", func(t *testing.T) {
			files, marks := renameMarks(unimportedFieldModule)
			s, paths := newReindexedServerOver(t, files)
			mark := marks[tt.label]
			edit, err := renameAt(t, s, paths[mark.file], mark.pos, "Title")
			if err != nil || edit == nil {
				t.Fatalf("rename = %v, %v; want edits", edit, err)
			}
			renamed := applyRename(t, filepath.Dir(paths[goModName]), edit)
			vetModule(t, renamed)
			assertSameAsGopls(t, unimportedFieldModule, "decl", "Title", renamed)
		})
	}
}

// TestRename_MethodOfUnimportedPackage checks that renaming such a method
// renames its uses through every type defined from its interface. gopls, asked
// at the declaration, leaves some and the module broken.
func TestRename_MethodOfUnimportedPackage(t *testing.T) {
	for _, label := range []string{"idecl", "get", "read"} {
		t.Run(label, func(t *testing.T) {
			files, marks := renameMarks(unimportedFieldModule)
			s, paths := newReindexedServerOver(t, files)
			mark := marks[label]
			edit, err := renameAt(t, s, paths[mark.file], mark.pos, "Fetch")
			if err != nil || edit == nil {
				t.Fatalf("rename = %v, %v; want edits", edit, err)
			}
			renamed := applyRename(t, filepath.Dir(paths[goModName]), edit)
			vetModule(t, renamed)
			if got := string(mustReadFile(t, filepath.Join(renamed, "main.go"))); strings.Count(got, "Fetch()") != 2 {
				t.Errorf("main.go after renaming:\n%s\nwant both calls renamed", got)
			}
		})
	}
}

// unimportedDependency is unimportedFieldModule's lib and mid as a dependency of
// the workspace, which holds main alone.
var unimportedDependency = map[string]string{
	goModName:    "module example.com/uf\n\ngo 1.26\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ./dep\n",
	"dep/go.mod": "module example.com/dep\n\ngo 1.26\n",
	"dep/lib/lib.go": "package lib\n\ntype CounterOpts Opts\n\ntype Opts struct {\n\t// Name names it.\n\t«decl»Name string\n}\n\n" +
		"type Getter interface {\n\t// Get gets it.\n\t«idecl»Get() string\n}\n",
	"dep/mid/mid.go": "package mid\n\nimport \"example.com/dep/lib\"\n\ntype Config lib.Opts\n\nfunc New() Config { return Config{} }\n\n" +
		"type Source lib.Getter\n\nfunc Open() Source { return nil }\n",
	"main.go": "package main\n\nimport \"example.com/dep/mid\"\n\nfunc main() {\n\tprintln(mid.New().«field»Name, mid.Open().«method»Get())\n}\n",
}

// TestDefinition_DependencyMemberOfUnimportedPackage checks that a dependency's
// field and method reached this way lead to their declarations, and hover shows
// what is written there.
func TestDefinition_DependencyMemberOfUnimportedPackage(t *testing.T) {
	files, marks := renameMarks(unimportedDependency)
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
			for _, tt := range []struct{ use, decl, doc, text string }{
				{"field", "decl", "Name names it.", "Name"},
				{"method", "idecl", "Get gets it.", "Get"},
			} {
				at := protocol.TextDocumentPositionParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(paths["main.go"])},
					Position:     marks[tt.use].pos,
				}
				result, err := s.handleDefinition(context.Background(), mustMarshal(t, &protocol.DefinitionParams{TextDocumentPositionParams: at}))
				if err != nil {
					t.Fatalf("handleDefinition(%s): %v", tt.use, err)
				}
				definitions, ok := result.(protocol.LocationSlice)
				if !ok || len(definitions) != 1 {
					t.Errorf("definition of the %s = %v, want one location", tt.use, result)
				} else if got, want := definitions[0], marks[tt.decl]; !sameFile(t, got.URI.FsPath(), paths[want.file]) || got.Range.Start != want.pos {
					t.Errorf("definition of the %s = %s:%v, want %s:%v", tt.use, got.URI.FsPath(), got.Range.Start, want.file, want.pos)
				}
				got := hoverValue(t, s, paths["main.go"], files["main.go"], ".", tt.text+map[string]string{"field": ",", "method": "("}[tt.use])
				if !strings.Contains(got, tt.doc) {
					t.Errorf("hover on the %s = %q, want the doc %q", tt.use, got, tt.doc)
				}
			}
		})
	}
}
