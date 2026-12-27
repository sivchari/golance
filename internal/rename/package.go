package rename

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/mod/modfile"
)

// PackageMove is the rename of a package together with the directory that
// holds it: Edits apply to the files where they are, which then move.
type PackageMove struct {
	Direct
	OldDir, NewDir string
	// Moved names the entries of OldDir that move to NewDir, files first.
	Moved []string
	// RemoveDir reports that nothing is left in OldDir.
	RemoveDir bool
}

// move is what a package becomes.
type move struct {
	dir, path, name string
}

// Package renames the package in dir to newName: a name, which also renames
// the directory, or a path of its module to move it to. As with gopls, a
// subdirectory holding a package stays; those holding none, such as testdata,
// move along.
//
// It returns ErrNoIdentifier if dir holds no package of the workspace, and a
// *RefusalError if the rename would not be safe.
func Package(ctx context.Context, src *Source, dir, newName string) (PackageMove, error) {
	ws := scan(src)
	p := ws.packageIn(dir)
	if p == nil {
		return PackageMove{}, ErrNoIdentifier
	}
	to, err := planMove(src, p, newName)
	if err != nil || to.path == p.path {
		return PackageMove{}, err
	}
	out := PackageMove{
		Direct: Direct{Edits: make(map[string][]Edit), Content: make(map[string][]byte)},
		OldDir: p.dir,
		NewDir: to.dir,
	}
	out.renameClauses(p, to)
	if err := out.renameImporters(ctx, src, ws, p, to); err != nil {
		return PackageMove{}, err
	}
	if err := out.listMoved(src, ws, p); err != nil {
		return PackageMove{}, err
	}
	for _, edits := range out.Edits {
		// An alias is inserted where the path it precedes is replaced.
		slices.SortFunc(edits, func(a, b Edit) int {
			if a.Start != b.Start {
				return a.Start - b.Start
			}
			return a.End - b.End
		})
	}
	return out, nil
}

// planMove returns what renaming p to newName makes of it.
func planMove(src *Source, p *dirPackage, newName string) (move, error) {
	switch {
	case p.name == mainName:
		return move{}, refusef("cannot rename package %q", mainName)
	case strings.HasSuffix(p.name, "_test"):
		return move{}, refusef("cannot rename an external test package")
	}
	modDir, modPath, ok := moduleOf(src, p.dir)
	if !ok {
		return move{}, refusef("cannot rename package %s: its module is unknown", p.path)
	}
	if modPath == p.path {
		return move{}, refusef("cannot rename package %s: its path is the module path", p.path)
	}
	if newName == p.name || newName == p.path {
		return move{path: p.path}, nil
	}
	if i := slices.IndexFunc(p.files, func(f *sourceFile) bool { return f.excluded }); i >= 0 {
		return move{}, refusef("cannot rename package %s: build constraints exclude %s", p.path, p.files[i].path)
	}

	to, err := destination(p, newName, modDir, modPath)
	if err != nil {
		return move{}, err
	}
	if entries, err := os.ReadDir(to.dir); err == nil && len(entries) > 0 {
		return move{}, refusef("cannot rename to %q: %s is not empty", newName, to.dir)
	}
	if dir, _, ok := moduleOf(src, to.dir); !ok || dir != modDir {
		return move{}, refusef("cannot move package %s across a module boundary", p.path)
	}
	return to, nil
}

// destination returns where newName, a name or a path of the module at modDir,
// puts p, and what it is then called.
func destination(p *dirPackage, newName, modDir, modPath string) (move, error) {
	var to move
	if token.IsIdentifier(newName) {
		to = move{dir: filepath.Join(filepath.Dir(p.dir), newName), path: path.Join(path.Dir(p.path), newName), name: newName}
	} else {
		rel, inModule := strings.CutPrefix(newName, modPath+"/")
		if !inModule || !fs.ValidPath(rel) {
			return move{}, refusef("cannot move package to %q: it is not a path of module %s", newName, modPath)
		}
		if filepath.Base(p.dir) != p.name {
			return move{}, refusef("cannot move package %s: its name is not that of its directory", p.path)
		}
		to = move{dir: filepath.Join(modDir, filepath.FromSlash(rel)), path: newName, name: path.Base(newName)}
	}
	if !token.IsIdentifier(to.name) || to.name == "_" || to.name == mainName || strings.HasSuffix(to.name, "_test") {
		return move{}, refusef("cannot rename to %q: not a valid package name", to.name)
	}
	return to, nil
}

// moduleOf returns the directory and path of the module dir belongs to.
func moduleOf(src *Source, dir string) (modDir, modPath string, ok bool) {
	for {
		if data, err := src.ReadFile(filepath.Join(dir, "go.mod")); err == nil {
			modPath = modfile.ModulePath(data)
			return dir, modPath, modPath != ""
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", "", false
		}
		dir = parent
	}
}

func (m *PackageMove) add(f *sourceFile, e Edit) {
	m.Edits[f.path] = append(m.Edits[f.path], e)
	m.Content[f.path] = f.data
}

// renameClauses edits the package clauses of p's files.
func (m *PackageMove) renameClauses(p *dirPackage, to move) {
	if to.name == p.name {
		return
	}
	for _, f := range p.files {
		var next string
		switch f.clause {
		case p.name:
			next = to.name
		case p.name + "_test":
			next = to.name + "_test"
		default:
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, f.path, f.data, parser.PackageClauseOnly)
		if err != nil {
			continue
		}
		start := fset.PositionFor(file.Name.Pos(), false).Offset
		m.add(f, Edit{Start: start, End: start + len(file.Name.Name), NewText: next})
	}
}

// renameImporters edits the imports of p, and the uses of its name where an
// import does not give its own.
func (m *PackageMove) renameImporters(ctx context.Context, src *Source, ws *workspace, p *dirPackage, to move) error {
	packages, importers := ws.all()
	var unnamed []string // files whose uses of the package's name change
	users := make(map[string]bool)
	// Its external test imports it too.
	for _, user := range append(slices.Clone(importers[p.path]), p.path) {
		for _, f := range packages[user].files {
			if !slices.Contains(f.imports, p.path) {
				continue
			}
			if !importable(user, to.path) {
				return refusef("cannot move package to %s: %s could not import it there", to.path, user)
			}
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, f.path, f.data, parser.ImportsOnly)
			if err != nil {
				return refusef("cannot rename: %v", err)
			}
			for _, spec := range file.Imports {
				if value, err := strconv.Unquote(spec.Path.Value); err != nil || value != p.path {
					continue
				}
				start := fset.PositionFor(spec.Path.Pos(), false).Offset
				m.add(f, Edit{Start: start, End: start + len(spec.Path.Value), NewText: strconv.Quote(to.path)})
				if spec.Name == nil && to.name != p.name {
					unnamed = append(unnamed, f.path)
					users[user] = true
				}
			}
		}
	}
	if len(unnamed) == 0 {
		return nil
	}
	prog, err := load(ctx, src, ws, users, &selection{only: true, names: []string{p.name, to.name}, files: unnamed})
	if err != nil {
		return err
	}
	for _, file := range unnamed {
		if err := m.renameUses(prog, p, to, file); err != nil {
			return err
		}
	}
	return nil
}

// importable reports whether the package at from may import the one at to.
func importable(from, to string) bool {
	parent, _, internal := strings.Cut("/"+to+"/", "/internal/")
	return !internal || strings.HasPrefix("/"+from+"/", parent+"/")
}

// renameUses renames what the file at filename calls p, where it imports it
// by its own name: to the new name, or to one derived from it that is free.
func (m *PackageMove) renameUses(prog *program, p *dirPackage, to move, filename string) error {
	for _, u := range prog.units {
		if !u.bodies {
			continue
		}
		for _, file := range u.asts {
			if prog.fset.PositionFor(file.Package, false).Filename != filename {
				continue
			}
			if err := unitErrors([]*unit{u}); err != nil {
				return err
			}
			return m.renameFileUses(prog, u, file, p, to)
		}
	}
	return refusef("cannot rename: %s was not type-checked", filename)
}

func (m *PackageMove) renameFileUses(prog *program, u *unit, file *ast.File, p *dirPackage, to move) error {
	data := make(map[string][]byte, len(u.files))
	for _, f := range u.files {
		data[f.path] = f.data
	}
	checked := &Checked{
		Dir: u.pkg.dir, Fset: prog.fset, Files: u.asts, Package: u.types, Info: u.info,
		Content: func(path string) ([]byte, bool) { d, ok := data[path]; return d, ok },
	}
	for _, spec := range file.Imports {
		name, ok := u.info.Implicits[spec].(*types.PkgName)
		if !ok || name.Imported().Path() != p.path {
			continue
		}
		local := to.name
		for i := 1; u.types.Scope().Lookup(local) != nil || name.Parent().Lookup(local) != nil; i++ {
			local = to.name + strconv.Itoa(i)
		}
		edits, err := importEdits(checked, name, local, to.name)
		if err != nil {
			return err
		}
		for path, es := range edits.Edits {
			for _, e := range es {
				// A spec without an alias that needs none is left alone.
				if e.Start < e.End || e.NewText != "" {
					m.Edits[path] = append(m.Edits[path], e)
					m.Content[path] = edits.Content[path]
				}
			}
		}
	}
	return nil
}

// listMoved sets what moves, and whether that empties the directory.
func (m *PackageMove) listMoved(src *Source, ws *workspace, p *dirPackage) error {
	l, err := divide(m.OldDir, m.NewDir)
	if err != nil {
		return err
	}
	modDir, _, ok := moduleOf(src, p.dir)
	if !ok {
		return refusef("cannot rename package %s: its module is unknown", p.path)
	}
	packages, _ := ws.all()
	if err := l.keepsReferences(src, packages, p, modDir); err != nil {
		return err
	}
	// An open file not yet saved moves too.
	for _, open := range src.OpenFiles {
		if filepath.Dir(open) == m.OldDir && !slices.Contains(l.files, filepath.Base(open)) {
			l.files = append(l.files, filepath.Base(open))
		}
	}
	slices.Sort(l.files)
	m.Moved = slices.Concat(l.files, l.dirs)
	m.RemoveDir = len(l.stay) == 0 && !inside(m.OldDir, m.NewDir)
	return nil
}
