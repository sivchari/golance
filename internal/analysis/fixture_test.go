package analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"log"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/depexport"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/typecheck"
)

const fixtureModule = "example.com/m"

// listedPackage is the subset of `go list -json` output a fixture reads.
type listedPackage struct {
	ImportPath string
	Dir        string
	GoFiles    []string
	Imports    []string
}

// fixture is a throwaway module together with the metadata of everything it
// imports.
type fixture struct {
	t       testing.TB
	root    string
	pkgs    map[string]listedPackage
	exports *depexport.Cache
}

// exportCAS holds the standard library's export data for the whole test
// binary, so each fixture does not compute it again.
var exportCAS *store.CAS

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "golance-analysis-test")
	if err != nil {
		log.Fatal(err)
	}
	if exportCAS, err = store.OpenCAS(dir); err != nil {
		log.Fatal(err)
	}
	code := m.Run()
	if err := os.RemoveAll(dir); err != nil {
		log.Print(err)
	}
	os.Exit(code)
}

// newFixture writes files (slash-separated paths relative to the module
// root) into a temporary module and loads its dependencies.
func newFixture(t testing.TB, files map[string]string) *fixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	if _, ok := files["go.mod"]; !ok {
		writeFixtureFile(t, root, "go.mod", "module "+fixtureModule+"\n\ngo 1.26\n")
	}
	for name, content := range files {
		writeFixtureFile(t, root, name, content)
	}
	f := &fixture{t: t, root: root}
	f.load()
	f.exports = depexport.NewCache(exportCAS, f, depcheck.NewProvider(f, depcheck.Options{}), depexport.Options{})
	return f
}

func writeFixtureFile(t testing.TB, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

// load lists every package of the fixture module and its dependencies,
// including the imports of its test files.
func (f *fixture) load() {
	f.t.Helper()
	cmd := exec.Command("go", "list", "-e", "-deps", "-test",
		"-json=ImportPath,Dir,GoFiles,Imports", "./...", "embed")
	cmd.Dir = f.root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		f.t.Fatalf("go list: %v\n%s", err, stderr.String())
	}
	f.pkgs = make(map[string]listedPackage)
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p listedPackage
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			return
		} else if err != nil {
			f.t.Fatalf("decode go list output: %v", err)
		}
		if strings.Contains(p.ImportPath, " [") || strings.HasSuffix(p.ImportPath, ".test") {
			continue
		}
		// The import graph golance loads names files absolutely.
		for i, name := range p.GoFiles {
			p.GoFiles[i] = filepath.Join(p.Dir, name)
		}
		f.pkgs[p.ImportPath] = p
	}
}

// Package implements Dependencies.
func (f *fixture) Package(pkgPath string) (dir string, goFiles, imports []string, ok bool) {
	p, ok := f.pkgs[pkgPath]
	if !ok {
		p, ok = f.pkgs["vendor/"+pkgPath]
	}
	if !ok {
		return "", nil, nil, false
	}
	return p.Dir, p.GoFiles, p.Imports, true
}

// Importer implements Dependencies, resolving export data the way the
// server does.
func (f *fixture) Importer(fset *token.FileSet) types.ImporterFrom {
	return typecheck.NewImporter(fset, f.exports, nil, typecheck.NewCache())
}

// check parses and type-checks the fixture package in dir ("" for the module
// root) together with its in-package test files.
func (f *fixture) check(dir string) *Package {
	f.t.Helper()
	abs := filepath.Join(f.root, filepath.FromSlash(dir))
	entries, err := os.ReadDir(abs)
	if err != nil {
		f.t.Fatalf("ReadDir: %v", err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	broken := false
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(abs, e.Name()), nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			broken = true
		}
		if strings.HasSuffix(file.Name.Name, "_test") {
			continue
		}
		files = append(files, file)
	}
	path := fixtureModule
	if dir != "" {
		path += "/" + dir
	}
	pkg, info, errs := typecheck.CheckPackage(fset, files, path, f.Importer(fset),
		typecheck.WithGoVersion(typecheck.LangVersion(new(ModuleVersions).GoVersion(abs))))
	if len(errs) > 0 {
		f.t.Logf("type errors: %v", errs)
	}
	return &Package{
		Path:       path,
		Dir:        abs,
		Fset:       fset,
		Files:      files,
		Types:      pkg,
		Info:       info,
		TypeErrors: errs,
		Broken:     broken || len(errs) > 0,
		ReadFile:   os.ReadFile,
	}
}

// newTestDriver returns a Driver resolving dependencies through f.
func newTestDriver(t testing.TB, f *fixture, opts ...Option) *Driver {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelDebug}))
	d, err := NewDriver(append([]Option{WithDependencies(f), WithLogger(logger)}, opts...)...)
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	return d
}

func lookupAnalyzers(t testing.TB, names ...string) []*Analyzer {
	t.Helper()
	all := Analyzers()
	var out []*Analyzer
	for _, name := range names {
		i := slices.IndexFunc(all, func(a *Analyzer) bool { return a.Name() == name })
		if i < 0 {
			t.Fatalf("no analyzer named %q", name)
		}
		out = append(out, all[i])
	}
	return out
}

// analyze runs the named analyzers over pkg.
func analyze(t testing.TB, d *Driver, pkg *Package, names ...string) []Diagnostic {
	t.Helper()
	diags, err := d.Analyze(context.Background(), pkg, lookupAnalyzers(t, names...))
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	return diags
}

// describe renders diagnostics as "file:line: message" lines (1-based).
func describe(diags []Diagnostic) []string {
	out := make([]string, len(diags))
	for i := range diags {
		d := &diags[i]
		out[i] = filepath.Base(d.File) + ":" + strconv.Itoa(int(d.Start.Line)+1) + ": " + d.Message
	}
	return out
}

// applyFix returns the content of file after applying fix's edits to it.
func applyFix(t testing.TB, file string, fix Fix) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var edits []TextEdit
	for _, e := range fix.Edits {
		if e.File == file {
			edits = append(edits, e)
		}
	}
	sort.SliceStable(edits, func(i, j int) bool { return edits[i].Start > edits[j].Start })
	for _, e := range edits {
		content = slices.Concat(content[:e.Start], []byte(e.NewText), content[e.End:])
	}
	return string(content)
}
