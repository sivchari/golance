package rename

// This file decides what of a package's directory moves with the package, and
// refuses a move that would leave something unable to find what it reads.

import (
	"go/parser"
	"go/scanner"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/mod/modfile"
)

// layout is how a package's directory is divided by its move.
type layout struct {
	old, new string
	// stay names the subdirectories holding a package, which keep their path.
	stay map[string]bool
	// files and dirs name what moves.
	files, dirs []string
	// movedGo lists the Go files of the moving subdirectories.
	movedGo []string
}

// inside reports whether path is dir or below it.
func inside(dir, path string) bool {
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}

// to returns where path is after the move.
func (l *layout) to(path string) string {
	if !inside(l.old, path) {
		return path
	}
	rel := strings.TrimPrefix(strings.TrimPrefix(path, l.old), string(filepath.Separator))
	first, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
	if l.stay[first] {
		return path
	}
	return filepath.Join(l.new, rel)
}

// toolIgnores reports whether the go command leaves a directory of name out of
// a module's packages.
func toolIgnores(name string) bool {
	return name == "testdata" || strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".")
}

// divide lays out the move of dir to next: its files move, and so does every
// subdirectory holding no package of the module.
func divide(dir, next string) (*layout, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, refusef("cannot rename: %v", err)
	}
	l := &layout{old: dir, new: next, stay: make(map[string]bool)}
	for _, e := range entries {
		name := e.Name()
		full := filepath.Join(dir, name)
		switch {
		case !e.IsDir():
			if err := l.checkLink(full, e.Type()); err != nil {
				return nil, err
			}
			l.files = append(l.files, name)
		case !toolIgnores(name) && holdsGo(full):
			l.stay[name] = true
		case inside(full, next):
			return nil, refusef("cannot move the package into its own directory %s", full)
		default:
			if err := l.walk(full); err != nil {
				return nil, err
			}
			l.dirs = append(l.dirs, name)
		}
	}
	return l, nil
}

// holdsGo reports whether there is a Go file in dir or below it.
func holdsGo(dir string) bool {
	found := false
	// A directory that cannot be read is taken to hold one, and stays.
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(path, ".go") {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found || err != nil
}

// walk records the Go files below a moving directory and checks its links.
func (l *layout) walk(dir string) error {
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasSuffix(path, ".go") && d.Type().IsRegular() {
			l.movedGo = append(l.movedGo, path)
		}
		return l.checkLink(path, d.Type())
	})
	if err != nil {
		return refusef("cannot rename: %v", err)
	}
	return nil
}

// checkLink refuses a relative symbolic link leaving the directory, which
// would lead elsewhere after the move.
func (l *layout) checkLink(path string, mode fs.FileMode) error {
	if mode&fs.ModeSymlink == 0 {
		return nil
	}
	target, err := os.Readlink(path)
	if err != nil {
		return refusef("cannot rename: %v", err)
	}
	if !filepath.IsAbs(target) && !inside(l.old, filepath.Join(filepath.Dir(path), target)) {
		return refusef("cannot rename: the symbolic link %s would no longer lead to %s", path, target)
	}
	return nil
}

// check refuses the move of p as l lays it out if an import, an embedding, a
// replacement or a test would lose what it names.
func (l *layout) check(src *Source, packages map[string]*dirPackage, p *dirPackage, modDir string) error {
	for _, check := range []func() error{
		func() error { return l.checkImports(src, packages, p) },
		func() error { return l.checkEmbeds(p) },
		func() error { return l.checkParentEmbeds(src, modDir) },
		func() error { return l.checkReplacements(src, modDir) },
		func() error { return l.checkTestPaths(packages) },
	} {
		if err := check(); err != nil {
			return err
		}
	}
	return nil
}

// checkImports refuses the move if a package below a moving directory is
// imported, or one of the files moving with such a directory imports p: no
// such import is rewritten.
func (l *layout) checkImports(src *Source, packages map[string]*dirPackage, p *dirPackage) error {
	moving := func(path string) bool {
		rel, below := strings.CutPrefix(path, p.path+"/")
		first, _, _ := strings.Cut(rel, "/")
		return below && slices.Contains(l.dirs, first)
	}
	for _, path := range slices.Sorted(maps.Keys(packages)) {
		for _, f := range packages[path].files {
			if i := slices.IndexFunc(f.imports, moving); i >= 0 {
				return refusef("cannot rename: %s imports %s, which would move", f.path, f.imports[i])
			}
		}
	}
	for _, file := range l.movedGo {
		data, err := src.ReadFile(file)
		if err != nil {
			return refusef("cannot rename: %v", err)
		}
		// What a broken test fixture still declares is checked.
		parsed, _ := parser.ParseFile(token.NewFileSet(), file, data, parser.ImportsOnly)
		if parsed == nil {
			continue
		}
		for _, spec := range parsed.Imports {
			if value, err := strconv.Unquote(spec.Path.Value); err == nil && (value == p.path || moving(value)) {
				return refusef("cannot rename: %s imports %s, and its import would not be rewritten", file, value)
			}
		}
	}
	return nil
}

// embedPatterns returns the patterns of the go:embed directives of src.
func embedPatterns(src []byte) []string {
	var out []string
	for _, line := range strings.Split(string(src), "\n") {
		args, ok := strings.CutPrefix(strings.TrimSpace(line), "//go:embed ")
		for ok {
			args = strings.TrimSpace(args)
			if args == "" {
				break
			}
			var pattern string
			if quoted, err := strconv.QuotedPrefix(args); err == nil {
				args = args[len(quoted):]
				pattern, _ = strconv.Unquote(quoted)
			} else {
				pattern, args, _ = strings.Cut(args, " ")
			}
			out = append(out, strings.TrimPrefix(pattern, "all:"))
		}
	}
	return out
}

// embedded returns the files and directories of dir that the go:embed
// directives of src name.
func embedded(dir string, src []byte) []string {
	var out []string
	for _, pattern := range embedPatterns(src) {
		// A malformed pattern already keeps the package from building.
		matches, err := fs.Glob(os.DirFS(dir), pattern)
		if err != nil {
			continue
		}
		for _, m := range matches {
			out = append(out, filepath.Join(dir, filepath.FromSlash(m)))
		}
	}
	return out
}

// checkEmbeds refuses the move if p embeds what stays behind.
func (l *layout) checkEmbeds(p *dirPackage) error {
	for _, f := range p.files {
		for _, match := range embedded(l.old, f.data) {
			if l.to(match) == match {
				return refusef("cannot rename: %s embeds %s, which holds a package and stays", f.path, match)
			}
		}
	}
	return nil
}

// checkParentEmbeds refuses the move if a directory above embeds what moves.
func (l *layout) checkParentEmbeds(src *Source, modDir string) error {
	for dir := filepath.Dir(l.old); inside(modDir, dir); dir = filepath.Dir(dir) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return refusef("cannot rename: %v", err)
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
				continue
			}
			file := filepath.Join(dir, e.Name())
			data, err := src.ReadFile(file)
			if err != nil {
				return refusef("cannot rename: %v", err)
			}
			for _, match := range embedded(dir, data) {
				if inside(l.old, match) || inside(match, l.old) {
					return refusef("cannot rename: %s embeds %s, which would move", file, match)
				}
			}
		}
	}
	return nil
}

// checkReplacements refuses the move if go.mod replaces a module with a
// directory that moves.
func (l *layout) checkReplacements(src *Source, modDir string) error {
	file := filepath.Join(modDir, "go.mod")
	data, err := src.ReadFile(file)
	if err != nil {
		return refusef("cannot rename: %v", err)
	}
	mod, err := modfile.Parse(file, data, nil)
	if err != nil {
		return refusef("cannot rename: %v", err)
	}
	for _, r := range mod.Replace {
		// A replacement by a directory has no version.
		if r.New.Version != "" {
			continue
		}
		target := filepath.FromSlash(r.New.Path)
		if !filepath.IsAbs(target) {
			target = filepath.Join(modDir, target)
		}
		if l.to(target) != target {
			return refusef("cannot rename: go.mod replaces %s with %s, which would move", r.Old.Path, r.New.Path)
		}
	}
	return nil
}

// checkTestPaths refuses the move if a test names, relative to its own
// directory, a file it would no longer find there.
func (l *layout) checkTestPaths(packages map[string]*dirPackage) error {
	for _, path := range slices.Sorted(maps.Keys(packages)) {
		for _, f := range packages[path].files {
			if !f.isTest() {
				continue
			}
			for _, name := range relativePaths(f.data) {
				if l.loses(f.path, name) {
					return refusef("cannot rename: %s would no longer find %q", f.path, name)
				}
			}
		}
	}
	return nil
}

// loses reports whether the file at from, naming name relative to its
// directory, names something else after the move.
func (l *layout) loses(from, name string) bool {
	target := filepath.Join(filepath.Dir(from), filepath.FromSlash(name))
	if !inside(l.old, target) && !inside(l.old, from) {
		return false
	}
	if _, err := os.Stat(target); err != nil {
		return false
	}
	return filepath.Join(filepath.Dir(l.to(from)), filepath.FromSlash(name)) != l.to(target)
}

// relativePaths returns the string literals of src that may be paths from its
// directory, a pattern cut to the directory it is in.
func relativePaths(src []byte) []string {
	fset := token.NewFileSet()
	var s scanner.Scanner
	s.Init(fset.AddFile("", fset.Base(), len(src)), src, nil, 0)
	var out []string
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			return out
		}
		if tok != token.STRING {
			continue
		}
		value, err := strconv.Unquote(lit)
		if err != nil {
			continue
		}
		if i := strings.IndexAny(value, "*?[%"); i >= 0 {
			value = value[:strings.LastIndexByte(value[:i], '/')+1]
		}
		if value != "." && value != ".." && !strings.Contains(value, "/") || filepath.IsAbs(value) {
			continue
		}
		out = append(out, value)
	}
}
