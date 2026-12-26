package analysis

import (
	"go/token"
	"go/types"
	"sync"
	"testing"
	"time"
)

// heldImports is a fixture whose importer imports held only once it has
// imported after, so that held is decoded while the package that imported
// after is at work.
type heldImports struct {
	*fixture
	held, after string
	imported    chan struct{}
}

func (h heldImports) Importer(fset *token.FileSet) types.ImporterFrom {
	return &heldImporter{ImporterFrom: h.fixture.Importer(fset), h: h, once: new(sync.Once)}
}

type heldImporter struct {
	types.ImporterFrom
	h    heldImports
	once *sync.Once
}

func (i *heldImporter) ImportFrom(path, dir string, mode types.ImportMode) (*types.Package, error) {
	if path == i.h.held {
		select {
		case <-i.h.imported:
		case <-time.After(20 * time.Second):
			i.h.t.Errorf("%s was never imported", i.h.after)
		}
	}
	pkg, err := i.ImporterFrom.ImportFrom(path, dir, mode)
	if path == i.h.after {
		i.once.Do(func() { close(i.h.imported) })
	}
	return pkg, err
}

// The workers share one importer, so one of them looks up the fact of a method
// whose package it has only been referred to while another decodes that
// package. The race detector fails this test if the two do not take turns.
func TestAnalyze_WorkerReadsFactWhileAnotherDecodesItsPackage(t *testing.T) {
	t.Parallel()
	f := newFixture(t, map[string]string{
		// V is what only decoding d adds to its scope: c's export data brings T.
		"d/d.go": "package d\n\nimport \"fmt\"\n\ntype T struct{}\n\n" +
			"func (T) Printf(format string, args ...any) { _ = fmt.Sprintf(format, args...) }\n\nvar V int\n",
		"c/c.go": "package c\n\nimport \"example.com/m/d\"\n\nfunc New() d.T { return d.T{} }\n",
		// Reaches d's method without importing d.
		"via/via.go": "package via\n\nimport \"example.com/m/c\"\n\n" +
			"func Logf(format string, args ...any) { c.New().Printf(format, args...) }\n",
		// Imports d, which decodes it.
		"direct/direct.go": "package direct\n\nimport \"example.com/m/d\"\n\n" +
			"func Logf(format string, args ...any) { d.T{}.Printf(format, args...) }\n",
		"a.go": "package m\n\nimport (\n\t\"example.com/m/direct\"\n\t\"example.com/m/via\"\n)\n\n" +
			"func use() {\n\tvia.Logf(\"%d\", \"x\")\n\tdirect.Logf(\"%d\", \"x\")\n}\n",
	})
	deps := heldImports{fixture: f, held: "example.com/m/d", after: "example.com/m/c", imported: make(chan struct{})}
	d := newTestDriver(t, f, WithDependencies(deps), WithFactWorkers(4))

	diags := analyze(t, d, f.check(""), "printf")

	assertDiagnostics(t, diags, []string{
		"9: example.com/m/via.Logf format %d has arg \"x\" of wrong type string",
		"10: example.com/m/direct.Logf format %d has arg \"x\" of wrong type string",
	})
}
