package rename

import (
	"bytes"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"
	"strings"
)

// Checked is a package as the editor's check has it.
type Checked struct {
	Dir     string
	Fset    *token.FileSet
	Files   []*ast.File
	Package *types.Package
	// Info has the Defs, Uses, Selections, Scopes and Implicits of Files.
	Info *types.Info
	// Content returns what the file at path was parsed from.
	Content func(path string) ([]byte, bool)
}

// Direct is a rename computed from one checked package.
type Direct struct {
	// Edits are the edits of each file, in order.
	Edits map[string][]Edit
	// Content is what each file's edits apply to.
	Content map[string][]byte
}

// direct is the state of one FromChecked.
type direct struct {
	src       *Source
	cp        *Checked
	old, next string
	refs      []*ast.Ident
}

// direct returns the object id denotes if it is one a direct rename to newName
// can be of, nil otherwise.
func (cp *Checked) direct(id *ast.Ident, newName string) types.Object {
	obj := cp.Info.Defs[id]
	if obj == nil {
		obj = cp.Info.Uses[id]
	}
	// An embedded field's identifier names its type too.
	if v, ok := obj.(*types.Var); ok && v.Embedded() {
		return nil
	}
	// A type switch's symbol is a variable of its own in each clause.
	if obj == nil || obj.Pkg() != cp.Package || checkName(id.Name, newName) != nil || cp.implicit(obj) {
		return nil
	}
	return obj
}

// FromChecked renames the identifier at seed to newName from cp alone,
// without type-checking anything again. ok is false unless that can vouch for
// the result, which it does only for what nothing outside cp's files can
// name: the caller then analyzes the rename in full, which also words the
// refusals.
//
// cp must have no parse error and no type error but unused variables and
// imports.
func FromChecked(src *Source, cp *Checked, seed Position, newName string) (Direct, bool) {
	file, id := cp.identAt(seed)
	if id == nil || file == nil {
		return Direct{}, false
	}
	obj := cp.direct(id, newName)
	if obj == nil {
		return Direct{}, false
	}
	d := &direct{src: src, cp: cp, old: id.Name, next: newName}
	obj = origin(obj)
	// What has no type here is for the full analysis, which says why.
	if d.untyped(obj) {
		return Direct{}, false
	}
	if !isLocal(obj, cp.Package) {
		if !d.unseenSafe(obj, d.collect(obj)) {
			return Direct{}, false
		}
		return d.edits()
	}
	group, ok := []types.Object{obj}, true
	// Only where a receiver is declared, as targets has it.
	if cp.Info.Defs[id] != nil {
		group, ok = d.coupled(obj)
	}
	if !ok {
		return Direct{}, false
	}
	for _, obj := range group {
		if !d.localSafe(obj, d.collect(obj)) {
			return Direct{}, false
		}
	}
	return d.edits()
}

// coupled returns the local object and those renamed with it: the receivers
// of one type's methods share a name. ok is false if files not checked may
// declare more of them.
func (d *direct) coupled(obj types.Object) ([]types.Object, bool) {
	receivers := make(map[*types.TypeName][]types.Object)
	var typ *types.TypeName
	for _, f := range d.cp.Files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || len(fn.Recv.List) == 0 || len(fn.Recv.List[0].Names) == 0 {
				continue
			}
			id := fn.Recv.List[0].Names[0]
			recv := d.cp.Info.Defs[id]
			if id.Name != d.old || recv == nil {
				continue
			}
			t := recv.Type()
			if ptr, ok := t.(*types.Pointer); ok {
				t = ptr.Elem()
			}
			named, ok := types.Unalias(t).(*types.Named)
			if !ok {
				continue
			}
			receivers[named.Origin().Obj()] = append(receivers[named.Origin().Obj()], recv)
			if recv == obj {
				typ = named.Origin().Obj()
			}
		}
	}
	if typ == nil {
		return []types.Object{obj}, true
	}
	return receivers[typ], d.otherFilesSilent(typ.Name())
}

func (cp *Checked) identAt(seed Position) (*ast.File, *ast.Ident) {
	for _, f := range cp.Files {
		if cp.filename(f.Package) == seed.File {
			return f, identAtOffset(cp.Fset, f, seed.Offset)
		}
	}
	return nil, nil
}

// implicit reports whether no identifier declares obj.
func (cp *Checked) implicit(obj types.Object) bool {
	for _, declared := range cp.Info.Implicits {
		if declared == obj {
			return true
		}
	}
	return false
}

func (cp *Checked) filename(pos token.Pos) string { return cp.Fset.PositionFor(pos, false).Filename }

// isLocal reports whether only the code of one scope inside a file of pkg can
// name obj.
func isLocal(obj types.Object, pkg *types.Package) bool {
	switch o := obj.(type) {
	case *types.Var:
		if o.IsField() {
			return false
		}
	case *types.Const, *types.TypeName:
	default:
		return false
	}
	scope := obj.Parent()
	return scope != nil && scope != pkg.Scope() && scope != types.Universe
}

// collect returns the identifiers denoting obj, adding them to those to
// rename.
func (d *direct) collect(obj types.Object) []*ast.Ident {
	var out []*ast.Ident
	for _, objects := range []map[*ast.Ident]types.Object{d.cp.Info.Defs, d.cp.Info.Uses} {
		for id, denoted := range objects {
			if denoted != nil && id.Name == d.old && origin(denoted) == obj {
				out = append(out, id)
			}
		}
	}
	d.refs = append(d.refs, out...)
	return out
}

// edits returns the edits of the references and of the doc comments of the
// declarations among them.
func (d *direct) edits() (Direct, bool) {
	out := Direct{Edits: make(map[string][]Edit), Content: make(map[string][]byte)}
	offsets := make(map[string][]int)
	add := func(pos token.Pos) {
		p := d.cp.Fset.PositionFor(pos, false)
		offsets[p.Filename] = append(offsets[p.Filename], p.Offset)
	}
	for _, id := range d.refs {
		add(id.Pos())
		if d.cp.Info.Defs[id] == nil {
			continue
		}
		for _, f := range d.cp.Files {
			if f.FileStart <= id.Pos() && id.Pos() < f.FileEnd {
				for _, pos := range docMentions(d.cp.Fset, f, id) {
					add(pos)
				}
			}
		}
	}
	for file, at := range offsets {
		content, ok := d.cp.Content(file)
		if !ok {
			return Direct{}, false
		}
		out.Content[file] = content
		slices.Sort(at)
		for _, offset := range slices.Compact(at) {
			out.Edits[file] = append(out.Edits[file], Edit{Start: offset, End: offset + len(d.old), NewText: d.next})
		}
	}
	return out, len(out.Edits) > 0
}

// unseenSafe reports whether renaming an object no other package can name is
// safe for a plain reason: the new name is spelled nowhere in the package, so
// that nothing can clash with it, capture it or be captured, and nothing lets
// the package rely on the old one unnamed.
func (d *direct) unseenSafe(obj types.Object, refs []*ast.Ident) bool {
	if token.IsExported(d.old) || token.IsExported(d.next) || isEntryName(d.old) || isEntryName(d.next) {
		return false
	}
	if !d.declared(obj) || d.spelled(d.next) || d.embedded(d.old) || d.reliedOn(obj) || d.testMethod() {
		return false
	}
	return len(refs) > 0 && d.otherFilesSilent(d.old, d.next) && !d.namedOutsideGo(obj)
}

// testMethod reports whether a test file declares a method of either name:
// the package built without its tests then resolves a selection of it
// differently.
func (d *direct) testMethod() bool {
	for _, f := range d.cp.Files {
		if !strings.HasSuffix(d.cp.filename(f.Package), "_test.go") {
			continue
		}
		for _, decl := range f.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv != nil && (fn.Name.Name == d.old || fn.Name.Name == d.next) {
				return true
			}
		}
	}
	return false
}

// isEntryName reports whether a declaration of name means something to the
// toolchain.
func isEntryName(name string) bool { return name == initName || name == mainName }

// declared reports whether the object is a method, a field with a name of its
// own, or declared at package level.
func (d *direct) declared(obj types.Object) bool {
	switch o := obj.(type) {
	case *types.Func:
		return o.Signature().Recv() != nil || o.Parent() == d.cp.Package.Scope()
	case *types.Var:
		return o.IsField() && !o.Embedded() || o.Parent() == d.cp.Package.Scope()
	case *types.Const, *types.TypeName:
		return o.Parent() == d.cp.Package.Scope()
	}
	return false
}

// spelled reports whether an identifier of the files is name.
func (d *direct) spelled(name string) bool {
	for _, objects := range []map[*ast.Ident]types.Object{d.cp.Info.Defs, d.cp.Info.Uses} {
		for id := range objects {
			if id.Name == name {
				return true
			}
		}
	}
	return false
}

// embedded reports whether a struct of the files embeds a type as name.
func (d *direct) embedded(name string) bool {
	for _, obj := range d.cp.Info.Defs {
		if v, ok := obj.(*types.Var); ok && v.Embedded() && v.Name() == name {
			return true
		}
	}
	return false
}

// reliedOn is Analysis.confined's test of a member, over the checked files.
func (d *direct) reliedOn(obj types.Object) bool {
	if obj.Parent() != nil {
		return false // not a member
	}
	structs := make(map[string]bool)
	return slices.ContainsFunc(d.cp.Files, func(f *ast.File) bool { return reliedOn(f, d.old, d.next, structs) })
}

// otherFilesSilent reports whether the files of the directory that are not
// among those checked, other platforms' and the external test's, mention none
// of names.
func (d *direct) otherFilesSilent(names ...string) bool {
	checked := make(map[string]bool, len(d.cp.Files))
	for _, f := range d.cp.Files {
		checked[d.cp.filename(f.Package)] = true
	}
	var open []string
	for _, path := range d.src.OpenFiles {
		if filepath.Dir(path) == d.cp.Dir {
			open = append(open, path)
		}
	}
	for _, path := range goFiles(d.cp.Dir, open) {
		if checked[path] {
			continue
		}
		data, err := d.src.ReadFile(path)
		if err != nil || slices.ContainsFunc(names, func(name string) bool { return bytes.Contains(data, []byte(name)) }) {
			return false
		}
	}
	return true
}

// untyped reports whether a file leaves renaming obj to the compiler.
func (d *direct) untyped(obj types.Object) bool {
	if !seesC(d.src, d.cp.Files) {
		return false
	}
	v, isVar := obj.(*types.Var)
	fn, isFunc := obj.(*types.Func)
	r := renaming{old: d.old, next: d.next, field: isVar && v.IsField()}
	r.member = r.field || isFunc && fn.Signature().Recv() != nil
	return slices.ContainsFunc(d.cp.Files, func(f *ast.File) bool {
		id, met := r.beyond(f, d.cp.Info)
		return id != nil || met != nil
	})
}

// namedByDirective reports whether a checked file may have a linker directive
// naming obj, or declares it without a body or exports it to C.
func (d *direct) namedByDirective(obj types.Object) bool {
	for _, f := range d.cp.Files {
		content, ok := d.cp.Content(d.cp.filename(f.Package))
		if !ok || linknameOf(d.old).Match(content) {
			return true
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok && fn.Name.Name == d.old && d.cp.Info.Defs[fn.Name] == obj && (fn.Body == nil || exportsToC(fn.Doc)) {
				return true
			}
		}
	}
	return false
}

// namedByAssembly reports whether assembly may refer to obj by name, or
// whether that cannot be told.
func (d *direct) namedByAssembly(obj types.Object) bool {
	names := map[string][]string{d.cp.Dir: append([]string{asmSymbol(d.old)}, asmMacros(obj)...)}
	if file, err := assemblyNaming(d.src, names); err != nil || file != "" {
		return true
	}
	v, ok := obj.(*types.Var)
	if !ok || !v.IsField() {
		return false
	}
	file, err := borrowedFieldMacro(scan(d.src), d.old)
	return err != nil || file != ""
}

// namedOutsideGo reports whether assembly, C or a linker directive may refer
// to the object by name, or whether that cannot be told.
func (d *direct) namedOutsideGo(obj types.Object) bool {
	if d.namedByDirective(obj) || d.namedByAssembly(obj) {
		return true
	}
	if !pullable(obj) {
		return false
	}
	file, err := linkPulling(scan(d.src), []string{d.cp.Package.Path()}, d.old)
	return err != nil || file != ""
}
