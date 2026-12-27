package langfeat_test

import (
	"context"
	"fmt"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/depexport"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/typecheck"
)

// linkedUsers is how many packages naming a type of dep are decoded while the
// doc links are resolved.
const linkedUsers = 40

// linkedUser is the import path of the i-th of them.
func linkedUser(i int) string { return fmt.Sprintf("example.com/m/u%d", i) }

// linkedModule is a main package whose doc comment links to dep, and packages
// each naming one more type of dep.
func linkedModule(main string) map[string]string {
	var dep strings.Builder
	dep.WriteString("package dep\n\ntype T struct{ Name string }\n\ntype Shape interface{ Sides() int }\n")
	files := map[string]string{"main.go": main}
	for i := range linkedUsers {
		fmt.Fprintf(&dep, "\ntype U%d int\n", i)
		files[fmt.Sprintf("u%d/u.go", i)] = fmt.Sprintf("package u%d\n\nimport \"example.com/m/dep\"\n\nvar V dep.U%d\n", i, i)
	}
	files["dep/dep.go"] = dep.String()
	return files
}

// Doc links are resolved in the scope of a package the file imports while the
// check's importer goes on decoding packages that name its types. The race
// detector watches the two.
func TestSemanticTokens_DocLinksWhileAPackageIsDecoded(t *testing.T) {
	const main = "package main\n\nimport \"example.com/m/dep\"\n\n" +
		"// f leads to [dep.T], [dep.Shape.Sides] and [dep.U7].\nfunc f() {}\n\nvar _ dep.T\n"
	root := writeModule(t, linkedModule(main))
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	meta := depcheck.NewGraphMetadataSource(snap)
	exports := depexport.NewCache(testCAS, meta, depcheck.NewProvider(meta, depcheck.Options{}), depexport.Options{})
	importer := typecheck.NewImporter(token.NewFileSet(), nil, exports, typecheck.NewCache())
	reader := overlay.New()
	engine := check.New(check.NewGraphSource(snap, reader), reader, func(context.Context) types.ImporterFrom { return importer }, check.Options{})
	t.Cleanup(engine.Stop)
	file := filepath.Join(root, "main.go")
	cp := checkModuleFile(t, engine, file)
	// Written beforehand, so that importing a user only decodes it.
	for i := range linkedUsers {
		if _, _, err := exports.ExportData(linkedUser(i)); err != nil {
			t.Fatalf("ExportData: %v", err)
		}
	}

	decoded := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			toks, err := langfeat.SemanticTokens(cp, file, []byte(main))
			if err != nil {
				t.Errorf("SemanticTokens: %v", err)
				return
			}
			if got := renderTokens(main, toks); !slices.Contains(got, "Sides method signature") {
				t.Errorf("tokens = %q, want the linked method", got)
				return
			}
			select {
			case <-decoded:
				return
			default:
			}
		}
	})
	wg.Go(func() {
		defer close(decoded)
		// As checks of files importing the users do.
		for i := range linkedUsers {
			if _, err := importer.Import(linkedUser(i)); err != nil {
				t.Errorf("Import: %v", err)
			}
		}
	})
	wg.Wait()
}
