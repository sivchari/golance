package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/xref"
)

const (
	wsLibBroken = "package lib\n\nfunc Old() int { return 1 }\n"
	wsLibFixed  = "package lib\n\nfunc New() int { return 1 }\n"
	wsUse       = "package use\n\nimport \"example.com/ws/lib\"\n\nvar V = lib.New()\n"
)

type indexedWorkspace struct {
	s     *Server
	out   *lockedBuffer
	root  string
	paths map[string]string
}

// newIndexedWorkspace returns a server over files with its index built,
// installed and verified, as after a startup.
func newIndexedWorkspace(t *testing.T, files map[string]string) *indexedWorkspace {
	t.Helper()
	root := t.TempDir()
	w := &indexedWorkspace{root: root, paths: make(map[string]string, len(files))}
	writeModuleFile(t, root, goModName, "module example.com/ws\n\ngo 1.26\n")
	for rel, content := range files {
		w.paths[rel] = writeModuleFile(t, root, rel, content)
	}
	s, snap, out := newPublishingServer(t, root)
	w.s, w.out = s, out

	db, err := store.Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	cas, err := store.OpenCAS(filepath.Join(t.TempDir(), "cas"))
	if err != nil {
		t.Fatalf("store.OpenCAS: %v", err)
	}
	relative := RelativeIndexPaths(root)
	if _, err := index.Build(context.Background(), snap, db, cas, withSharedDepCAS(t, &index.Options{RelativePaths: relative})); err != nil {
		t.Fatalf("index.Build: %v", err)
	}
	s.depExportCAS = cas
	s.idx.Store(&indexState{db: db, cas: cas, resolver: xref.New(db, cas, snap, relative)})
	t.Cleanup(func() {
		s.bg.Wait()
		if err := db.Close(); err != nil {
			t.Errorf("db.Close: %v", err)
		}
	})
	return w
}

// last returns what the client currently shows for rel, and whether anything
// was ever published for it.
func (w *indexedWorkspace) last(t *testing.T, rel string) ([]string, bool) {
	t.Helper()
	all, ok := w.out.publications(t)[w.paths[rel]]
	return lastPublication(all), ok
}

func (w *indexedWorkspace) waitShown(t *testing.T, rel, substr string) {
	t.Helper()
	waitFor(t, rel+" to show "+substr, func() bool {
		messages, ok := w.last(t, rel)
		if substr == "" {
			return ok && len(messages) == 0
		}
		return containsMessage(messages, substr)
	})
}

// changedOnDisk writes content to rel and brings the index up to date, as a
// watched file change does.
func (w *indexedWorkspace) changedOnDisk(t *testing.T, rel, content string) {
	t.Helper()
	writeModuleFile(t, w.root, rel, content)
	w.s.revalidateIndex(context.Background(), w.root)
}

func (w *indexedWorkspace) reload() {
	w.s.revalidateGraph(graph.Options{Dir: w.root}, []string{allPackagesPattern})
}

// edit replaces the content of the open document rel and sends the change to
// the server.
func (w *indexedWorkspace) edit(t *testing.T, rel string, version int32, text string) {
	t.Helper()
	params := mustMarshal(t, &protocol.DidChangeTextDocumentParams{
		TextDocument: protocol.VersionedTextDocumentIdentifier{
			TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: uri.File(w.paths[rel])},
			Version:                version,
		},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{
			&protocol.TextDocumentContentChangeWholeDocument{Text: text},
		},
	})
	if err := w.s.handleDidChange(context.Background(), params); err != nil {
		t.Fatalf("handleDidChange: %v", err)
	}
}

func (w *indexedWorkspace) close(t *testing.T, rel string) {
	t.Helper()
	params := mustMarshal(t, &protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(w.paths[rel])},
	})
	if err := w.s.handleDidClose(context.Background(), params); err != nil {
		t.Fatalf("handleDidClose: %v", err)
	}
}

// A check the engine makes of a package nothing is open in, as for one an open
// file imports, leaves its files to the index.
func TestIndexDiagnostics_EngineRecheckOfClosedPackage(t *testing.T) {
	w := newIndexedWorkspace(t, map[string]string{"lib/lib.go": wsLibBroken, "use/use.go": wsUse})
	w.s.revalidateIndex(context.Background(), w.root)
	w.waitShown(t, "use/use.go", "undefined: lib.New")
	_, before := w.raw(t, "use/use.go")

	engine := w.s.workspace().engine
	if _, err := engine.Get(context.Background(), w.paths["use/use.go"]); err != nil {
		t.Fatalf("Get: %v", err)
	}
	engine.InvalidateDependency([]string{filepath.Dir(w.paths["use/use.go"])})
	engine.Wait()

	if got, after := w.raw(t, "use/use.go"); after != before {
		t.Errorf("use/use.go was published %d more times, last with %s", after-before, got)
	}
}

func TestIndexDiagnostics_FollowTheDisk(t *testing.T) {
	w := newIndexedWorkspace(t, map[string]string{
		"lib/lib.go":     wsLibBroken,
		"use/use.go":     wsUse,
		"clean/clean.go": "package clean\n",
	})
	if _, ok := w.last(t, "use/use.go"); ok {
		t.Fatal("published before the index was compared with the disk")
	}

	w.s.revalidateIndex(context.Background(), w.root)
	w.waitShown(t, "use/use.go", "undefined: lib.New")
	if _, ok := w.last(t, "clean/clean.go"); ok {
		t.Error("published for a clean file")
	}

	w.changedOnDisk(t, "lib/lib.go", wsLibFixed)
	w.waitShown(t, "use/use.go", "")
	w.changedOnDisk(t, "lib/lib.go", wsLibBroken)
	w.waitShown(t, "use/use.go", "undefined: lib.New")
}

// A file deleted or excluded by a build constraint takes its errors with it.
func TestIndexDiagnostics_FileGone(t *testing.T) {
	const bad = "package p\n\nvar Bad int = \"s\"\n"
	tests := []struct {
		name   string
		change func(t *testing.T, w *indexedWorkspace)
	}{
		{"deleted", func(t *testing.T, w *indexedWorkspace) {
			if err := os.Remove(w.paths["p/bad.go"]); err != nil {
				t.Fatalf("remove: %v", err)
			}
			w.reload()
		}},
		{"excluded by a build tag", func(t *testing.T, w *indexedWorkspace) {
			w.changedOnDisk(t, "p/bad.go", "//go:build never\n\n"+bad)
		}},
		{"package deleted", func(t *testing.T, w *indexedWorkspace) {
			if err := os.RemoveAll(filepath.Dir(w.paths["p/bad.go"])); err != nil {
				t.Fatalf("remove: %v", err)
			}
			w.reload()
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newIndexedWorkspace(t, map[string]string{"p/ok.go": "package p\n", "p/bad.go": bad, "q/q.go": "package q\n"})
			w.s.revalidateIndex(context.Background(), w.root)
			w.waitShown(t, "p/bad.go", "cannot use")

			tt.change(t, w)

			w.waitShown(t, "p/bad.go", "")
		})
	}
}

// An open package's check speaks for all its files, the closed ones included,
// and the index again once none is open.
func TestIndexDiagnostics_OpenAndClose(t *testing.T) {
	const declaring = wsUse + "\nconst Declared = "
	w := newIndexedWorkspace(t, map[string]string{
		"lib/lib.go":   wsLibBroken,
		"use/use.go":   declaring + "\"s\"\n",
		"use/other.go": "package use\n\nvar Other int = Declared\n",
	})
	w.s.revalidateIndex(context.Background(), w.root)
	w.waitShown(t, "use/use.go", "undefined: lib.New")
	w.waitShown(t, "use/other.go", "cannot use")

	openFromDisk(t, w.s, w.paths["use/use.go"])
	w.edit(t, "use/use.go", 2, declaring+"1\n")
	w.waitShown(t, "use/other.go", "")

	// What the index records predates the edit.
	w.s.publishIndexDiagnostics()
	if messages, _ := w.last(t, "use/other.go"); len(messages) != 0 {
		t.Errorf("the index brought back %q for a file of an open package", messages)
	}

	w.close(t, "use/use.go")

	w.waitShown(t, "use/other.go", "cannot use")
	w.waitShown(t, "use/use.go", "undefined: lib.New")
}

// Unsaved content discarded by a close leaves no trace.
func TestIndexDiagnostics_CloseWithoutSaving(t *testing.T) {
	w := newIndexedWorkspace(t, map[string]string{
		"lib/lib.go": wsLibFixed,
		"use/use.go": wsUse,
	})
	w.s.revalidateIndex(context.Background(), w.root)

	openFromDisk(t, w.s, w.paths["use/use.go"])
	w.edit(t, "use/use.go", 2, "package use\n\nvar V int = \"unsaved\"\n")
	w.waitShown(t, "use/use.go", "cannot use")

	w.close(t, "use/use.go")

	w.waitShown(t, "use/use.go", "")
}

// Where golance could not resolve an import itself, it cannot tell an error
// from a consequence of that, in the importing package or in any depending on
// it.
func TestIndexDiagnostics_UnresolvedImport(t *testing.T) {
	w := newIndexedWorkspace(t, map[string]string{
		"missing/missing.go": "package missing\n\nimport \"example.com/nowhere\"\n\ntype T struct{ nowhere.T }\n\nvar Wrong int = \"s\"\n",
		"over/over.go":       "package over\n\nimport \"example.com/ws/missing\"\n\nfunc F() { missing.T{}.Method() }\n\nvar Wrong int = \"s\"\n",
		"syntax/syntax.go":   "package syntax\n\nimport \"example.com/ws/missing\"\n\nvar _ = missing.T{}\n\nfunc F( {}\n",
		"apart/apart.go":     "package apart\n\nvar Wrong int = \"s\"\n",
	})

	w.s.revalidateIndex(context.Background(), w.root)

	w.waitShown(t, "apart/apart.go", "cannot use")
	w.waitShown(t, "syntax/syntax.go", "expected")
	for _, rel := range []string{"missing/missing.go", "over/over.go"} {
		if messages, ok := w.last(t, rel); ok {
			t.Errorf("%s shows %q, want nothing", rel, messages)
		}
	}
	if messages, _ := w.last(t, "syntax/syntax.go"); containsMessage(messages, "import") {
		t.Errorf("syntax/syntax.go shows %q, want syntax errors only", messages)
	}
}

// raw returns the diagnostics of the latest publication for rel, encoded, and
// how many publications there were.
func (w *indexedWorkspace) raw(t *testing.T, rel string) (diagnostics string, publications int) {
	t.Helper()
	for frame := range strings.SplitSeq(w.out.String(), "Content-Length:") {
		_, body, ok := strings.Cut(frame, "\r\n\r\n")
		if !ok {
			continue
		}
		var m struct {
			Method string `json:"method"`
			Params struct {
				URI         uri.URI         `json:"uri"`
				Diagnostics json.RawMessage `json:"diagnostics"`
			} `json:"params"`
		}
		if json.Unmarshal([]byte(body), &m) != nil || m.Method != protocol.MethodTextDocumentPublishDiagnostics || m.Params.URI.FsPath() != w.paths[rel] {
			continue
		}
		diagnostics = string(m.Params.Diagnostics)
		publications++
	}
	return diagnostics, publications
}

func TestIndexDiagnostics_SameAsOpen(t *testing.T) {
	files := map[string]string{
		goModName:          "module example.com/ws\n\ngo 1.21\n",
		"unused/unused.go": "package unused\n\nimport \"os\"\n\nfunc F() {\n\tx := 1\n}\n",
		"twice/twice.go":   "package twice\n\nvar X int\n\nvar X string\n",
		"broken/broken.go": "package broken\n\nfunc F( {}\n\nvar _ int = \"s\"\n\nfunc G() { x := }\n",
		"loop/loop.go":     "package loop\n\nfunc F() {\n\tfor range 10 {\n\t}\n}\n",
	}
	w := newIndexedWorkspace(t, files)
	w.s.revalidateIndex(context.Background(), w.root)

	for rel, text := range files {
		if rel == goModName {
			continue
		}
		var closed string
		var before int
		waitFor(t, rel+" to be published closed", func() bool {
			closed, before = w.raw(t, rel)
			return before > 0
		})
		params := mustMarshal(t, &protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{
			URI: uri.File(w.paths[rel]), LanguageID: "go", Version: 1, Text: text,
		}})
		if err := w.s.handleDidOpen(context.Background(), params); err != nil {
			t.Fatalf("handleDidOpen: %v", err)
		}
		var open string
		waitFor(t, rel+" to be published open", func() bool {
			latest, n := w.raw(t, rel)
			open = latest
			return n > before
		})
		if open != closed {
			t.Errorf("%s: open and closed diagnostics differ\nclosed: %s\nopen:   %s", rel, closed, open)
		}
	}
}

func TestIndexDiagnostics_ExternalTestPackage(t *testing.T) {
	w := newIndexedWorkspace(t, map[string]string{
		"lib/lib.go":           wsLibBroken,
		"lib/external_test.go": "package lib_test\n\nimport \"example.com/ws/lib\"\n\nvar V = lib.New()\n",
	})
	w.s.revalidateIndex(context.Background(), w.root)
	w.waitShown(t, "lib/external_test.go", "undefined: lib.New")
}

// An open go.mod beside a package's files does not make the package an open
// one: with its last Go file closed, the index speaks for them again.
func TestIndexDiagnostics_OnlyGoModOpenBeside(t *testing.T) {
	w := newIndexedWorkspace(t, map[string]string{
		"a.go": "package ws\n",
		"b.go": "package ws\n\nvar Wrong int = \"s\"\n",
	})
	w.paths[goModName] = filepath.Join(w.root, goModName)
	w.s.revalidateIndex(context.Background(), w.root)
	w.waitShown(t, "b.go", "cannot use")
	openFromDisk(t, w.s, w.paths["a.go"])
	openFile(t, w.s, w.paths[goModName])
	w.waitShown(t, "a.go", "")

	w.close(t, "a.go")

	w.s.indexDiags.mu.Lock()
	defer w.s.indexDiags.mu.Unlock()
	if _, claimed := w.s.indexDiags.checked[w.paths["b.go"]]; claimed {
		t.Error("b.go is still left to the check of a package no Go file is open in")
	}
}

// A saved file with a selector still being typed keeps declaring what follows
// it to its importers, as in gopls, and shows its own syntax error.
func TestIndexDiagnostics_DanglingSelectorKeepsDependentsClean(t *testing.T) {
	tests := []struct{ name, broken string }{
		{"field type", "type S struct {\n\tf x.\n}"},
		{"parameter type", "func A(v x.) {}"},
		{"before the next declaration", "var v = x."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newIndexedWorkspace(t, map[string]string{
				"lib/lib.go": "package lib\n\n" + tt.broken + "\n\nfunc New() int { return 1 }\n",
				"use/use.go": wsUse,
			})

			w.s.revalidateIndex(context.Background(), w.root)

			w.waitShown(t, "lib/lib.go", "expected")
			if messages, ok := w.last(t, "use/use.go"); ok {
				t.Errorf("use/use.go shows %q, want nothing", messages)
			}
		})
	}
}

// Importers of a workspace package no file of which has a package clause say
// so, as gopls does, and nothing else: what they use of it cannot be told
// right from wrong.
func TestIndexDiagnostics_ImportWithoutPackageClause(t *testing.T) {
	const (
		one  = "package one\n\nfunc D() int { return 1 }\n"
		use  = "package use\n\nimport \"example.com/ws/one\"\n\nvar V = one.D()\n\nvar Wrong int = \"s\"\n"
		want = `could not import example.com/ws/one (no required module provides package "example.com/ws/one")`
	)
	tests := []struct{ name, broken string }{
		{"misspelt keyword", "packag one\n\nfunc D() int { return 1 }\n"},
		{"no clause", "func D() int { return 1 }\n"},
		{"empty file", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newIndexedWorkspace(t, map[string]string{"one/one.go": one, "use/use.go": use})
			w.s.revalidateIndex(context.Background(), w.root)
			w.waitShown(t, "use/use.go", "cannot use")

			w.changedOnDisk(t, "one/one.go", tt.broken)

			w.waitShown(t, "use/use.go", want)
			if messages, _ := w.last(t, "use/use.go"); len(messages) != 1 {
				t.Errorf("use/use.go shows %q, want the import only", messages)
			}

			w.changedOnDisk(t, "one/one.go", one)
			w.waitShown(t, "use/use.go", "cannot use")
		})
	}
}

// A file's type error and an analyzer's finding in it are published by
// different runs, and for a closed file by the index or the package's check:
// none of them takes the type error away, and the finding is there while the
// file is open.
func TestIndexDiagnostics_FindingAndTypeErrorAcrossCloseAndOpen(t *testing.T) {
	const (
		typed, found = "cannot use", "unreachable code"
		b            = "package p\n\nfunc B() {}\n"
	)
	w := newIndexedWorkspace(t, map[string]string{
		"p/a.go": "package p\n\nvar Wrong int = \"s\"\n\nfunc F() int {\n\treturn 1\n\tprintln()\n\treturn 2\n}\n",
		"p/b.go": b,
	})
	w.s.analyzers.quiet = 20 * time.Millisecond
	w.s.revalidateIndex(context.Background(), w.root)
	w.waitShown(t, "p/a.go", typed)

	settled := func() {
		t.Helper()
		w.s.bg.Wait()
		w.s.workspace().engine.Wait()
		waitFor(t, "the analyzers to finish", w.s.analyzers.idle)
	}
	shows := func(when string, wantFinding bool) {
		t.Helper()
		settled()
		waitFor(t, fmt.Sprintf("p/a.go, %s, to show the type error and the finding: %t", when, wantFinding), func() bool {
			messages, _ := w.last(t, "p/a.go")
			return containsMessage(messages, typed) && containsMessage(messages, found) == wantFinding
		})
	}

	openFromDisk(t, w.s, w.paths["p/b.go"])
	openFromDisk(t, w.s, w.paths["p/a.go"])
	w.waitShown(t, "p/a.go", found)
	shows("open", true)

	w.close(t, "p/a.go")
	shows("closed", false)

	// The open package's check speaks for the closed file again.
	w.edit(t, "p/b.go", 2, b+"\nfunc C() {}\n")
	shows("closed, its package checked again", false)

	openFromDisk(t, w.s, w.paths["p/a.go"])
	w.waitShown(t, "p/a.go", found)
	shows("open again", true)

	for i, messages := range w.out.publications(t)[w.paths["p/a.go"]] {
		if !containsMessage(messages, typed) {
			t.Errorf("publication %d of p/a.go is %q, without the type error", i, messages)
		}
	}
}
