package check

import (
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sivchari/golance/internal/overlay"
)

// TestEngine_ListCandidateFiles_ReadsADirectoryAgainOnlyWhenItChanged
// asserts that every request does not read the package's directory again,
// and that a listing is never kept once the directory's time says it may be
// out of date.
func TestEngine_ListCandidateFiles_ReadsADirectoryAgainOnlyWhenItChanged(t *testing.T) {
	tests := []struct {
		name string
		// Age of the directory when listed before and after b.go was added.
		before, after time.Duration
		want          int
	}{
		{name: "unchanged time", before: time.Hour, after: time.Hour, want: 1},
		{name: "changed time", before: time.Hour, after: time.Hour - time.Second, want: 2},
		// A file added within the file system's timestamp granularity of the
		// listing leaves the time as it was.
		{name: "too recent to trust", before: 0, after: 0, want: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, _ := newTestEngine(t, overlay.New(), Options{})
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				add := func(name string, age time.Duration) {
					if err := os.WriteFile(filepath.Join(dir, name), []byte("package p\n"), 0o600); err != nil {
						t.Fatalf("WriteFile: %v", err)
					}
					modified := time.Now().Add(-age)
					if err := os.Chtimes(dir, modified, modified); err != nil {
						t.Fatalf("Chtimes: %v", err)
					}
				}
				add("a.go", tt.before)
				first, err := e.listCandidateFiles(dir)
				if err != nil || len(first) != 1 {
					t.Fatalf("listCandidateFiles = %v, %v, want a.go", first, err)
				}
				// A caller may filter the listing in place.
				first[0] = ""

				add("b.go", tt.after)
				got, err := e.listCandidateFiles(dir)

				if err != nil || len(got) != tt.want || got[0] != filepath.Join(dir, "a.go") {
					t.Errorf("listCandidateFiles = %v, %v, want %d files starting with a.go", got, err, tt.want)
				}
			})
		})
	}
}
