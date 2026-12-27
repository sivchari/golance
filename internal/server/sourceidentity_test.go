package server

import (
	"maps"
	"os"
	"testing"
	"testing/synctest"
	"time"
)

// TestSource_KeepsOneIdentityPerPackage asserts that a check never sees two
// versions of a package sourced from the editor: one it imports itself, and
// one that another of its imports was checked against.
func TestSource_KeepsOneIdentityPerPackage(t *testing.T) {
	module := maps.Clone(saveModule)
	module["setup/setup.go"] = "package setup\n\nimport \"example.com/savemod/s\"\n\n// Default returns s's type.\nfunc Default() s.U { return s.U{} }\n"
	module["use/use.go"] = "package use\n\nimport (\n\t\"example.com/savemod/s\"\n\t\"example.com/savemod/setup\"\n)\n\n// U is what setup returns.\nvar U s.U = setup.Default()\n"

	synctest.Test(t, func(t *testing.T) {
		s, paths := newIndexedServerOver(t, module)
		low, use := paths["s/s.go"], paths["use/use.go"]
		openFile(t, s, low)
		// The mistake is s's own to report, and leaves s.U as it was.
		editDoc(t, s, low, 2, module["s/s.go"]+"\nvar _ int = \"real\"\n")
		openFile(t, s, use)
		synctest.Wait()
		if got := messages(t, s, use); len(got) != 0 {
			t.Fatalf("before the change on disk: %q, want none", got)
		}

		// Another tool rewrites a file of s, which only s's own files show.
		later := time.Now().Add(time.Hour)
		if err := os.Chtimes(low, later, later); err != nil {
			t.Fatalf("touch %s: %v", low, err)
		}
		editDoc(t, s, use, 2, module["use/use.go"]+"\n// edited\n")
		synctest.Wait()
		if got := messages(t, s, use); len(got) != 0 {
			t.Errorf("after s changed on disk: %q, want none", got)
		}
	})
}
