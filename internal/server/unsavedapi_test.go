package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/check"
)

const (
	// renamedU no longer declares what a and dep refer to.
	renamedU = "package s\n\n// V was U.\ntype V struct{ X int }\n\n// Zero returns the zero V.\nfunc Zero() V { return V{} }\n"
	// widenedU changes what a literal must hold to be passed as U.
	widenedU = "package s\n\n// U is edited by the tests.\ntype U struct{ X, Y int }\n\n// Zero returns the zero U.\nfunc Zero() U { return U{} }\n"
)

// published reports whether the diagnostics last published for path's
// package include any for path.
func published(s *Server, pkgPath, path string) bool {
	s.diagMu.Lock()
	defer s.diagMu.Unlock()
	return s.diagFiles[pkgPath][path]
}

// editDoc replaces path's whole content through the didChange handler.
func editDoc(t *testing.T, s *Server, path string, version int32, text string) {
	t.Helper()
	if err := s.handleDidChange(context.Background(), mustMarshal(t, &protocol.DidChangeTextDocumentParams{
		TextDocument: protocol.VersionedTextDocumentIdentifier{
			TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: uri.File(path)},
			Version:                version,
		},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{
			&protocol.TextDocumentContentChangeWholeDocument{Text: text},
		},
	})); err != nil {
		t.Fatalf("handleDidChange(%s): %v", path, err)
	}
}

// closeFile closes path through the didClose handler.
func closeFile(t *testing.T, s *Server, path string) {
	t.Helper()
	if err := s.handleDidClose(context.Background(), mustMarshal(t, &protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(path)},
	})); err != nil {
		t.Fatalf("handleDidClose(%s): %v", path, err)
	}
}

// TestHandleDidChange_DependentsSeeUnsavedAPI asserts that an unsaved change
// to what a package declares reaches the open packages that import it,
// directly or not, and that undoing it or closing the file without saving
// restores them.
func TestHandleDidChange_DependentsSeeUnsavedAPI(t *testing.T) {
	undo := map[string]func(t *testing.T, s *Server, low string){
		"undone": func(t *testing.T, s *Server, low string) {
			editDoc(t, s, low, 3, saveModule["s/s.go"])
		},
		"closed without saving": closeFile,
	}
	tests := []struct {
		name, dependent, pkgPath, edited string
	}{
		{"direct", "dep/d.go", "example.com/savemod/dep", renamedU},
		{"transitive", "e/e.go", "example.com/savemod/e", widenedU},
	}
	for _, tt := range tests {
		for how, restore := range undo {
			t.Run(tt.name+", "+how, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s, paths := newIndexedServer(t)
					dep, low := paths[tt.dependent], paths["s/s.go"]
					openFile(t, s, dep)
					openFile(t, s, low)
					synctest.Wait()
					if got := messages(t, s, dep); len(got) != 0 {
						t.Fatalf("dependent before the edit reports %q, want none", got)
					}

					editDoc(t, s, low, 2, tt.edited)
					pauseEditing()
					if !published(s, tt.pkgPath, dep) {
						t.Error("no diagnostics were published for the dependent after the edit")
					}
					if got := messages(t, s, dep); len(got) == 0 {
						t.Error("dependent after the edit reports nothing, want the error the edit causes")
					}

					restore(t, s, low)
					pauseEditing()
					if published(s, tt.pkgPath, dep) {
						t.Error("the dependent's published diagnostics were not cleared")
					}
					if got := messages(t, s, dep); len(got) != 0 {
						t.Errorf("dependent after restoring reports %q, want none", got)
					}
				})
			})
		}
	}
}

// pauseEditing lets the fake clock pass the pause after which dependents are
// checked again, and waits for those checks.
func pauseEditing() {
	synctest.Wait()
	time.Sleep(500 * time.Millisecond)
	synctest.Wait()
}

// TestHandleDidOpen_UnsavedContentReachesDependents asserts that opening a
// file whose editor content already differs from disk rechecks dependents.
func TestHandleDidOpen_UnsavedContentReachesDependents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, paths := newIndexedServer(t)
		dep, low := paths["dep/d.go"], paths["s/s.go"]
		openFile(t, s, dep)
		synctest.Wait()

		if err := s.handleDidOpen(context.Background(), mustMarshal(t, &protocol.DidOpenTextDocumentParams{
			TextDocument: protocol.TextDocumentItem{URI: uri.File(low), Version: 1, Text: renamedU},
		})); err != nil {
			t.Fatalf("handleDidOpen: %v", err)
		}
		pauseEditing()

		if !published(s, "example.com/savemod/dep", dep) {
			t.Error("no diagnostics were published for the dependent")
		}
	})
}

// TestHandleDidChange_ClosedDependentIsCheckedAgain asserts that a check
// kept for a dependent that is no longer open is not served after what it
// imports changed.
func TestHandleDidChange_ClosedDependentIsCheckedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, paths := newIndexedServer(t)
		dep, low := paths["dep/d.go"], paths["s/s.go"]
		openFile(t, s, dep)
		openFile(t, s, low)
		synctest.Wait()
		closeFile(t, s, dep)

		editDoc(t, s, low, 2, renamedU)
		synctest.Wait()

		if got := messages(t, s, dep); len(got) == 0 {
			t.Error("closed dependent reports nothing, want the error the edit causes")
		}
	})
}

// TestHandleDidChange_BodyEditLeavesDependentsAlone asserts that an unsaved
// edit that changes nothing a package declares does not recheck its
// dependents, and that rechecking one afterwards still finds one identity
// for the edited package's types.
func TestHandleDidChange_BodyEditLeavesDependentsAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, paths := newIndexedServer(t)
		dep, low := paths["dep/d.go"], paths["s/s.go"]
		openFile(t, s, dep)
		openFile(t, s, low)
		synctest.Wait()
		before := checked(t, s, dep)

		editDoc(t, s, low, 2, "package s\n\n// U is edited by the tests.\ntype U struct{ X int }\n\n// Zero returns the zero U.\nfunc Zero() U {\n\t// Still zero.\n\treturn U{X: 0}\n}\n")
		synctest.Wait()
		if checked(t, s, dep) != before {
			t.Error("the dependent was rechecked after an edit inside a function body")
		}

		text, err := os.ReadFile(dep)
		if err != nil {
			t.Fatal(err)
		}
		editDoc(t, s, dep, 2, string(text)+"\n// edited\n")
		synctest.Wait()
		if got := messages(t, s, dep); len(got) != 0 {
			t.Errorf("dependent rechecked against the edited package reports %q, want none", got)
		}
	})
}

// TestHandleDidChange_DependentsSeeWhatBrokenContentDeclares asserts that
// content with syntax errors shows dependents the declarations the parser
// recovers from it, as gopls does.
func TestHandleDidChange_DependentsSeeWhatBrokenContentDeclares(t *testing.T) {
	const after = "\n// U is edited by the tests.\ntype U struct{ X int }\n"
	const lost, gone = "undefined: s.U", `could not import example.com/savemod/s (no required module provides package "example.com/savemod/s")`
	tests := []struct {
		name, content, want string // want is what the dependent reports first, if anything
	}{
		{"unclosed call", "package s\n\nfunc use() {\n\tprintln(\n}\n" + after, lost},
		{"dangling selector", "package s\n\nfunc use(x U) {\n\tx.\n\treturn\n}\n" + after, ""},
		{"dangling selector in a type", "package s\n\nvar v U.\n" + after, ""},
		{"dangling selector before a brace", "package s\n\nfunc use(x U) {\n\tx.\n}\n" + after, ""},
		// The package's only file then declares nothing at all.
		{"emptied", "", gone},
		{"half a package clause", "packag s\n" + after, gone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, paths := newIndexedServer(t)
				dep, low := paths["dep/d.go"], paths["s/s.go"]
				openFile(t, s, dep)
				openFile(t, s, low)
				synctest.Wait()

				editDoc(t, s, low, 2, tt.content)
				synctest.Wait()
				got := messages(t, s, dep)
				if tt.want == "" && len(got) != 0 || tt.want != "" && (len(got) == 0 || !strings.HasPrefix(got[0], tt.want)) {
					t.Errorf("dependent reports %q, want %q", got, tt.want)
				}

				editDoc(t, s, low, 3, saveModule["s/s.go"])
				synctest.Wait()
				if got := messages(t, s, dep); len(got) != 0 {
					t.Errorf("dependent after repairing reports %q, want none", got)
				}
			})
		})
	}
}

// TestHandleDidOpen_UnsavedFileJoinsItsPackage asserts that a file nobody has
// saved is part of its package for the packages importing it, until it is
// closed.
func TestHandleDidOpen_UnsavedFileJoinsItsPackage(t *testing.T) {
	const content = "package s\n\n// W is in a file nobody has saved.\nfunc W() {}\n"
	const uses = "package dep\n\nimport \"example.com/savemod/s\"\n\n// F calls W.\nfunc F() { s.W() }\n"
	tests := []struct {
		name        string
		openedFirst bool
	}{
		{"opened before the dependent refers to it", true},
		{"opened after the dependent refers to it", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, paths := newIndexedServer(t)
				dep, added := paths["dep/d.go"], filepath.Join(filepath.Dir(paths["s/s.go"]), "w.go")
				open := func() {
					t.Helper()
					if err := s.handleDidOpen(context.Background(), mustMarshal(t, &protocol.DidOpenTextDocumentParams{
						TextDocument: protocol.TextDocumentItem{URI: uri.File(added), Version: 1, Text: content},
					})); err != nil {
						t.Fatalf("handleDidOpen: %v", err)
					}
					pauseEditing()
				}
				use := func() {
					t.Helper()
					editDoc(t, s, dep, 2, uses)
					pauseEditing()
				}
				openFile(t, s, dep)
				synctest.Wait()

				if tt.openedFirst {
					open()
					use()
				} else {
					use()
					open()
				}
				if published(s, "example.com/savemod/dep", dep) {
					t.Error("diagnostics of the dependent are still published")
				}
				if got := messages(t, s, dep); len(got) != 0 {
					t.Errorf("dependent reports %q, want none", got)
				}
				if got := definitionAt(t, s, dep, uses, strings.Index(uses, "W()")); !strings.Contains(got, "w.go") {
					t.Errorf("definition of W = %s, want the unsaved file", got)
				}

				closeFile(t, s, added)
				pauseEditing()
				if !published(s, "example.com/savemod/dep", dep) {
					t.Error("no diagnostics were published for the dependent after the file was closed")
				}
			})
		})
	}
}

// checked returns the current check of path's package.
func checked(t *testing.T, s *Server, path string) *check.CheckedPackage {
	t.Helper()
	cp, err := s.workspace().engine.Get(context.Background(), path)
	if err != nil {
		t.Fatalf("Get(%s): %v", path, err)
	}
	return cp
}

func TestAPIFingerprint_ChangesOnlyWithDeclarations(t *testing.T) {
	const base = "package p\n\nimport \"io\"\n\nvar V = 1\n\ntype T struct{ R io.Reader }\n\nfunc (T) M() int { return 1 }\n\nfunc F() {}\n"
	tests := []struct {
		name string
		src  string
		same bool
	}{
		{"function body", "package p\n\nimport \"io\"\n\nvar V = 1\n\ntype T struct{ R io.Reader }\n\nfunc (T) M() int { x := 2; return x }\n\nfunc F() { println() }\n", true},
		{"comments and blank lines", "// Package p.\npackage p\n\nimport \"io\"\n\n// V is one.\nvar V = 1 // one\n\n\ntype T struct{ R io.Reader }\n\nfunc (T) M() int { return 1 }\n\nfunc F() {}\n", true},
		{"result type", "package p\n\nimport \"io\"\n\nvar V = 1\n\ntype T struct{ R io.Reader }\n\nfunc (T) M() string { return 1 }\n\nfunc F() {}\n", false},
		{"field", "package p\n\nimport \"io\"\n\nvar V = 1\n\ntype T struct{ W io.Writer }\n\nfunc (T) M() int { return 1 }\n\nfunc F() {}\n", false},
		{"variable's initializer", "package p\n\nimport \"io\"\n\nvar V = \"\"\n\ntype T struct{ R io.Reader }\n\nfunc (T) M() int { return 1 }\n\nfunc F() {}\n", false},
		{"import path", "package p\n\nimport \"os\"\n\nvar V = 1\n\ntype T struct{ R io.Reader }\n\nfunc (T) M() int { return 1 }\n\nfunc F() {}\n", false},
		{"new declaration", base + "\nfunc G() {}\n", false},
		{"package name", "package q\n\nimport \"io\"\n\nvar V = 1\n\ntype T struct{ R io.Reader }\n\nfunc (T) M() int { return 1 }\n\nfunc F() {}\n", false},
	}
	want, _ := apiFingerprint([]byte(base))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sum, parsed := apiFingerprint([]byte(tt.src))
			if !parsed {
				t.Fatal("source did not parse")
			}
			if got := sum == want; got != tt.same {
				t.Errorf("fingerprint equal to the base = %v, want %v", got, tt.same)
			}
		})
	}
}
