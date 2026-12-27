package server

import (
	"context"
	"go/types"
	"testing"
	"testing/synctest"
)

// TestHandleDidSave_DropsFallbackChecks asserts that a package checked for
// its importers before a save is checked again after it: what it was checked
// into holds the types of the packages it imports as they were then.
func TestHandleDidSave_DropsFallbackChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, paths := newIndexedServer(t)
		ws := s.workspace()
		// fields counts the fields of s.U as the fallback's check of a, which
		// takes one, sees it.
		fields := func() int {
			cp, err := ws.rootFallback.GetPackage(context.Background(), "example.com/savemod/a")
			if err != nil {
				t.Fatalf("GetPackage: %v", err)
			}
			use, ok := cp.Package().Scope().Lookup("Use").Type().(*types.Signature)
			if !ok {
				t.Fatal("a.Use is not a function")
			}
			u, ok := use.Params().At(0).Type().Underlying().(*types.Struct)
			if !ok {
				t.Fatal("s.U is not a struct")
			}
			return u.NumFields()
		}
		if got := fields(); got != 1 {
			t.Fatalf("s.U has %d fields before the save, want 1", got)
		}

		openFile(t, s, paths["s/s.go"])
		saveFile(t, s, paths["s/s.go"], "package s\n\n// U is edited by the tests.\ntype U struct{ X, Y int }\n\n// Zero returns the zero U.\nfunc Zero() U { return U{} }\n")
		synctest.Wait()

		if got := fields(); got != 2 {
			t.Errorf("s.U has %d fields after the save, want 2", got)
		}
	})
}
