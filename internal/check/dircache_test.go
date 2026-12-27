package check

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sivchari/golance/internal/overlay"
)

// TestEngine_ListCandidateFiles_ReadsADirectoryAgainOnlyWhenItChanged
// asserts that every request does not read the package's directory again,
// and that a listing is never kept once the directory's time says it may be
// out of date.
func TestEngine_ListCandidateFiles_ReadsADirectoryAgainOnlyWhenItChanged(t *testing.T) {
	long := time.Now().Add(-time.Hour)
	tests := []struct {
		name string
		// listedAt is the directory's time when it is first listed, and after
		// when it is listed again, after b.go was added.
		listedAt, after time.Time
		want            int
	}{
		{name: "unchanged time", listedAt: long, after: long, want: 1},
		{name: "changed time", listedAt: long, after: long.Add(time.Second), want: 2},
		// A file added within the file system's timestamp granularity of the
		// listing leaves the time as it was.
		{name: "too recent to trust", listedAt: time.Now(), after: time.Time{}, want: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, _ := newTestEngine(t, overlay.New(), Options{})
			dir := t.TempDir()
			add := func(name string, modified time.Time) {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("package p\n"), 0o600); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
				if err := os.Chtimes(dir, modified, modified); err != nil {
					t.Fatalf("Chtimes: %v", err)
				}
			}
			add("a.go", tt.listedAt)
			first, err := e.listCandidateFiles(dir)
			if err != nil || len(first) != 1 {
				t.Fatalf("listCandidateFiles = %v, %v, want a.go", first, err)
			}
			// A caller may filter the listing in place.
			first[0] = ""

			after := tt.after
			if after.IsZero() {
				after = tt.listedAt
			}
			add("b.go", after)
			got, err := e.listCandidateFiles(dir)

			if err != nil || len(got) != tt.want || got[0] != filepath.Join(dir, "a.go") {
				t.Errorf("listCandidateFiles = %v, %v, want %d files starting with a.go", got, err, tt.want)
			}
		})
	}
}
