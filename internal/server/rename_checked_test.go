package server

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/rename"
)

// trapModule has names no other package can name whose rename still takes
// more than the open file's check shows.
var trapModule = map[string]string{
	"go.mod": "module example.com/trap\n\ngo 1.25\n",

	// The test build alone resolves t.shown to the test file's method.
	"hide/hide.go":        "package hide\n\ntype Base struct{}\n\nfunc (Base) shown() {}\n\ntype T struct{ Base }\n\nfunc Use(t T) { t.shown() }\n",
	"hide/export_test.go": "package hide\n\nfunc (T) shown() {}\n",

	// Another platform refers to these.
	"plat/plat.go":         "package plat\n\ntype S struct{ field int }\n\nfunc (s *S) helper() int { return s.field }\n\nfunc Get(s *S) int { return s.helper() }\n",
	"plat/plat_windows.go": "package plat\n\nfunc (s *S) other() int { return s.field + s.helper() }\n",

	// A second struct type of the same fields is convertible to the first.
	"conv/conv.go": "package conv\n\ntype a struct{ count int }\n\ntype b struct{ count int }\n\nfunc F(v b) a { return a(v) }\n",

	// An unnamed interface requires the method.
	"need/need.go": "package need\n\ntype t struct{}\n\nfunc (t) run() {}\n\nfunc F() {\n\tvar _ interface{ run() } = t{}\n}\n",

	// The type's name is a field's too.
	"emb/emb.go": "package emb\n\ntype inner struct{ n int }\n\ntype outer struct{ inner }\n\nfunc F(o outer) int { return o.inner.n }\n",

	// Plain members and package-level names, among which the rest hide.
	"plain/plain.go": `package plain

type store struct {
	entries map[string]int
	limit   int
}

const defaultLimit = 8

var shared = store{limit: defaultLimit}

// lookup returns the entry of key.
func (s *store) lookup(key string) int { return s.entries[key] + s.limit }

func (s *store) size() int { return len(s.entries) }

func find(key string) int { return shared.lookup(key) + shared.size() }
`,
	"plain/plain_test.go": "package plain\n\nimport \"testing\"\n\nfunc TestFind(t *testing.T) { _ = find(\"a\") + shared.lookup(\"b\") }\n",

	// Another package reaches this one's method by its symbol.
	"linked/linked.go": "package linked\n\ntype T struct{}\n\nfunc (*T) reached() {}\n",
	"puller/pull.go":   "package puller\n\nimport (\n\t\"example.com/trap/linked\"\n\t_ \"unsafe\"\n)\n\n//go:linkname reached example.com/trap/linked.(*T).reached\nfunc reached(*linked.T)\n",

	// Assembly names the layout.
	"asm/asm.go":      "package asm\n\ntype frame struct{ slot int }\n\nconst width = 8\n\nvar _ = frame{slot: width}\n",
	"asm/asm_arm64.s": "#include \"go_asm.h\"\n",
	"asm/asm_amd64.s": "#include \"go_asm.h\"\n// frame_slot const_width\n",
}

// uncheckableModule has a package with a file that no configuration can check:
// no build of syscall has what it names. Its Windows file is checked as
// Windows builds it.
var uncheckableModule = map[string]string{
	"go.mod": "module example.com/uncheckable\n\ngo 1.25\n",
	"dev/dev.go": `package dev

type T struct{ «field»total int }

func («coupled»t T) «size»size() int { return t.total }

type Plain struct{}

func («recv»p Plain) «do»Do() Plain { return p }

func «shared»Shared() int {
	«local»count := «helper»helper()
	return count
}

func helper() int { return 1 }

var «named»Named = 1

type failed struct{}

func (failed) «error»Error() string { return "" }
`,
	"dev/dev_windows.go": `package dev

import "syscall"

func (t T) Close(h syscall.Handle) int {
	count := Named
	return count
}
`,
	"dev/dev_never.go": `//go:build never

package dev

import "syscall"

func (t T) Stop(h syscall.NoSuchHandle) int {
	count := Named
	return count
}
`,
}

// TestRename_BesideAFileThatCannotBeChecked renames in a package with a file
// that build constraints exclude and that cannot be checked here: what the
// file cannot concern is renamed all the same.
func TestRename_BesideAFileThatCannotBeChecked(t *testing.T) {
	module, marks := renameMarks(uncheckableModule)
	s, paths := newIndexedServerOver(t, module)
	root := filepath.Dir(paths[goModName])

	for _, tt := range []struct {
		label, newName string
		refused        bool
	}{
		{label: "shared", newName: "Common"},
		{label: "helper", newName: "assist"},
		// The file declares a local of the same name, which is another.
		{label: "local", newName: "sum"},
		{label: "field", newName: "sum"},
		{label: "size", newName: "length"},
		{label: "recv", newName: "q"},
		// What the file imports is not loaded here, and may require an
		// exported method without naming it.
		{label: "do", newName: "Run", refused: true},
		// The file declares another method of the receiver's type.
		{label: "coupled", newName: "v", refused: true},
		{label: "named", newName: "Listed", refused: true},
		// The universe's error requires the method without naming it.
		{label: "error", newName: "Text", refused: true},
	} {
		t.Run(tt.label, func(t *testing.T) {
			mark := marks[tt.label]
			edit, err := renameAt(t, s, paths[mark.file], mark.pos, tt.newName)
			if tt.refused {
				checkRefused(t, edit, err, "cannot check")
				return
			}
			if err != nil || edit == nil {
				t.Fatalf("rename = %v, %v; want edits", edit, err)
			}
			vetAll(t, applyRename(t, root, edit), "./...", []string{"linux", "windows"})
		})
	}
}

// TestRenameChecked_AgreesWithTheFullAnalysis renames every identifier of the
// rename fixtures from the open file's check alone, to a new name and to names
// their packages already spell. Whatever that accepts, the full analysis must
// answer with the same edits.
func TestRenameChecked_AgreesWithTheFullAnalysis(t *testing.T) {
	for _, tt := range []struct {
		name   string
		module map[string]string
		names  []string
	}{
		{name: "traps", module: trapModule, names: []string{"zzfresh", "size", "limit", "other", "n", "count"}},
		{name: "safety", module: renameModule, names: []string{"zzfresh"}},
		{name: "scope", module: scopeModule, names: []string{"zzfresh"}},
		{name: "variants", module: variantModule, names: []string{"zzfresh"}},
		{name: "importers", module: importersModule, names: []string{"zzfresh"}},
		{name: "uncheckable", module: uncheckableModule, names: []string{"zzfresh", "count"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			module, _ := renameMarks(tt.module)
			s, paths := newIndexedServerOver(t, module)
			accepted := 0
			for _, file := range slices.Sorted(maps.Keys(module)) {
				if !strings.HasSuffix(file, ".go") {
					continue
				}
				for _, id := range identifiers(t, paths[file], module[file]) {
					for _, next := range tt.names {
						if agreesWithFull(t, s, paths[file], id, next) {
							accepted++
						}
					}
				}
			}
			if accepted == 0 {
				t.Error("no rename was answered from the open file")
			}
		})
	}
}

// identifier is one identifier of a file.
type identifier struct {
	name string
	pos  protocol.Position
}

func identifiers(t *testing.T, path, text string) []identifier {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, text, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	var out []identifier
	positions := overlay.NewUTF16PositionConverter([]byte(text))
	ast.Inspect(file, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok || id == file.Name || id.Name == "_" {
			return true
		}
		if pos, ok := positions.Position(fset.Position(id.Pos()).Offset); ok {
			out = append(out, identifier{id.Name, pos})
		}
		return true
	})
	return out
}

// agreesWithFull reports whether the rename of id to next is answered from the
// open file, and fails t if the full analysis answers otherwise.
func agreesWithFull(t *testing.T, s *Server, path string, id identifier, next string) bool {
	t.Helper()
	ctx := context.Background()
	cf := s.identifierAt(ctx, uri.File(path), id.pos)
	if !cf.ok {
		return false
	}
	obj, err := langfeat.ObjectAt(cf.cp, cf.path, cf.offset)
	if err != nil {
		return false
	}
	got, ok := s.renameChecked(ctx, cf, obj, next)
	if !ok {
		return false
	}
	text := mustReadFile(t, path)
	offset, valid := byteOffsetForPosition(text, id.pos)
	if !valid {
		t.Fatalf("%s:%d: no offset", path, id.pos.Line+1)
	}
	want, err := s.computeRename(ctx, rename.Position{File: path, Offset: offset}, next)
	at := filepath.Base(path)
	if err != nil {
		t.Errorf("%s:%d: renaming %s to %s is answered from the open file, and the full analysis refuses it: %v", at, id.pos.Line+1, id.name, next, err)
		return true
	}
	if !maps.EqualFunc(got.edits, want.edits, slices.Equal) {
		t.Errorf("%s:%d: renaming %s to %s edits %v from the open file, %v in full", at, id.pos.Line+1, id.name, next, got.edits, want.edits)
	}
	return true
}
