package check

import (
	"context"
	"go/types"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/sivchari/golance/internal/overlay"
)

// gatedTestImporter is an importer that reports imports left unresolved while
// closed is true.
type gatedTestImporter struct {
	types.ImporterFrom
	closed bool
}

func (i gatedTestImporter) Partial() bool { return i.closed }

func TestEngine_Get_PartialPackageIsCheckedAgainOnceItCanBeWhole(t *testing.T) {
	var lifted atomic.Bool
	e, root := newTestEngineWithImporterHook(t, overlay.New(), Options{PartialExpired: lifted.Load}, func(base Importer) Importer {
		return func(ctx context.Context) types.ImporterFrom {
			return gatedTestImporter{ImporterFrom: base(ctx), closed: !lifted.Load()}
		}
	})
	file := filepath.Join(root, "basic", "basic.go")
	get := func() *CheckedPackage {
		t.Helper()
		cp, err := e.Get(context.Background(), file)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		return cp
	}

	first := get()
	if !first.Partial() {
		t.Fatal("Partial() = false for a package whose importer left an import unresolved")
	}
	if get() != first {
		t.Error("a partial package was checked again while it could not be whole")
	}

	lifted.Store(true)
	if again := get(); again == first || again.Partial() {
		t.Errorf("Get after the gate lifted returned the cached package = %v, partial = %v; want a new whole one", again == first, again.Partial())
	}
}

func TestDiagnostics_MarksSyntaxErrors(t *testing.T) {
	ov := overlay.New()
	e, root := newTestEngine(t, ov, Options{})
	file := filepath.Join(root, "basic", "basic.go")
	// A file with a syntax error reports no type errors, so the type error
	// sits in a second file.
	openOverlayOnly(ov, file, "package basic\n\nfunc broken() { y := }\n")
	openOverlayOnly(ov, filepath.Join(root, "basic", "typed.go"), "package basic\n\nvar _ int = \"x\"\n")

	cp, err := e.Get(context.Background(), file)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	var syntax, other int
	for _, d := range Diagnostics(cp, ov) {
		if d.Source == SourceSyntax {
			syntax++
		} else {
			other++
		}
	}
	if syntax == 0 || other == 0 {
		t.Errorf("syntax = %d, other = %d diagnostics, want both kinds", syntax, other)
	}
}
