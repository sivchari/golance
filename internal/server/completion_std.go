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

// How long one completion request waits for work on a source tree not done
// yet, which goes on afterwards for the next request. Listing the standard
// library happens once, normally long before any request, and everything a
// list offers depends on it; reading one package is repeated for many.
const (
	stdIndexWait = time.Second
	stdReadWait  = 20 * time.Millisecond
)

// sourceLibrary reads from source the packages the import graph may lack,
// those of the standard library and of the required modules, as they are
// asked for: which packages there are, and what each exports. Nothing is
// type-checked, so that offering a package the workspace does not import
// costs no more memory than the names.
type sourceLibrary struct {
	mu    sync.Mutex
	index *sourceTree // the standard library this session completes from
	// modules are the trees of the modules required when the graph was
	// modulesOf.
	modules   []*sourceTree
	modulesOf weak.Pointer[graph.Snapshot]
}

// sharedTrees holds the source trees that the sessions of one Go environment
// share. A tree no session refers to any more is garbage collected.
type sharedTrees struct {
	mu    sync.Mutex
	byKey map[treeKey]weak.Pointer[sourceTree]
}

// of returns the tree for key, making it with create if no session holds
// one. created reports that it did.
func (x *sharedTrees) of(key *treeKey, create func() *sourceTree) (tree *sourceTree, created bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if held := x.byKey[*key].Value(); held != nil {
		return held, false
	}
	if x.byKey == nil {
		x.byKey = map[treeKey]weak.Pointer[sourceTree]{}
	}
	maps.DeleteFunc(x.byKey, func(_ treeKey, p weak.Pointer[sourceTree]) bool { return p.Value() == nil })
	tree = create()
	x.byKey[*key] = weak.Make(tree)
	return tree, true
}

// treeKey is what the listing of a source tree depends on: the directory,
// and the build context that selects files under it.
type treeKey struct {
	// module and dir are the path and directory of a required module, empty
	// for the standard library, whose GOROOT the next three tell.
	module, dir string

	// runtimeDir is the directory of "runtime" in the import graph, which
	// tells GOROOT. For a graph without it, the go command is asked instead,
	// in root and under env.
	runtimeDir, root, env string

	// toolchain tells apart what an upgrade put in the same GOROOT.
	toolchain string

	goos, goarch, tags string
	cgo                bool
}

// sourceTree lists the importable packages below one directory, the standard
// library's or a required module's, under one build context.
type sourceTree struct {
	key   treeKey
	build build.Context
	dir   string        // empty while GOROOT has to be asked for
	env   []string      // what the go command is asked under
	done  chan struct{} // closed once the fields below are set

	dirs   map[string]string   // directory by import path
	byName map[string][]string // import paths by package name

	mu       sync.Mutex
	packages map[string]*sourcePackage // by import path, as they are asked for
}

// sourcePackage is what one package of a source tree exports.
type sourcePackage struct {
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
func (s *Server) stdIndexOf(ctx context.Context, ws *workspace, deadline time.Time) (*sourceTree, bool) {
	index, started := s.stdReading(ws)
	return index, awaitStd(ctx, index.done, started, deadline)
}

// stdReading returns the reading of ws's standard library that s completes
// from, shared with every session of the same Go environment. started
// reports that this call began it.
func (s *Server) stdReading(ws *workspace) (index *sourceTree, started bool) {
	key, buildContext, env := stdSettings(ws)

	lib := &s.completions.std
	lib.mu.Lock()
	defer lib.mu.Unlock()
	if lib.index != nil && lib.index.key == key {
		return lib.index, false
	}
	index, started = s.primary().completions.shared.of(&key, func() *sourceTree {
		t := newSourceTree(&key, &buildContext)
		t.env = env
		if key.runtimeDir != "" {
			t.dir = filepath.Dir(key.runtimeDir)
		}
		return t
	})
	lib.index = index
	if started {
		s.listTrees([]*sourceTree{index})
	}
	return index, started
}

func newSourceTree(key *treeKey, buildContext *build.Context) *sourceTree {
	return &sourceTree{key: *key, build: *buildContext, dir: key.dir, done: make(chan struct{}), packages: map[string]*sourcePackage{}}
}

// listTrees lists each of trees in the background, as many at a time as there
// are index jobs, and closes its done.
func (s *Server) listTrees(trees []*sourceTree) {
	// The primary outlives every other session, so that a listing others
	// share does not end with the one that began it.
	primary := s.primary()
	listing := primary.spawn(func(ctx context.Context) {
		queue := make(chan *sourceTree)
		var wg sync.WaitGroup
		for range min(len(trees), primary.resolvedIndexJobs()) {
			wg.Go(func() {
				for t := range queue {
					if err := t.list(ctx); err != nil {
						primary.logger.Printf("server: listing packages: %v", err)
					}
					close(t.done)
				}
			})
		}
		for _, t := range trees {
			queue <- t
		}
		close(queue)
		wg.Wait()
	})
	if !listing {
		// Left empty, as when GOROOT cannot be found.
		for _, t := range trees {
			close(t.done)
		}
	}
}

// stdSettings returns what the standard library of ws is read by: the key
// telling readings apart, the build context selecting files, and the
// environment the go command runs with.
func stdSettings(ws *workspace) (key treeKey, buildContext build.Context, env []string) {
	buildContext = ws.snap.BuildContext()
	key = treeKey{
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

// list finds the importable packages below t's directory, until ctx ends. A
// directory that does not exist or cannot be read only leaves its packages
// out.
func (t *sourceTree) list(ctx context.Context) error {
	root := t.dir
	if root == "" {
		var err error
		if root, err = gorootSrc(ctx, t.key.root, t.env); err != nil {
			return err
		}
	}
	t.dirs, t.byName = map[string]string{}, map[string][]string{}
	err := filepath.WalkDir(root, func(file string, d fs.DirEntry, err error) error {
		switch {
		case ctx.Err() != nil:
			return filepath.SkipAll
		case err != nil:
			return nil //nolint:nilerr // keep walking past what cannot be read
		case d.IsDir():
			if file != root && t.skips(file, d.Name()) {
				return filepath.SkipDir
			}
		default:
			t.add(root, file)
		}
		return nil
	})
	for _, paths := range t.byName {
		slices.Sort(paths)
	}
	return err
}

// add records the package of file's directory, below root, if file is what
// tells it.
func (t *sourceTree) add(root, file string) {
	dir := filepath.Dir(file)
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return
	}
	importPath := path.Join(t.key.module, filepath.ToSlash(rel))
	if _, ok := t.dirs[importPath]; ok || importPath == "." || importPath == "builtin" || !buildsHere(&t.build, dir, filepath.Base(file)) {
		return
	}
	f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.PackageClauseOnly)
	if err != nil || f.Name.Name == mainPackage || f.Name.Name == "documentation" {
		return
	}
	t.dirs[importPath] = dir
	t.byName[f.Name.Name] = append(t.byName[f.Name.Name], importPath)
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

// skips reports whether the directory dir of t, called name, holds nothing to
// import from outside the tree.
func (t *sourceTree) skips(dir, name string) bool {
	switch {
	case name == "testdata" || name == "vendor" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_"):
		return true
	case t.key.module == "":
		return name == "internal" || name == "cmd"
	}
	// A nested module is listed on its own, if it is required.
	_, err := os.Stat(filepath.Join(dir, goModFile))
	return err == nil
}

// sourcePackageOf returns what the package at importPath of the listed tree
// exports, beginning to read it if needed. ok is false if it is not read by
// deadline.
func (s *Server) sourcePackageOf(ctx context.Context, tree *sourceTree, importPath string, deadline time.Time) (*sourcePackage, bool) {
	tree.mu.Lock()
	pkg, known := tree.packages[importPath]
	if !known {
		pkg = &sourcePackage{done: make(chan struct{})}
		tree.packages[importPath] = pkg
		dir := tree.dirs[importPath]
		reading := s.primary().spawn(func(context.Context) {
			defer close(pkg.done)
			pkg.read(&tree.build, dir)
		})
		if !reading {
			close(pkg.done)
		}
	}
	tree.mu.Unlock()
	return pkg, awaitStd(ctx, pkg.done, !known, deadline)
}

// sourceDoc returns the documentation of label in the package at importPath
// of tree, if that package has been read.
func sourceDoc(tree *sourceTree, importPath, label string) string {
	tree.mu.Lock()
	pkg, ok := tree.packages[importPath]
	tree.mu.Unlock()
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
func (p *sourcePackage) read(buildContext *build.Context, dir string) {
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

func (p *sourcePackage) add(symbol *langfeat.UnimportedSymbol, doc *ast.CommentGroup, deprecated map[string]bool) {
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
func (p *sourcePackage) addSpecs(d *ast.GenDecl, deprecated map[string]bool) {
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
