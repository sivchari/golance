package index

import (
	"context"
	"slices"
	"sync"
	"testing"
)

// Build hands out what it records of a package before anything of one that
// imports it, whether it checked the package or found it unchanged.
func TestBuild_Recorded(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/app\n\ngo 1.26\n")
	writeFile(t, dir, "lib/lib.go", "package lib\n\nvar V int = \"a\"\n")
	writeFile(t, dir, "use/use.go", "package use\n\nimport \"example.com/app/lib\"\n\nvar W string = lib.V\n")
	writeFile(t, dir, "clean/clean.go", "package clean\n")

	var mu sync.Mutex
	var recorded []string
	opts := &Options{RelativePaths: true, Recorded: func(encoded []byte) {
		report, err := DecodeReport(encoded, dir, true)
		if err != nil {
			t.Errorf("DecodeReport: %v", err)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		recorded = append(recorded, report.PkgPath)
	}}
	snap, db, cas := buildReplaced(t, dir, opts)
	want := []string{"example.com/app/lib", "example.com/app/use"}
	if !slices.Equal(recorded, want) {
		t.Errorf("a first build recorded %q, want %q", recorded, want)
	}

	recorded = nil
	if _, err := Build(context.Background(), snap, db, cas, opts); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if !slices.Equal(recorded, want) {
		t.Errorf("a build of an unchanged module recorded %q, want %q", recorded, want)
	}
}
