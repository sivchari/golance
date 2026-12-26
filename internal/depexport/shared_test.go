package depexport

import (
	"context"
	"go/token"
	"go/types"
	"testing"

	"github.com/sivchari/golance/internal/typecheck"
)

// Checks running at once decode into one set of packages, so a dependency of
// many of them is held once, until the set has grown past the budget.
func TestBuilderShare_OneSetUntilItOutgrowsTheBudget(t *testing.T) {
	b := (&Cache{}).newBuilder()
	first := b.share()
	if second := b.share(); second != first {
		t.Error("share() returned another set for a check starting alongside")
	}

	dep := types.NewPackage("example.com/dep", "dep")
	dep.MarkComplete()
	blob, err := typecheck.WriteExport(dep, token.NewFileSet())
	if err != nil {
		t.Fatalf("WriteExport: %v", err)
	}
	if _, err := typecheck.ReadExport(blob, first.fset, dep.Path(), first.cache); err != nil {
		t.Fatalf("ReadExport: %v", err)
	}

	b.budget = 0
	if next := b.share(); next == first {
		t.Error("share() returned the set that outgrew the budget")
	}
}

// A stand-in for an import that cannot be resolved must not be decoded into the
// set other checks share.
func TestDepImporter_StandInStaysOutOfTheSharedSet(t *testing.T) {
	const missing = "example.com/missing"

	b := (&Cache{}).newBuilder()
	tests := []struct {
		name    string
		set     *decoded
		shared  bool
		wantErr bool
	}{
		{name: "shared", set: b.share(), shared: true, wantErr: true},
		{name: "own", set: newDecoded()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			imp := &depImporter{c: b.c, ctx: context.Background(), decoded: tt.set, shared: tt.shared}
			_, err := imp.Import(missing)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Import() error = %v, want one: %t", err, tt.wantErr)
			}
			if imp.needsOwnSet != tt.shared {
				t.Errorf("needsOwnSet = %t, want %t", imp.needsOwnSet, tt.shared)
			}
			if _, ok := tt.set.cache.Lookup(missing); ok == tt.shared {
				t.Errorf("stand-in decoded into the set: %t", ok)
			}
		})
	}
}
