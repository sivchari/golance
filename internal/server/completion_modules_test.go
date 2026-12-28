package server

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"weak"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/rpc"
)

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		writeTempFile(t, filepath.Dir(path), filepath.Base(path), content)
	}
}

// A package of a module go.mod requires can be imported before anything
// does, so completion, the quick fix and organizing imports offer it.
func TestRequiredModules_PackagesNothingImports(t *testing.T) {
	modCache := t.TempDir()
	writeFiles(t, modCache, map[string]string{
		"example.org/req@v1.0.0/go.mod":            "module example.org/req\n\ngo 1.26\n",
		"example.org/req@v1.0.0/yaml/y.go":         "package yaml\n\nfunc Unmarshal() {}\n",
		"example.org/req@v1.0.0/go-foo/f.go":       "package foo\n\nfunc Load() {}\n",
		"example.org/req@v1.0.0/internal/sec/s.go": "package sec\n\nfunc Key() {}\n",
	})
	t.Setenv("GOMODCACHE", modCache)
	s, root := newActionServer(t, map[string]string{
		"go.mod":     "module example.com/a\n\ngo 1.26\n\nrequire (\n\texample.org/gone v1.0.0\n\texample.org/req v1.0.0\n)\n",
		"std/std.go": "package std\n\nfunc F() { strings.ToUpper(\"a\") }\n",
		"yaml/y.go":  "package yaml\n\nfunc F() { yaml.Unmarshal() }\n",
		"foo/f.go":   "package foo\n\nfunc F() { foo.Load() }\n",
		"sec/s.go":   "package sec\n\nfunc F() { sec.Key() }\n",
	}, codeActionClient{})
	s.config.load.Store(&graph.Options{Env: map[string]string{envGOMODCACHE: modCache}})
	t.Chdir(root)
	actions := func(file, qualifier string, kind protocol.CodeActionKind) []string {
		path := filepath.Join(root, filepath.FromSlash(file))
		var diags []protocol.Diagnostic
		if qualifier != "" {
			diags = []protocol.Diagnostic{{Range: spanOf(t, path, qualifier+"."), Message: protocol.String("undefined: " + qualifier)}}
		}
		var out []string
		for _, a := range codeActionsAt(t, s, path, protocol.Range{}, protocol.CodeActionContext{Diagnostics: diags, Only: []protocol.CodeActionKind{kind}}) {
			if !strings.HasPrefix(a.Title, "Add import: ") && a.Title != "Organize imports" {
				continue
			}
			for _, edit := range a.Edit.Changes[uri.File(path)] {
				out = append(out, a.Title+" "+edit.NewText)
			}
		}
		return out
	}
	offers := func(got []string, title, path string) bool {
		return len(got) == 1 && strings.HasPrefix(got[0], title) && strings.Contains(got[0], `"`+path+`"`)
	}

	if got := actions("std/std.go", "", protocol.CodeActionKindSourceOrganizeImports); !offers(got, "Organize imports", "strings") {
		t.Errorf("organizing a standard name: %q", got)
	}
	if s.completions.std.modules != nil {
		t.Error("the modules were listed for a name the standard library has")
	}
	if got := actions("yaml/y.go", "yaml", protocol.CodeActionKindQuickFix); !offers(got, `Add import:  "example.org/req/yaml"`, "example.org/req/yaml") {
		t.Errorf("quick fix: %q", got)
	}
	if got := actions("foo/f.go", "", protocol.CodeActionKindSourceOrganizeImports); !offers(got, "Organize imports", "example.org/req/go-foo") {
		t.Errorf("organizing imports: %q", got)
	}
	if got := actions("sec/s.go", "sec", protocol.CodeActionKindQuickFix); len(got) != 0 {
		t.Errorf("an internal package of another module is offered: %q", got)
	}

	path := filepath.Join(root, "std", "std.go")
	pos := openSource(t, s, path, "package std\n\nfunc F() {\n\tyaml.Unma<>\n}\n")
	items, _ := completionAt(t, s, path, pos)
	if len(importing(items, "Unmarshal", "example.org/req/yaml")) != 1 {
		t.Errorf("completion offers no Unmarshal importing example.org/req/yaml among %d items", len(items))
	}
}

// The modules offered are those the workspace's go.mod files require, each at
// the highest version and as replaced, and none for a vendor build.
func TestRequiredModules_Selection(t *testing.T) {
	root := t.TempDir()
	modCache := filepath.Join(root, "cache")
	writeFiles(t, root, map[string]string{
		"w/go.work":  "go 1.26\n\nuse (\n\t./a\n\t./b\n)\n\nreplace example.org/z => ../zed\n",
		"w/a/go.mod": "module example.com/a\n\ngo 1.26\n\nrequire (\n\texample.com/b v0.0.0\n\texample.org/x v1.2.0\n\texample.org/z v1.0.0\n)\n",
		"w/b/go.mod": "module example.com/b\n\ngo 1.26\n\nrequire (\n\texample.org/x v1.10.0\n\texample.org/y v1.0.0\n)\n\nreplace example.org/y => ../../why\n",
	})
	s := New(rpc.NewServer(rpc.WithLogger(newTestLogger(t))), Options{Logger: newTestLogger(t)})
	s.config.load.Store(&graph.Options{Env: map[string]string{envGOMODCACHE: modCache}})
	work := filepath.Join(root, "w")
	want := []requiredModule{
		{path: "example.org/x", dir: filepath.Join(modCache, "example.org", "x@v1.10.0")},
		{path: "example.org/y", dir: filepath.Join(root, "why"), local: true},
		{path: "example.org/z", dir: filepath.Join(root, "zed"), local: true},
	}
	if got := s.requiredModules(work); !slices.Equal(got, want) {
		t.Errorf("requiredModules = %+v, want %+v", got, want)
	}

	writeFiles(t, work, map[string]string{"vendor/modules.txt": "# example.org/x v1.10.0\n"})
	if got := s.requiredModules(work); got != nil {
		t.Errorf("requiredModules of a vendor build = %+v, want none", got)
	}
}

// A reloaded import graph lists the sources again at once, so that the next
// completion does not wait for that.
func TestRequiredModules_ListedWhenTheGraphIsReloaded(t *testing.T) {
	s, root := newActionServer(t, map[string]string{
		"go.mod":     "module example.com/a\n\ngo 1.26\n\nrequire example.com/lib v0.0.0\n\nreplace example.com/lib => ./lib\n",
		"a.go":       "package a\n",
		"lib/go.mod": "module example.com/lib\n\ngo 1.26\n",
		"lib/x/x.go": "package x\n",
	}, codeActionClient{})
	if _, ok := s.reloadGraph(graph.Options{Dir: root}, []string{allPackagesPattern}); !ok {
		t.Fatal("reload failed")
	}

	lib := &s.completions.std
	lib.mu.Lock()
	defer lib.mu.Unlock()
	if lib.modulesOf != weak.Make(s.workspace().snap) || len(lib.modules) != 1 {
		t.Errorf("after a reload %d module trees are listed for this graph, want the replacement's", len(lib.modules))
	}
}
