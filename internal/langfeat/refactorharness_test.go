package langfeat_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/langfeat"
)

// actionCase is one code action scenario. The marked file carries a cursor
// or selection marker.
type actionCase struct {
	name  string
	files map[string]string
	// file is the marked file; "p/p.go" if empty.
	file  string
	kind  string
	title string
	// want maps a file to the exact content expected after the action; a
	// file not listed is only type-checked.
	want map[string]string
	// contains maps a file to substrings expected in it after the action.
	contains map[string][]string
	// absent marks that no action of kind (and title) may be offered, and
	// unsafe that it is offered but refuses to apply.
	absent, unsafe bool
	// broken marks that the module does not build before the action.
	broken bool
	// run executes package p before and after and compares the output.
	run bool
}

// testWorkspace serves a module's packages to refactorings.
type testWorkspace struct {
	t      *testing.T
	engine *check.Engine
	root   string
}

func (w testWorkspace) Contains(pkgPath string) bool {
	return pkgPath == "example.com/m" || strings.HasPrefix(pkgPath, "example.com/m/")
}

func (w testWorkspace) Package(ctx context.Context, pkgPath string) (*check.CheckedPackage, error) {
	return w.engine.GetPackage(ctx, pkgPath)
}

func (w testWorkspace) Referrers(ctx context.Context, _ string, _ int) ([]*check.CheckedPackage, error) {
	var out []*check.CheckedPackage
	seen := map[string]bool{}
	err := filepath.WalkDir(w.root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
			return err
		}
		cp, err := w.engine.Get(ctx, path)
		if err != nil {
			return err
		}
		if !seen[cp.PkgPath()] {
			seen[cp.PkgPath()] = true
			out = append(out, cp)
		}
		return nil
	})
	return out, err
}

// actionDiagnostics converts cp's errors on the lines of the selection into
// the diagnostics a client would send.
func actionDiagnostics(cp *check.CheckedPackage, path string, text []byte, start, end int) []langfeat.ActionDiagnostic {
	lines := strings.SplitAfter(string(text), "\n")
	offset := func(line, col uint32) int {
		n := 0
		for i := range int(line) {
			n += len(lines[i])
		}
		return n + int(col)
	}
	startLine, _ := lineCol(text, start)
	endLine, _ := lineCol(text, end)
	reader := contentReader{cp}
	var out []langfeat.ActionDiagnostic
	for _, d := range check.Diagnostics(cp, reader) {
		if d.File != path || int(d.EndLine)+1 < startLine || int(d.StartLine)+1 > endLine {
			continue
		}
		out = append(out, langfeat.ActionDiagnostic{
			Start: offset(d.StartLine, d.StartCol), End: offset(d.EndLine, d.EndCol), Message: d.Message,
		})
	}
	return out
}

type contentReader struct{ cp *check.CheckedPackage }

func (r contentReader) ReadFile(path string) ([]byte, error) {
	text, ok := r.cp.FileText(path)
	if !ok {
		return nil, os.ErrNotExist
	}
	return text, nil
}

// buildErrors compiles every package of the module at root, tests included,
// and returns what the compiler reported. It compiles in a subprocess, which
// unlike loading the packages here runs without the race detector and reuses
// the build cache for the dependencies.
func buildErrors(t *testing.T, root string) []string {
	t.Helper()
	cmd := exec.Command("go", "test", "-count=1", "-vet=off", "-run=^$", "./...")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		return []string{string(out)}
	}
	return nil
}

func goRun(t *testing.T, root string) string {
	t.Helper()
	cmd := exec.Command("go", "run", "./p")
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go run: %v\n%s", err, out)
	}
	return string(out)
}

// preparedAction is a written module with the actions available at its
// marker.
type preparedAction struct {
	root, path string
	actions    []langfeat.Refactoring
}

func prepareActions(t *testing.T, tc *actionCase) preparedAction {
	t.Helper()
	marked := tc.file
	if marked == "" {
		marked = "p/p.go"
	}
	files := map[string]string{}
	start, end, found := 0, 0, false
	for name, content := range tc.files {
		if name == marked {
			content, start, end, found = unmark(content)
		}
		files[name] = content
	}
	if !found {
		t.Fatalf("no marker in %s", marked)
	}
	root := writeModule(t, files)
	path := filepath.Join(root, filepath.FromSlash(marked))
	engine := moduleEngine(t, root)
	cp := checkModuleFile(t, engine, path)
	actions, err := langfeat.Refactorings(&langfeat.ActionQuery{
		Package: cp, File: path, Start: start, End: end,
		Wants:       func(kind string) bool { return kind == tc.kind },
		Diagnostics: actionDiagnostics(cp, path, []byte(files[marked]), start, end),
		Workspace:   testWorkspace{t: t, engine: engine, root: root},
	})
	if err != nil {
		t.Fatalf("Refactorings: %v", err)
	}
	return preparedAction{root: root, path: path, actions: actions}
}

func titles(actions []langfeat.Refactoring) []string {
	var out []string
	for _, a := range actions {
		out = append(out, a.Title)
	}
	sort.Strings(out)
	return out
}

// applyChanges writes changes to disk.
func applyChanges(t *testing.T, changes []langfeat.FileChange) {
	t.Helper()
	for _, ch := range changes {
		var src []byte
		if !ch.Create {
			var err error
			if src, err = os.ReadFile(ch.File); err != nil {
				t.Fatalf("read %s: %v", ch.File, err)
			}
		} else if _, err := os.Stat(ch.File); err == nil {
			t.Fatalf("%s already exists", ch.File)
		}
		writeFile(t, ch.File, applyEdits(string(src), ch.Edits))
	}
}

func runActionCases(t *testing.T, cases []actionCase) {
	t.Helper()
	for i := range cases {
		tc := &cases[i]
		t.Run(tc.name, func(t *testing.T) {
			// Each case has its own module, and most of its time goes to
			// type-checking the module's dependencies.
			t.Parallel()
			runActionCase(t, tc)
		})
	}
}

func runActionCase(t *testing.T, tc *actionCase) {
	t.Helper()
	p := prepareActions(t, tc)
	i := slices.IndexFunc(p.actions, func(a langfeat.Refactoring) bool { return tc.title == "" || a.Title == tc.title })
	if tc.absent {
		if i >= 0 {
			t.Fatalf("offered %q, want nothing", titles(p.actions))
		}
		return
	}
	if i < 0 {
		t.Fatalf("no %s action titled %q; offered %q", tc.kind, tc.title, titles(p.actions))
	}
	var before string
	if tc.run {
		before = goRun(t, p.root)
	} else if !tc.broken {
		if errs := buildErrors(t, p.root); len(errs) > 0 {
			t.Fatalf("fixture does not build: %v", errs)
		}
	}
	applyAction(t, tc, p.root, p.actions[i])
	if tc.run {
		if after := goRun(t, p.root); after != before {
			t.Errorf("output changed:\nbefore: %s\nafter: %s", before, after)
		}
	}
}

// applyAction applies a and checks the resulting module, or that a refuses
// for a case marked unsafe.
func applyAction(t *testing.T, tc *actionCase, root string, a langfeat.Refactoring) {
	t.Helper()
	changes, err := a.Apply(context.Background())
	if tc.unsafe {
		if !errors.Is(err, langfeat.ErrUnsafeRefactoring) {
			t.Fatalf("Apply = %v, %v; want ErrUnsafeRefactoring", changes, err)
		}
		t.SkipNow()
	}
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(changes) == 0 {
		t.Fatal("Apply returned no changes")
	}
	applyChanges(t, changes)
	checkResult(t, tc, root)
}

func checkResult(t *testing.T, tc *actionCase, root string) {
	t.Helper()
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return string(b)
	}
	dump := func() string {
		var b strings.Builder
		_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(path, ".go") {
				content, _ := os.ReadFile(filepath.Clean(path)) //nolint:gosec // the test reads back its own temporary files
				b.WriteString("== " + path + "\n" + string(content))
			}
			return nil
		})
		return b.String()
	}
	if errs := buildErrors(t, root); len(errs) > 0 {
		t.Fatalf("result does not build: %v\n%s", errs, dump())
	}
	for name, want := range tc.want {
		if got := read(name); got != want {
			t.Errorf("%s =\n%s\nwant:\n%s", name, got, want)
		}
	}
	for name, subs := range tc.contains {
		got := read(name)
		for _, s := range subs {
			if !strings.Contains(got, s) {
				t.Errorf("%s does not contain %q:\n%s", name, s, got)
			}
		}
	}
}

// one builds the files of a single-file package p.
func one(src string) map[string]string { return map[string]string{"p/p.go": src} }
