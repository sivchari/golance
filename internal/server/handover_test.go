package server

import (
	"testing"

	"go.lsp.dev/uri"
)

// What answered without an index is let go of once there is one: the closure,
// what was decoded from it, and the checks that hold types of it.
func TestRecheckOpenFilesAfterIndexReady_LetsGoOfTheClosure(t *testing.T) {
	t.Parallel()
	f := newColdFixture(t)
	ws := f.s.workspace()
	cold := ws.depCache.cold
	before := ws.depCache.decodeTarget()
	if cold.closure == nil || !ws.depCache.fromClosure {
		t.Fatalf("during a cold build: closure %v, fromClosure %t; want the check to have used one", cold.closure, ws.depCache.fromClosure)
	}
	checked, err := ws.engine.Get(t.Context(), uri.File(f.main).FsPath())
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	f.open(t)

	cold.mu.Lock()
	closure := cold.closure
	cold.mu.Unlock()
	if closure != nil {
		t.Error("the closure is still held once the index is open")
	}
	if after := ws.depCache.decodeTarget(); after.cache == before.cache || after.fset == before.fset {
		t.Error("what was decoded from the closure is still the pair checks decode into")
	}
	again, err := ws.engine.Get(t.Context(), f.main)
	if err != nil {
		t.Fatalf("Get after the index opened: %v", err)
	}
	if again == checked || again.Partial() {
		t.Errorf("check after the index opened = same %t, partial %t; want one made anew and complete", again == checked, again.Partial())
	}
	// What is imported has one identity in the new check.
	imports := again.Package().Imports()
	if len(imports) != 1 || imports[0].Path() != "example.com/cold/dep" || imports[0].Scope().Lookup("New") == nil {
		t.Errorf("imports of the new check = %v, want dep with New", imports)
	}
}

// A server that was never without an index keeps what it decoded.
func TestDepCacheHolder_HandOver_KeepsWhatNoClosureGave(t *testing.T) {
	t.Parallel()
	f := newOpeningFixture(t)
	ws := f.s.workspace()
	before := ws.depCache.decodeTarget()
	if ws.depCache.handOver() {
		t.Error("handOver reported a closure where none was used")
	}
	if after := ws.depCache.decodeTarget(); after != before {
		t.Error("handOver replaced a cache that holds nothing of a closure")
	}
}
