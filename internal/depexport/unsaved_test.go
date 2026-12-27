package depexport

import (
	"go/token"
	"testing"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/typecheck"
)

// A package of a mutable directory follows the editor's content, and returns
// to the saved one when the editor no longer differs.
func TestCache_PreferUnsaved_FollowsEditorContent(t *testing.T) {
	dir, goFile := writeLocalPackage(t)
	const pkgPath = "example.com/local"
	meta := fakeMetadataSource{pkgPath: pkgPath, dir: dir, goFiles: []string{goFile}}
	cache := NewCache(newTestCAS(t), meta, depcheck.NewProvider(meta, depcheck.Options{}), Options{})
	var buffer []byte
	cache.PreferUnsaved(func(path string) ([]byte, bool) { return buffer, buffer != nil && path == goFile })

	typeOfV := func() string {
		t.Helper()
		data, ok, err := cache.ExportData(pkgPath)
		if err != nil || !ok {
			t.Fatalf("ExportData: ok=%v err=%v", ok, err)
		}
		pkg, err := typecheck.ReadExport(data, token.NewFileSet(), pkgPath, typecheck.NewCache())
		if err != nil {
			t.Fatalf("ReadExport: %v", err)
		}
		return pkg.Scope().Lookup("V").Type().String()
	}

	for _, step := range []struct{ buffer, want string }{
		{"", "untyped int"},
		{"package local\n\nconst V = \"edited\"\n", "untyped string"},
		{"", "untyped int"},
	} {
		if buffer = nil; step.buffer != "" {
			buffer = []byte(step.buffer)
		}
		if got := typeOfV(); got != step.want {
			t.Errorf("with buffer %q: V is %s, want %s", step.buffer, got, step.want)
		}
	}
}
