package typecheck_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"sync"
	"testing"

	"github.com/sivchari/golance/internal/typecheck"
)

// checkFromSource type-checks content as the package path, importing from src
// through cache.
func checkFromSource(t *testing.T, src blobSource, fset *token.FileSet, cache *typecheck.Cache, path, content string) (*types.Package, *types.Info, *ast.File) {
	t.Helper()
	f, err := parser.ParseFile(fset, path+".go", content, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	pkg, info, errs := typecheck.CheckPackage(fset, []*ast.File{f}, path, typecheck.NewImporter(fset, nil, src, cache))
	if len(errs) != 0 {
		t.Fatalf("check %s: %v", path, errs)
	}
	return pkg, info, f
}

// usesByName returns the identifiers of file that use an object, by name.
func usesByName(file *ast.File, info *types.Info) map[string]*ast.Ident {
	uses := map[string]*ast.Ident{}
	ast.Inspect(file, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && info.Uses[id] != nil {
			uses[id.Name] = id
		}
		return true
	})
	return uses
}

// A field reached through a type that another package defines from its struct
// is answered with the declaring package's field, and only when asked: the info
// the package was checked into keeps what go/types recorded.
func TestDeclarations_MemberOfUnimportedPackage(t *testing.T) {
	const libPath, midPath, mainPath = "example.com/lib", "example.com/mid", "example.com/main"

	src := blobSource{blobs: map[string][]byte{}}
	for _, dep := range []struct{ path, content string }{
		{libPath, "package lib\n\ntype Opts struct{ Name string }\n"},
		{midPath, "package mid\n\nimport \"" + libPath + "\"\n\ntype Config lib.Opts\n\nfunc New() Config { return Config{} }\n"},
	} {
		fset := token.NewFileSet()
		pkg, _, _ := checkFromSource(t, src, fset, typecheck.NewCache(), dep.path, dep.content)
		blob, err := typecheck.WriteExport(pkg, fset)
		if err != nil {
			t.Fatalf("WriteExport %s: %v", dep.path, err)
		}
		src.blobs[dep.path] = blob
	}

	fset, cache := token.NewFileSet(), typecheck.NewCache()
	pkg, info, file := checkFromSource(t, src, fset, cache, mainPath,
		"package main\n\nimport \""+midPath+"\"\n\ntype local struct{ Own int }\n\nfunc main() {\n\tprintln(mid.New().Name, local{}.Own)\n}\n")

	uses := usesByName(file, info)

	var opened int
	declarations := typecheck.NewDeclarations(pkg, info, nil, func() types.ImporterFrom {
		opened++
		return typecheck.NewImporter(fset, nil, src, cache)
	})

	for _, name := range []string{"Own", "New", "println"} {
		obj := info.Uses[uses[name]]
		if got := declarations.Object(obj); got != obj {
			t.Errorf("Object(%s) = %v, want itself", name, got)
		}
	}
	if opened != 0 {
		t.Errorf("importers opened for objects that need none = %d, want 0", opened)
	}

	copied := info.Uses[uses["Name"]]
	var wg sync.WaitGroup
	var declared types.Object
	var recorded *types.Info
	wg.Go(func() { declared = declarations.Object(copied) })
	wg.Go(func() { recorded = declarations.Info() })
	wg.Wait()

	lib, err := typecheck.NewImporter(fset, nil, src, cache).Import(libPath)
	if err != nil {
		t.Fatalf("import lib: %v", err)
	}
	opts, ok := lib.Scope().Lookup("Opts").Type().Underlying().(*types.Struct)
	if !ok {
		t.Fatal("lib.Opts is not a struct")
	}
	want := opts.Field(0)
	if copied == types.Object(want) {
		t.Fatal("the check already recorded the declared field, so this tests nothing")
	}
	if declared != want {
		t.Errorf("Object(Name) = %p, want the field lib declares %p", declared, want)
	}
	if got := recorded.Uses[uses["Name"]]; got != want {
		t.Errorf("Info().Uses[Name] = %p, want %p", got, want)
	}
	if got := recorded.Uses[uses["Own"]]; got != info.Uses[uses["Own"]] {
		t.Errorf("Info().Uses[Own] = %v, want what the check recorded", got)
	}
	if info.Uses[uses["Name"]] != copied {
		t.Error("the info the package was checked into was written to")
	}
	if again := declarations.Info(); again != recorded {
		t.Error("Info() was built twice")
	}
}
