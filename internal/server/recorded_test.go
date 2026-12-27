package server

import (
	"context"
	"log"
	"path/filepath"
	"strings"
	"testing"
)

// The export source tells of a record it finds out of date, and of no other.
func TestRootExportSource_Blob_TellsOfAnOutOfDateRecord(t *testing.T) {
	tests := []struct {
		name, content string
		served        bool
	}{
		{"unchanged", staleBefore, true},
		{"a body edit", staleBodyEdit, true},
		{"a declaration edit", staleDeclEdit, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, root := newStaleServer(t)
			ws := s.workspace()
			source := newRootExportSource(ws.graphSrc, s.overlay, s.idx.Load, RelativeIndexPaths(root))
			source.outOfDate = s.recordOutOfDate
			// No event tells the server of this.
			writeTempFile(t, filepath.Join(root, "a"), "a.go", tt.content)

			if _, ok := source.blob(context.Background(), staleA); ok != tt.served {
				t.Errorf("blob() ok = %v, want %v", ok, tt.served)
			}
			if got := s.pending.current().has(staleA); got == tt.served {
				t.Errorf("a pending = %v, want %v", got, !tt.served)
			}
		})
	}
}

// An analysis asks for the export data of every import, dependencies included.
func TestRootExportSource_Blob_LeavesADependencyAlone(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	writeTempFile(t, root, "go.mod", "module example.com/dep\n\ngo 1.26\n")
	writeTempFile(t, root, "a.go", "package a\n\nimport \"errors\"\n\nvar Err = errors.New(\"a\")\n")
	s, _ := newRootExportTestServerAt(t, root)
	t.Cleanup(s.watch.Stop)

	source := newRootExportSource(s.workspace().graphSrc, s.overlay, s.idx.Load, RelativeIndexPaths(root))
	source.outOfDate = func(pkgPath string) { t.Errorf("outOfDate(%s), want no call", pkgPath) }

	if _, ok := source.blob(context.Background(), "errors"); ok {
		t.Error("blob(errors) ok = true, want false")
	}
}

// Comparing a package with its record cannot tell what a file the graph does
// not list declares.
func TestServer_RecordServes(t *testing.T) {
	s, root := newStaleServer(t)
	dir := filepath.Join(root, "a")
	edited := writeTempFile(t, dir, "a.go", staleBodyEdit)
	added := writeTempFile(t, dir, "added.go", "package a\n\nfunc Added() {}\n")
	test := writeTempFile(t, dir, "a_test.go", "package a\n")

	for _, tt := range []struct {
		path string
		want bool
	}{{edited, true}, {added, false}, {test, true}} {
		if got := s.recordServes(context.Background(), staleA, []string{tt.path}); got != tt.want {
			t.Errorf("recordServes(%s) = %v, want %v", filepath.Base(tt.path), got, tt.want)
		}
	}
}

// The first comparison of an index opened from disk rechecks the open files if
// it leaves a package pending, and no later one does.
func TestServer_RevalidateIndex_WarmStartRechecksOnce(t *testing.T) {
	const rechecking = "rechecking the open files"
	tests := []struct {
		name, content string
		want          int
	}{
		{"nothing changed", staleBefore, 0},
		{"a body edit", staleBodyEdit, 0},
		{"a declaration edit", staleDeclEdit, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, root := newStaleServer(t)
			var logged lockedBuffer
			s.logger = log.New(&logged, "", 0)
			s.installWarmIndex(s.idx.Load())
			dir := filepath.Join(root, "a")
			writeTempFile(t, dir, "a.go", tt.content)

			s.revalidateIndex(context.Background(), root)
			if got := strings.Count(logged.String(), rechecking); got != tt.want {
				t.Errorf("rechecks after the first comparison = %d, want %d:\n%s", got, tt.want, logged.String())
			}

			writeTempFile(t, dir, "a.go", "package a\n\ntype T struct{ M string }\n\nfunc F() T { return T{} }\n")
			s.revalidateIndex(context.Background(), root)
			if got := strings.Count(logged.String(), rechecking); got != tt.want {
				t.Errorf("rechecks after a later comparison = %d, want %d:\n%s", got, tt.want, logged.String())
			}
		})
	}
}
