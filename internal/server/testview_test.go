package server

import (
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// exportTestModule is a package a whose in-package test file adds to what it
// exports, a package b between a and a's external test, and that test, which
// passes values of a's type between the two.
var exportTestModule = map[string]string{
	goModName:          "module example.com/et\n\ngo 1.26\n",
	"a/a.go":           "package a\n\n// T is shared.\ntype T struct{ N int }\n\n// New returns a T.\nfunc New() T { return T{} }\n",
	"a/export_test.go": "package a\n\n// Hidden is only there under go test.\nvar Hidden = func(T) {}\n\n// Peek is only there under go test.\nfunc (T) Peek() int { return 1 }\n",
	"b/b.go":           "package b\n\nimport \"example.com/et/a\"\n\n// Make returns a's type.\nfunc Make() a.T { return a.New() }\n\n// Use takes a's type.\nfunc Use(a.T) {}\n",
	"a/a_test.go":      "package a_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/et/a\"\n\t\"example.com/et/b\"\n)\n\nfunc TestT(t *testing.T) {\n\ta.Hidden(b.Make())\n\tb.Use(a.New())\n\t_ = b.Make().Peek()\n}\n",
}

// TestExternalTest_SeesInPackageTestFiles asserts that an external test
// package is checked against its base package as go test builds it, together
// with the packages between the two, and follows unsaved edits of both.
func TestExternalTest_SeesInPackageTestFiles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, paths := newIndexedServerOver(t, exportTestModule)
		test, export, between := paths["a/a_test.go"], paths["a/export_test.go"], paths["b/b.go"]
		openFile(t, s, test)
		synctest.Wait()
		if got := messages(t, s, test); len(got) != 0 {
			t.Fatalf("external test reports %q, want none", got)
		}

		openFile(t, s, export)
		openFile(t, s, between)
		editDoc(t, s, export, 2, "package a\n\n// Peek is only there under go test.\nfunc (T) Peek() int { return 1 }\n")
		synctest.Wait()
		wantOnly(t, messages(t, s, test), "undefined: a.Hidden")

		editDoc(t, s, export, 3, exportTestModule["a/export_test.go"])
		editDoc(t, s, between, 2, "package b\n\nimport \"example.com/et/a\"\n\n// Make returns a's type.\nfunc Make() a.T { return a.New() }\n\n// Used replaces Use.\nfunc Used(a.T) {}\n")
		synctest.Wait()
		wantOnly(t, messages(t, s, test), "undefined: b.Use")
	})
}

// TestExternalTest_FollowsDependencyOfView asserts that the packages built
// for an external test are rebuilt when a package they were built against is,
// though none of their own files changed: the test sees that one directly too.
func TestExternalTest_FollowsDependencyOfView(t *testing.T) {
	module := map[string]string{
		goModName:          "module example.com/et\n\ngo 1.26\n",
		"s/s.go":           "package s\n\n// U is shared.\ntype U struct{ X int }\n",
		"a/a.go":           "package a\n\nimport \"example.com/et/s\"\n\n// New returns s's type.\nfunc New() s.U { return s.U{} }\n",
		"a/export_test.go": "package a\n\n// Hidden is only there under go test.\nvar Hidden = New\n",
		"a/a_test.go":      "package a_test\n\nimport (\n\t\"example.com/et/a\"\n\t\"example.com/et/s\"\n)\n\nvar _ s.U = a.Hidden()\n",
	}
	synctest.Test(t, func(t *testing.T) {
		s, paths := newIndexedServerOver(t, module)
		low, test := paths["s/s.go"], paths["a/a_test.go"]
		openFile(t, s, low)
		editDoc(t, s, low, 2, module["s/s.go"]+"\nvar _ int = \"real\"\n")
		openFile(t, s, test)
		synctest.Wait()
		if got := messages(t, s, test); len(got) != 0 {
			t.Fatalf("before the change on disk: %q, want none", got)
		}

		// Another tool rewrites a file of s, which only s's own files show.
		later := time.Now().Add(time.Hour)
		if err := os.Chtimes(low, later, later); err != nil {
			t.Fatalf("touch %s: %v", low, err)
		}
		editDoc(t, s, test, 2, module["a/a_test.go"]+"\n// edited\n")
		synctest.Wait()
		if got := messages(t, s, test); len(got) != 0 {
			t.Errorf("after s changed on disk: %q, want none", got)
		}
	})
}

// wantOnly fails the test unless got is a single message starting with want.
func wantOnly(t *testing.T, got []string, want string) {
	t.Helper()
	if len(got) != 1 || !slices.ContainsFunc(got, func(m string) bool { return strings.HasPrefix(m, want) }) {
		t.Errorf("external test reports %q, want only %q", got, want)
	}
}
