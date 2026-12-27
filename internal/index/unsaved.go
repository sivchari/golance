package index

import (
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"slices"
	"strings"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/typecheck"
)

// Unsaved returns the facts and index entries Build would record for a package
// type-checked by its caller, from content that may be in no file, without the
// export data. File paths in them are absolute, and SymbolIDs are written as
// enc names them.
func Unsaved(fset *token.FileSet, tpkg *types.Package, info *types.Info, files []*ast.File, enc *typecheck.PathEncoder) (store.UnitBlob, error) {
	fileList := make([]string, len(files))
	for i, f := range files {
		fileList[i] = fset.File(f.FileStart).Name()
	}
	b := store.NewBuilder()
	entries := extractFacts(fset, store.Hash(check.ImportPath(tpkg.Path())), tpkg, info, files, fileList, b, "", false, enc)
	facts, err := b.Build()
	if err != nil {
		return store.UnitBlob{}, err
	}
	return store.UnitBlob{Facts: facts, Index: entries}, nil
}

// Recorded reports whether pointer, of the package path, was recorded from file
// as it is on disk now: its stats show that, or the content of the package
// hashes to the recorded one. An empty file asks about the content alone.
func Recorded(snap *graph.Snapshot, path string, pointer *store.UnitPointer, file string, relative bool) bool {
	root := snap.Dir()
	key := file
	if relative {
		key = relPath(root, file)
	}
	if i := slices.IndexFunc(pointer.Files, func(f store.FileStat) bool { return f.Path == key }); i >= 0 {
		if info, err := os.Stat(file); err == nil && info.Size() == pointer.Files[i].Size && info.ModTime().UnixNano() == pointer.Files[i].ModTimeNanos {
			return true
		}
	}
	pkg, ok := snap.Package(path)
	if !ok {
		return false
	}
	files := keyFiles(snap, pkg, testFilesInPackage(pkg, readFileDisk), readFileDisk)
	hash, err := contentHash(files, snap.WithToolchain(resolveBuildFlagsFingerprint(snap, "")), readFileDisk, root, relative)
	return err == nil && hash == pointer.ContentHash
}

// MemberRenames adds to renamed what Unsaved needs for pkg, of which the index
// has the export data saved: a field or method saved has under the same names
// keeps the ID it has there, which what refers to it uses, and any other gets an
// ID that nothing saved names. A field moved into an embedded struct counts as
// another. Members export data leaves out, declared in a _test.go file or of a
// name declared there, keep their own.
func MemberRenames(renamed map[string]string, savedFset *token.FileSet, saved *types.Package, fset *token.FileSet, pkg *types.Package) {
	was := memberIDs(savedFset, saved)
	for name, id := range memberIDs(fset, pkg) {
		old, ok := was[name]
		if !ok {
			top, _, _ := strings.Cut(name, ".")
			if saved.Scope().Lookup(top) == nil {
				continue
			}
			old = id + "+" // no object path ends so
		}
		if old != id {
			renamed[id] = old
		}
	}
}

// memberIDs returns the SymbolID of every field and method declared under a
// package-level name of pkg, keyed by the names leading to it.
func memberIDs(fset *token.FileSet, pkg *types.Package) map[string]string {
	ids := make(map[string]string)
	enc := new(typecheck.PathEncoder)
	// top is the package-level name whose declaration is walked: a member of
	// another one, reached through an embedded interface or a type defined
	// from another, is that one's.
	var top string
	add := func(name string, obj types.Object) {
		if obj.Pkg() != pkg || strings.HasSuffix(fset.Position(obj.Pos()).Filename, "_test.go") {
			return
		}
		if id := symbolID(obj, enc, fset); strings.HasPrefix(id, store.BuildSymbolID(pkg.Path(), top+".")) {
			ids[name] = id
		}
	}
	var walk func(name string, t types.Type)
	walk = func(name string, t types.Type) {
		switch t := t.(type) {
		case *types.Struct:
			for f := range t.Fields() {
				add(name+"."+f.Name(), f)
				walk(name+"."+f.Name(), f.Type())
			}
		case *types.Interface:
			for m := range t.ExplicitMethods() {
				add(name+"."+m.Name(), m)
			}
		case interface{ Elem() types.Type }:
			walk(name, t.Elem())
		}
	}
	scope := pkg.Scope()
	for _, name := range scope.Names() {
		top = name
		obj := scope.Lookup(name)
		t := obj.Type()
		if named, ok := t.(*types.Named); ok {
			if _, declares := obj.(*types.TypeName); !declares {
				continue
			}
			for m := range named.Methods() {
				add(name+"."+m.Name(), m)
			}
			t = named.Underlying()
		}
		walk(name, t)
	}
	return ids
}
