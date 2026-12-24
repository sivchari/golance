package server

import (
	"context"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sivchari/golance/internal/langfeat"
)

// How long one completion request waits for work on the standard library not
// done yet, which goes on afterwards for the next request. Listing its
// packages happens once, normally long before any request, and everything a
// list offers depends on it; reading one package is repeated for many.
const (
	stdIndexWait = time.Second
	stdReadWait  = 20 * time.Millisecond
)

// stdLibrary reads the standard library from source, as completion asks for
// it: which packages there are, and what each exports. Nothing is
// type-checked, so that offering a package the workspace does not import
// costs no more memory than the names.
type stdLibrary struct {
	mu       sync.Mutex
	index    *stdIndex
	packages map[string]*stdPackage // by import path
}

// stdIndex lists the importable packages of one GOROOT.
type stdIndex struct {
	runtimeDir string        // of the import graph the index was made for, if it has one
	done       chan struct{} // closed once the fields below are set

	src    string
	paths  []string
	byName map[string][]string
	has    map[string]bool
}

// stdPackage is what one package of the standard library exports.
type stdPackage struct {
	done chan struct{} // closed once the fields below are set

	symbols []langfeat.UnimportedSymbol
	docs    map[string]string
}

// stdDeadline returns when a request stops waiting, given the usual wait.
// completionCache.stdWait overrides that; negative, it means not at all.
func (s *Server) stdDeadline(usual time.Duration) time.Time {
	if s.completions.stdWait != 0 {
		usual = s.completions.stdWait
	}
	return time.Now().Add(usual)
}

// awaitStd reports whether done closes before deadline. started says the
// work was only just begun, which a request not waiting at all does not
// expect to be over.
func awaitStd(ctx context.Context, done <-chan struct{}, started bool, deadline time.Time) bool {
	left := time.Until(deadline)
	if left <= 0 && started {
		return false
	}
	select {
	case <-done:
		return true
	default:
	}
	timer := time.NewTimer(left)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-ctx.Done():
	case <-timer.C:
	}
	return false
}

// stdIndexOf returns the index of ws's standard library, beginning to make
// it if needed. ok is false if it is not ready by deadline.
func (s *Server) stdIndexOf(ctx context.Context, ws *workspace, deadline time.Time) (*stdIndex, bool) {
	var runtimeDir string
	// Most programs depend on "runtime", which tells where GOROOT is
	// without asking the go command.
	if pkg, ok := ws.snap.Packages["runtime"]; ok {
		runtimeDir = pkg.Dir
	}

	lib := &s.completions.std
	lib.mu.Lock()
	index := lib.index
	started := index == nil || index.runtimeDir != runtimeDir
	if started {
		index = &stdIndex{runtimeDir: runtimeDir, done: make(chan struct{})}
		lib.index, lib.packages = index, map[string]*stdPackage{}
		root := ws.root
		s.rpc.Go(func(ctx context.Context) {
			defer close(index.done)
			src := filepath.Dir(runtimeDir)
			if runtimeDir == "" {
				var err error
				if src, err = gorootSrc(ctx, root); err != nil {
					s.logger.Printf("server: locating the standard library: %v", err)
					return
				}
			}
			index.fill(src)
		})
	}
	lib.mu.Unlock()
	return index, awaitStd(ctx, index.done, started, deadline)
}

// warmStdIndex begins listing the standard library, so that completion does
// not wait for it.
func (s *Server) warmStdIndex(ctx context.Context) {
	if ws := s.workspace(); ws != nil {
		s.stdIndexOf(ctx, ws, time.Time{})
	}
}

// gorootSrc asks the go command, run in dir, where the standard library's
// sources are.
func gorootSrc(ctx context.Context, dir string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", "env", "GOROOT")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return filepath.Join(strings.TrimSpace(string(out)), "src"), nil
}

func (x *stdIndex) fill(src string) {
	x.src = src
	x.paths = packagesUnder(src)
	x.byName = map[string][]string{}
	x.has = make(map[string]bool, len(x.paths))
	for _, p := range x.paths {
		x.has[p] = true
		name := stdPackageName(p)
		x.byName[name] = append(x.byName[name], p)
	}
}

// stdPackageName returns the name of the standard package at importPath:
// its last element, not counting a major version.
func stdPackageName(importPath string) string {
	name := path.Base(importPath)
	if len(name) > 1 && name[0] == 'v' && strings.Trim(name[1:], "0123456789") == "" {
		return path.Base(path.Dir(importPath))
	}
	return name
}

// packagesUnder returns the importable package paths of the source tree at
// root, a GOROOT's "src". An unreadable directory only leaves its packages
// out.
func packagesUnder(root string) []string {
	found := map[string]bool{}
	_ = filepath.WalkDir(root, func(file string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return nil //nolint:nilerr // keep walking past what cannot be read
		case d.IsDir():
			if file != root && unimportableDir(d.Name()) {
				return filepath.SkipDir
			}
		default:
			rel, err := filepath.Rel(root, filepath.Dir(file))
			if err == nil && rel != "." && rel != "builtin" && !found[filepath.ToSlash(rel)] && buildsHere(filepath.Dir(file), d.Name()) {
				found[filepath.ToSlash(rel)] = true
			}
		}
		return nil
	})
	return slices.Sorted(maps.Keys(found))
}

// buildsHere reports whether dir's file of this name is part of its package
// on this platform.
func buildsHere(dir, name string) bool {
	if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
		return false
	}
	match, err := build.Default.MatchFile(dir, name)
	return err == nil && match
}

// unimportableDir reports whether a GOROOT directory of this name holds
// nothing a program outside GOROOT can import.
func unimportableDir(name string) bool {
	switch name {
	case "testdata", "vendor", "internal", "cmd":
		return true
	}
	return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")
}

// stdPackageOf returns what the package at importPath of index exports,
// beginning to read it if needed. ok is false if it is not read by
// deadline.
func (s *Server) stdPackageOf(ctx context.Context, index *stdIndex, importPath string, deadline time.Time) (*stdPackage, bool) {
	lib := &s.completions.std
	lib.mu.Lock()
	pkg, known := lib.packages[importPath]
	if !known {
		pkg = &stdPackage{done: make(chan struct{})}
		lib.packages[importPath] = pkg
		dir := filepath.Join(index.src, filepath.FromSlash(importPath))
		s.rpc.Go(func(context.Context) {
			defer close(pkg.done)
			pkg.read(dir)
		})
	}
	lib.mu.Unlock()
	return pkg, awaitStd(ctx, pkg.done, !known, deadline)
}

// stdDoc returns the documentation of label in the standard package at
// importPath, if that package has been read.
func (s *Server) stdDoc(importPath, label string) string {
	lib := &s.completions.std
	lib.mu.Lock()
	pkg, ok := lib.packages[importPath]
	lib.mu.Unlock()
	if !ok {
		return ""
	}
	select {
	case <-pkg.done:
		return pkg.docs[label]
	default:
		return ""
	}
}

// read collects the exported package-level declarations of the package in
// dir. A file that cannot be read or parsed contributes what it can.
func (p *stdPackage) read(dir string) {
	p.docs = map[string]string{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		if entry.IsDir() || !buildsHere(dir, entry.Name()) {
			continue
		}
		f, _ := parser.ParseFile(fset, filepath.Join(dir, entry.Name()), nil, parser.ParseComments|parser.SkipObjectResolution)
		if f == nil {
			continue
		}
		deprecated := langfeat.DeprecatedNames(f)
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					symbol := funcSymbol(d)
					p.add(&symbol, d.Doc, deprecated)
				}
			case *ast.GenDecl:
				p.addSpecs(d, deprecated)
			}
		}
	}
}

func (p *stdPackage) add(symbol *langfeat.UnimportedSymbol, doc *ast.CommentGroup, deprecated map[string]bool) {
	if !ast.IsExported(symbol.Name) {
		return
	}
	symbol.Deprecated = deprecated[symbol.Name]
	p.symbols = append(p.symbols, *symbol)
	if text := doc.Text(); text != "" {
		p.docs[symbol.Name] = text
	}
}

// addSpecs adds the types, constants and variables d declares.
func (p *stdPackage) addSpecs(d *ast.GenDecl, deprecated map[string]bool) {
	for _, spec := range d.Specs {
		switch s := spec.(type) {
		case *ast.TypeSpec:
			detail := "type " + s.Name.Name + " " + typeShape(s.Type)
			p.add(&langfeat.UnimportedSymbol{Name: s.Name.Name, Kind: langfeat.KindType, Detail: detail}, specDoc(s.Doc, d), deprecated)
		case *ast.ValueSpec:
			kind, keyword := langfeat.KindVar, "var "
			if d.Tok == token.CONST {
				kind, keyword = langfeat.KindConst, "const "
			}
			for _, name := range s.Names {
				detail := keyword + name.Name
				if s.Type != nil {
					detail += " " + types.ExprString(s.Type)
				}
				p.add(&langfeat.UnimportedSymbol{Name: name.Name, Kind: kind, Detail: detail}, specDoc(s.Doc, d), deprecated)
			}
		}
	}
}

// specDoc returns the comment documenting a spec of d: its own, or else
// that of the declaration.
func specDoc(own *ast.CommentGroup, d *ast.GenDecl) *ast.CommentGroup {
	if own != nil {
		return own
	}
	return d.Doc
}

// typeShape writes a type declaration's right side, leaving out the fields
// and methods of a literal type.
func typeShape(e ast.Expr) string {
	switch e.(type) {
	case *ast.StructType:
		return "struct"
	case *ast.InterfaceType:
		return "interface"
	}
	return types.ExprString(e)
}

// funcSymbol describes the function d declares.
func funcSymbol(d *ast.FuncDecl) langfeat.UnimportedSymbol {
	var params []string
	for _, field := range d.Type.Params.List {
		typ := types.ExprString(field.Type)
		if len(field.Names) == 0 {
			params = append(params, typ)
		}
		for _, name := range field.Names {
			params = append(params, name.Name+" "+typ)
		}
	}
	typeParams := ""
	if d.Type.TypeParams != nil {
		var list []string
		for _, field := range d.Type.TypeParams.List {
			for _, name := range field.Names {
				list = append(list, name.Name+" "+types.ExprString(field.Type))
			}
		}
		typeParams = "[" + strings.Join(list, ", ") + "]"
	}
	signature := strings.TrimPrefix(types.ExprString(d.Type), "func")
	return langfeat.UnimportedSymbol{
		Name: d.Name.Name, Kind: langfeat.KindFunc,
		Detail:   "func " + d.Name.Name + typeParams + signature,
		TypeArgs: explicitTypeParams(d.Type), Params: params,
	}
}

// explicitTypeParams returns the names of fn's type parameters if some of
// them cannot be inferred from arguments, and so a call must write them.
func explicitTypeParams(fn *ast.FuncType) []string {
	if fn.TypeParams == nil {
		return nil
	}
	constraints := map[string]ast.Expr{}
	var names []string
	for _, field := range fn.TypeParams.List {
		for _, name := range field.Names {
			names = append(names, name.Name)
			constraints[name.Name] = field.Type
		}
	}
	inferred := map[string]bool{}
	var mark func(e ast.Expr)
	mark = func(e ast.Expr) {
		ast.Inspect(e, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if ok && constraints[id.Name] != nil && !inferred[id.Name] {
				inferred[id.Name] = true
				mark(constraints[id.Name]) // "S ~[]E" infers E from S
			}
			return true
		})
	}
	for _, field := range fn.Params.List {
		mark(field.Type)
	}
	if len(inferred) == len(names) {
		return nil
	}
	return names
}
