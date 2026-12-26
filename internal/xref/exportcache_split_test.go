package xref

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

// writeSplitIdentityFixture writes a module rooted in t.TempDir() shaped to
// expose an exportCache reset in the middle of a confirmation: an interface
// method takes a shared dependency-package type (shared.Ctx) as a parameter,
// and numImpls implementers, each with a generic receiver, implement it the
// same way, each also referencing shared.Ctx. use.go adds one concrete-typed
// call site per implementer (never through the interface type), so References
// on the interface method's own SymbolID has no direct postings of its own:
// every result comes from correspondingMethodSymbols' confirmed-implementer
// union, the same confirmation implementingTypes runs for Implementation.
func writeSplitIdentityFixture(t *testing.T, numImpls int) (root, ifacePkg string) {
	t.Helper()
	root = t.TempDir()
	writeTestFile(t, root, "go.mod", "module example.com/xrefsplit\n\ngo 1.23\n")
	writeTestFile(t, root, "shared/shared.go", `package shared

type Ctx struct {
	A, B, C, D, E int
}
`)
	writeTestFile(t, root, "iface/iface.go", `package iface

import "example.com/xrefsplit/shared"

type Repository interface {
	Get(ctx shared.Ctx) error
}
`)
	var calls, imports string
	for i := 0; i < numImpls; i++ {
		name := fmt.Sprintf("impl%d", i)
		writeTestFile(t, root, filepath.Join(name, name+".go"), fmt.Sprintf(`package %s

import "example.com/xrefsplit/shared"

type Repo[T any] struct{}

func (r *Repo[T]) Get(ctx shared.Ctx) error { return nil }
`, name))
		imports += fmt.Sprintf("\t%s \"example.com/xrefsplit/%s\"\n", name, name)
		calls += fmt.Sprintf("func Call%d() error {\n\tvar r %s.Repo[int]\n\treturn r.Get(shared.Ctx{})\n}\n\n", i, name)
	}
	src := fmt.Sprintf("package use\n\nimport (\n\t\"example.com/xrefsplit/shared\"\n%s)\n\n%s", imports, calls)
	writeTestFile(t, root, "use/use.go", src)
	return root, "example.com/xrefsplit/iface"
}

// splitFixtureExportCap is smaller than any one decoded package of these
// fixtures, so the export cache is over its cap whenever it is checked with
// anything in it: whatever is not pinned to one (fset, cache) pair is decoded
// into another.
const splitFixtureExportCap = 1

func TestImplementation_ExportCacheResetMidQuery_DoesNotSplitConfirmation(t *testing.T) {
	root, ifacePkg := writeSplitIdentityFixture(t, 3)

	baseline, snap := newBenchResolver(t, root)
	ifaceFile := goFile(t, snap, ifacePkg, "iface.go")
	line, col := identOccurrence(t, ifaceFile, "Repository")
	ctx := context.Background()

	want, err := baseline.Implementation(ctx, ifaceFile, line, col)
	if err != nil {
		t.Fatalf("Implementation (uncapped baseline): %v", err)
	}
	if len(want) != 3 {
		t.Fatalf("Implementation (uncapped baseline) = %d results, want 3 (all three generic implementers)", len(want))
	}

	r, _ := newBenchResolver(t, root, WithExportCacheBytes(splitFixtureExportCap))
	got, err := r.Implementation(ctx, ifaceFile, line, col)
	if err != nil {
		t.Fatalf("Implementation (tiny export cache cap): %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("Implementation under a %d-byte export cache cap = %d results, want %d (identical to the uncapped baseline -- a mid-confirmation exportCache reset must not split candidate/interface type identity)", splitFixtureExportCap, len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("result[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}

	runsAfterFirst := r.confirmRunCount()
	got2, err := r.Implementation(ctx, ifaceFile, line, col)
	if err != nil {
		t.Fatalf("Implementation (repeat, tiny cap): %v", err)
	}
	if runsAfterRepeat := r.confirmRunCount(); runsAfterRepeat != runsAfterFirst {
		t.Errorf("repeat query added %d confirmation runs, want 0 (served from memo)", runsAfterRepeat-runsAfterFirst)
	}
	if len(got2) != len(want) {
		t.Errorf("repeat query = %d results, want %d", len(got2), len(want))
	}
}

func TestReferences_ExportCacheResetMidQuery_DoesNotCollapseCorrespondingMethods(t *testing.T) {
	root, ifacePkg := writeSplitIdentityFixture(t, 3)

	baseline, snap := newBenchResolver(t, root)
	ifaceFile := goFile(t, snap, ifacePkg, "iface.go")
	line, col := identOccurrence(t, ifaceFile, "Get")
	ctx := context.Background()

	want, err := baseline.References(ctx, ifaceFile, line, col, false)
	if err != nil {
		t.Fatalf("References (uncapped baseline): %v", err)
	}
	if len(want) != 3 {
		t.Fatalf("References (uncapped baseline) = %d results, want 3 (one concrete-typed call site per confirmed implementer; the interface method's own SymbolID has no direct call site in this fixture)", len(want))
	}

	r, _ := newBenchResolver(t, root, WithExportCacheBytes(splitFixtureExportCap))
	got, err := r.References(ctx, ifaceFile, line, col, false)
	if err != nil {
		t.Fatalf("References (tiny export cache cap): %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("References under a %d-byte export cache cap = %d results, want %d (identical to the uncapped baseline)", splitFixtureExportCap, len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("result[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}

	runsAfterFirst := r.confirmRunCount()
	got2, err := r.References(ctx, ifaceFile, line, col, false)
	if err != nil {
		t.Fatalf("References (repeat, tiny cap): %v", err)
	}
	if runsAfterRepeat := r.confirmRunCount(); runsAfterRepeat != runsAfterFirst {
		t.Errorf("repeat query added %d confirmation runs, want 0 (served from memo)", runsAfterRepeat-runsAfterFirst)
	}
	if len(got2) != len(want) {
		t.Errorf("repeat query = %d results, want %d", len(got2), len(want))
	}
}

// TestImplementedInterfaces_ExportCacheResetMidQuery_KeepsTypeIdentity pins
// the one comparison left that needs two decoded types to agree on identity: a
// decoded receiver against decoded candidate interfaces with types.Implements.
// Both name shared.Ctx, which is one type only if they come from one pinned
// (fset, cache) pair, however far over its cap the cache is.
func TestImplementedInterfaces_ExportCacheResetMidQuery_KeepsTypeIdentity(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "go.mod", "module example.com/xrefsplit\n\ngo 1.23\n")
	writeTestFile(t, root, "shared/shared.go", `package shared

type Ctx struct {
	A, B, C, D, E int
}
`)
	writeTestFile(t, root, "impl/impl.go", `package impl

import "example.com/xrefsplit/shared"

type Repo struct{}

func (r *Repo) Get(ctx shared.Ctx) error { return nil }
`)
	const numIfaces = 3
	for i := range numIfaces {
		name := fmt.Sprintf("iface%d", i)
		writeTestFile(t, root, filepath.Join(name, name+".go"), fmt.Sprintf(`package %s

import "example.com/xrefsplit/shared"

type Repository interface {
	Get(ctx shared.Ctx) error
}
`, name))
	}

	r, _ := newBenchResolver(t, root, WithExportCacheBytes(splitFixtureExportCap))
	ctx := r.pinExportCache(context.Background())
	named, err := r.resolveNamed(ctx, "example.com/xrefsplit/impl", "Repo")
	if err != nil {
		t.Fatalf("resolveNamed(impl.Repo): %v", err)
	}
	names := []string{"Get"}
	got, err := r.implementedInterfaces(ctx, named, names, newImplDiag(names))
	if err != nil {
		t.Fatalf("implementedInterfaces: %v", err)
	}
	if len(got) != numIfaces {
		t.Errorf("implementedInterfaces = %d interfaces, want %d", len(got), numIfaces)
	}
}
