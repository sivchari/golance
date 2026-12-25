package server

import (
	"context"
	"slices"
	"strings"
	"testing"
)

const (
	ruleSecret  = "example.com/ws/lib/internal/secret"
	ruleRefused = "use of internal package " + ruleSecret + " not allowed"
	ruleInvalid = "could not import " + ruleSecret
	ruleProgram = "is a program, not an importable package"
	ruleMixed   = "found packages alpha (a.go) and beta (b.go)"
	ruleClause  = "package beta; expected package alpha"
)

// ruleWorkspaceFiles is a workspace breaking each import rule once, with an
// unrelated type error beside one of them.
func ruleWorkspaceFiles() map[string]string {
	return map[string]string{
		"lib/internal/secret/s.go": "package secret\n\nconst Name = \"s\"\n",
		"own/a.go":                 "package own\n\nimport \"" + ruleSecret + "\"\n\nvar _ int = secret.Name\n",
		"own/b.go":                 "package own\n\nvar B int = \"b\"\n",
		"prog/main.go":             "package main\n\nfunc main() {}\n",
		"useprog/a.go":             "package useprog\n\nimport _ \"example.com/ws/prog\"\n",
		"mixed/a.go":               "package alpha\n\nconst A = 1\n",
		"mixed/b.go":               "package beta\n\nconst B = 1\n",
	}
}

// waitExactly waits until rel shows one diagnostic per substring of want, each
// holding it.
func (w *indexedWorkspace) waitExactly(t *testing.T, rel string, want ...string) {
	t.Helper()
	waitFor(t, rel+" to show "+strings.Join(want, "; "), func() bool {
		messages, ok := w.last(t, rel)
		return ok && len(messages) == len(want) && !slices.ContainsFunc(want, func(s string) bool { return !containsMessage(messages, s) })
	})
}

// The files nothing is open in show what the import rules say of them, as an
// open one does, until the cause goes, wherever it lies.
func TestClosedImportRules_ShownAndWithdrawn(t *testing.T) {
	w := newIndexedWorkspace(t, ruleWorkspaceFiles())
	w.s.revalidateIndex(context.Background(), w.root)

	// The type error that resolving the refused import finds is not reported.
	w.waitExactly(t, "own/a.go", ruleRefused, ruleInvalid)
	w.waitExactly(t, "useprog/a.go", ruleProgram)
	w.waitExactly(t, "mixed/a.go", ruleMixed)
	w.waitExactly(t, "mixed/b.go", ruleMixed, ruleClause)

	writeModuleFile(t, w.root, "prog/main.go", "package prog\n")
	writeModuleFile(t, w.root, "mixed/b.go", "package alpha\n\nconst B = 1\n")
	w.reload()

	w.waitExactly(t, "useprog/a.go")
	w.waitExactly(t, "mixed/a.go")
	w.waitExactly(t, "mixed/b.go")
	w.waitExactly(t, "own/a.go", ruleRefused, ruleInvalid)
}

// Opening and closing a file neither drops nor repeats what it shows.
func TestClosedImportRules_AcrossOpenAndClose(t *testing.T) {
	w := newIndexedWorkspace(t, ruleWorkspaceFiles())
	w.s.revalidateIndex(context.Background(), w.root)
	want := map[string][]string{
		"own/a.go":   {ruleRefused, ruleInvalid},
		"mixed/a.go": {ruleMixed},
		"mixed/b.go": {ruleMixed, ruleClause},
	}
	settled := func() {
		t.Helper()
		w.s.bg.Wait()
		w.s.workspace().engine.Wait()
		for rel, diags := range want {
			w.waitExactly(t, rel, diags...)
		}
	}
	settled()

	for _, rel := range []string{"mixed/b.go", "own/a.go"} {
		openFromDisk(t, w.s, w.paths[rel])
		settled()
		w.close(t, rel)
		settled()
	}

	published := w.out.publications(t)
	for rel, diags := range want {
		for i, messages := range published[w.paths[rel]] {
			if len(messages) != len(diags) {
				t.Errorf("publication %d of %s = %q, want %d diagnostics", i, rel, messages, len(diags))
			}
		}
	}
}

// The check of a closed importer of an unsaved edit says what the index says.
func TestClosedImportRules_UnsavedDependency(t *testing.T) {
	w := newIndexedWorkspace(t, ruleWorkspaceFiles())
	w.s.revalidateIndex(context.Background(), w.root)
	w.waitExactly(t, "own/a.go", ruleRefused, ruleInvalid)

	openFromDisk(t, w.s, w.paths["lib/internal/secret/s.go"])
	w.edit(t, "lib/internal/secret/s.go", 2, "package secret\n\nconst Name = \"t\"\n\nconst Other = 2\n")
	waitFor(t, "the closed importers to be checked", w.s.closedRecheck.idle)
	w.s.bg.Wait()

	for i, messages := range w.out.publications(t)[w.paths["own/a.go"]] {
		if len(messages) != 2 || !containsMessage(messages, ruleRefused) || !containsMessage(messages, ruleInvalid) {
			t.Errorf("publication %d of own/a.go = %q, want the two of the import rule", i, messages)
		}
	}
	for i, messages := range w.out.publications(t)[w.paths["own/b.go"]] {
		if len(messages) != 1 || !containsMessage(messages, "cannot use") {
			t.Errorf("publication %d of own/b.go = %q, want its type error", i, messages)
		}
	}
}

// A refused import takes no type error with it: the closed files of its
// package say what the open ones do.
func TestClosedImportRules_KeepsOtherTypeErrors(t *testing.T) {
	w := newIndexedWorkspace(t, ruleWorkspaceFiles())
	w.s.revalidateIndex(context.Background(), w.root)
	w.waitExactly(t, "own/a.go", ruleRefused, ruleInvalid)
	w.waitExactly(t, "own/b.go", "cannot use")

	rels := []string{"own/a.go", "own/b.go"}
	shown := func() map[string][]string {
		t.Helper()
		out := make(map[string][]string, len(rels))
		for _, rel := range rels {
			messages, _ := w.last(t, rel)
			out[rel] = slices.Sorted(slices.Values(messages))
		}
		return out
	}
	closed := shown()

	for _, rel := range rels {
		openFromDisk(t, w.s, w.paths[rel])
	}
	_, before := w.raw(t, "own/b.go")
	w.edit(t, "own/b.go", 2, "package own\n\nvar B int = \"b\"\n\n// edited\n")
	waitFor(t, "the open package to be published", func() bool {
		_, now := w.raw(t, "own/b.go")
		return now > before
	})
	w.s.bg.Wait()
	w.s.workspace().engine.Wait()

	open := shown()
	for _, rel := range rels {
		if !slices.Equal(open[rel], closed[rel]) {
			t.Errorf("%s: open %q, closed %q", rel, open[rel], closed[rel])
		}
	}
}
