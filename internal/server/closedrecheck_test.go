package server

import (
	"context"
	"slices"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

const (
	crLib      = "package lib\n\ntype T struct{ F int }\n\nfunc Old() T { return T{} }\n"
	crRenamed  = "package lib\n\ntype T struct{ F int }\n\nfunc New() T { return T{} }\n"
	crNewField = "package lib\n\ntype T struct{ G int }\n\nfunc Old() T { return T{} }\n"
)

// crWorkspace is a lib with direct importers, among them a test file and an
// external test package, and a package that only sees lib's type through
// another one.
func crWorkspace() map[string]string {
	return map[string]string{
		"lib/lib.go":            crLib,
		"lib/external_test.go":  "package lib_test\n\nimport \"example.com/ws/lib\"\n\nvar external = lib.Old()\n",
		"use/use.go":            "package use\n\nimport \"example.com/ws/lib\"\n\nvar V = lib.Old()\n",
		"intest/intest.go":      "package intest\n",
		"intest/intest_test.go": "package intest\n\nimport \"example.com/ws/lib\"\n\nvar inTest = lib.Old()\n",
		"far/far.go":            "package far\n\nimport \"example.com/ws/use\"\n\nvar F = use.V.F\n",
	}
}

// openUnsaved opens rel with the content it has on disk and waits for its
// check.
func (w *indexedWorkspace) openUnsaved(t *testing.T, rel, text string) {
	t.Helper()
	params := mustMarshal(t, &protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{
		URI: uri.File(w.paths[rel]), LanguageID: "go", Version: 1, Text: text,
	}})
	if err := w.s.handleDidOpen(context.Background(), params); err != nil {
		t.Fatalf("handleDidOpen: %v", err)
	}
	waitFor(t, rel+" to be published", func() bool {
		_, ok := w.last(t, rel)
		return ok
	})
}

func newRecheckWorkspace(t *testing.T, files map[string]string) *indexedWorkspace {
	t.Helper()
	w := newIndexedWorkspace(t, files)
	w.s.closedRecheck.delay = 10 * time.Millisecond
	w.s.revalidateIndex(context.Background(), w.root)
	w.openUnsaved(t, "lib/lib.go", files["lib/lib.go"])
	return w
}

func TestClosedRecheck_UnsavedRename(t *testing.T) {
	w := newRecheckWorkspace(t, crWorkspace())
	dependents := []string{"use/use.go", "intest/intest_test.go", "lib/external_test.go"}

	w.edit(t, "lib/lib.go", 2, crRenamed)
	for _, rel := range dependents {
		w.waitShown(t, rel, "undefined: lib.Old")
	}

	w.edit(t, "lib/lib.go", 3, crLib)
	for _, rel := range dependents {
		w.waitShown(t, rel, "")
	}
}

func TestClosedRecheck_TypeReachedThroughAnotherPackage(t *testing.T) {
	w := newRecheckWorkspace(t, crWorkspace())
	w.edit(t, "lib/lib.go", 2, crNewField)
	w.waitShown(t, "far/far.go", "use.V.F undefined")
}

// An edit that repairs a saved error clears it before the save.
func TestClosedRecheck_UnsavedFix(t *testing.T) {
	files := crWorkspace()
	files["lib/lib.go"] = crRenamed
	w := newRecheckWorkspace(t, files)
	w.waitShown(t, "use/use.go", "undefined: lib.Old")

	w.edit(t, "lib/lib.go", 2, crLib)
	w.waitShown(t, "use/use.go", "")
	w.edit(t, "lib/lib.go", 3, crRenamed)
	w.waitShown(t, "use/use.go", "undefined: lib.Old")
}

func TestClosedRecheck_CloseWithoutSaving(t *testing.T) {
	w := newRecheckWorkspace(t, crWorkspace())
	w.edit(t, "lib/lib.go", 2, crRenamed)
	w.waitShown(t, "use/use.go", "undefined: lib.Old")
	w.close(t, "lib/lib.go")
	w.waitShown(t, "use/use.go", "")
}

func TestClosedRecheck_UnresolvedImport(t *testing.T) {
	files := crWorkspace()
	files["gone/gone.go"] = "package gone\n\nimport (\n\t\"example.com/nowhere\"\n\t\"example.com/ws/lib\"\n)\n\nvar V, W = nowhere.V, lib.Old()\n"
	w := newRecheckWorkspace(t, files)
	w.edit(t, "lib/lib.go", 2, crRenamed)
	w.waitShown(t, "use/use.go", "undefined: lib.Old")
	w.s.bg.Wait()
	if got, ok := w.last(t, "gone/gone.go"); ok && slices.ContainsFunc(got, func(m string) bool { return m != "" }) {
		t.Errorf("gone/gone.go = %q, want nothing for a package with an unresolved import", got)
	}
}

// Past the bound, the direct importers are the ones rechecked.
func TestClosedRecheck_Bounded(t *testing.T) {
	w := newRecheckWorkspace(t, crWorkspace())
	// use, intest and lib's external test package.
	w.s.closedRecheck.limit = 3
	w.edit(t, "lib/lib.go", 2, "package lib\n\ntype T struct{ G int }\n\nfunc New() T { return T{} }\n")
	for _, rel := range []string{"use/use.go", "intest/intest_test.go", "lib/external_test.go"} {
		w.waitShown(t, rel, "undefined: lib.Old")
	}
	waitFor(t, "the recheck to finish", w.s.closedRecheck.idle)
	if got, ok := w.last(t, "far/far.go"); ok {
		t.Errorf("far/far.go = %q, want it left alone past the bound", got)
	}
}

// Saving hands the errors over to the index without clearing them in between.
func TestClosedRecheck_Save(t *testing.T) {
	w := newRecheckWorkspace(t, crWorkspace())
	w.edit(t, "lib/lib.go", 2, crRenamed)
	w.waitShown(t, "use/use.go", "undefined: lib.Old")
	before := len(w.out.publications(t)[w.paths["use/use.go"]])

	writeModuleFile(t, w.root, "lib/lib.go", crRenamed)
	params := mustMarshal(t, &protocol.DidSaveTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(w.paths["lib/lib.go"])},
	})
	if err := w.s.handleDidSave(context.Background(), params); err != nil {
		t.Fatalf("handleDidSave: %v", err)
	}
	waitFor(t, "the reports of unsaved content to be dropped", func() bool {
		return !w.s.hasUnsavedReports() && w.s.closedRecheck.idle()
	})
	w.s.bg.Wait()
	// Nor is what the unsaved check already showed sent again.
	if got := w.out.publications(t)[w.paths["use/use.go"]][before:]; len(got) != 0 {
		t.Errorf("use/use.go was published again, with %q, by the save", got)
	}
}

// Content with syntax errors shows closed dependents what the parser recovers
// from it, the rest of the package included, as gopls does.
func TestClosedRecheck_SyntaxError(t *testing.T) {
	files := crWorkspace()
	files["lib/other.go"] = "package lib\n\nfunc Other() {}\n"
	files["use/use.go"] = "package use\n\nimport \"example.com/ws/lib\"\n\nvar V = lib.Old()\n\nvar _ = lib.Other\n"
	w := newRecheckWorkspace(t, files)

	// The dangling selector hides nothing: no dependent has anything to say.
	w.edit(t, "lib/lib.go", 2, crLib+"\nfunc use(t T) {\n\tt.\n\treturn\n}\n\nfunc Last() {}\n")
	w.waitRechecked(t)
	if got, ok := w.last(t, "use/use.go"); ok {
		t.Errorf("use/use.go = %q after a dangling selector, want nothing", got)
	}

	w.edit(t, "lib/lib.go", 3, "")
	w.waitShown(t, "use/use.go", "undefined: lib.Old")
	if got, _ := w.last(t, "use/use.go"); containsMessage(got, "lib.Other") {
		t.Errorf("use/use.go = %q, want what lib's other file declares to stay", got)
	}

	w.edit(t, "lib/lib.go", 4, crLib)
	w.waitShown(t, "use/use.go", "")
}

// waitRechecked waits until no recheck of closed packages is waiting or
// running.
func (w *indexedWorkspace) waitRechecked(t *testing.T) {
	t.Helper()
	waitFor(t, "the closed recheck", w.s.closedRecheck.idle)
	w.s.bg.Wait()
}

// What a _test.go file declares is seen by its directory's external test.
func TestClosedRecheck_ExportTest(t *testing.T) {
	const export = "package lib\n\nvar Exported = Old\n"
	const renamed = "package lib\n\nvar Renamed = Old\n"
	restore := map[string]func(t *testing.T, w *indexedWorkspace){
		"undone":                func(t *testing.T, w *indexedWorkspace) { w.edit(t, "lib/export_test.go", 3, export) },
		"closed without saving": func(t *testing.T, w *indexedWorkspace) { w.close(t, "lib/export_test.go") },
	}
	for how, restore := range restore {
		t.Run(how, func(t *testing.T) {
			files := crWorkspace()
			files["lib/export_test.go"] = export
			files["lib/external_test.go"] = "package lib_test\n\nimport \"example.com/ws/lib\"\n\nvar external = lib.Exported()\n"
			w := newIndexedWorkspace(t, files)
			w.s.closedRecheck.delay = 10 * time.Millisecond
			w.s.revalidateIndex(context.Background(), w.root)
			w.openUnsaved(t, "lib/export_test.go", export)

			w.edit(t, "lib/export_test.go", 2, renamed)
			w.waitShown(t, "lib/external_test.go", "undefined: lib.Exported")

			restore(t, w)
			w.waitShown(t, "lib/external_test.go", "")
		})
	}
}

// The session of a nested module is not built by New.
func TestClosedRecheck_ZeroValue(t *testing.T) {
	w := newIndexedWorkspace(t, crWorkspace())
	w.s.closedRecheck.delay, w.s.closedRecheck.limit = 0, 0
	w.s.revalidateIndex(context.Background(), w.root)
	w.openUnsaved(t, "lib/lib.go", crLib)
	w.edit(t, "lib/lib.go", 2, crRenamed)
	w.waitShown(t, "use/use.go", "undefined: lib.Old")
}
