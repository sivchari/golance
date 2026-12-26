package langfeat

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"go/types"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/tools/go/ast/astutil"
)

// goroot resolves the toolchain's GOROOT once: "go env GOROOT" is the
// supported way to locate it (runtime.GOROOT is deprecated since Go 1.24
// and wrong for a relocated binary), with the GOROOT environment variable
// as a fallback when the go binary is not on PATH.
var goroot = sync.OnceValue(func() string {
	if out, err := exec.Command("go", "env", "GOROOT").Output(); err == nil {
		if root := strings.TrimSpace(string(out)); root != "" {
			return root
		}
	}
	return os.Getenv("GOROOT")
})

// parseBuiltinFile parses the toolchain's $GOROOT/src/builtin/builtin.go —
// gopls's own resolution target for every universe (predeclared) identifier
// and the error interface's Error method (see gopls@v0.23.0's
// internal/golang/definition.go, builtinDecl; internal/cache/snapshot.go,
// Snapshot.BuiltinFile) — with comments (needed for hover doc text). Unlike
// a workspace or module-dependency package, builtin.go is never in any
// import graph (see internal/depcheck's package doc: nothing imports the
// pseudo-package "builtin"), so it needs its own dedicated resolution
// rather than routing through internal/depcheck.Provider's metadata-driven
// one. Called once per process on success, or at most once per
// builtinRetryInterval while failing — see loadBuiltinFile below, which
// memoizes it.
func parseBuiltinFile() (*ast.File, *token.FileSet, error) {
	root := goroot()
	if root == "" {
		return nil, nil, errors.New("langfeat: GOROOT could not be determined")
	}
	path := filepath.Join(root, "src", "builtin", "builtin.go")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
	if err != nil {
		return nil, nil, fmt.Errorf("langfeat: parse %s: %w", path, err)
	}
	return file, fset, nil
}

// builtinFileResult boxes parseBuiltinFile's three return values for
// builtinFileCache below.
type builtinFileResult struct {
	file *ast.File
	fset *token.FileSet
	err  error
}

// builtinRetryInterval bounds how often a failed parseBuiltinFile is
// retried: often enough that a transient failure (a slow/unavailable `go
// env` at startup) self-heals within a session, rarely enough that a
// permanently broken toolchain does not re-run `go env`/re-parse
// builtin.go on every hover/definition keystroke.
const builtinRetryInterval = 30 * time.Second

// builtinFileCache memoizes parseBuiltinFile, but only caches success for
// golance's lifetime; a failure (e.g. a transient `go env GOROOT` error)
// is cached only for builtinRetryInterval so a later call retries instead
// of leaving every builtin hover/definition/typeDefinition broken until
// restart. Guarded by mu rather than sync.OnceValue, which has no way to
// express "cache this outcome, but only conditionally forever".
var builtinFileCache struct {
	mu            sync.Mutex
	result        builtinFileResult
	have          bool
	lastTry       time.Time
	loggedFailure bool
}

// loadBuiltinFile returns builtinFileCache's memoized result, calling
// parseBuiltinFile if there is no cached success and either no attempt has
// been made yet or the last failed attempt is older than
// builtinRetryInterval. Logs a failure once per newly observed error so a
// broken GOROOT is diagnosable without spamming on every retry.
func loadBuiltinFile() (*ast.File, *token.FileSet, error) {
	builtinFileCache.mu.Lock()
	defer builtinFileCache.mu.Unlock()

	if builtinFileCache.have && builtinFileCache.result.err == nil {
		return builtinFileCache.result.file, builtinFileCache.result.fset, nil
	}
	if builtinFileCache.have && time.Since(builtinFileCache.lastTry) < builtinRetryInterval {
		return builtinFileCache.result.file, builtinFileCache.result.fset, builtinFileCache.result.err
	}

	file, fset, err := parseBuiltinFile()
	builtinFileCache.result = builtinFileResult{file: file, fset: fset, err: err}
	builtinFileCache.have = true
	builtinFileCache.lastTry = time.Now()
	if err != nil {
		if !builtinFileCache.loggedFailure {
			log.Printf("langfeat: %v; builtin hover/definition/typeDefinition unavailable until this succeeds", err)
			builtinFileCache.loggedFailure = true
		}
	} else {
		builtinFileCache.loggedFailure = false
	}
	return file, fset, err
}

// builtinDetail writes the signature of the builtin function name as
// builtin.go declares it, its type classes replaced by their common member,
// or returns "" if that cannot be read.
func builtinDetail(name string) string {
	file, fset, err := loadBuiltinFile()
	if err != nil {
		return ""
	}
	for _, decl := range file.Decls {
		d, ok := decl.(*ast.FuncDecl)
		if !ok || d.Name.Name != name || d.Recv != nil {
			continue
		}
		params, _ := builtinFields(fset, d.Type.Params)
		signature := "func(" + strings.Join(params, ", ") + ")"
		results, parens := builtinFields(fset, d.Type.Results)
		switch {
		case len(results) == 0:
			return signature
		case parens:
			return signature + " (" + strings.Join(results, ", ") + ")"
		}
		return signature + " " + results[0]
	}
	return ""
}

var builtinClasses = strings.NewReplacer("ComplexType", "complex128", "FloatType", "float64", "IntegerType", "int")

// builtinFields writes each parameter or result of list, and reports whether
// results so written need parentheses.
func builtinFields(fset *token.FileSet, list *ast.FieldList) (out []string, parens bool) {
	if list == nil {
		return nil, false
	}
	for i, field := range list.List {
		var b bytes.Buffer
		if err := printer.Fprint(&b, fset, field.Type); err != nil {
			continue
		}
		typ := builtinClasses.Replace(b.String())
		parens = parens || i > 0 || len(field.Names) > 0
		if len(field.Names) == 0 {
			out = append(out, typ)
		}
		for _, name := range field.Names {
			out = append(out, name.Name+" "+typ)
		}
	}
	return out, parens || len(out) > 1
}

// resolveBuiltinIdent resolves obj — a universe (predeclared) object or the
// error interface's Error method, both identified by types.Object.Pkg() ==
// nil — to its declaring identifier in builtin.go. Mirrors gopls's own
// two-branch dispatch (gopls@v0.23.0's internal/golang/definition.go,
// builtinDecl): a plain top-level declaration for a Parent() ==
// types.Universe object (a builtin type/func/const/var), or the error
// interface literal's sole method for the special-cased "Error" name. ok is
// false if obj is not actually a builtin, or GOROOT/builtin.go could not be
// resolved or parsed (a missing or corrupt toolchain install).
func resolveBuiltinIdent(obj types.Object) (id *ast.Ident, file *ast.File, fset *token.FileSet, ok bool) {
	load := loadBuiltinFile
	if obj.Pkg() == types.Unsafe {
		load = loadUnsafeFile
	}
	file, fset, err := load()
	if err != nil {
		return nil, nil, nil, false
	}
	switch {
	case obj.Parent() == types.Universe || obj.Pkg() == types.Unsafe:
		id = topLevelBuiltinIdent(file, obj.Name())
	case obj.Name() == "Error":
		id = errorMethodIdent(file)
	}
	if id == nil {
		return nil, nil, nil, false
	}
	return id, file, fset, true
}

// BuiltinPosition returns where obj, a predeclared object or the error
// interface's Error method, is declared in the toolchain's builtin.go.
func BuiltinPosition(obj types.Object) (token.Position, bool) {
	id, _, fset, ok := resolveBuiltinIdent(obj)
	if !ok {
		return token.Position{}, false
	}
	return fset.Position(id.Pos()), true
}

// hoverBuiltin fills in info.Signature/Doc for obj, a universe
// (predeclared) object or the error interface's Error method
// (obj.Pkg() == nil) — mirrors gopls's own hoverBuiltin (gopls@v0.23.0's
// internal/golang/hover.go): the Error method keeps info's
// already-computed types.ObjectString signature and gets no doc (gopls's
// own simplification for that one case — see its TODO — mirrored here
// rather than improved on, for parity); every other builtin gets its
// builtin.go declaration (rendered with its doc comment stripped out) as
// Signature, and that doc comment as Doc. info.Signature is left as its
// already-computed types.ObjectString fallback if GOROOT/builtin.go cannot
// be resolved or parsed (a missing or corrupt toolchain install).
func hoverBuiltin(obj types.Object, info *HoverInfo) {
	if obj.Name() == "Error" {
		return
	}
	id, file, fset, ok := resolveBuiltinIdent(obj)
	if !ok {
		return
	}
	signature, doc := builtinDeclText(fset, file, id)
	if signature != "" {
		info.Signature = signature
	}
	info.Doc = doc
}

// loadUnsafeFile parses the toolchain's unsafe.go, which documents the
// declarations of package unsafe.
func loadUnsafeFile() (*ast.File, *token.FileSet, error) {
	root := goroot()
	if root == "" {
		return nil, nil, errors.New("langfeat: GOROOT could not be determined")
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filepath.Join(root, "src", "unsafe", "unsafe.go"), nil, parser.ParseComments)
	if err != nil {
		return nil, nil, fmt.Errorf("langfeat: parse unsafe.go: %w", err)
	}
	return file, fset, nil
}

// topLevelBuiltinIdent returns the declaring identifier named name among
// file's top-level declarations (a *ast.FuncDecl's name, or a
// *ast.TypeSpec's/*ast.ValueSpec's, inside a *ast.GenDecl) — a manual walk
// rather than file.Scope's legacy ast.Object resolution (deprecated since
// Go 1.22 and never populated unless parsed without
// parser.SkipObjectResolution), for every builtin.go declaration kind
// BuiltinDefinition/Hover need to resolve (see resolveBuiltinIdent's Parent
// == types.Universe branch). nil if name has no top-level declaration.
func topLevelBuiltinIdent(file *ast.File, name string) *ast.Ident {
	for _, d := range file.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Name.Name == name {
				return d.Name
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					if s.Name.Name == name {
						return s.Name
					}
				case *ast.ValueSpec:
					for _, n := range s.Names {
						if n.Name == name {
							return n
						}
					}
				}
			}
		}
	}
	return nil
}

// errorMethodIdent returns the declaring identifier of the "Error" method
// inside file's "type error interface { Error() string }" declaration —
// the error interface's own sole method, resolveBuiltinIdent's special
// case for an object whose Name() is "Error" but whose Parent() is not
// types.Universe (see gopls's identical special case). nil if file has no
// such declaration.
func errorMethodIdent(file *ast.File) *ast.Ident {
	for _, d := range file.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range gd.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok || ts.Name.Name != errorName {
				continue
			}
			iface, ok := ts.Type.(*ast.InterfaceType)
			if !ok || iface.Methods == nil || len(iface.Methods.List) == 0 || len(iface.Methods.List[0].Names) == 0 {
				return nil
			}
			return iface.Methods.List[0].Names[0]
		}
	}
	return nil
}

// builtinTypeReplacer replaces builtin.go's synthetic "type classes" with
// their most common constituent type, mirroring gopls's own cosmetic
// substitution for a builtin's rendered signature (gopls@v0.23.0's
// internal/golang/types_format.go).
var builtinTypeReplacer = strings.NewReplacer(
	`ComplexType`, `complex128`,
	`FloatType`, `float64`,
	`IntegerType`, `int`,
)

// builtinDeclText renders the nearest enclosing *ast.GenDecl or
// *ast.FuncDecl around id as a signature, the declaration without its doc
// comment, printed with tabs as gopls prints it (unlike gofmt), and doc, that
// comment's text. Both are "" if id has no enclosing GenDecl/FuncDecl
// (unreachable for any real builtin.go declaration), and signature alone if
// printing fails.
func builtinDeclText(fset *token.FileSet, file *ast.File, id *ast.Ident) (signature, doc string) {
	path, _ := astutil.PathEnclosingInterval(file, id.Pos(), id.Pos())
	for _, n := range path {
		var docGroup *ast.CommentGroup
		var decl ast.Node
		switch d := n.(type) {
		case *ast.FuncDecl:
			docGroup = d.Doc
			stripped := *d
			stripped.Doc = nil
			decl = &stripped
		case *ast.GenDecl:
			docGroup = d.Doc
			stripped := *d
			stripped.Doc = nil
			decl = &stripped
		default:
			continue
		}
		var buf bytes.Buffer
		if err := (&printer.Config{Tabwidth: 8}).Fprint(&buf, fset, decl); err != nil {
			return "", docGroup.Text()
		}
		return builtinTypeReplacer.Replace(buf.String()), docGroup.Text()
	}
	return "", ""
}
