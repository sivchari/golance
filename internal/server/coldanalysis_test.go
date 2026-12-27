package server

import (
	"path/filepath"
	"strings"
	"testing"
)

// Analyzers check the dependencies from source, which beside the closure costs
// more memory than the closure: they wait for the index. That their diagnostics,
// and with them their quick fixes, are only there from then on is meant; type
// errors are published before, as this test's first publication is.
func TestPublishDiagnostics_AnalyzesOnlyOnceTheIndexIsBuilt(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := writeModule(t, coldFiles("app", map[string]string{
		"app.go": "package app\n\n// Self returns x.\nfunc Self(x int) int {\n\tx = x\n\treturn x\n}\n",
	}))
	s, snap, out := newPublishingServer(t, root)
	beginColdBuild(t, s)
	app := filepath.Join(root, "app", "app.go")
	openFromDisk(t, s, app)
	cp, err := s.workspace().engine.Get(t.Context(), app)
	if err != nil || cp.Partial() {
		t.Fatalf("Get = %v, %v; want a complete check from the closure", cp, err)
	}
	awaitLoaded(t, "the first publication", func() bool { return len(out.publications(t)[app]) > 0 })
	if n := s.analyzers.unitCount(); n != 0 {
		t.Fatalf("%d packages scheduled for analysis while the index is being built", n)
	}

	dbPath := buildColdIndex(t, root, snap)
	idx, ok := s.tryWarmOpen(root)
	if !ok {
		t.Fatalf("tryWarmOpen(%s) failed for %s", root, dbPath)
	}
	s.installWarmIndex(idx)

	awaitLoaded(t, "the analyzer's finding", func() bool {
		return containsMessage(lastPublication(out.publications(t)[app]), "self-assignment")
	})
	for _, messages := range out.publications(t)[app] {
		if len(messages) > 0 && !strings.Contains(messages[0], "self-assignment") {
			t.Errorf("app.go was published with %q", messages)
		}
	}
}
