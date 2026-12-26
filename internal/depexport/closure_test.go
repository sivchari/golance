package depexport

import (
	"context"
	"go/token"
	"go/types"
	"testing"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/typecheck"
)

// exportOf returns the export data of the package cl holds for path, written
// now if nothing has written it yet.
func exportOf(cl *Closure, path string) (data []byte, ok bool, err error) {
	task := cl.schedule(path)
	if task == nil {
		return nil, false, nil
	}
	<-task.ready
	data, err = cl.c.data(cl.ctx, task)
	return data, err == nil, err
}

// packageOf returns the package cl holds for path.
func packageOf(t *testing.T, cl *Closure, path string) *types.Package {
	t.Helper()
	pkg, ok, err := cl.Package(path)
	if err != nil || !ok {
		t.Fatalf("Package(%s): ok=%t err=%v", path, ok, err)
	}
	return pkg
}

// readExportOf decodes the export data of the package cl holds for path.
func readExportOf(t *testing.T, cl *Closure, path string) *types.Package {
	t.Helper()
	data, ok, err := exportOf(cl, path)
	if err != nil || !ok {
		t.Fatalf("export data of %s: ok=%t err=%v", path, ok, err)
	}
	pkg, err := typecheck.ReadExport(data, token.NewFileSet(), path, typecheck.NewCache())
	if err != nil {
		t.Fatalf("ReadExport(%s): %v", path, err)
	}
	return pkg
}

// A closure answers for the workspace's own packages too, which are never
// persisted, checks each package once however often it is asked for, and
// leaves the dependencies it checked for others to read.
func TestClosure_Package_WorkspacePackagesAndTheirDependencies(t *testing.T) {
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

	for name, pkg := range map[string]*types.Package{
		"Package":     packageOf(t, closure, "example.com/app/api"),
		"export data": readExportOf(t, closure, "example.com/app/api"),
	} {
		if pkg.Scope().Lookup("T") == nil || pkg.Scope().Lookup("New") == nil {
			t.Errorf("%s: api's declarations = %v, want T and New", name, pkg.Scope().Names())
		}
	}
	if got := provider.Checked(); got != checked {
		t.Errorf("Checked() went from %d to %d asking again for a started package", checked, got)
	}
	if _, ok, err := freshCache(cas, meta).ExportDataFromCache("strings"); err != nil || !ok {
		t.Errorf("strings not persisted for others: ok=%t err=%v", ok, err)
	}
	if pkg, ok, err := closure.Package("example.com/unknown"); err != nil || ok || pkg != nil {
		t.Errorf("Package(unknown) = %v, %t, %v; want nothing", pkg, ok, err)
	}
}

// A closure whose context ended builds nothing more and says why.
func TestClosure_Package_Canceled(t *testing.T) {
	t.Parallel()
	meta := loadTestGraph(t)
	provider := depcheck.NewProvider(meta, depcheck.Options{})
	c := NewCache(newTestCAS(t), meta, provider, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	closure := c.NewClosure(ctx)
	if pkg, _, err := closure.Package("strings"); err == nil || pkg != nil {
		t.Errorf("Package after cancel = %v, %v; want only an error", pkg, err)
	}
	if got := provider.Checked(); got != 0 {
		t.Errorf("Checked() = %d after cancel, want nothing built", got)
	}
}
