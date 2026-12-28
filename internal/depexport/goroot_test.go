package depexport

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sivchari/golance/internal/depcheck"
)

// gorootMetadata is a standard library of one package, "lib", a dependency of
// whatever asks for it.
type gorootMetadata struct{ goroot string }

func (m gorootMetadata) Package(pkgPath string) (string, []string, []string, bool) {
	dir := filepath.Join(m.goroot, "src", "lib")
	return dir, []string{filepath.Join(dir, "lib.go")}, nil, pkgPath == "lib"
}

func (gorootMetadata) IsWorkspace(string) bool { return false }

// A Cache remembers what a file held, and has to notice a later write to it,
// also one that keeps its size, as a checkout of another revision may.
func TestCache_KeyFollowsARewrittenFile(t *testing.T) {
	goroot := t.TempDir()
	meta := gorootMetadata{goroot: goroot}
	cache := NewCache(newTestCAS(t), meta, depcheck.NewProvider(meta, depcheck.Options{}), Options{GOROOT: goroot})
	key := func(code string, written time.Time) uint64 {
		writeTree(t, goroot, map[string]string{"src/lib/lib.go": "package lib\n\ntype Code " + code + "\n"})
		// Old enough for the content to be remembered.
		if err := os.Chtimes(filepath.Join(goroot, "src", "lib", "lib.go"), written, written); err != nil {
			t.Fatalf("Chtimes: %v", err)
		}
		return cache.newWalker().node("lib").key
	}

	before := time.Now().Add(-2 * time.Hour)
	if key("int8", before) == key("bool", before.Add(time.Hour)) {
		t.Error("key unchanged after the file was rewritten")
	}
}

func TestCache_ExportData_GOROOTIsImmutableOnlyInARelease(t *testing.T) {
	tests := []struct {
		name    string
		version string // of GOROOT/VERSION, "" for none
		want    string // Code's type after the edit
	}{
		{name: "built from source", want: "int"},
		{name: "development version", version: "devel go1.28\n", want: "int"},
		{name: "release", version: "go1.26.0\ntime 2026-01-01T00:00:00Z\n", want: "string"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			goroot := t.TempDir()
			if tt.version != "" {
				writeTree(t, goroot, map[string]string{"VERSION": tt.version})
			}
			cas := newTestCAS(t)
			underlying := func(code string) string {
				writeTree(t, goroot, map[string]string{
					"src/lib/lib.go": "package lib\n\n// Code is a fixture type.\ntype Code " + code + "\n",
				})
				meta := gorootMetadata{goroot: goroot}
				cache := NewCache(cas, meta, depcheck.NewProvider(meta, depcheck.Options{}), Options{GOROOT: goroot})
				return underlyingOf(t, mustExport(t, cache, "lib"), "lib", "Code")
			}
			underlying("string")
			if got := underlying("int"); got != tt.want {
				t.Errorf("Code is %s after an edit, want %s", got, tt.want)
			}
		})
	}
}
