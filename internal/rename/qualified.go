package rename

import (
	"bytes"
	"go/ast"
	"go/token"
	"runtime"
	"slices"
	"sync"
)

// importers is what the packages importing the one declaring a package-level
// object say of it, read from their syntax. Renaming such an object is
// renaming the selector of every qualified reference: that reference cannot
// be captured or clash, and nothing else in the package can change meaning.
type importers struct {
	refs map[string][]int // offsets referring to the object, by file
	// data has the content of each file of refs.
	data map[string][]byte
	// from has a package referring to the object, "" if none does.
	from string
	// check are the packages syntax cannot speak for: they import it under no
	// name, or use the name they import it by for something else too.
	check map[string]bool
	// embeds reports whether a struct embeds the object, so that renaming it
	// renames a field.
	embeds bool
}

// importersOf reads what the packages importing declaring say of the object
// named a.old it declares at package level.
func (a *Analysis) importersOf(declaring string) *importers {
	found := &importers{refs: make(map[string][]int), data: make(map[string][]byte), check: make(map[string]bool)}
	packages, importers := a.ws.all()
	name := packages[declaring].name
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, runtime.GOMAXPROCS(0))
	for _, path := range importers[declaring] {
		p := packages[path]
		if p == nil || path == declaring {
			continue
		}
		for _, f := range p.files {
			locals, dot := f.localNames(declaring, name)
			if dot {
				mu.Lock()
				found.check[path] = true
				mu.Unlock()
				continue
			}
			if len(locals) == 0 || !bytes.Contains(f.data, []byte(a.old)) {
				continue
			}
			wg.Go(func() {
				slots <- struct{}{}
				defer func() { <-slots }()
				parsed := a.ws.parses.parse(f)
				var offsets []int
				var embeds, plain bool
				if parsed.err == nil {
					offsets, embeds, plain = qualifiedRefs(a.ws.parses.fset, parsed.file, locals, a.old, a.next)
				}
				mu.Lock()
				defer mu.Unlock()
				found.embeds = found.embeds || embeds
				switch {
				case !plain:
					found.check[path] = true
				case len(offsets) > 0:
					found.refs[f.path] = offsets
					found.data[f.path] = f.data
					if found.from == "" || path < found.from {
						found.from = path
					}
				}
			})
		}
	}
	wg.Wait()
	return found
}

// localNames returns the names f refers to the package at importPath by,
// declared name name, and whether it imports it under no name.
func (f *sourceFile) localNames(importPath, name string) (locals []string, dot bool) {
	for i, imp := range f.imports {
		if imp != importPath {
			continue
		}
		switch local := f.locals[i]; local {
		case ".":
			dot = true
		case "_":
		case "":
			locals = append(locals, name)
		default:
			locals = append(locals, local)
		}
	}
	return locals, dot
}

// qualifiedRefs returns where file selects old of a package named one of
// locals, and whether a struct embeds what it selects. plain reports whether
// syntax settles it: file declares or uses those names for nothing but
// selecting, so that each selection is of the package, and it selects no next
// of one, which does not compile now and would be given a meaning.
func qualifiedRefs(fset *token.FileSet, file *ast.File, locals []string, old, next string) (offsets []int, embeds, plain bool) {
	plain = true
	selecting := make(map[*ast.Ident]bool)
	ast.Inspect(file, func(n ast.Node) bool {
		switch t := n.(type) {
		case *ast.ImportSpec:
			return false
		case *ast.StructType:
			embeds = embeds || embedsSelected(t, locals, old)
		case *ast.SelectorExpr:
			selecting[t.Sel] = true
			pkg, sel := selected(t, locals)
			if pkg == nil {
				break
			}
			selecting[pkg] = true
			switch sel.Name {
			case old:
				offsets = append(offsets, fset.PositionFor(sel.Pos(), false).Offset)
			case next:
				plain = false
			}
		case *ast.Ident:
			if t != file.Name && !selecting[t] && slices.Contains(locals, t.Name) {
				plain = false
			}
		}
		return true
	})
	return offsets, embeds, plain
}

// selected returns the two identifiers of e if it selects from one of locals,
// and nils otherwise.
func selected(e ast.Expr, locals []string) (pkg, sel *ast.Ident) {
	s, ok := e.(*ast.SelectorExpr)
	if !ok {
		return nil, nil
	}
	x, ok := s.X.(*ast.Ident)
	if !ok || !slices.Contains(locals, x.Name) {
		return nil, nil
	}
	return x, s.Sel
}

// embedsSelected reports whether t embeds what is named name in one of locals.
func embedsSelected(t *ast.StructType, locals []string, name string) bool {
	return slices.ContainsFunc(t.Fields.List, func(field *ast.Field) bool {
		_, sel := selected(embeddedExpr(field), locals)
		return sel != nil && sel.Name == name
	})
}

// embeddedExpr returns the type field embeds, without its pointer and type
// arguments, or nil if field is named.
func embeddedExpr(field *ast.Field) ast.Expr {
	if len(field.Names) > 0 {
		return nil
	}
	e := field.Type
	for {
		switch t := e.(type) {
		case *ast.StarExpr:
			e = t.X
		case *ast.IndexExpr:
			e = t.X
		case *ast.IndexListExpr:
			e = t.X
		default:
			return e
		}
	}
}

// each calls f for every reference read, in order. i may be nil.
func (i *importers) each(f func(file string, offset int)) {
	if i == nil {
		return
	}
	for _, file := range sortedKeys(i.refs) {
		for _, offset := range i.refs[file] {
			f(file, offset)
		}
	}
}
