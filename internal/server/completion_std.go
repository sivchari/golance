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
	"weak"

	"github.com/sivchari/golance/internal/graph"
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
	mu    sync.Mutex
	index *stdIndex // the reading this session completes from
}

// stdIndexes holds the readings of the standard library that the sessions of
// one Go environment share. A reading no session refers to any more is
// garbage collected.
type stdIndexes struct {
	mu    sync.Mutex
	byKey map[stdKey]weak.Pointer[stdIndex]
}

// of returns the reading for key, making it with create if no session holds
// one. created reports that it did.
func (x *stdIndexes) of(key *stdKey, create func() *stdIndex) (index *stdIndex, created bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if held := x.byKey[*key].Value(); held != nil {
		return held, false
	}
	if x.byKey == nil {
		x.byKey = map[stdKey]weak.Pointer[stdIndex]{}
	}
	maps.DeleteFunc(x.byKey, func(_ stdKey, p weak.Pointer[stdIndex]) bool { return p.Value() == nil })
	index = create()
	x.byKey[*key] = weak.Make(index)
	return index, true
}

// stdKey is what a reading of the standard library depends on: the GOROOT,
// and the build context that selects files under it.
type stdKey struct {
	// runtimeDir is the directory of "runtime" in the import graph, which
	// tells GOROOT. For a graph without it, the go command is asked instead,
	// in root and under env.
	runtimeDir, root, env string

	// toolchain tells apart what an upgrade put in the same GOROOT.
	toolchain string

	goos, goarch, tags string
	cgo                bool
}

// stdIndex lists the importable packages of one GOROOT under one build
// context.
type stdIndex struct {
	key   stdKey
	build build.Context
	done  chan struct{} // closed once the fields below are set

	src    string
	paths  []string
	byName map[string][]string
	has    map[string]bool

	mu       sync.Mutex
	packages map[string]*stdPackage // by import path, as they are asked for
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
	index, started := s.stdReading(ws)
	return index, awaitStd(ctx, index.done, started, deadline)
}

// stdReading returns the reading of ws's standard library that s completes
// from, shared with every session of the same Go environment. started
// reports that this call began it.
func (s *Server) stdReading(ws *workspace) (index *stdIndex, started bool) {
	key, buildContext, env := stdSettings(ws)

	lib := &s.completions.std
	lib.mu.Lock()
	defer lib.mu.Unlock()
	if lib.index != nil && lib.index.key == key {
		return lib.index, false
	}
	// The primary outlives every other session, so that a reading others
	// share does not end with the one that began it.
	primary := s.primary()
	index, started = primary.completions.shared.of(&key, func() *stdIndex {
		return &stdIndex{key: key, build: buildContext, done: make(chan struct{}), packages: map[string]*stdPackage{}}
	})
	lib.index = index
	if started {
		filling := primary.spawn(func(ctx context.Context) {
			defer close(index.done)
			src := filepath.Dir(key.runtimeDir)
			if key.runtimeDir == "" {
				var err error
				if src, err = gorootSrc(ctx, key.root, env); err != nil {
					primary.logger.Printf("server: locating the standard library: %v", err)
					return
				}
			}
			index.fill(src)
		})
		if !filling {
			// Left empty, as when GOROOT cannot be found.
			close(index.done)
		}
	}
	return index, started
}

// stdSettings returns what the standard library of ws is read by: the key
// telling readings apart, the build context selecting files, and the
// environment the go command runs with.
func stdSettings(ws *workspace) (key stdKey, buildContext build.Context, env []string) {
	buildContext = ws.snap.BuildContext()
	key = stdKey{
		goos: buildContext.GOOS, goarch: buildContext.GOARCH, cgo: buildContext.CgoEnabled,
		tags:      strings.Join(buildContext.BuildTags, ","),
		toolchain: ws.snap.Toolchain().ID(),
	}
	for name, value := range ws.snap.LoadOptions().Env {
		env = append(env, name+"="+value)
	}
	slices.Sort(env)
	// Most programs depend on "runtime", which tells where GOROOT is
	// without asking the go command.
	if pkg, ok := ws.snap.Packages["runtime"]; ok {
		key.runtimeDir = pkg.Dir
	} else {
		key.root, key.env = ws.root, strings.Join(env, "\x00")
	}
	return key, buildContext, env
}

// warmStdIndex begins listing the standard library, so that completion does
// not wait for it.
func (s *Server) warmStdIndex(ctx context.Context) {
	if ws := s.workspace(); ws != nil {
		s.stdIndexOf(ctx, ws, time.Time{})
	}
}

// gorootSrc asks the go command, run in dir with env added to the process's
// own environment, where the standard library's sources are.
func gorootSrc(ctx context.Context, dir string, env []string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", "env", "GOROOT")
	cmd.Dir = dir
	cmd.Env = graph.MergeEnv(os.Environ(), env)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return filepath.Join(strings.TrimSpace(string(out)), "src"), nil
}

func (x *stdIndex) fill(src string) {
	x.src = src
	x.paths = packagesUnder(&x.build, src)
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
// root, a GOROOT's "src", as buildContext builds it. An unreadable directory
// only leaves its packages out.
func packagesUnder(buildContext *build.Context, root string) []string {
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
			if err == nil && rel != "." && rel != "builtin" && !found[filepath.ToSlash(rel)] && buildsHere(buildContext, filepath.Dir(file), d.Name()) {
				found[filepath.ToSlash(rel)] = true
			}
		}
		return nil
	})
	return slices.Sorted(maps.Keys(found))
}

// buildsHere reports whether dir's file of this name is part of its package
// under buildContext.
func buildsHere(buildContext *build.Context, dir, name string) bool {
	if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
		return false
	}
	match, err := buildContext.MatchFile(dir, name)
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
	index.mu.Lock()
	pkg, known := index.packages[importPath]
	if !known {
		pkg = &stdPackage{done: make(chan struct{})}
		index.packages[importPath] = pkg
		dir := filepath.Join(index.src, filepath.FromSlash(importPath))
		reading := s.primary().spawn(func(context.Context) {
			defer close(pkg.done)
			pkg.read(&index.build, dir)
		})
		if !reading {
			close(pkg.done)
		}
	}
	index.mu.Unlock()
	return pkg, awaitStd(ctx, pkg.done, !known, deadline)
}

// stdDoc returns the documentation of label in the standard package at
// importPath, if that package has been read.
func (s *Server) stdDoc(importPath, label string) string {
	lib := &s.completions.std
	lib.mu.Lock()
	index := lib.index
	lib.mu.Unlock()
	if index == nil {
		return ""
	}
	index.mu.Lock()
	pkg, ok := index.packages[importPath]
	index.mu.Unlock()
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
// dir that buildContext builds. A file that cannot be read or parsed
// contributes what it can.
func (p *stdPackage) read(buildContext *build.Context, dir string) {
	p.docs = map[string]string{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		if entry.IsDir() || !buildsHere(buildContext, dir, entry.Name()) {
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
