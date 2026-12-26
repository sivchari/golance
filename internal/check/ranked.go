package check

import (
	"bytes"
	"context"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
)

// GetRanked is GetFile for a caller that also ranks by how often the package
// refers to an object (CheckedPackage.UsesElsewhere), as completion does. A
// file check can tell that only while its unit was checked before and nothing
// but the inside of filePath's function bodies has changed since, which leaves
// what every other body refers to as it was; otherwise GetRanked is Get.
func (e *Engine) GetRanked(ctx context.Context, filePath string) (*CheckedPackage, error) {
	return e.getFile(ctx, filePath, func(req request) (finisher, string) {
		e.mu.Lock()
		entry := e.cache[req.key]
		depSeq := e.jobStateLocked(req.key).depSeq
		e.mu.Unlock()
		switch {
		case entry == nil:
			return nil, wholeNoEarlier
		case entry.pkg.partial || entry.pkg.pending:
			return nil, wholeEarlierLacking
		case entry.pkg.depSeq != depSeq:
			return nil, wholeDependency
		case !unchangedBeside(entry.pkg, req.src, filePath):
			return nil, wholeOtherFiles
		}
		return func(cp *CheckedPackage) (*CheckedPackage, string) {
			return e.rankedBy(cp, req.key, entry, filePath)
		}, ""
	})
}

// unchangedBeside reports whether src holds the files prev was checked
// against, all but path with the same content.
func unchangedBeside(prev *CheckedPackage, src *unitSource, path string) bool {
	files := slices.Concat(src.files, src.clauseless)
	if len(prev.texts) != len(files) {
		return false
	}
	for _, f := range files {
		was, ok := prev.texts[f.path]
		if !ok || (f.path != path && !bytes.Equal(was, f.data)) {
			return false
		}
	}
	return true
}

// rankedBy returns the file check cp of path with the uses that other files'
// bodies make, taken from entry, the last check of the whole unit. why is set
// if they need not be the same any more: the declarations of path changed, or
// an import is no longer the package entry resolved it to.
func (e *Engine) rankedBy(cp *CheckedPackage, key unitKey, entry *cacheEntry, path string) (ranked *CheckedPackage, why string) {
	prev := entry.pkg
	switch {
	case !sameDeclarations(prev, cp, path):
		return nil, wholeDeclarations
	case !sameImports(prev.pkg, cp.pkg):
		return nil, wholeObjectIdentity
	}

	e.mu.Lock()
	uses := entry.uses
	e.mu.Unlock()
	if uses == nil || uses.path != path {
		uses = usesOutside(prev, path)
		e.mu.Lock()
		if e.cache[key] == entry {
			entry.uses = uses
		}
		e.mu.Unlock()
	}

	withUses := *cp
	withUses.uses = uses
	return &withUses, ""
}

// sameImports reports whether every package now imports is the very one prev
// imports, so that their objects are the same ones. A package without
// objects, as one that could not be imported is, is new with every check and
// does not count.
func sameImports(prev, now *types.Package) bool {
	imports := prev.Imports()
	for _, p := range now.Imports() {
		if p.Scope().Len() > 0 && !slices.Contains(imports, p) {
			return false
		}
	}
	return true
}

// sameDeclarations reports whether path reads the same in prev and now outside
// its function bodies.
func sameDeclarations(prev, now *CheckedPackage, path string) bool {
	a, aok := prev.declarationText(path)
	b, bok := now.declarationText(path)
	return aok && bok && slices.EqualFunc(a, b, bytes.Equal)
}

// declarationText returns the text of path cut around the inside of each of
// its function bodies.
func (cp *CheckedPackage) declarationText(path string) ([][]byte, bool) {
	text, ok := cp.texts[path]
	if !ok {
		return nil, false
	}
	bodies, ok := cp.bodies(path)
	if !ok {
		return nil, false
	}
	parts := make([][]byte, 0, len(bodies)+1)
	from := 0
	for _, b := range bodies {
		parts = append(parts, text[from:b.from])
		from = b.to
	}
	return append(parts, text[from:]), true
}

// span is the bytes [from, to) of a file.
type span struct{ from, to int }

// bodies returns what lies inside the braces of each function body of path, in
// order. ok is false if path is not one of cp's files or a body has no extent
// in it.
func (cp *CheckedPackage) bodies(path string) (bodies []span, ok bool) {
	for _, f := range cp.files {
		tf := cp.fset.File(f.Package)
		if tf == nil || tf.Name() != path {
			continue
		}
		from := 0
		for _, decl := range f.Decls {
			fn, isFunc := decl.(*ast.FuncDecl)
			if !isFunc || fn.Body == nil {
				continue
			}
			open, shut := fn.Body.Lbrace, fn.Body.Rbrace
			if !open.IsValid() || !shut.IsValid() || int(shut) > tf.Base()+tf.Size() {
				return nil, false
			}
			b := span{from: tf.Offset(open) + 1, to: tf.Offset(shut)}
			if b.from < from || b.to < b.from {
				return nil, false
			}
			bodies = append(bodies, b)
			from = b.to
		}
		return bodies, true
	}
	return nil, false
}

// declared places a declaration of a unit so that it is found again after the
// inside of function bodies has changed: the offset is that of the file
// without them.
type declared struct {
	file   string
	offset int
	name   string
}

// placer places the declarations of one CheckedPackage.
type placer struct {
	cp     *CheckedPackage
	bodies map[string][]span
}

// place returns where obj is declared. ok is false if it is declared inside a
// function body, where no other file refers to it.
func (p *placer) place(obj types.Object) (declared, bool) {
	tf := p.cp.fset.File(obj.Pos())
	if tf == nil {
		return declared{}, false
	}
	bodies, ok := p.bodies[tf.Name()]
	if !ok {
		bodies, ok = p.cp.bodies(tf.Name())
		if !ok {
			return declared{}, false
		}
		p.bodies[tf.Name()] = bodies
	}
	offset, skipped := tf.Offset(obj.Pos()), 0
	for _, b := range bodies {
		if offset < b.from {
			break
		}
		if offset < b.to {
			return declared{}, false
		}
		skipped += b.to - b.from
	}
	return declared{file: tf.Name(), offset: offset - skipped, name: obj.Name()}, true
}

// useTally counts what the function bodies of a unit's files other than path
// refer to: the unit's own declarations by where they are, the rest by object.
type useTally struct {
	path     string
	own      map[declared]int
	imported map[types.Object]int
}

// usesOutside tallies prev's uses in function bodies outside path.
func usesOutside(prev *CheckedPackage, path string) *useTally {
	t := &useTally{path: path, own: make(map[declared]int), imported: make(map[types.Object]int)}
	p := &placer{cp: prev, bodies: make(map[string][]span)}
	inside := make(map[string][]span)
	for _, f := range prev.files {
		tf := prev.fset.File(f.Package)
		if tf == nil || tf.Name() == path {
			continue
		}
		if bodies, ok := prev.bodies(tf.Name()); ok {
			inside[tf.Name()] = bodies
		}
	}
	for id, obj := range prev.info.Uses {
		if obj.Pkg() == nil || instantiated(obj) || !within(prev.fset, inside, id.Pos()) {
			continue
		}
		if obj.Pkg() != prev.pkg {
			t.imported[obj]++
		} else if at, ok := p.place(obj); ok {
			t.own[at]++
		}
	}
	return t
}

// within reports whether pos lies in one of the spans of its file.
func within(fset *token.FileSet, spans map[string][]span, pos token.Pos) bool {
	tf := fset.File(pos)
	if tf == nil {
		return false
	}
	offset := tf.Offset(pos)
	_, found := slices.BinarySearchFunc(spans[tf.Name()], offset, func(s span, offset int) int {
		switch {
		case s.to <= offset:
			return -1
		case s.from > offset:
			return 1
		}
		return 0
	})
	return found
}

// instantiated reports whether obj is a method or field of an instantiated
// generic type, an object each check makes anew.
func instantiated(obj types.Object) bool {
	switch o := obj.(type) {
	case *types.Func:
		return o.Origin() != o
	case *types.Var:
		return o.Origin() != o
	}
	return false
}
