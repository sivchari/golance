package depcheck_test

import (
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"testing"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/typecheck"
)

type sizedMetadata struct{ dir, file string }

func (m sizedMetadata) Package(string) (dir string, goFiles, imports []string, ok bool) {
	return m.dir, []string{m.file}, []string{"unsafe"}, true
}

// A dependency's declarations depend on the architecture's sizes, by either
// way of checking them.
func TestProvider_SizesFollowTheArch(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.go")
	const src = "package a\n\nimport \"unsafe\"\n\nconst Word = unsafe.Sizeof(uintptr(0))\n"
	if err := os.WriteFile(file, []byte(src), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	provider := depcheck.NewProvider(sizedMetadata{dir, file}, depcheck.Options{Arch: "386"})
	word := func(pkg *types.Package) string {
		c, ok := pkg.Scope().Lookup("Word").(*types.Const)
		if !ok {
			t.Fatal("no constant Word")
		}
		return c.Val().String()
	}

	cp, err := provider.Package(t.Context(), "example.com/a")
	if err != nil {
		t.Fatalf("Package: %v", err)
	}
	if got := word(cp.Types()); got != "4" {
		t.Errorf("Package: Word = %s, want 4", got)
	}

	fset := token.NewFileSet()
	imp := typecheck.NewImporter(fset, nil, nil, typecheck.NewCache())
	pkg, _, err := provider.CheckDecls(t.Context(), "example.com/a", fset, imp, os.ReadFile)
	if err != nil {
		t.Fatalf("CheckDecls: %v", err)
	}
	if got := word(pkg); got != "4" {
		t.Errorf("CheckDecls: Word = %s, want 4", got)
	}
}
