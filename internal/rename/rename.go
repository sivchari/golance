// Package rename computes a rename of an identifier across a workspace and
// refuses any it cannot show to keep the workspace compiling.
//
// It type-checks the packages that can be affected from their current
// content, unsaved edits included, rather than answering from the facts
// index: a method rename depends on which types each of them assigns to
// which interfaces, and the result is checked by type-checking the edited
// files again.
package rename

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// ErrNoIdentifier is returned for a position naming nothing that can be
// renamed.
var ErrNoIdentifier = errors.New("rename: no renameable identifier")

// RefusalError is why a rename is refused.
type RefusalError struct {
	// Reason is fit to show to the user.
	Reason string
	// Dependency is the package declaring the identifier, if the rename is
	// refused because that package is not part of the workspace.
	Dependency string
}

// Error implements error.
func (e *RefusalError) Error() string { return "rename: " + e.Reason }

func refusef(format string, args ...any) error {
	return &RefusalError{Reason: fmt.Sprintf(format, args...)}
}

// Renameable reports why obj could not be renamed whatever the new name, as
// far as its declaration tells: a *RefusalError, or ErrNoIdentifier for what
// is never renamed. owned reports whether the package at an import path is
// part of the workspace.
//
// What depends on how obj is used is Analyze's to refuse.
func Renameable(obj types.Object, owned func(importPath string) bool) error {
	switch o := obj.(type) {
	case nil, *types.PkgName:
		return ErrNoIdentifier
	case *types.Builtin, *types.Nil:
		return refuseBuiltin(obj.Name())
	case *types.Label:
		return nil
	case *types.Func:
		if o.Signature().Recv() == nil {
			if err := checkFunc(o, obj.Name(), ""); err != nil {
				return err
			}
		}
	}
	if obj.Pkg() == nil {
		return refuseBuiltin(obj.Name())
	}
	if path := strings.TrimSuffix(obj.Pkg().Path(), "_test"); !owned(path) {
		return refuseOutside(obj.Name(), obj.Pkg().Path())
	}
	field, ok := obj.(*types.Var)
	if !ok || !field.Embedded() {
		return nil
	}
	named := embeddedType(field)
	if named == nil {
		return refuseEmbeddedBuiltin(obj.Name())
	}
	if path := named.Pkg().Path(); !owned(path) {
		return refuseOutside(obj.Name(), path)
	}
	return nil
}

func refuseBuiltin(name string) error { return refusef("cannot rename the builtin %s", name) }

func refuseEmbeddedBuiltin(name string) error {
	return refusef("cannot rename the embedded field %s: it is named after a builtin type", name)
}

// refuseOutside refuses to rename name, declared in a package that is not
// part of the workspace.
func refuseOutside(name, importPath string) error {
	return &RefusalError{
		Reason:     fmt.Sprintf("cannot rename %s: it is declared in %s, %s", name, importPath, outside(importPath)),
		Dependency: importPath,
	}
}

// embeddedType returns the declaration of the type the embedded field is
// named after, nil for a builtin one.
func embeddedType(field *types.Var) *types.TypeName {
	t := field.Type()
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := t.(interface{ Obj() *types.TypeName })
	if !ok || named.Obj().Pkg() == nil {
		return nil
	}
	return named.Obj()
}

// Position is a place in a file.
type Position struct {
	File   string
	Offset int // in bytes
}

// Edit replaces the bytes [Start, End) of a file.
type Edit struct {
	Start, End int
	NewText    string
}

// Analysis is what renaming an identifier takes within one workspace.
type Analysis struct {
	// Targets has a declaring identifier of every object renamed. Another
	// workspace sharing those files must rename them too.
	Targets []Position
	// Edits are the edits of each file, in order.
	Edits map[string][]Edit
	// Content is what each file's edits apply to.
	Content map[string][]byte

	src *Source
	ws  *workspace
	sel selection
	// member reports whether a method or field name changes, which method
	// sets, and so interfaces, depend on.
	member bool
	// quietly is set for a quiet rename.
	quietly bool
	// roots are the packages declaring what the seeds name.
	roots []string
	// elsewhere, if set, is what the packages not type-checked say of the
	// renamed object.
	elsewhere    *importers
	seedPackages map[string]bool
	paths        map[string]bool
	// prog and index are of the analyzed program, until before is taken from
	// it.
	prog      *program
	index     *index
	before    baseline
	old, next string
}

// Analyze computes the rename to newName of the identifiers at seeds, which
// share a name.
//
// It returns ErrNoIdentifier if the first seed is not on an identifier that
// can be renamed, and a *RefusalError if renaming it would not be safe.
func Analyze(ctx context.Context, src *Source, seeds []Position, newName string) (*Analysis, error) {
	if len(seeds) == 0 {
		return nil, ErrNoIdentifier
	}
	a := &Analysis{src: src, next: newName, ws: scan(src)}
	seedPackages := make(map[string]bool)
	for i, seed := range seeds {
		p, name, err := a.identifier(seed)
		if err != nil {
			return nil, err
		}
		if i == 0 {
			a.old = name
		} else if name != a.old {
			return nil, refusef("%q and %q would have to be renamed together", a.old, name)
		}
		seedPackages[p.path] = true
	}
	if err := checkName(a.old, newName); err != nil {
		return nil, err
	}
	if err := a.selectScope(ctx, seeds, seedPackages); err != nil {
		return nil, err
	}
	if err := a.widen(ctx, seeds); err != nil {
		return nil, err
	}
	if err := a.release(); err != nil {
		return nil, err
	}
	return a, nil
}

func checkName(old, next string) error {
	switch {
	case next == old:
		return refusef("the new name is the same as the old name")
	case !token.IsIdentifier(next) || next == "_":
		return refusef("cannot rename to %q: not a valid identifier", next)
	}
	return nil
}

// identifier returns the package of seed's file and the name at seed.
func (a *Analysis) identifier(seed Position) (*dirPackage, string, error) {
	p := a.ws.packageIn(filepath.Dir(seed.File))
	if p == nil {
		return nil, "", refusef("cannot rename in %s: it is not a package of the workspace", filepath.Dir(seed.File))
	}
	for _, f := range p.files {
		if f.path != seed.File {
			continue
		}
		file := a.ws.parses.parse(f).file
		if file == nil {
			break
		}
		if id := identAtOffset(a.ws.parses.fset, file, seed.Offset); id != nil && id.Name != "_" && id != file.Name {
			return p, id.Name, nil
		}
	}
	return nil, "", ErrNoIdentifier
}

// identAtOffset returns the identifier containing offset, or ending at it if
// none contains it.
func identAtOffset(fset *token.FileSet, file *ast.File, offset int) *ast.Ident {
	var found, touching *ast.Ident
	ast.Inspect(file, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		switch start := fset.PositionFor(id.Pos(), false).Offset; {
		case start <= offset && offset < start+len(id.Name):
			found = id
		case offset == start+len(id.Name):
			touching = id
		}
		return true
	})
	if found == nil {
		return touching
	}
	return found
}

// seedRefs returns how each unit of prog resolves the identifiers at seeds.
func seedRefs(x *index, seeds []Position, name string) []ref {
	files := make([]string, 0, len(seeds))
	for _, seed := range seeds {
		files = append(files, seed.File)
	}
	var out []ref
	for _, u := range x.p.units {
		x.refs(u, []string{name}, func(r ref) {
			start := x.p.fset.PositionFor(r.ident.Pos(), false).Offset
			for _, s := range seeds {
				if s.File == r.file && start <= s.Offset && s.Offset <= start+len(name) {
					out = append(out, r)
					break
				}
			}
		}, files...)
	}
	return out
}

// selectScope resolves the seeds within their own packages and sets which
// packages a rename of them starts from and which units it examines.
func (a *Analysis) selectScope(ctx context.Context, seeds []Position, seedPackages map[string]bool) error {
	names := []string{a.old, a.next}
	var files []string
	for _, s := range seeds {
		files = append(files, s.File)
	}
	sel := selection{only: true, names: names, files: files, whole: map[string]bool{}}
	prog, err := load(ctx, a.src, a.ws, seedPackages, &sel)
	if err != nil {
		return err
	}
	found, err := a.scopeOf(prog, seeds)
	if err != nil {
		return err
	}
	a.member, a.seedPackages = found.member, seedPackages
	a.roots = slices.Compact(slices.Sorted(slices.Values(found.packages)))
	// own is set if no other package can refer to the objects or rely on them.
	var own bool
	if found.member {
		own = a.confined(a.roots)
	} else {
		own = !found.shared || found.testOnly
	}
	switch {
	case own:
		a.sel = selectionFor(found, names, files)
		a.paths = maps.Clone(seedPackages)
		for _, root := range a.roots {
			a.paths[root] = true
		}
	case found.member && found.narrowable() && a.quiet(a.roots, found.field):
		a.quietly = true
		a.readQuietly()
	case found.member:
		a.checkDependents()
	default:
		a.readImporters()
	}
	return nil
}

// checkDependents selects every package depending on a root, to be
// type-checked.
func (a *Analysis) checkDependents() {
	a.elsewhere = nil
	a.quietly = false
	a.sel = selection{all: true, names: []string{a.old, a.next}}
	a.paths = maps.Clone(a.seedPackages)
	for _, root := range a.roots {
		maps.Copy(a.paths, a.ws.closure(root))
	}
}

// readImporters selects the packages a rename of an exported package-level
// object type-checks, and reads from syntax what the others that import its
// package say of it.
func (a *Analysis) readImporters() {
	if len(a.roots) != 1 {
		a.checkDependents()
		return
	}
	found := a.importersOf(a.roots[0])
	if found.embeds {
		// The field takes the new name too, and with it what the embedding
		// type promotes.
		a.member = true
		a.checkDependents()
		return
	}
	a.elsewhere = found
	paths := maps.Clone(found.check)
	maps.Copy(paths, a.seedPackages)
	paths[a.roots[0]] = true
	whole := maps.Clone(paths)
	a.paths = a.ws.withIntermediates(paths, a.roots)
	a.sel = selection{names: []string{a.old, a.next}, whole: whole}
}

// selectionFor returns the units a rename of the unshared object found
// examines, files being those holding the seeds.
func selectionFor(found scope, names, files []string) selection {
	out := selection{only: true, names: names, receiverOf: found.receiverOf, whole: map[string]bool{}}
	if found.local {
		out.files = files
	}
	return out
}

// scopeOf combines the scopes of every resolution of the seeds in prog.
func (a *Analysis) scopeOf(prog *program, seeds []Position) (scope, error) {
	x := newIndex(prog)
	refs := seedRefs(x, seeds, a.old)
	if len(refs) == 0 {
		return scope{}, ErrNoIdentifier
	}
	out := scope{local: true, testOnly: true, method: true, field: true}
	for i := range refs {
		found, err := a.classify(x, &refs[i])
		if err != nil {
			// A unit with errors may not resolve the identifier at all.
			if broken := unitErrors(prog.units); broken != nil {
				return scope{}, broken
			}
			return scope{}, err
		}
		out.packages = append(out.packages, found.packages...)
		out.shared = out.shared || found.shared
		out.member = out.member || found.member
		out.local = out.local && found.local
		out.testOnly = out.testOnly && found.testOnly
		out.method = out.method && found.method
		out.field = out.field && found.field
		out.receiverOf = cmp.Or(out.receiverOf, found.receiverOf)
	}
	return out, nil
}

// scope is where one resolution of the seed can be used.
type scope struct {
	packages              []string // declaring the objects
	shared, member, local bool
	// testOnly reports whether a test file declares the object: no other
	// package can name it, though the package's own path may declare
	// another of the same name.
	testOnly bool
	// method reports whether the object is a method of a concrete type, and
	// field whether it is a struct field that no type names.
	method, field bool
	// receiverOf is the type of the method whose receiver the seed declares.
	// Such a name is shared with the type's other receivers, so that it is
	// not local to a file.
	receiverOf string
}

// narrowable reports whether the member is one a quiet rename can be of.
func (s scope) narrowable() bool { return s.method || s.field }

func (a *Analysis) classify(x *index, r *ref) (scope, error) {
	own := func() scope { return scope{packages: []string{r.unit.pkg.path}} }
	obj := r.obj
	if obj == nil {
		if r.key.source() {
			s := own()
			s.local = true // a type switch's symbolic variable
			return s, nil
		}
		return scope{}, ErrNoIdentifier
	}
	switch obj.(type) {
	case *types.PkgName:
		return scope{}, ErrNoIdentifier
	case *types.Builtin, *types.Nil:
		return scope{}, refuseBuiltin(a.old)
	case *types.Label:
		s := own()
		s.local = true
		return s, nil
	}
	if obj.Pkg() == nil {
		return scope{}, refuseBuiltin(a.old)
	}
	s, err := a.classifyDeclared(x, obj)
	// As coupleReceivers: only a declaration takes the other receivers along.
	if v, ok := r.declares.(*types.Var); ok && v.Kind() == types.RecvVar && err == nil {
		if typ := receiverType(v); typ != nil {
			s.local, s.receiverOf = false, typ.Name()
		}
	}
	return s, err
}

// classifyDeclared classifies an object some package declares.
func (a *Analysis) classifyDeclared(x *index, obj types.Object) (scope, error) {
	declared, err := a.declaringPackage(x, obj)
	if err != nil {
		return scope{}, err
	}
	s := scope{packages: []string{declared}}
	switch o := obj.(type) {
	case *types.Func:
		if o.Signature().Recv() != nil {
			s.member = true
			_, abstract := interfaceMethod(o)
			s.method = !abstract
			return s, nil
		}
		if err := checkFunc(o, a.old, a.next); err != nil {
			return scope{}, err
		}
	case *types.Var:
		if o.IsField() {
			s.member, s.field = true, !o.Embedded()
			if o.Embedded() {
				typePackage, err := a.embeddedTypePackage(x, o)
				if err != nil {
					return scope{}, err
				}
				s.packages = append(s.packages, typePackage)
			}
			return s, nil
		}
	}
	if obj.Parent() != nil && obj.Parent() == obj.Pkg().Scope() {
		// Only a directory's own tests can import a main package, and they
		// are examined with it. A generator's main is not what the importers
		// of its directory see.
		s.shared = obj.Pkg().Name() != mainName && (token.IsExported(a.old) || token.IsExported(a.next))
		// An object not checked from source here comes from export data,
		// which has no test files.
		s.testOnly = x.p.own[obj.Pkg()] && strings.HasSuffix(x.p.fset.PositionFor(obj.Pos(), false).Filename, "_test.go")
		return s, nil
	}
	s.local = true
	return s, nil
}

// embeddedTypePackage returns the package declaring the type the embedded
// field is named after.
func (a *Analysis) embeddedTypePackage(x *index, field *types.Var) (string, error) {
	named := embeddedType(field)
	if named == nil {
		return "", refuseEmbeddedBuiltin(a.old)
	}
	return a.declaringPackage(x, named)
}

// declaringPackage returns the workspace package declaring obj.
func (a *Analysis) declaringPackage(x *index, obj types.Object) (string, error) {
	path := strings.TrimSuffix(obj.Pkg().Path(), "_test")
	if a.ws.owns(path) {
		return path, nil
	}
	if x.p.own[obj.Pkg()] {
		return obj.Pkg().Path(), nil
	}
	return "", refuseOutside(a.old, obj.Pkg().Path())
}

// outside describes a package that is not part of the workspace.
func outside(path string) string {
	if first, _, _ := strings.Cut(path, "/"); !strings.Contains(first, ".") {
		return "in the standard library"
	}
	return "a dependency"
}

// The names of the functions the runtime calls.
const (
	initName = "init"
	mainName = "main"
)

// checkFunc refuses to rename the function fn from old to next if either name
// makes the runtime call it. next is empty if not yet known.
func checkFunc(fn *types.Func, old, next string) error {
	main := fn.Pkg() != nil && fn.Pkg().Name() == mainName
	switch {
	case old == initName:
		return refusef("cannot rename func init")
	case old == mainName && main:
		return refusef("cannot rename func main of a command")
	case next == initName:
		return refusef("renaming %s to init would run it at program start instead of where it is called", old)
	case next == mainName && main:
		return refusef("renaming %s to main would make it the command's entry point", old)
	}
	return nil
}

// widen loads a.paths and follows the couplings of the seeds, loading more
// packages until none of them leads outside what is loaded.
func (a *Analysis) widen(ctx context.Context, seeds []Position) error {
	for {
		loaded, err := load(ctx, a.src, a.ws, a.paths, &a.sel)
		if err != nil {
			return err
		}
		prog, err := a.dropBrokenExcluded(loaded)
		if err != nil {
			return err
		}
		if err := unitErrors(prog.units); err != nil {
			return err
		}
		x := newIndex(prog)
		t, err := a.targets(x, seeds)
		if err != nil {
			return err
		}
		if t.embedded && !a.member {
			// As in readImporters.
			a.member = true
			a.checkDependents()
			continue
		}
		if len(t.missing) == 0 {
			a.prog, a.index = prog, x
			return a.collect(t.keys)
		}
		grown := false
		for _, path := range t.missing {
			for dependent := range a.ws.closure(path) {
				grown = grown || !a.paths[dependent]
				a.paths[dependent] = true
			}
		}
		if !grown {
			return refusef("cannot find every declaration that has to be renamed with %s (in %s)", a.old, strings.Join(t.missing, ", "))
		}
		if !a.sel.all {
			a.sel = selection{all: true, names: a.sel.names}
		}
		a.quietly = false
	}
}

// dropBrokenExcluded removes the excluded files' units that do not
// type-check, their dependencies being loaded for another configuration. It
// fails if the rename cannot do without one of them.
func (a *Analysis) dropBrokenExcluded(prog *program) (*program, error) {
	var broken error
	out := prog.restricted(func(u *unit) bool {
		if u.kind != unitExcluded || unitErrors([]*unit{u}) == nil {
			return true
		}
		if a.bears(u) && broken == nil {
			what := u.files[0].path + ", which build constraints exclude here"
			if u.variant {
				what = fmt.Sprintf("package %s as built for %s/%s", u.path, u.config.GOOS, u.config.GOARCH)
			}
			broken = refusef("cannot check %s: %v", what, firstError(u))
		}
		return false
	})
	return out, broken
}

// bears reports whether the excluded unit u can matter to the rename. Its
// files built here are checked as they are built, so only the excluded ones
// can add a reference or a clash, which takes spelling a name, unless the
// object can be relied on unnamed: then any file of u may tell of it. A member
// other packages see is taken to be so, whatever the workspace says, since
// what u imports is not loaded here to be searched.
func (a *Analysis) bears(u *unit) bool {
	// A variant has no excluded file: any of its files may hold a use that
	// only its configuration resolves.
	if u.variant || a.sel.whole == nil || a.member && (token.IsExported(a.old) || token.IsExported(a.next)) {
		return spelledIn(u.files, a.sel.names)
	}
	excluded := slices.DeleteFunc(slices.Clone(u.files), func(f *sourceFile) bool {
		return !f.excluded || len(a.sel.files) > 0 && !slices.Contains(a.sel.files, f.path)
	})
	names := a.sel.names
	// A file declares another receiver to rename by spelling the type.
	if a.sel.receiverOf != "" {
		names = []string{a.sel.receiverOf}
	}
	return spelledIn(excluded, names)
}

// firstError returns the first error of u that hides what an identifier
// means: imports that could not be resolved, a parse error, or a type error
// hardError returns.
func firstError(u *unit) error {
	if u.loadErr != nil {
		return u.loadErr
	}
	if u.parseErr != nil {
		return u.parseErr
	}
	return hardError(u.errs)
}

// hardError returns the first of errs other than an unused variable or import,
// and than one that can come from C.
func hardError(errs []types.Error) error {
	for _, e := range errs {
		if !e.Soft && !fromC(e) {
			return e
		}
	}
	return nil
}

func unitErrors(units []*unit) error {
	for _, u := range units {
		if err := firstError(u); err != nil {
			return refusef("package %s has errors, so its references could not be resolved and renaming is not safe: %v", u.path, err)
		}
	}
	return nil
}

// targets is the outcome of following the seeds' couplings.
type targets struct {
	keys     map[objectKey]bool
	missing  []string // workspace packages declaring targets, not yet loaded
	embedded bool     // an embedded field is among them
}

func (a *Analysis) targets(x *index, seeds []Position) (targets, error) {
	refs := seedRefs(x, seeds, a.old)
	if len(refs) == 0 {
		return targets{}, ErrNoIdentifier
	}
	// A quiet rename has no requirement to follow.
	l, err := x.links(a.old, a.member && !a.quietly)
	if err != nil {
		return targets{}, err
	}
	x.coupleReceivers(l, a.old, refs)
	var concrete, abstract bool
	for i := range refs {
		if fn, ok := refs[i].obj.(*types.Func); ok && fn.Signature().Recv() != nil {
			_, isInterface := interfaceMethod(fn)
			concrete = concrete || !isInterface
			abstract = abstract || isInterface
		}
	}
	// A concrete method seeded along with an interface method is one another
	// session reached from it, not the one asked for.
	concrete = concrete && !abstract
	c := &follower{a: a, x: x, links: l, concrete: concrete, keys: make(map[objectKey]bool), missing: make(map[string]bool)}
	for i := range refs {
		if err := c.follow(refs[i].key, nil); err != nil {
			return targets{}, err
		}
	}
	if !concrete && len(c.missing) == 0 {
		if err := c.implementations(); err != nil {
			return targets{}, err
		}
	}
	return targets{keys: c.keys, missing: sortedKeys(c.missing), embedded: c.embedded}, nil
}

// follower collects the declarations that must be renamed together.
type follower struct {
	a        *Analysis
	x        *index
	links    links
	concrete bool // the seed is a method of a concrete type
	keys     map[objectKey]bool
	missing  map[string]bool
	embedded bool
}

// follow adds k and what is coupled to it. via is the requirement that led
// to k, if one did.
func (c *follower) follow(k objectKey, via *constraint) error {
	if c.keys[k] {
		return nil
	}
	if !k.source() {
		path := k.pkg
		if c.a.ws.owns(path) {
			c.missing[path] = true
			return nil
		}
		return c.external(k, via)
	}
	c.keys[k] = true
	for _, e := range c.links[k] {
		c.embedded = c.embedded || e.field
		if e.via != nil && c.concrete {
			// An interface requires the method of this type: renaming it
			// alone would break that, and the interface was not asked for.
			return c.required(e.via)
		}
		if err := c.follow(e.to, e.via); err != nil {
			return err
		}
	}
	return nil
}

func (c *follower) external(k objectKey, via *constraint) error {
	path, where := k.pkg, "the universe scope"
	if path != "" {
		where = path + ", " + outside(path)
	}
	if via != nil {
		return refusef("%s would make %s no longer assignable to interface %s (declared in %s)",
			c.renaming(), types.TypeString(via.rhs, nil), interfaceName(via.required), where)
	}
	return refusef("cannot rename %s: it is declared in %s", c.a.old, where)
}

func (c *follower) required(via *constraint) error {
	name := interfaceName(via.required)
	message := fmt.Sprintf("%s would make %s no longer assignable to interface %s", c.renaming(), types.TypeString(via.rhs, nil), name)
	pkg := via.required.Pkg()
	switch {
	case pkg == nil:
	case c.a.ws.owns(strings.TrimSuffix(pkg.Path(), "_test")):
		message += fmt.Sprintf(" (rename %s.%s.%s if you intend to change both)", pkg.Path(), name, via.required.Name())
	default:
		message += fmt.Sprintf(" (declared in %s, %s)", pkg.Path(), outside(pkg.Path()))
	}
	return &RefusalError{Reason: message}
}

func (c *follower) renaming() string {
	return fmt.Sprintf("renaming %q to %q", c.a.old, c.a.next)
}

// interfaceName returns the name of the interface declaring method.
func interfaceName(method *types.Func) string {
	recv := method.Signature().Recv().Type()
	if named, ok := types.Unalias(recv).(*types.Named); ok {
		return named.Obj().Name()
	}
	return types.TypeString(recv, nil)
}

// implementations adds the methods of the types implementing a targeted
// interface method that no requirement shows: nothing assigns them to the
// interface, so no compile error would report them left behind. Only types of
// packages that can name the interface are considered, and a method another
// interface requires stays.
func (c *follower) implementations() error {
	objects := c.x.interfaceMethods(c.a.old)
	done := make(map[objectKey]bool)
	for changed := true; changed; {
		changed = false
		for _, k := range slices.SortedFunc(maps.Keys(c.keys), compareKeys) {
			method, ok := objects[k]
			if !ok || done[k] {
				continue
			}
			done[k], changed = true, true
			iface, _ := interfaceMethod(method)
			within := c.a.ws.closure(strings.TrimSuffix(method.Pkg().Path(), "_test"))
			for _, named := range c.x.p.namedTypes(within) {
				fn, ok := methodNamed(named, method)
				if !ok || !implements(iface, named) {
					continue
				}
				if m := c.x.key(fn); m.source() && !c.links.required(m) {
					if err := c.follow(m, nil); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// interfaceMethods returns the interface methods named name that the program
// declares.
func (x *index) interfaceMethods(name string) map[objectKey]*types.Func {
	out := make(map[objectKey]*types.Func)
	for _, u := range x.p.units {
		x.refs(u, []string{name}, func(r ref) {
			if fn, ok := r.declares.(*types.Func); ok {
				if _, isInterface := interfaceMethod(fn); isInterface {
					out[r.key] = fn
				}
			}
		})
	}
	return out
}

// renamed is every identifier denoting a target.
type renamed struct {
	uses    []ref
	edits   map[string]map[int]bool // by file, then offset
	targets map[objectKey]Position
	// declaredIn is the package path declaring each target.
	declaredIn map[objectKey]string
}

func (r *renamed) add(file string, offset int) {
	if r.edits[file] == nil {
		r.edits[file] = make(map[int]bool)
	}
	r.edits[file][offset] = true
}

// find returns the identifiers denoting one of keys and the doc comment
// mentions that go with the declarations among them.
func (a *Analysis) find(keys map[objectKey]bool) *renamed {
	out := &renamed{edits: make(map[string]map[int]bool), targets: make(map[objectKey]Position), declaredIn: make(map[objectKey]string)}
	offset := func(pos token.Pos) int { return a.prog.fset.PositionFor(pos, false).Offset }
	for _, u := range a.prog.units {
		asts := make(map[string]*ast.File, len(u.asts))
		for _, f := range u.asts {
			asts[a.prog.fset.PositionFor(f.Package, false).Filename] = f
		}
		a.index.refs(u, []string{a.old}, func(r ref) {
			if !keys[r.key] {
				return
			}
			out.add(r.file, offset(r.ident.Pos()))
			out.uses = append(out.uses, r)
			if r.declares == nil || a.index.key(r.declares) != r.key {
				return
			}
			out.declaredIn[r.key] = u.path
			out.targets[r.key] = Position{File: r.file, Offset: offset(r.ident.Pos())}
			for _, pos := range docMentions(a.prog.fset, asts[r.file], r.ident) {
				out.add(r.file, offset(pos))
			}
		})
	}
	return out
}

// collect computes the edits renaming every identifier that denotes one of
// keys.
func (a *Analysis) collect(keys map[objectKey]bool) error {
	found := a.find(keys)
	if err := a.ws.unnamedOutsideGo(a.old, a.prog.fset, a.prog.units, found); err != nil {
		return err
	}
	if err := a.typed(found); err != nil {
		return err
	}
	if err := a.staysVisible(found); err != nil {
		return err
	}
	a.Targets = a.Targets[:0]
	for _, k := range slices.SortedFunc(maps.Keys(found.targets), compareKeys) {
		a.Targets = append(a.Targets, found.targets[k])
	}
	a.Edits = make(map[string][]Edit, len(found.edits))
	a.Content = make(map[string][]byte)
	for _, u := range a.prog.units {
		for _, f := range u.files {
			a.Content[f.path] = f.data
		}
	}
	a.addElsewhere(found)
	for file, offsets := range found.edits {
		for _, offset := range slices.Sorted(maps.Keys(offsets)) {
			a.Edits[file] = append(a.Edits[file], Edit{Start: offset, End: offset + len(a.old), NewText: a.next})
		}
	}
	return nil
}

// addElsewhere adds the references of the packages only read.
func (a *Analysis) addElsewhere(found *renamed) {
	if a.elsewhere == nil {
		return
	}
	for file, offsets := range a.elsewhere.refs {
		if a.paths[a.ws.dirs[filepath.Dir(file)]] {
			continue // checked, so its references are found already
		}
		for _, offset := range offsets {
			found.add(file, offset)
		}
		a.Content[file] = a.elsewhere.data[file]
	}
}

// staysVisible refuses a new name that hides a target from a package using
// it.
func (a *Analysis) staysVisible(found *renamed) error {
	if !token.IsExported(a.old) || token.IsExported(a.next) {
		return nil
	}
	refuse := func(from string) error {
		return refusef("renaming %q to %q would make it unexported and break references from package %s", a.old, a.next, from)
	}
	for i := range found.uses {
		r := &found.uses[i]
		if path, ok := found.declaredIn[r.key]; ok && path != r.unit.path {
			return refuse(r.unit.path)
		}
	}
	if a.elsewhere != nil && a.elsewhere.from != "" {
		return refuse(a.elsewhere.from)
	}
	return nil
}

// unnamedOutsideGo refuses to rename what code the type checker does not see
// refers to by name: assembly, C or a linker directive. found is what is
// renamed from name, and units the files it was found in, parsed into fset.
func (w *workspace) unnamedOutsideGo(name string, fset *token.FileSet, units []*unit, found *renamed) error {
	if err := w.unnamedInAssembly(name, found); err != nil {
		return err
	}
	if err := w.unpulled(name, found); err != nil {
		return err
	}
	linkname := regexp.MustCompile(`(?m)^//go:linkname\s.*\b` + regexp.QuoteMeta(name) + `\b`)
	for _, u := range units {
		for _, f := range u.files {
			// Looking for the directive first is far cheaper than the
			// pattern.
			if bytes.Contains(f.data, []byte("//go:linkname")) && linkname.Match(f.data) {
				return refusef("cannot rename %s: %s refers to it in a //go:linkname directive", name, filepath.Base(f.path))
			}
		}
		for _, file := range u.asts {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Name.Name != name || u.info == nil {
					continue
				}
				pos := fset.PositionFor(fn.Name.Pos(), false)
				if !found.edits[pos.Filename][pos.Offset] {
					continue
				}
				switch {
				case fn.Body == nil:
					return refusef("cannot rename %s: it is implemented outside Go, which refers to it by name", name)
				case exportsToC(fn.Doc):
					return refusef("cannot rename %s: C code refers to it by the name it is exported under", name)
				}
			}
		}
	}
	return nil
}

// exportsToC reports whether doc has a cgo //export directive.
func exportsToC(doc *ast.CommentGroup) bool {
	return doc != nil && slices.ContainsFunc(doc.List, func(c *ast.Comment) bool { return strings.HasPrefix(c.Text, "//export ") })
}

// unnamedInAssembly refuses to rename what an assembly file of its package
// names: a symbol, or a macro of the go_asm.h generated for the package.
func (w *workspace) unnamedInAssembly(name string, found *renamed) error {
	names := make(map[string][]string) // by directory
	for _, p := range found.targets {
		// A symbol of its own package.
		names[filepath.Dir(p.File)] = []string{"·" + regexp.QuoteMeta(name)}
	}
	for i := range found.uses {
		r := &found.uses[i]
		if dir := filepath.Dir(r.file); r.declares != nil {
			names[dir] = append(names[dir], asmMacros(r.declares)...)
		}
	}
	file, err := assemblyNaming(w.src, names)
	if err == nil && file == "" && found.declaresField() {
		file, err = borrowedFieldMacro(w, name)
	}
	if err != nil {
		return err
	}
	if file != "" {
		return refusef("cannot rename %s: %s refers to it by name", name, filepath.Base(file))
	}
	return nil
}

// assemblyNaming returns an assembly file of one of the directories that
// matches a pattern given for it, or "".
func assemblyNaming(src *Source, names map[string][]string) (string, error) {
	for _, dir := range slices.Sorted(maps.Keys(names)) {
		files, err := filepath.Glob(filepath.Join(dir, "*.s"))
		if err != nil {
			return "", fmt.Errorf("rename: assembly files of %s: %w", dir, err)
		}
		if len(files) == 0 {
			continue
		}
		pattern := regexp.MustCompile(`(?:` + strings.Join(names[dir], "|") + `)\b`)
		for _, file := range files {
			data, err := src.ReadFile(file)
			if err != nil {
				return "", fmt.Errorf("rename: read %s: %w", file, err)
			}
			if pattern.Match(data) {
				return file, nil
			}
		}
	}
	return "", nil
}

// borrowedFieldMacro returns an assembly file that names a field called name
// through a type declared from another one, or "": go_asm.h has a macro for
// every field of every struct type a package declares, whichever package wrote
// the fields.
func borrowedFieldMacro(ws *workspace, name string) (string, error) {
	macro := regexp.MustCompile(`\b([\p{L}\p{N}_]+)_` + regexp.QuoteMeta(name) + `\b`)
	for _, dir := range sortedKeys(ws.dirs) {
		files, err := filepath.Glob(filepath.Join(dir, "*.s"))
		if err != nil {
			return "", fmt.Errorf("rename: assembly files of %s: %w", dir, err)
		}
		var borrowed map[string]bool
		for _, file := range files {
			data, err := ws.src.ReadFile(file)
			if err != nil {
				return "", fmt.Errorf("rename: read %s: %w", file, err)
			}
			for _, m := range macro.FindAllSubmatch(data, -1) {
				if borrowed == nil {
					borrowed = ws.borrowingTypes(dir)
				}
				if borrowed[string(m[1])] {
					return file, nil
				}
			}
		}
	}
	return "", nil
}

// borrowingTypes returns the names of the types of the package in dir declared
// as anything but a struct type written out, whose fields may be another
// package's.
func (w *workspace) borrowingTypes(dir string) map[string]bool {
	out := make(map[string]bool)
	p := w.packageIn(dir)
	if p == nil {
		return out
	}
	for _, f := range p.files {
		parsed := w.parses.parse(f)
		if parsed.file == nil {
			continue
		}
		for _, decl := range parsed.file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}
			for _, spec := range gen.Specs {
				if t, ok := spec.(*ast.TypeSpec); ok {
					if _, written := ast.Unparen(t.Type).(*ast.StructType); !written {
						out[t.Name.Name] = true
					}
				}
			}
		}
	}
	return out
}

// declaresField reports whether a field is among what is renamed.
func (r *renamed) declaresField() bool {
	return slices.ContainsFunc(r.uses, func(use ref) bool {
		v, ok := use.declares.(*types.Var)
		return ok && v.IsField()
	})
}

// asmMacros returns patterns of the go_asm.h macros whose names contain obj's:
// const_name for a constant, type_field and type__size for a struct type.
func asmMacros(obj types.Object) []string {
	if obj.Pkg() == nil {
		return nil
	}
	name := regexp.QuoteMeta(obj.Name())
	scope := obj.Pkg().Scope()
	switch o := obj.(type) {
	case *types.Const:
		if o.Parent() == scope {
			return []string{`\bconst_` + name}
		}
	case *types.TypeName:
		if st, ok := o.Type().Underlying().(*types.Struct); ok && o.Parent() == scope {
			out := []string{`\b` + name + `__size`}
			for field := range st.Fields() {
				out = append(out, `\b`+name+"_"+regexp.QuoteMeta(field.Name()))
			}
			return out
		}
	case *types.Var:
		if !o.IsField() {
			return nil
		}
		var out []string
		for _, typeName := range scope.Names() {
			t, ok := scope.Lookup(typeName).(*types.TypeName)
			if !ok {
				continue
			}
			if st, ok := t.Type().Underlying().(*types.Struct); ok && slices.Contains(slices.Collect(st.Fields()), o) {
				out = append(out, `\b`+regexp.QuoteMeta(typeName)+"_"+name)
			}
		}
		return out
	}
	return nil
}

// unpulled refuses to rename a symbol a //go:linkname directive anywhere in
// the workspace reaches by its full name, whether or not the package holding
// it is one the rename reads otherwise.
func (w *workspace) unpulled(name string, found *renamed) error {
	var declaring []string
	for i := range found.uses {
		r := &found.uses[i]
		if path, ok := found.declaredIn[r.key]; ok && pullable(r.declares) {
			declaring = append(declaring, regexp.QuoteMeta(path))
		}
	}
	if len(declaring) == 0 {
		return nil
	}
	slices.Sort(declaring)
	// A method is reached as path.T.name or path.(*T).name.
	pulled := regexp.MustCompile(`(?m)^//go:linkname\s+\S+\s+(?:` + strings.Join(slices.Compact(declaring), "|") + `)\.(?:\S*[.*])?` + regexp.QuoteMeta(name) + `\b`)
	for _, path := range w.linknamed() {
		data, err := w.src.ReadFile(path)
		if err != nil {
			return fmt.Errorf("rename: read %s: %w", path, err)
		}
		if pulled.Match(data) {
			return refusef("cannot rename %s: %s refers to it in a //go:linkname directive", name, filepath.Base(path))
		}
	}
	return nil
}

// pullable reports whether obj is, or names the methods of, a symbol
// //go:linkname can reach: a function, or a package-level variable or type.
func pullable(obj types.Object) bool {
	switch o := obj.(type) {
	case *types.Func:
		return true
	case *types.Var:
		return !o.IsField() && o.Parent() == o.Pkg().Scope()
	case *types.TypeName:
		return o.Parent() == o.Pkg().Scope()
	}
	return false
}
