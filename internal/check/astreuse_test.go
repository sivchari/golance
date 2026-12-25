package check

import (
	"context"
	"go/ast"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/sivchari/golance/internal/overlay"
)

// twoFilePackage opens a second file beside basic.go and returns both paths.
func twoFilePackage(ov *overlay.Overlay, root string) (basic, extra string) {
	basic = filepath.Join(root, "basic", "basic.go")
	extra = filepath.Join(root, "basic", "extra.go")
	setText(ov, extra, "package basic\n\n// Twice doubles a.\nfunc Twice(a int) int { return Add(a, a) }\n")
	return basic, extra
}

// fileNamed returns cp's AST for path.
func fileNamed(t *testing.T, cp *CheckedPackage, path string) *ast.File {
	t.Helper()
	for _, f := range cp.Files() {
		if cp.FileSet().Position(f.Package).Filename == path {
			return f
		}
	}
	t.Fatalf("%s is not among the checked files", path)
	return nil
}

// TestEngine_Recheck_ReusesUnchangedFileASTs asserts that only an edited
// file is parsed again, and that both the old and the new CheckedPackage keep
// resolving positions.
func TestEngine_Recheck_ReusesUnchangedFileASTs(t *testing.T) {
	ov := overlay.New()
	e, root := newTestEngine(t, ov, Options{})
	basic, extra := twoFilePackage(ov, root)

	first, err := e.Get(context.Background(), basic)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	setText(ov, basic, undefinedText(1))
	second, err := e.Get(context.Background(), basic)
	if err != nil {
		t.Fatalf("Get after edit: %v", err)
	}

	if fileNamed(t, first, extra) != fileNamed(t, second, extra) {
		t.Error("the unchanged file was parsed again")
	}
	if fileNamed(t, first, basic) == fileNamed(t, second, basic) {
		t.Error("the edited file reused its old AST")
	}
	for _, cp := range []*CheckedPackage{first, second} {
		obj := cp.Package().Scope().Lookup("Twice")
		if got := cp.FileSet().Position(obj.Pos()); got.Filename != extra || got.Line != 4 {
			t.Errorf("Twice resolves to %s, want line 4 of %s", got, extra)
		}
	}
}

// TestEngine_Recheck_ReusedASTsMatchFreshParse asserts that checking over
// reused ASTs reports exactly what a fresh engine reports for the same
// content, including errors in files that did not change.
func TestEngine_Recheck_ReusedASTsMatchFreshParse(t *testing.T) {
	ov := overlay.New()
	warm, root := newTestEngine(t, ov, Options{})
	basic, extra := twoFilePackage(ov, root)

	steps := []struct{ name, path, text string }{
		{"syntax error in one file", extra, "package basic\n\nfunc Twice(a int) int { return Add(a, a) \n"},
		{"edit beside the broken file", basic, undefinedText(1)},
		{"second edit beside the broken file", basic, undefinedText(2)},
		{"repair", extra, "package basic\n\nfunc Twice(a int) int { return Add(a, a) }\n"},
		{"signature change breaks the other file", basic, "package basic\n\nfunc Add(a int) int { return a }\n"},
		{"duplicate declaration", basic, "package basic\n\nfunc Add(a, b int) int { return a + b }\n\nfunc Twice() {}\n"},
		{"file made empty", extra, ""},
		{"file restored", extra, "package basic\n\nimport \"fmt\"\n\nfunc Twice(a int) int { return a * 2 }\n"},
	}
	for _, step := range steps {
		setText(ov, step.path, step.text)
		got, err := warm.Get(context.Background(), basic)
		if err != nil {
			t.Fatalf("%s: Get: %v", step.name, err)
		}
		fresh, _ := newTestEngine(t, ov, Options{})
		want, err := fresh.Get(context.Background(), basic)
		if err != nil {
			t.Fatalf("%s: fresh Get: %v", step.name, err)
		}
		if g, w := Diagnostics(got, ov), Diagnostics(want, ov); !reflect.DeepEqual(g, w) {
			t.Errorf("%s: diagnostics = %+v, want %+v", step.name, g, w)
		}
	}
}

// TestEngine_Recheck_ConcurrentChecksShareASTs runs checks that share
// unchanged ASTs concurrently, for the race detector.
func TestEngine_Recheck_ConcurrentChecksShareASTs(t *testing.T) {
	ov := overlay.New()
	e, root := newTestEngine(t, ov, Options{})
	basic, extra := twoFilePackage(ov, root)

	var wg sync.WaitGroup
	for version := range 16 {
		setText(ov, basic, undefinedText(version))
		wg.Go(func() {
			cp, err := e.Get(context.Background(), extra)
			if err != nil {
				t.Errorf("Get: %v", err)
				return
			}
			for _, f := range cp.Files() {
				ast.Inspect(f, func(n ast.Node) bool {
					if n != nil {
						_ = cp.FileSet().Position(n.Pos())
					}
					return true
				})
			}
		})
	}
	wg.Wait()
}
