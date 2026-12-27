package server

import (
	"context"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/graph"
)

// TestImports_UnsavedImportIsResolved covers an import an edit adds of a
// package nothing in the workspace imported when it was loaded.
func TestImports_UnsavedImportIsResolved(t *testing.T) {
	// Each use assigns something of the imported package to an int: the
	// error proves the package was really loaded.
	tests := []struct {
		name, path, use, want string
	}{
		{name: "standard library", path: "sync", use: "var _ int = sync.Mutex{}", want: "cannot use sync.Mutex{}"},
		{name: "workspace package", path: "example.com/m/lib", use: "var _ int = lib.Name", want: "cannot use lib.Name"},
		{name: "module of the build list", path: "example.org/dep", use: "var _ int = dep.Name", want: "cannot use dep.Name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const before = "package a\n"
			s, log, root := newAnalysisServer(t, map[string]string{
				"go.mod":     "module example.com/m\n\ngo 1.26\n\nrequire example.org/dep v0.0.0\n\nreplace example.org/dep => ./dep\n",
				"a/a.go":     before,
				"lib/lib.go": "package lib\n\nconst Name = \"lib\"\n",
				"dep/go.mod": "module example.org/dep\n\ngo 1.26\n",
				"dep/dep.go": "package dep\n\nconst Name = \"dep\"\n",
			})
			file := filepath.Join(root, "a", "a.go")
			didOpenFile(t, s, file, before)
			log.await(t, file, "clean", describedAs())

			didChangeFile(t, s, file, 2, "package a\n\nimport \""+tt.path+"\"\n\n"+tt.use+"\n")
			log.await(t, file, "with the type error of the use", func(p protocol.PublishDiagnosticsParams) bool {
				got := described(p)
				return len(got) == 1 && strings.Contains(got[0], tt.want)
			})
			for _, p := range log.forFile(file) {
				if got := described(p); slices.ContainsFunc(got, func(d string) bool { return strings.Contains(d, "could not import") }) {
					t.Errorf("published %q while the import was looked up", got)
				}
			}
		})
	}
}

// TestImports_UnsavedImportWithoutAPackage covers an added import that there
// is nothing to load for.
func TestImports_UnsavedImportWithoutAPackage(t *testing.T) {
	const before = "package a\n"
	s, log, root := newAnalysisServer(t, map[string]string{"a/a.go": before})
	file := filepath.Join(root, "a", "a.go")
	didOpenFile(t, s, file, before)
	log.await(t, file, "clean", describedAs())

	for version, path := range []string{"example.org/nope", "nosuchpkg", "./relative", "std", "example.com/m/..."} {
		didChangeFile(t, s, file, int32(version+2), blankImport("a", path))
		log.await(t, file, "with the failed import of "+path, describedAs(notProvided(path)))
	}
}

// TestImports_UnsavedCycle covers an edit that closes an import cycle, which
// the loaded graph cannot know yet and which must not stop the check.
func TestImports_UnsavedCycle(t *testing.T) {
	const before = "package a\n"
	s, log, root := newAnalysisServer(t, map[string]string{
		"a/a.go": before,
		"b/b.go": blankImport("b", "example.com/m/a"),
	})
	file := filepath.Join(root, "a", "a.go")
	didOpenFile(t, s, file, before)
	log.await(t, file, "clean", describedAs())

	didChangeFile(t, s, file, 2, blankImport("a", "example.com/m/b"))
	log.await(t, file, "with the cycle", func(p protocol.PublishDiagnosticsParams) bool {
		got := described(p)
		return len(got) == 2 && strings.Contains(got[0], "import cycle not allowed") && strings.Contains(got[1], "missing metadata for import of")
	})
	if _, err := s.workspace().engine.Get(context.Background(), file); err != nil {
		t.Fatalf("Get: %v", err)
	}
}

// TestImportResolver_CancelsALookupNothingWants covers typing on: the go
// command looking up a path stops once no package imports it any more.
func TestImportResolver_CancelsALookupNothingWants(t *testing.T) {
	s, _, root := newAnalysisServer(t, map[string]string{"a/a.go": "package a\n", "b/b.go": "package b\n"})
	started := make(chan context.Context, 1)
	s.imports.lookup = func(ctx context.Context, _ graph.Options, _ []string) (map[string]*graph.Package, error) {
		started <- ctx
		<-ctx.Done()
		return nil, ctx.Err()
	}
	imports := []string{"example.org/half/typed"}
	check := func(pkg string, paths []string) map[string]check.ImportProblem {
		return s.imports.check(filepath.Join(root, pkg), "example.com/m/"+pkg, paths)
	}
	for _, pkg := range []string{"a", "b"} {
		if p := check(pkg, imports)[imports[0]]; !p.Pending {
			t.Fatalf("problem in %s = %+v, want it pending", pkg, p)
		}
	}
	ctx := <-started

	check("a", nil)
	if err := ctx.Err(); err != nil {
		t.Fatalf("lookup canceled while b still imports the path: %v", err)
	}
	check("b", nil)
	select {
	case <-ctx.Done():
	case <-time.After(publishWait):
		t.Fatal("lookup not canceled after the last import of the path was removed")
	}
}

// TestImportResolver_LooksAgainAfterFilesChangedDuringALookup covers a package
// created while the go command was looking for it: an answer of "nothing" from
// before the change is not the last word.
func TestImportResolver_LooksAgainAfterFilesChangedDuringALookup(t *testing.T) {
	s, _, root := newAnalysisServer(t, map[string]string{"a/a.go": "package a\n"})
	// The second lookup is left running: end it before the server is drained.
	t.Cleanup(s.imports.close)
	started, answer := make(chan struct{}, 2), make(chan struct{})
	s.imports.lookup = func(ctx context.Context, _ graph.Options, _ []string) (map[string]*graph.Package, error) {
		started <- struct{}{}
		select {
		case <-answer:
		case <-ctx.Done():
		}
		return nil, ctx.Err()
	}
	const imported = "example.org/half/typed"
	// The check that follows a finished lookup reads the file, which has to
	// import what the calls here say it does, or the path is given up.
	writeNewFile(t, filepath.Join(root, "a", "a.go"), blankImport("a", imported))
	check := func() check.ImportProblem {
		return s.imports.check(filepath.Join(root, "a"), "example.com/m/a", []string{imported})[imported]
	}
	wait := func(what string) {
		t.Helper()
		select {
		case <-started:
		case <-time.After(publishWait):
			t.Fatalf("no lookup %s", what)
		}
	}
	check()
	wait("of a new import")
	s.imports.stale()
	answer <- struct{}{}
	// The finished lookup has the package checked again: the path is reported,
	// and looked up once more.
	deadline := time.After(publishWait)
	for check().Pending {
		select {
		case <-deadline:
			t.Fatal("the first lookup did not end")
		case <-time.After(time.Millisecond):
		}
	}
	wait("after files changed during the first")
}

// TestImports_UnsavedCycleBetweenSourcedPackages covers a package checked
// against two others that unsaved edits make both out of date and, together
// with what is saved, a cycle: type-checking them from the editor's content
// must not go round it.
func TestImports_UnsavedCycleBetweenSourcedPackages(t *testing.T) {
	// Going round without end fails at once rather than after gigabytes.
	previous := debug.SetMaxStack(64 << 20)
	t.Cleanup(func() { debug.SetMaxStack(previous) })

	const before = "package b\n\nconst B = 1\n"
	s, log, root := newAnalysisServer(t, map[string]string{
		"a/a.go": "package a\n\nimport \"example.com/m/b\"\n\nconst A = b.B\n",
		"b/b.go": before,
		"c/c.go": "package c\n\nimport \"example.com/m/a\"\n\nvar C = a.A\n",
	})
	edited := filepath.Join(root, "b", "b.go")
	didOpenFile(t, s, edited, before)
	log.await(t, edited, "clean", describedAs())
	didChangeFile(t, s, edited, 2, "package b\n\nimport \"example.com/m/a\"\n\nconst B = 1\n\nconst D = a.A\n")

	importer := filepath.Join(root, "c", "c.go")
	if _, err := s.workspace().engine.Get(context.Background(), importer); err != nil {
		t.Errorf("Get: %v", err)
	}
}
