package index

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"math"
	"slices"
	"sort"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/sigmatch"
	"github.com/sivchari/golance/internal/store"
	"github.com/sivchari/golance/internal/typecheck"
)

// Symbol kinds recorded in [store.SymbolInput.Kind].
const (
	KindFunc uint8 = iota
	KindMethod
	KindType
	KindInterface
	KindVar
	KindConst
	KindField
)

// FlagExported marks a symbol whose name is exported, in [store.SymbolInput.Flags].
const FlagExported uint8 = 1 << 0

// extractFacts walks tpkg's type-check result, populating b with its symbol
// definitions and outgoing references, and returning the name index, method
// index, and SymbolID string entries produced along the way. files must be
// the parsed *ast.File values for pkgPath, in the same order as fileList
// (used to build the FileIdx each symbol/ref record points into). When
// relative is set, the file table b.SetFiles writes stores each path
// relative to root instead of fileList's own absolute form (see
// Options.RelativePaths); the FileIdx lookup below still keys by fileList's
// original absolute paths, since that is what fset positions carry.
//
// The returned entries belong in the same PutPackage/PutPackagesBatch
// transaction as the rest of the package's data (see [store.UnitEntry].
// Index): a package can produce thousands of them (one per definition and
// reference), and writing each in its own commit would serialize on
// bbolt's single writer across every concurrent Build worker.
//
// enc names the symbols, with whatever it was given to find the declaration of
// a member reached through another package's type.
func extractFacts(fset *token.FileSet, pkgHash uint64, tpkg *types.Package, info *types.Info, files []*ast.File, fileList []string, b *store.Builder, root string, relative bool, enc *typecheck.PathEncoder) store.PackageIndexEntries {
	storedFiles := fileList
	if relative {
		storedFiles = make([]string, len(fileList))
		for i, f := range fileList {
			storedFiles[i] = relPath(root, f)
		}
	}
	b.SetFiles(storedFiles)

	fileIdx := make(map[string]uint32, len(fileList))
	for i, f := range fileList {
		fileIdx[f] = uint32(i)
	}

	docs := make(map[*ast.Ident]string)
	for _, f := range files {
		collectDocsInto(f, docs)
	}

	var idx store.PackageIndexEntries

	addDefs(fset, pkgHash, tpkg, info, fileIdx, docs, enc, b, &idx)
	addRefs(fset, info, fileIdx, storedFiles, enc, b, &idx)
	idx.SymStrs = distinct(idx.SymStrs)
	return idx
}

// distinct drops the repeats among entries, in place: every type with a
// method of one signature records its text.
func distinct(entries []store.SymStrEntry) []store.SymStrEntry {
	seen := make(map[store.SymStrEntry]bool, len(entries))
	return slices.DeleteFunc(entries, func(e store.SymStrEntry) bool {
		repeated := seen[e]
		seen[e] = true
		return repeated
	})
}

// defEntry pairs a defining identifier with the object it declares, sorted
// by position for a deterministic symbol table.
type defEntry struct {
	ident *ast.Ident
	obj   types.Object
}

// addDefs adds one store symbol per definition in info.Defs, in source
// position order.
func addDefs(fset *token.FileSet, pkgHash uint64, tpkg *types.Package, info *types.Info, fileIdx map[string]uint32, docs map[*ast.Ident]string, enc *typecheck.PathEncoder, b *store.Builder, idx *store.PackageIndexEntries) {
	defs := make([]defEntry, 0, len(info.Defs))
	for id, obj := range info.Defs {
		if obj == nil || isSkippedObject(obj) {
			continue
		}
		defs = append(defs, defEntry{id, obj})
	}
	sort.Slice(defs, func(i, j int) bool { return defs[i].ident.Pos() < defs[j].ident.Pos() })

	for _, d := range defs {
		addDef(fset, pkgHash, tpkg, fileIdx, docs, enc, b, idx, d.ident, d.obj)
	}
}

// addDef records one symbol definition, its name/method indexing, and (for
// a non-interface named type) its method set.
func addDef(fset *token.FileSet, pkgHash uint64, tpkg *types.Package, fileIdx map[string]uint32, docs map[*ast.Ident]string, enc *typecheck.PathEncoder, b *store.Builder, idx *store.PackageIndexEntries, ident *ast.Ident, obj types.Object) {
	pos := fset.Position(ident.Pos())
	fi, ok := fileIdx[pos.Filename]
	if !ok {
		return
	}

	sid := symbolID(obj, enc, fset)
	idHash := store.Hash(sid)
	kind, flags := classify(obj)

	b.AddSymbol(&store.SymbolInput{
		IDHash:  idHash,
		Kind:    kind,
		Flags:   flags,
		Name:    obj.Name(),
		Doc:     docs[ident],
		Sig:     types.ObjectString(obj, qualifier(tpkg)),
		FileIdx: fi,
		Line:    u32pos(pos.Line),
		Col:     u32pos(pos.Column),
	})

	idx.SymStrs = append(idx.SymStrs, store.SymStrEntry{IDHash: idHash, SymbolID: sid})
	// Every definition is indexed by name, exported or not: workspace/symbol
	// (internal/xref's WorkspaceSymbol, via store.LookupNamePrefix) matches
	// gopls's own behavior of ranking every name by fuzzy score alone, with
	// no visibility filter — an unexported func/const is exactly as
	// findable there as an exported one already is via findReferences.
	// Gating this on obj.Exported() used to silently drop every unexported
	// symbol from workspace/symbol results even though the facts index
	// otherwise knows about it (see findReferences, which never applied
	// this filter). See factsSchemaVersion's doc for why this change alone
	// forces a one-time rebuild instead of relying on already-indexed
	// packages to somehow gain the data retroactively.
	idx.Names = append(idx.Names, store.NameEntry{Name: obj.Name(), IDHash: idHash})

	tn, ok := obj.(*types.TypeName)
	if !ok {
		return
	}
	named, ok := tn.Type().(*types.Named)
	if !ok {
		return
	}
	if types.IsInterface(named) {
		registerInterfaceMethodSet(idx, pkgHash, idHash, named, enc, fset)
		return
	}
	registerMethodSet(idx, pkgHash, idHash, named, enc, fset)
}

// u32pos converts a go/token.Position field (Line, Column) — always
// non-negative and never remotely close to 4 GiB for a valid position —
// to uint32, clamping to 0 instead of wrapping around if it is somehow
// out of range.
func u32pos(n int) uint32 {
	if n < 0 {
		return 0
	}
	if n > math.MaxUint32 {
		return 0
	}
	return uint32(n)
}

// addRefs adds one store ref per outgoing identifier and selector-field/method
// use recorded in info, plus a matching [store.PostingEntry] for the reverse
// reference index (see extractFacts's doc): storedFiles is fileIdx's
// reverse mapping (index -> path, in the same relative/absolute form the
// facts blob's own file table stores — see Options.RelativePaths), needed
// because a posting is stored independently of any one package's facts
// blob and so cannot resolve a bare FileIdx back to a path itself the way
// [store.View.FileAt] does.
func addRefs(fset *token.FileSet, info *types.Info, fileIdx map[string]uint32, storedFiles []string, enc *typecheck.PathEncoder, b *store.Builder, idx *store.PackageIndexEntries) {
	for id, obj := range info.Uses {
		addRef(fset, fileIdx, storedFiles, enc, b, idx, fset.Position(id.Pos()), fset.Position(id.End()), obj)
	}
	for sel, selection := range info.Selections {
		addRef(fset, fileIdx, storedFiles, enc, b, idx, fset.Position(sel.Sel.Pos()), fset.Position(sel.Sel.End()), selection.Obj())
	}
}

func addRef(fset *token.FileSet, fileIdx map[string]uint32, storedFiles []string, enc *typecheck.PathEncoder, b *store.Builder, idx *store.PackageIndexEntries, pos, end token.Position, obj types.Object) {
	if obj == nil || isSkippedObject(obj) {
		return
	}
	fi, ok := fileIdx[pos.Filename]
	if !ok {
		return
	}
	// The posting goes to the package of the object named, which is not
	// obj's for a member reached through another package's type.
	obj = canonicalMember(obj, enc, fset)
	sid := symbolID(obj, enc, fset)
	idHash := store.Hash(sid)
	line, col, endCol := u32pos(pos.Line), u32pos(pos.Column), u32pos(end.Column)
	toPkgHash := store.Hash(check.ImportPath(obj.Pkg().Path()))
	b.AddRef(store.RefInput{
		FileIdx:        fi,
		Line:           line,
		Col:            col,
		EndCol:         endCol,
		ToSymbolIDHash: idHash,
		ToPkgHash:      toPkgHash,
	})
	idx.SymStrs = append(idx.SymStrs, store.SymStrEntry{IDHash: idHash, SymbolID: sid})
	idx.Postings = append(idx.Postings, store.PostingEntry{
		TargetPkgHash: toPkgHash,
		TargetIDHash:  idHash,
		File:          storedFiles[fi],
		Line:          line,
		Col:           col,
		EndCol:        endCol,
	})
}

// registerMethodSet records every method in named's pointer method set (a
// superset of its value method set) under idx's method index, keyed by
// method name, so implementation queries can find named as a candidate
// receiver type via a name-based first pass. Alongside the receiver type's
// own identity (typeIDHash), each entry also records the method's own
// SymbolID (via methodEntrySelf) and a canonical signature fingerprint (via
// MethodFingerprint) — see [store.MethodEntry]'s doc — letting
// internal/xref confirm interface satisfaction and resolve the method's own
// declaration for a candidate whose export data is unreachable there (the
// dominant case for an unexported type: export data only ever carries
// exported package-scope objects, so a candidate like this used to be
// silently dropped by the old decode-then-types.Implements confirmation no
// matter how genuinely it implemented the interface).
func registerMethodSet(idx *store.PackageIndexEntries, pkgHash, typeIDHash uint64, named *types.Named, enc *typecheck.PathEncoder, fset *token.FileSet) {
	ms := types.NewMethodSet(types.NewPointer(named))
	for i := 0; i < ms.Len(); i++ {
		fn, ok := ms.At(i).Obj().(*types.Func)
		if !ok {
			continue
		}
		addMethod(idx, pkgHash, typeIDHash, fn, enc, fset)
	}
}

// addMethod records fn as a method of the type identified by (pkgHash,
// typeIDHash). The SymbolID of one promoted from another package is recorded
// too: that package may be a dependency, whose facts nothing else records and
// whose method internal/xref then finds by name. So is the signature's text,
// under its fingerprint: matching one that mentions type parameters needs
// both sides'.
func addMethod(idx *store.PackageIndexEntries, pkgHash, typeIDHash uint64, fn *types.Func, enc *typecheck.PathEncoder, fset *token.FileSet) {
	e, sid := methodEntrySelf(pkgHash, typeIDHash, fn, enc, fset)
	if sig, ok := fn.Type().(*types.Signature); ok {
		text := CanonicalSignature(sig)
		e.Fingerprint = sigmatch.Fingerprint(text)
		idx.SymStrs = append(idx.SymStrs, store.SymStrEntry{IDHash: e.Fingerprint, SymbolID: text})
	}
	idx.Methods = append(idx.Methods, store.MethodSymbolEntry{Name: fn.Name(), Entry: e})
	if sid != "" && e.MethodPkgHash != pkgHash {
		idx.SymStrs = append(idx.SymStrs, store.SymStrEntry{IDHash: e.MethodIDHash, SymbolID: sid})
	}
}

// registerInterfaceMethodSet records every method named declares directly
// (not those promoted from embedded interfaces beyond what NumMethods/Method
// already flatten) under idx's method index, alongside registerMethodSet's
// concrete-type entries. An implementation query distinguishes the two by
// looking up each candidate's [store.Symbol.Kind]: this lets both directions
// of an implementation query (interface -> implementers, concrete type ->
// interfaces it satisfies) share the same name-based first pass. See
// registerMethodSet's doc for what each entry records.
func registerInterfaceMethodSet(idx *store.PackageIndexEntries, pkgHash, typeIDHash uint64, named *types.Named, enc *typecheck.PathEncoder, fset *token.FileSet) {
	iface, ok := named.Underlying().(*types.Interface)
	if !ok {
		return
	}
	for i := 0; i < iface.NumMethods(); i++ {
		addMethod(idx, pkgHash, typeIDHash, iface.Method(i), enc, fset)
	}
}

// methodEntrySelf builds one store.MethodEntry for fn, a method belonging
// to the type identified by (pkgHash, typeIDHash): fn's own SymbolID (the
// same deterministic computation addDef uses for fn's own definition,
// applied here too since a method is itself a definition info.Defs walks
// separately — see symbolID's doc for why this always lands on the same
// IDHash addDef already recorded for fn). It also returns that SymbolID,
// empty if fn has no package.
//
// fn.Pkg() is nil for a method belonging to the predeclared universe scope
// (concretely: error's Error method, reached whenever an indexed interface
// or struct embeds the builtin error — extremely common, e.g. `interface {
// error; Code() int }`). Such a method has no declaring package and can
// never itself be a workspace jump target, so MethodPkgHash/MethodIDHash
// are left at their zero sentinel instead of deriving them from fn (which
// would otherwise panic on fn.Pkg().Path()): internal/xref's
// methodEntriesOfKind re-resolves every entry's self-symbol before trusting
// it and silently drops one that does not resolve, which is exactly the
// "degraded but non-crashing" outcome wanted here. The method's Name is
// still recorded by the caller under idx.Methods regardless, so the
// candidate-intersection first pass (finding implementers of an
// error-embedding interface) is unaffected — see registerMethodSet/
// registerInterfaceMethodSet's callers. The fingerprint addMethod adds is
// unaffected too: it is computed from fn's signature alone (no package
// involved for Error() string) and remains valid for confirming a real
// implementer.
func methodEntrySelf(pkgHash, typeIDHash uint64, fn *types.Func, enc *typecheck.PathEncoder, fset *token.FileSet) (e store.MethodEntry, sid string) {
	e = store.MethodEntry{
		PkgHash:          pkgHash,
		TypeSymbolIDHash: typeIDHash,
	}
	if pkg := fn.Pkg(); pkg != nil {
		sid = symbolID(fn, enc, fset)
		e.MethodPkgHash = store.Hash(check.ImportPath(pkg.Path()))
		e.MethodIDHash = store.Hash(sid)
	}
	return e, sid
}

// fingerprintQualifier renders every package — including a signature's own
// home package — by its full import path, unlike qualifier's local-package
// blanking. MethodFingerprint needs this: two independently type-checked
// renderings of the very same method signature (once from the type that
// declares it, once from an interface elsewhere referencing the same named
// types) must produce identical text, which only holds if the qualifier
// never special-cases "whichever package happens to be current".
func fingerprintQualifier(p *types.Package) string {
	return p.Path()
}

// MethodFingerprint returns the [store.MethodEntry.Fingerprint] of sig: equal
// for the signatures Go considers identical when comparing method sets, and
// marked when sig mentions type parameters (see [sigmatch.Generic]).
func MethodFingerprint(sig *types.Signature) uint64 {
	return sigmatch.Fingerprint(CanonicalSignature(sig))
}

// isSkippedObject reports whether obj denotes something facts extraction
// has no use for: an import name, a predeclared identifier, or an object
// with no home package (predeclared error/any/nil and similar).
func isSkippedObject(obj types.Object) bool {
	switch obj.(type) {
	case *types.PkgName, *types.Builtin, *types.Nil:
		return true
	}
	return obj.Pkg() == nil
}

// symbolID returns the canonical SymbolID string for obj: its defining
// package's import path plus an objectpath (stable across separately
// type-checked copies of the same package, so a reference computed while
// checking one package matches the SymbolID computed while checking obj's
// defining package). Objects unreachable from their package scope (e.g.
// function-local variables) fall back to a position-based path.
//
// A field or interface method is first replaced by
// [typecheck.PathEncoder.CanonicalField]'s or
// [typecheck.PathEncoder.CanonicalMethod]'s answer, without which one member
// could get the paths of two types defined one from the other.
//
// obj is normalized through [depcheck.OriginObject] first: a field or
// method reached through an INSTANTIATED generic type (e.g.
// connect.Request[T].Msg, or a method call on Box[Concrete]) is a
// synthetic *types.Var/*types.Func go/types creates for that
// instantiation, not identity-equal to its origin declaration — and
// objectpath.Encoder.For, which only ever walks origin declarations
// reachable from package scope, cannot encode a path for it, so without
// this normalization addRef's call here would silently fall back to the
// position-based path below while addDef's call for the very same
// field/method's own declaration succeeds via the origin's objectpath —
// two different SymbolID strings, hence two different IDHashes, for what
// is unambiguously the same symbol. That mismatch made every reference
// through an instantiated generic type invisible to References/Rename: the
// posting was written under the wrong IDHash and so never matched the
// declaration's own SymbolID lookup. See OriginObject's own doc for why
// this call is a no-op for every other kind of object (the overwhelming
// common case).
func symbolID(obj types.Object, enc *typecheck.PathEncoder, fset *token.FileSet) string {
	obj = canonicalMember(obj, enc, fset)
	// A check of unsaved content names an external test package its own way.
	pkgPath := check.ImportPath(obj.Pkg().Path())
	var id string
	if path, err := enc.For(obj); err == nil {
		id = store.BuildSymbolID(pkgPath, string(path))
	} else {
		pos := fset.Position(obj.Pos())
		id = store.BuildSymbolID(pkgPath, fmt.Sprintf("%s:%d:%d", pos.Filename, pos.Line, pos.Column))
	}
	if renamed, ok := enc.Renamed[id]; ok {
		return renamed
	}
	return id
}

// canonicalMember returns the object symbolID names for obj.
func canonicalMember(obj types.Object, enc *typecheck.PathEncoder, fset *token.FileSet) types.Object {
	switch o := depcheck.OriginObject(obj).(type) {
	case *types.Var:
		if o.IsField() {
			return enc.CanonicalField(o, fset)
		}
		return o
	case *types.Func:
		return enc.CanonicalMethod(o, fset)
	default:
		return o
	}
}

// ObjectSymbolID returns the SymbolID the facts index records for obj, which
// must belong to a package: the identity under which a reference to it from
// any package is posted. fset resolves the position of an object that
// objectpath cannot name.
func ObjectSymbolID(obj types.Object, fset *token.FileSet) string {
	return symbolID(obj, new(typecheck.PathEncoder), fset)
}

// classify maps a types.Object to its store Kind byte plus flags.
func classify(obj types.Object) (kind, flags uint8) {
	if obj.Exported() {
		flags |= FlagExported
	}
	switch o := obj.(type) {
	case *types.Func:
		if o.Signature().Recv() != nil {
			return KindMethod, flags
		}
		return KindFunc, flags
	case *types.TypeName:
		if types.IsInterface(o.Type()) {
			return KindInterface, flags
		}
		return KindType, flags
	case *types.Var:
		if o.IsField() {
			return KindField, flags
		}
		return KindVar, flags
	case *types.Const:
		return KindConst, flags
	default:
		return KindVar, flags
	}
}

// qualifier returns a types.Qualifier that renders identifiers from pkg
// unqualified and every other package by its short name, for
// [store.SymbolInput.Sig].
func qualifier(pkg *types.Package) types.Qualifier {
	return func(p *types.Package) string {
		if p == pkg {
			return ""
		}
		return p.Name()
	}
}

// collectDocsInto records, for every identifier in f that declares a
// documented func, type, var/const, struct field, or interface method, the
// Doc.Text() of its associated comment.
func collectDocsInto(f *ast.File, docs map[*ast.Ident]string) {
	ast.Inspect(f, func(n ast.Node) bool {
		switch d := n.(type) {
		case *ast.FuncDecl:
			recordDoc(docs, d.Doc, identSlice(d.Name))
		case *ast.GenDecl:
			collectGenDeclDocs(d, docs)
		case *ast.Field:
			recordDoc(docs, d.Doc, d.Names)
		}
		return true
	})
}

// collectGenDeclDocs handles type/var/const declarations: a spec's own Doc
// takes priority, falling back to the declaration's Doc when it is the only
// spec in the group (the non-parenthesized `type T ...` / `var x ...` case).
func collectGenDeclDocs(d *ast.GenDecl, docs map[*ast.Ident]string) {
	single := len(d.Specs) == 1
	for _, spec := range d.Specs {
		switch s := spec.(type) {
		case *ast.TypeSpec:
			recordDoc(docs, specDoc(s.Doc, d.Doc, single), identSlice(s.Name))
		case *ast.ValueSpec:
			recordDoc(docs, specDoc(s.Doc, d.Doc, single), s.Names)
		}
	}
}

func specDoc(own, parent *ast.CommentGroup, singleSpec bool) *ast.CommentGroup {
	if own != nil || !singleSpec {
		return own
	}
	return parent
}

func recordDoc(docs map[*ast.Ident]string, doc *ast.CommentGroup, names []*ast.Ident) {
	if doc == nil {
		return
	}
	text := doc.Text()
	for _, name := range names {
		if name != nil {
			docs[name] = text
		}
	}
}

func identSlice(id *ast.Ident) []*ast.Ident {
	if id == nil {
		return nil
	}
	return []*ast.Ident{id}
}
