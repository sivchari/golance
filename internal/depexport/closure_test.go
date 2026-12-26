package depexport

import (
	"context"
	"go/token"
	"testing"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/typecheck"
)

// A closure answers for the workspace's own packages too, which are never
// persisted, checks each package once however often it is asked for, and
// leaves the dependencies it checked for others to read.
func TestClosure_ExportData_WorkspacePackagesAndTheirDependencies(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"go.mod":     "module example.com/app\n\ngo 1.26\n",
		"app.go":     "package app\n\nimport \"example.com/app/api\"\n\nvar V = api.New()\n",
		"api/api.go": "package api\n\nimport \"strings\"\n\n// T is a fixture type.\ntype T struct{ B strings.Builder }\n\n// New returns a T.\nfunc New() *T { return nil }\n",
	})
	meta := loadDir(t, root)
	provider := depcheck.NewProvider(meta, depcheck.Options{})
	cas := newTestCAS(t)
	c := NewCache(cas, meta, provider, Options{})
	ctx := context.Background()

	closure := c.NewClosure(ctx)
	wait := closure.Start([]string{"example.com/app/api", "unsafe", "example.com/unknown"})
	if err := wait(ctx); err != nil {
		t.Fatalf("wait: %v", err)
	}
	checked := provider.Checked()

	data, ok, err := closure.ExportData("example.com/app/api")
	if err != nil || !ok {
		t.Fatalf("ExportData(api): ok=%t err=%v", ok, err)
	}
	pkg, err := typecheck.ReadExport(data, token.NewFileSet(), "example.com/app/api", typecheck.NewCache())
	if err != nil {
		t.Fatalf("ReadExport: %v", err)
	}
	if pkg.Scope().Lookup("T") == nil || pkg.Scope().Lookup("New") == nil {
		t.Errorf("api's declarations = %v, want T and New", pkg.Scope().Names())
	}
	if got := provider.Checked(); got != checked {
		t.Errorf("Checked() went from %d to %d asking again for a started package", checked, got)
	}
	if _, ok, err := freshCache(cas, meta).ExportDataFromCache("strings"); err != nil || !ok {
		t.Errorf("strings not persisted for others: ok=%t err=%v", ok, err)
	}
	if _, ok, err := closure.ExportData("example.com/unknown"); err != nil || ok {
		t.Errorf("ExportData(unknown): ok=%t err=%v, want neither", ok, err)
	}
}

// A closure whose context ended builds nothing more and says why.
func TestClosure_ExportData_Canceled(t *testing.T) {
	t.Parallel()
	meta := loadTestGraph(t)
	c := NewCache(newTestCAS(t), meta, depcheck.NewProvider(meta, depcheck.Options{}), Options{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	closure := c.NewClosure(ctx)
	if _, _, err := closure.ExportData("strings"); err == nil {
		t.Error("ExportData after cancel succeeded")
	}
}
