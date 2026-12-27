package check

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"

	"github.com/sivchari/golance/internal/typecheck"
)

// CompilesWith reports whether cp's unit, with content in place of the file at
// path, has no type error in that file it does not have as it is. The function
// bodies of the other files are not checked, and nothing is cached or
// published. It reports false when it cannot tell, as while dependencies are
// still being built.
func (e *Engine) CompilesWith(ctx context.Context, cp *CheckedPackage, path string, content []byte) (bool, error) {
	if cp.excludedFile != "" || cp.pkg == nil {
		return false, nil
	}
	after, ok, err := e.errorsWith(ctx, cp, path, content)
	if err != nil || !ok || len(after) == 0 {
		return ok && err == nil, err
	}
	before, ok, err := e.errorsWith(ctx, cp, path, cp.texts[path])
	if err != nil || !ok {
		return false, err
	}
	for msg, n := range after {
		if n > before[msg] {
			return false, nil
		}
	}
	return true, nil
}

// errorsWith counts, by message, the type errors in the file at path when
// cp's unit holds content there, and reports whether they are all of them.
func (e *Engine) errorsWith(ctx context.Context, cp *CheckedPackage, path string, content []byte) (errs map[string]int, complete bool, err error) {
	fset := token.NewFileSet()
	files := make([]*ast.File, 0, len(cp.files))
	found := false
	for _, f := range cp.files {
		name := cp.fset.File(f.FileStart).Name()
		text := cp.texts[name]
		if name == path {
			text, found = content, true
		}
		parsed, err := parser.ParseFile(fset, name, text, parser.ParseComments|parser.SkipObjectResolution)
		if name == path {
			if err != nil {
				return nil, false, nil //nolint:nilerr // content that does not parse does not compile
			}
		} else {
			dropBodies(parsed)
		}
		if parsed != nil {
			files = append(files, parsed)
		}
	}
	if !found {
		return nil, false, nil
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

	errs = map[string]int{}
	for _, terr := range typeErrs {
		if fset.PositionFor(terr.Pos, false).Filename == path {
			errs[terr.Msg]++
		}
	}
	return errs, true, nil
}

func dropBodies(file *ast.File) {
	if file == nil {
		return
	}
	for _, d := range file.Decls {
		if decl, ok := d.(*ast.FuncDecl); ok {
			decl.Body = nil
		}
	}
}
