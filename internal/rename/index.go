package rename

import (
	"go/ast"
	"go/types"
	"strings"

	"golang.org/x/tools/refactor/satisfy"
)

// objectKey identifies a declared object across the units that see it. An
// object declared in a file checked from source is identified by the file and
// its declaring identifier's place in it, which renaming leaves unchanged;
// any other by its package and name.
type objectKey struct {
	file string
	// ord counts the file's identifiers up to the declaring one, or is the
	// negated line of a declaration without an identifier.
	ord       int
	pkg, name string
}

func (k objectKey) source() bool { return k.file != "" }

// ref is one identifier as one unit resolves it.
type ref struct {
	unit  *unit
	file  string
	ord   int
	ident *ast.Ident
	// obj is what the identifier denotes, key its identity. A type switch's
	// symbolic variable has a key but no object.
	obj types.Object
	key objectKey
	// declares is what the identifier declares, nil for a mere use.
	declares types.Object
}

// fileIdents numbers one file's identifiers.
type fileIdents struct {
	ords map[int]int // byte offset to ordinal
}

// index resolves objects and identifiers of a program.
type index struct {
	p     *program
	files map[string]*fileIdents
	// externals has an object for every key not declared in source.
	externals map[objectKey]types.Object
	pairs     [][]satisfy.Constraint // see satisfied
}

func newIndex(p *program) *index {
	x := &index{p: p, files: make(map[string]*fileIdents), externals: make(map[objectKey]types.Object)}
	for _, u := range p.units {
		for _, file := range u.asts {
			name := p.fset.PositionFor(file.Package, false).Filename
			if x.files[name] != nil {
				continue
			}
			ids := &fileIdents{ords: make(map[int]int)}
			x.files[name] = ids
			tf := p.fset.File(file.Package)
			ast.Inspect(file, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok {
					ids.ords[tf.Offset(id.Pos())] = len(ids.ords)
				}
				return true
			})
		}
	}
	return x
}

// origin returns the declared object an instantiated one comes from.
func origin(obj types.Object) types.Object {
	switch o := obj.(type) {
	case *types.Func:
		return o.Origin()
	case *types.Var:
		return o.Origin()
	}
	return obj
}

// key returns obj's identity.
func (x *index) key(obj types.Object) objectKey {
	obj = origin(obj)
	if k, ok := x.sourceKey(obj); ok {
		return k
	}
	k := objectKey{name: memberName(obj)}
	if pkg := obj.Pkg(); pkg != nil {
		k.pkg = strings.TrimSuffix(pkg.Path(), "_test")
	}
	x.externals[k] = obj
	return k
}

// sourceKey returns obj's identity if a file checked from source declares it.
func (x *index) sourceKey(obj types.Object) (objectKey, bool) {
	if obj.Pkg() == nil || !x.p.own[obj.Pkg()] || !obj.Pos().IsValid() {
		return objectKey{}, false
	}
	pos := x.p.fset.PositionFor(obj.Pos(), false)
	ids := x.files[pos.Filename]
	if ids == nil {
		return objectKey{}, false
	}
	if ord, ok := ids.ords[pos.Offset]; ok {
		return objectKey{file: pos.Filename, ord: ord}, true
	}
	return objectKey{file: pos.Filename, ord: -pos.Line}, true
}

// memberName returns obj's name, qualified by its receiver type if it has one.
func memberName(obj types.Object) string {
	if fn, ok := obj.(*types.Func); ok {
		if recv := fn.Signature().Recv(); recv != nil {
			return types.TypeString(recv.Type(), func(*types.Package) string { return "" }) + "." + fn.Name()
		}
	}
	return obj.Name()
}

// refs calls f for every identifier of u named one of names, or for every
// identifier if names is empty.
func (x *index) refs(u *unit, names []string, f func(ref)) {
	if u.info == nil || !u.bodies {
		return
	}
	for _, file := range u.asts {
		tf := x.p.fset.File(file.Package)
		name := x.p.fset.PositionFor(file.Package, false).Filename
		ids := x.files[name]
		symbolic := make(map[*ast.Ident]bool)
		ast.Inspect(file, func(n ast.Node) bool {
			// A switch is visited before the identifier it declares.
			if s, ok := n.(*ast.TypeSwitchStmt); ok {
				if id := typeSwitchSymbol(s); id != nil {
					symbolic[id] = true
				}
			}
			id, ok := n.(*ast.Ident)
			if !ok || len(names) > 0 && !contains(names, id.Name) {
				return true
			}
			r := ref{unit: u, file: name, ident: id, ord: ids.ords[tf.Offset(id.Pos())]}
			r.declares = u.info.Defs[id]
			r.obj = u.info.Uses[id]
			if r.obj == nil {
				r.obj = r.declares
			}
			switch {
			case r.obj != nil:
				r.key = x.key(r.obj)
			case symbolic[id]:
				r.key = objectKey{file: name, ord: r.ord}
			}
			f(r)
			return true
		})
	}
}

func contains(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

// typeSwitchSymbol returns the identifier declaring s's symbolic variable,
// which go/types records no object for, nil if it has none.
func typeSwitchSymbol(s *ast.TypeSwitchStmt) *ast.Ident {
	if a, ok := s.Assign.(*ast.AssignStmt); ok && len(a.Lhs) == 1 {
		if id, ok := a.Lhs[0].(*ast.Ident); ok {
			return id
		}
	}
	return nil
}
