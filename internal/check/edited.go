package check

import (
	"context"
	"crypto/sha256"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"weak"

	"github.com/sivchari/golance/internal/typecheck"
)

// CompilesWith reports whether cp's unit, with content in place of the file at
// filename, has no type error in that file it does not have as it is. Only the
// bodies of the functions content changes are checked, unless it changes a
// declaration they are typed by, and nothing but the answer is kept. It
// reports false when it cannot tell, as while dependencies are still being
// built.
func (e *Engine) CompilesWith(ctx context.Context, cp *CheckedPackage, filename string, content []byte) (bool, error) {
	if cp.excludedFile != "" || cp.pkg == nil {
		return false, nil
	}
	asked := editedUnit{unit: weak.Make(cp), filename: filename, content: sha256.Sum256(content)}
	if compiles, ok := e.compiled.get(asked); ok {
		return compiles, nil
	}
	compiles, complete, err := e.compilesWith(ctx, cp, filename, content)
	if err != nil {
		return false, err
	}
	// An answer given for want of dependencies may differ once they are there.
	if complete {
		e.compiled.put(asked, compiles)
	}
	return compiles, nil
}

// compilesWith answers CompilesWith, and reports whether all it takes to tell
// was there.
func (e *Engine) compilesWith(ctx context.Context, cp *CheckedPackage, filename string, content []byte) (compiles, complete bool, err error) {
	at := slices.IndexFunc(cp.files, func(f *ast.File) bool { return cp.fset.File(f.FileStart).Name() == filename })
	if at < 0 {
		return false, true, nil
	}
	// The other files are read as the unit was checked from them, so that only
	// the new content has to be parsed.
	was, wasTok := cp.files[at], cp.fset.File(cp.files[at].FileStart)
	others := make([]*token.File, 0, len(cp.files)-1)
	for i, f := range cp.files {
		if i != at {
			others = append(others, cp.fset.File(f.FileStart))
		}
	}
	fset := token.NewFileSet()
	fset.AddExistingFiles(others...)
	edited, err := parser.ParseFile(fset, filename, content, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return false, true, nil //nolint:nilerr // content that does not parse does not compile
	}

	q := e.newEditCheck(ctx, cp, at,
		declSource{was, wasTok, cp.texts[filename]},
		declSource{edited, fset.File(edited.FileStart), content},
	)
	after, complete, err := e.errorsIn(ctx, q, fset, edited)
	if err != nil || !complete || len(after) == 0 {
		return complete && err == nil, complete, err
	}
	wasSet := token.NewFileSet()
	wasSet.AddExistingFiles(append(others, wasTok)...)
	before, complete, err := e.errorsIn(ctx, q, wasSet, was)
	if err != nil || !complete {
		return false, complete, err
	}
	for msg, n := range after {
		if n > before[msg] {
			return false, true, nil
		}
	}
	return true, true, nil
}

// editCheck is what the checks of a file before and after an edit share.
type editCheck struct {
	cp *CheckedPackage
	// at is the index of the edited file in cp's unit.
	at int
	// all has every body of the file checked.
	all bool
	// checked names the functions whose bodies are checked when not all are.
	checked map[string]bool
	// used holds the imports the bodies left out refer to.
	used map[importUse]bool
}

// newEditCheck decides what to check of file at of cp's unit as it was and as
// it is edited. The bodies the edit leaves alone are left out only when
// nothing outside them can have changed what they mean.
func (e *Engine) newEditCheck(ctx context.Context, cp *CheckedPackage, at int, was, edited declSource) *editCheck {
	everything := &editCheck{cp: cp, at: at, all: true}
	if !slices.Equal(was.outsideBodies(), edited.outsideBodies()) {
		return everything
	}
	checked, dropped := changedBodies(was, edited)
	used := importsUsedIn(cp.info, cp.pkg, dropped)
	imp := e.newImporter(ctx)
	nameOf := func(path string) (string, bool) {
		pkg, err := imp.ImportFrom(path, cp.dir, 0)
		if err != nil {
			return "", false
		}
		return pkg.Name(), true
	}
	if importsReach(cp.pkg, was.file, edited.file, used, nameOf) {
		return everything
	}
	return &editCheck{cp: cp, at: at, checked: checked, used: used}
}

// errorsIn counts, by message, the type errors in file when it stands for the
// edited one of q's unit, and reports whether they are all of them.
func (e *Engine) errorsIn(ctx context.Context, q *editCheck, fset *token.FileSet, file *ast.File) (errs map[string]int, complete bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	cp := q.cp
	files := make([]*ast.File, len(cp.files))
	for i, f := range cp.files {
		switch {
		case i != q.at:
			files[i] = withoutBodies(f, nil)
		case q.all:
			files[i] = file
		default:
			files[i] = withoutBodies(file, q.checked)
		}
	}

	key := unitKeyFor(cp.pkgPath, cp.dir)
	problems := e.importRules(cp.pkgPath, files)
	imp := e.newImporter(ctx)
	_, _, typeErrs := e.checkUnit(key, fset, files, cp.pkgPath, cancelable(ctx, guard(imp, problems, nil)),
		typecheck.WithGoVersion(cp.pkg.GoVersion()), typecheck.WithArch(e.opts.Arch))
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if e.partial(imp, problems) {
		return nil, false, nil
	}
	typeErrs, _, _ = applyImportProblems(files, typeErrs, problems)

	name := fset.File(file.FileStart).Name()
	errs = map[string]int{}
	for _, terr := range typeErrs {
		if fset.PositionFor(terr.Pos, false).Filename == name && !unusedForWantOfBodies(cp.pkg, file, q.used, terr) {
			errs[terr.Msg]++
		}
	}
	return errs, true, nil
}

// declSource is a parsed file and the text it was parsed from.
type declSource struct {
	file *ast.File
	tok  *token.File
	text []byte
}

func (s declSource) textOf(n ast.Node) string {
	return string(s.text[s.tok.Offset(n.Pos()):s.tok.Offset(n.End())])
}

// outsideBodies returns the language version the file asks for and what it
// declares, but for its imports and the bodies of its functions.
func (s declSource) outsideBodies() []string {
	out := []string{s.file.GoVersion}
	for _, d := range s.file.Decls {
		switch decl := d.(type) {
		case *ast.FuncDecl:
			end := decl.End()
			if decl.Body != nil {
				end = decl.Body.Lbrace
			}
			out = append(out, string(s.text[s.tok.Offset(decl.Pos()):s.tok.Offset(end)]))
		case *ast.GenDecl:
			if decl.Tok != token.IMPORT {
				out = append(out, s.textOf(decl))
			}
		}
	}
	return out
}

// changedBodies returns the functions of edited whose bodies was does not have
// as they are, and the functions of was that are then left unchecked.
func changedBodies(was, edited declSource) (checked map[string]bool, dropped []*ast.FuncDecl) {
	had := map[string]bool{}
	for _, d := range was.file.Decls {
		if decl, ok := d.(*ast.FuncDecl); ok {
			had[was.textOf(decl)] = true
		}
	}
	checked = map[string]bool{}
	for _, d := range edited.file.Decls {
		if decl, ok := d.(*ast.FuncDecl); ok && !had[edited.textOf(decl)] {
			checked[funcKey(decl)] = true
		}
	}
	for _, d := range was.file.Decls {
		if decl, ok := d.(*ast.FuncDecl); ok && !checked[funcKey(decl)] {
			dropped = append(dropped, decl)
		}
	}
	return checked, dropped
}

// funcKey tells the functions of a file apart, but for its inits.
func funcKey(decl *ast.FuncDecl) string {
	if decl.Recv == nil || len(decl.Recv.List) == 0 {
		return decl.Name.Name
	}
	return types.ExprString(decl.Recv.List[0].Type) + "." + decl.Name.Name
}

// withoutBodies returns file with the functions not in keep declared only,
// leaving file itself as it is.
func withoutBodies(file *ast.File, keep map[string]bool) *ast.File {
	out := *file
	out.Decls = slices.Clone(file.Decls)
	for i, d := range out.Decls {
		if decl, ok := d.(*ast.FuncDecl); ok && decl.Body != nil && !keep[funcKey(decl)] {
			declared := *decl
			declared.Body = nil
			out.Decls[i] = &declared
		}
	}
	return &out
}

// importUse is an import referred to: its path, and the name it is referred to
// by, which is "." for a member named without one.
type importUse struct {
	path, name string
}

// importsUsedIn returns the imports of pkg that decls refer to.
func importsUsedIn(info *types.Info, pkg *types.Package, decls []*ast.FuncDecl) map[importUse]bool {
	used := map[importUse]bool{}
	for _, decl := range decls {
		ast.Inspect(decl, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			switch obj := info.Uses[id].(type) {
			case nil:
			case *types.PkgName:
				used[importUse{obj.Imported().Path(), obj.Name()}] = true
			default:
				if obj.Pkg() != nil && obj.Pkg() != pkg && obj.Parent() == obj.Pkg().Scope() {
					used[importUse{obj.Pkg().Path(), "."}] = true
				}
			}
			return true
		})
	}
	return used
}

// importsReach reports whether the imports of edited can change what a body
// left unchecked means: one that used holds is gone, or an added one hides a
// predeclared name or brings in names of its own. nameOf returns the name of
// the package at a path, and reports whether it is known.
func importsReach(pkg *types.Package, was, edited *ast.File, used map[importUse]bool, nameOf func(string) (string, bool)) bool {
	declared := func(spec *ast.ImportSpec) importUse {
		at, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return importUse{}
		}
		return importUse{at, importName(pkg, spec, at)}
	}
	has, had := map[importUse]bool{}, map[importUse]bool{}
	for _, spec := range edited.Imports {
		has[declared(spec)] = true
	}
	for _, spec := range was.Imports {
		use := declared(spec)
		had[use] = true
		if used[use] && !has[use] {
			return true
		}
	}
	return slices.ContainsFunc(edited.Imports, func(spec *ast.ImportSpec) bool {
		use := declared(spec)
		if had[use] {
			return false
		}
		if spec.Name == nil {
			name, known := nameOf(use.path)
			if !known {
				return true
			}
			use.name = name
		}
		return use.name == "." || types.Universe.Lookup(use.name) != nil
	})
}

// unusedForWantOfBodies reports whether terr calls unused an import of file
// that is referred to in a body left unchecked.
func unusedForWantOfBodies(pkg *types.Package, file *ast.File, used map[importUse]bool, terr types.Error) bool {
	if !strings.Contains(terr.Msg, "imported") || !strings.Contains(terr.Msg, "not used") {
		return false
	}
	for _, spec := range file.Imports {
		if terr.Pos < spec.Pos() || spec.End() < terr.Pos {
			continue
		}
		at, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return false
		}
		return used[importUse{at, importName(pkg, spec, at)}]
	}
	return false
}

// importName returns the name spec, which imports the package at at, declares
// in its file.
func importName(pkg *types.Package, spec *ast.ImportSpec, at string) string {
	if spec.Name != nil {
		return spec.Name.Name
	}
	for _, imported := range pkg.Imports() {
		if imported.Path() == at {
			return imported.Name()
		}
	}
	return path.Base(at)
}

// editedUnit is a question CompilesWith was asked: a checked unit, which a
// change to the package replaces, and the new content of one of its files.
type editedUnit struct {
	unit     weak.Pointer[CheckedPackage]
	filename string
	content  [sha256.Size]byte
}

// compiledCap is how many answers CompilesWith keeps: an editor asks for the
// actions of the same few places over and over.
const compiledCap = 64

// compiledMemo holds CompilesWith's latest answers. The zero value is empty.
type compiledMemo struct {
	mu      sync.Mutex
	answers map[editedUnit]bool
	order   []editedUnit
}

func (m *compiledMemo) get(asked editedUnit) (compiles, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	compiles, ok = m.answers[asked]
	return compiles, ok
}

func (m *compiledMemo) put(asked editedUnit, compiles bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.answers[asked]; ok {
		return
	}
	if m.answers == nil {
		m.answers = map[editedUnit]bool{}
	}
	if len(m.order) == compiledCap {
		delete(m.answers, m.order[0])
		m.order = m.order[1:]
	}
	m.answers[asked] = compiles
	m.order = append(m.order, asked)
}
