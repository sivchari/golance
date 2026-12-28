package index

// This file decides whether what the index recorded of a package still names
// what a check of it would name, after packages it depends on came to declare
// otherwise. The references a record holds are what its check read of them: it
// stands if none of those declarations differ.

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"iter"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/store"
)

// DeclDiff is how a package's declarations differ from those of the export data
// recorded of it.
type DeclDiff struct {
	path string
	// names holds what the export data declares.
	names map[string]recordedDecl
}

type recordedDecl struct {
	differs  bool // or is gone
	mentions []declName
}

type declName struct{ pkg, name string }

// CompareDeclarations compares pkg with saved, the export data recorded of it.
// A name saved lacks is no difference: nothing recorded against saved refers to
// it.
func CompareDeclarations(savedFset *token.FileSet, saved *types.Package, fset *token.FileSet, pkg *types.Package) *DeclDiff {
	d := &DeclDiff{path: pkg.Path(), names: make(map[string]recordedDecl)}
	for _, name := range saved.Scope().Names() {
		was, mentions := describe(savedFset, saved.Scope().Lookup(name))
		var is string
		if obj := pkg.Scope().Lookup(name); obj != nil {
			is, _ = describe(fset, obj)
		}
		d.names[name] = recordedDecl{differs: is != was || saved.Name() != pkg.Name(), mentions: mentions}
	}
	return d
}

// describe returns what obj declares to the packages importing it, apart from
// positions, and the declared types that mentions.
func describe(fset *token.FileSet, obj types.Object) (string, []declName) {
	var (
		b        strings.Builder
		mentions []declName
	)
	write := func(label string, t types.Type) {
		b.WriteString(label + " " + types.TypeString(t, nil) + "\n")
		mentioned(t, &mentions)
	}
	switch obj := obj.(type) {
	case *types.Const:
		write("const "+obj.Val().ExactString(), obj.Type())
	case *types.TypeName:
		if alias, ok := obj.Type().(*types.Alias); ok && obj.IsAlias() {
			for p := range alias.TypeParams().TypeParams() {
				write(p.Obj().Name(), p.Constraint())
			}
			write("=", alias.Rhs())
			break
		}
		named, ok := obj.Type().(*types.Named)
		if !ok || obj.IsAlias() {
			write("=", obj.Type())
			break
		}
		for p := range named.TypeParams().TypeParams() {
			write(p.Obj().Name(), p.Constraint())
		}
		write("type", named.Underlying())
		methods := slices.SortedFunc(named.Methods(), func(a, b *types.Func) int { return strings.Compare(a.Id(), b.Id()) })
		for _, m := range methods {
			// Export data of a package leaves out its test files.
			if strings.HasSuffix(fset.Position(m.Pos()).Filename, "_test.go") {
				continue
			}
			write(m.Id(), m.Signature().Recv().Type())
			write(m.Id(), m.Type())
		}
	case *types.Func:
		write("func", obj.Type())
	default:
		write("var", obj.Type())
	}
	return b.String(), mentions
}

// declaredType is a *types.Named or a *types.Alias.
type declaredType interface {
	Obj() *types.TypeName
	TypeArgs() *types.TypeList
}

// mentioned appends to names the declared types written in t.
func mentioned(t types.Type, names *[]declName) {
	if d, ok := t.(declaredType); ok {
		if obj := d.Obj(); obj.Pkg() != nil {
			*names = append(*names, declName{obj.Pkg().Path(), obj.Name()})
		}
		for arg := range d.TypeArgs().Types() {
			mentioned(arg, names)
		}
		return
	}
	switch t := t.(type) {
	case *types.Map:
		mentioned(t.Key(), names)
		mentioned(t.Elem(), names)
	case interface{ Elem() types.Type }:
		mentioned(t.Elem(), names)
	case *types.Signature:
		for p := range t.TypeParams().TypeParams() {
			mentioned(p.Constraint(), names)
		}
		mentioned(t.Params(), names)
		mentioned(t.Results(), names)
	case *types.Tuple:
		mentionedIn(t.Variables(), names)
	case *types.Struct:
		mentionedIn(t.Fields(), names)
	case *types.Interface:
		mentionedIn(t.ExplicitMethods(), names)
		for e := range t.EmbeddedTypes() {
			mentioned(e, names)
		}
	case *types.Union:
		mentionedIn(t.Terms(), names)
	}
}

// mentionedIn appends to names what mentioned finds in the types of typed:
// variables, methods or union terms.
func mentionedIn[T interface{ Type() types.Type }](typed iter.Seq[T], names *[]declName) {
	for x := range typed {
		mentioned(x.Type(), names)
	}
}

// Records answers, for packages depending on ones that came to declare
// otherwise, whether their records still stand. It is not safe for concurrent
// use.
type Records struct {
	snap *graph.Snapshot
	db   *store.DB
	cas  *store.CAS

	changed map[uint64]*DeclDiff // by package hash
	byPath  map[string]*DeclDiff
	tainted map[declName]bool // declared otherwise, itself or what it mentions
	units   map[uint64]string // those depending on a changed package, by hash
	read    map[string]record // the records read, by unit
	named   map[uint64]bool   // whether a symbol of a changed package is tainted
}

// NewRecords checks saved records against diffs. Scope contains the changed
// packages and their transitive importers, as returned by [graph.Snapshot.ClosureUnits].
func NewRecords(snap *graph.Snapshot, db *store.DB, cas *store.CAS, diffs []*DeclDiff, scope []string) *Records {
	r := &Records{
		snap: snap, db: db, cas: cas,
		changed: make(map[uint64]*DeclDiff), byPath: make(map[string]*DeclDiff),
		tainted: make(map[declName]bool), units: make(map[uint64]string, len(scope)),
		read: make(map[string]record), named: make(map[uint64]bool),
	}
	for _, d := range diffs {
		r.changed[store.Hash(d.path)], r.byPath[d.path] = d, d
	}
	for _, unit := range scope {
		r.units[store.Hash(unit)] = unit
	}
	for more := true; more; {
		more = false
		for _, d := range diffs {
			for name, decl := range d.names {
				n := declName{d.path, name}
				if !r.tainted[n] && (decl.differs || slices.ContainsFunc(decl.mentions, r.taints)) {
					r.tainted[n], more = true, true
				}
			}
		}
	}
	return r
}

// taints reports whether n, of a changed package, is declared otherwise than
// recorded. One its export data does not declare cannot be told apart.
func (r *Records) taints(n declName) bool {
	d, ok := r.byPath[n.pkg]
	if !ok {
		return false
	}
	_, recorded := d.names[n.name]
	return !recorded || r.tainted[n]
}

// Stand reports whether the record of unit, whose own content is what was
// recorded, answers for it: it imports no changed package into a file scope,
// where a new name could conflict, and neither it nor a record it reads through
// was made with errors or refers to a declaration that differs.
func (r *Records) Stand(ctx context.Context, unit string) bool {
	if r.dotImportsChanged(unit) {
		return false
	}
	// Test files can make units refer to each other.
	seen := map[string]bool{unit: true}
	for queue := []string{unit}; len(queue) > 0; queue = queue[1:] {
		read, ok := r.read[queue[0]]
		if !ok {
			read = r.readRecord(ctx, queue[0])
			r.read[queue[0]] = read
		}
		if !read.stands {
			return false
		}
		for _, dep := range read.through {
			if !seen[dep] {
				seen[dep] = true
				queue = append(queue, dep)
			}
		}
	}
	return true
}

// record is what one unit's record says of itself.
type record struct {
	stands  bool     // checked without errors, referring to nothing tainted
	through []string // the units it refers to that depend on a changed package
}

// readRecord reads the record of unit. One that cannot be read does not stand.
func (r *Records) readRecord(ctx context.Context, unit string) record {
	if report, err := r.db.Report(store.Hash(unit)); err != nil || report != nil {
		return record{}
	}
	pointer, err := r.db.GetUnit(ctx, store.Hash(unit))
	if err != nil {
		return record{}
	}
	blob, ok, err := r.cas.Get(ctx, pointer.BlobKey)
	if err != nil || !ok {
		return record{}
	}
	decoded, err := store.DecodeUnitBlob(blob)
	if err != nil {
		return record{}
	}
	facts, err := store.NewView(decoded.Facts)
	if err != nil {
		return record{}
	}
	through := make(map[string]bool)
	for i := range facts.RefsCount() {
		ref, err := facts.RefAt(i)
		if err != nil {
			return record{}
		}
		to := ref.ToPkgHash()
		if _, changed := r.changed[to]; changed {
			if r.refersToTainted(ctx, ref.ToSymbolIDHash()) {
				return record{}
			}
		} else if dep, ok := r.units[to]; ok {
			through[dep] = true
		}
	}
	return record{stands: true, through: slices.Collect(maps.Keys(through))}
}

// refersToTainted reports whether the symbol hashing to id, of a changed
// package, is or belongs to a tainted declaration.
func (r *Records) refersToTainted(ctx context.Context, id uint64) bool {
	tainted, ok := r.named[id]
	if !ok {
		symbols, err := r.db.SymbolIDStrings(ctx, id)
		tainted = err != nil || len(symbols) == 0 || slices.ContainsFunc(symbols, func(symbol string) bool {
			pkg, path, _ := strings.Cut(symbol, "#")
			// An object path starts with the package-level name.
			top, _, _ := strings.Cut(path, ".")
			return r.taints(declName{pkg, top})
		})
		r.named[id] = tainted
	}
	return tainted
}

// dotImportsChanged reports whether a file of unit imports a changed package
// into its file scope, or that cannot be told.
func (r *Records) dotImportsChanged(unit string) bool {
	pkg, ok := r.snap.Package(unit)
	if !ok {
		return true
	}
	return slices.ContainsFunc(keyFiles(r.snap, pkg, testFilesInPackage(pkg, readFileDisk), readFileDisk), func(path string) bool {
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		return err != nil || slices.ContainsFunc(f.Imports, func(spec *ast.ImportSpec) bool {
			// The parser has checked that the path is a string literal.
			imported, _ := strconv.Unquote(spec.Path.Value)
			return spec.Name != nil && spec.Name.Name == "." && r.byPath[imported] != nil
		})
	})
}
