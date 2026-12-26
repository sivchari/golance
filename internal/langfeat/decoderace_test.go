package langfeat_test

import (
	"context"
	"fmt"
	"go/token"
	"go/types"
	"maps"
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

// decodeUsers is how many packages add to dep's scope while a request is made.
const decodeUsers = 40

// userPath is the import path of the i-th package naming a type of dep.
func userPath(i int) string { return fmt.Sprintf("example.com/m/u%d", i) }

// decodeModule is a dependency dep, a package mid through which main reaches
// it, and packages each naming one more type of dep, so that decoding one
// writes into dep's scope.
func decodeModule() map[string]string {
	var dep strings.Builder
	dep.WriteString(`package dep

type T struct{ Name string }

type Kind int

const (
	First Kind = iota
	Second
)

type Shape interface{ Sides() int }

type Square struct{}

func (Square) Sides() int { return 4 }
`)
	files := map[string]string{
		"mid/mid.go": `package mid

import "example.com/m/dep"

var (
	V dep.T
	K dep.Kind
	S dep.Shape
)

func Set(dep.Kind) {}
`,
	}
	for i := range decodeUsers {
		fmt.Fprintf(&dep, "\ntype U%d int\n", i)
		files[fmt.Sprintf("u%d/u.go", i)] = fmt.Sprintf("package u%d\n\nimport \"example.com/m/dep\"\n\nvar V dep.U%d\n", i, i)
	}
	files["dep/dep.go"] = dep.String()
	return files
}

// decodeRequest is a request that looks into dep from a main.go holding body.
type decodeRequest struct {
	name string
	body string
	ask  func(t *testing.T, cp *check.CheckedPackage, text []byte, file string, offset int) error
}

func askHover(t *testing.T, cp *check.CheckedPackage, _ []byte, file string, offset int) error {
	info, err := langfeat.Hover(cp, file, offset)
	if err == nil && (info == nil || !strings.Contains(info.Signature, "Name string")) {
		t.Errorf("Hover = %+v, want the field Name", info)
	}
	return err
}

func askFields(t *testing.T, cp *check.CheckedPackage, text []byte, file string, offset int) error {
	items, err := langfeat.Completion(cp, text, file, offset)
	if err == nil && !slices.ContainsFunc(items, func(i langfeat.CompletionItem) bool { return i.Label == "Name" }) {
		t.Errorf("Completion = %v, want the field Name", items)
	}
	return err
}

func askConstants(_ *testing.T, cp *check.CheckedPackage, text []byte, file string, offset int) error {
	_, err := langfeat.Completion(cp, text, file, offset)
	return err
}

func askSwitchCases(_ *testing.T, cp *check.CheckedPackage, _ []byte, file string, offset int) error {
	_, err := langfeat.Refactorings(&langfeat.ActionQuery{
		Package: cp, File: file, Start: offset, End: offset,
		Wants:     func(kind string) bool { return kind == langfeat.KindFillSwitch },
		GoVersion: "go1.26",
	})
	return err
}

// A request may look into a package that the check's importer has only
// declared part of, and that it goes on to fill for other checks. Under the
// race detector, this fails when the request does not take turns with the
// decoding.
func TestRequestsWhileAPackageIsDecoded(t *testing.T) {
	askEachWhileDecoding(t, func(exports *depexport.Cache) types.ImporterFrom {
		return typecheck.NewImporter(token.NewFileSet(), nil, exports, typecheck.NewCache())
	})
}

// The same holds while the dependencies come from a closure, as they do until
// the index is built.
func TestRequestsWhileAClosureFillsAPackage(t *testing.T) {
	askEachWhileDecoding(t, func(exports *depexport.Cache) types.ImporterFrom {
		return closureImports{exports.NewClosure(t.Context())}
	})
}

// closureImports imports what a closure holds.
type closureImports struct{ closure *depexport.Closure }

func (c closureImports) Import(path string) (*types.Package, error) {
	return c.ImportFrom(path, "", 0)
}

func (c closureImports) ImportFrom(path, _ string, _ types.ImportMode) (*types.Package, error) {
	pkg, ok, err := c.closure.Package(path)
	if err == nil && !ok {
		err = fmt.Errorf("no package %s", path)
	}
	return pkg, err
}

// askEachWhileDecoding makes each request against checks whose imports come
// from what newImporter returns.
func askEachWhileDecoding(t *testing.T, newImporter func(*depexport.Cache) types.ImporterFrom) {
	t.Helper()
	files := decodeModule()
	for _, tt := range []decodeRequest{
		{name: "hover on a field", body: "var _ = mid.V.Na‸me", ask: askHover},
		{name: "completion of fields", body: "var _ = mid.V.Na‸me", ask: askFields},
		{name: "completion of constants", body: "func main() { mid.Set(‸) }", ask: askConstants},
		{name: "cases of a constant switch", body: "func main() {\n\tswitch mid.K‸ {\n\t}\n}", ask: askSwitchCases},
		{name: "cases of a type switch", body: "func main() {\n\tswitch mid.S.(type) {‸\n\t}\n}", ask: askSwitchCases},
	} {
		t.Run(tt.name, func(t *testing.T) {
			askWhileDecoding(t, files, tt, newImporter)
		})
	}
}

// askWhileDecoding repeats req for as long as the importer of its check
// imports the users of dep.
func askWhileDecoding(t *testing.T, files map[string]string, req decodeRequest, newImporter func(*depexport.Cache) types.ImporterFrom) {
	t.Helper()
	text, offset, _, ok := unmark("package main\n\nimport \"example.com/m/mid\"\n\n" + req.body + "\n")
	if !ok {
		t.Fatal("no cursor")
	}
	module := maps.Clone(files)
	module["main.go"] = text
	root := writeModule(t, module)
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	meta := depcheck.NewGraphMetadataSource(snap)
	exports := depexport.NewCache(testCAS, meta, depcheck.NewProvider(meta, depcheck.Options{}), depexport.Options{})
	importer := newImporter(exports)
	reader := overlay.New()
	engine := check.New(check.NewGraphSource(snap, reader), reader, func(context.Context) types.ImporterFrom { return importer }, check.Options{})
	t.Cleanup(engine.Stop)
	file := filepath.Join(root, "main.go")
	cp := checkModuleFile(t, engine, file)
	// Written beforehand, so that importing a user only decodes it.
	for i := range decodeUsers {
		if _, _, err := exports.ExportData(userPath(i)); err != nil {
			t.Fatalf("ExportData: %v", err)
		}
	}

	decoded := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			if err := req.ask(t, cp, []byte(text), file, offset); err != nil {
				t.Errorf("%s: %v", req.name, err)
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
		for i := range decodeUsers {
			if _, err := importer.Import(userPath(i)); err != nil {
				t.Errorf("Import: %v", err)
			}
		}
	})
	wg.Wait()
}
