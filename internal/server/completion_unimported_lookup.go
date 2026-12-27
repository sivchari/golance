package server

import (
	"bytes"
	"cmp"
	"context"
	"go/parser"
	"go/token"
	pathpkg "path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
)

// Which packages of one name are offered first, as gopls orders them, except
// that a package any of the workspace uses precedes the unused ones of the
// standard library.
const (
	tierSamePackage = iota // imported by another file of the package
	tierWorkspace          // of the workspace, or imported by it
	tierStandard
	tierDependency // only reached through other packages
)

// packageChoice is a package that can be imported into the file at the
// cursor.
type packageChoice struct {
	name, path string
	tier       int
	inGraph    bool // its types can be loaded
	relevance  float64
}

// unimportedLookup gathers, for one request, the packages of the workspace's
// import graph and of the standard library that the file at the cursor could
// import.
type unimportedLookup struct {
	s        *Server
	ctx      context.Context
	ws       *workspace
	cp       *check.CheckedPackage
	cf       checkedFileResult
	deadline time.Time

	std      *stdIndex // nil while it is being made
	sibling  map[string]bool
	used     map[string]bool
	imported map[string]bool // by the file itself
	// taken, if set, reports the names to leave out of packagesStartingWith.
	taken func(name string) bool

	gomod        func() []byte     // the go.mod above the file, nil if unknown
	requirements *requirements     // of gomod, nil until one is asked for
	memo         *requirementsMemo // of the go.mod files parsed before, or nil
}

// graphLookup returns a lookup over the import graph of ws alone.
func graphLookup(ws *workspace, cp *check.CheckedPackage) *unimportedLookup {
	l := &unimportedLookup{
		ws: ws, cp: cp,
		sibling:  importedPackagePaths(cp),
		used:     map[string]bool{},
		imported: importedPackagePaths(cp),
	}
	if ws.snap == nil {
		return l
	}
	for path, pkg := range ws.snap.Packages {
		if !pkg.Root {
			continue
		}
		l.used[path] = true
		for _, imports := range [][]string{pkg.Imports, pkg.TestImports} {
			for _, p := range imports {
				l.used[p] = true
			}
		}
	}
	return l
}

// newUnimportedLookup returns the lookup of one completion request, over
// the standard library too once that has been listed.
func (s *Server) newUnimportedLookup(ctx context.Context, ws *workspace, cf checkedFileResult) *unimportedLookup {
	l := graphLookup(ws, cf.cp)
	l.s, l.ctx, l.cf = s, ctx, cf
	l.gomod = func() []byte { return s.goMods.Load().above(s.overlay, cf.cp.Dir()) }
	l.memo = &s.requirements
	if index, ok := s.stdIndexOf(ctx, ws, s.stdDeadline(stdIndexWait)); ok {
		l.std = index
	}
	l.deadline = s.stdDeadline(stdReadWait)
	// Only the file's own imports need no offering: one of another file's is
	// the likeliest to be wanted here. A file too broken to parse them keeps
	// the package's.
	if f, _ := parser.ParseFile(token.NewFileSet(), cf.path, cf.text, parser.ImportsOnly); f != nil {
		l.imported = map[string]bool{}
		for _, spec := range f.Imports {
			if path, err := strconv.Unquote(spec.Path.Value); err == nil {
				l.imported[path] = true
			}
		}
	}
	return l
}

// choice describes the package name at path, and reports whether the file
// can import it.
func (l *unimportedLookup) choice(name, path string, inGraph bool) (packageChoice, bool) {
	own := l.cp.PkgPath()
	if path == own || l.imported[path] || !importableFrom(own, path) {
		return packageChoice{}, false
	}
	c := packageChoice{name: name, path: path, inGraph: inGraph, tier: tierDependency}
	switch {
	case l.sibling[path]:
		c.tier = tierSamePackage
	case l.used[path]:
		c.tier = tierWorkspace
	case l.std != nil && l.std.has[path]:
		c.tier = tierStandard
	}
	return c, true
}

// named returns the importable packages called name, best first.
func (l *unimportedLookup) named(name string) []packageChoice {
	var out []packageChoice
	inGraph := map[string]bool{}
	for _, path := range l.ws.pkgNameIndex[name] {
		inGraph[path] = true
		if c, ok := l.choice(name, path, true); ok {
			out = append(out, c)
		}
	}
	if l.std != nil {
		for _, path := range l.std.byName[name] {
			if inGraph[path] {
				continue
			}
			if c, ok := l.choice(name, path, false); ok {
				out = append(out, c)
			}
		}
	}
	sortChoices(out)
	return out
}

// packagesStartingWith returns the packages to offer for a bare name
// starting with prefix, at most maxUnimportedPackages of them, and whether
// there are more. As gopls does, it takes those of the import graph before
// the rest of the standard library, the most relevant first.
func (l *unimportedLookup) packagesStartingWith(prefix string) (candidates []langfeat.UnimportedPackageCandidate, more bool) {
	choices := slices.DeleteFunc(l.startingWith(prefix), func(c packageChoice) bool { return l.taken != nil && l.taken(c.name) })
	more = len(choices) > maxUnimportedPackages
	for i := range choices {
		choices[i].relevance = l.relevance(choices[i].path)
	}
	slices.SortStableFunc(choices, func(a, b packageChoice) int {
		if a.inGraph != b.inGraph {
			if a.inGraph {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(b.relevance, a.relevance), cmp.Compare(a.path, b.path))
	})
	for _, c := range choices[:min(len(choices), maxUnimportedPackages)] {
		candidates = append(candidates, langfeat.UnimportedPackageCandidate{Name: c.name, ImportPath: c.path, Relevance: c.relevance})
	}
	return candidates, more
}

// relevance rates the package at path as goimports does: the standard
// library above the workspace, that above what go.mod requires itself, that
// above what it requires only indirectly, and a later major version of a
// module above an earlier one.
func (l *unimportedLookup) relevance(path string) float64 {
	const standard, workspace, direct, indirect = 7, 6, 5, 4
	if l.std != nil && l.std.has[path] {
		return standard
	}
	if l.requirements == nil {
		l.requirements = l.memo.read(l.gomod)
	}
	if l.ws.snap != nil {
		if pkg := l.ws.snap.Packages[path]; pkg != nil && pkg.Root {
			return workspace + majorVersion(l.requirements.module)/1000
		}
	}
	for m := path; m != "."; m = pathpkg.Dir(m) {
		if only, ok := l.requirements.indirect[m]; ok {
			if only {
				return indirect + majorVersion(m)/1000
			}
			return direct + majorVersion(m)/1000
		}
	}
	if first, _, _ := strings.Cut(path, "/"); !strings.Contains(first, ".") {
		return standard
	}
	// Without a go.mod, what the workspace imports stands for what it requires.
	if len(l.requirements.indirect) == 0 && l.used[path] {
		return direct
	}
	return indirect
}

// requirements is what relevance takes from a go.mod. It is not written to
// once parsed, and so may be shared between requests.
type requirements struct {
	source   []byte // the go.mod
	module   string
	indirect map[string]bool // by required module path
}

// goModCache keeps, per directory, the go.mod above it as first read since the
// workspace was loaded: completion asks on every keystroke, and a change to a
// go.mod on disk loads the workspace again. The nil cache keeps nothing.
type goModCache struct{ dirs sync.Map } // directory to goModFound

type goModFound struct {
	path string
	data []byte
}

// above returns the content of the go.mod of dir or the nearest directory
// above it, as the editor holds it if it is open, or nil if none has one.
func (c *goModCache) above(files *overlay.Overlay, dir string) []byte {
	if found, ok := c.found(dir); ok {
		if files.IsOpen(found.path) {
			if data, err := files.ReadFile(found.path); err == nil {
				return data
			}
		}
		return found.data
	}
	for d := dir; ; d = filepath.Dir(d) {
		path := filepath.Join(d, "go.mod")
		if data, err := files.ReadFile(path); err == nil {
			// What the editor holds may never reach the disk.
			if c != nil && !files.IsOpen(path) {
				c.dirs.Store(dir, goModFound{path: path, data: data})
			}
			return data
		}
		if filepath.Dir(d) == d {
			return nil
		}
	}
}

// found returns what above has kept for dir.
func (c *goModCache) found(dir string) (goModFound, bool) {
	if c == nil {
		return goModFound{}, false
	}
	v, _ := c.dirs.Load(dir)
	found, ok := v.(goModFound)
	return found, ok
}

// requirementsMemo keeps the last go.mod parsed, which costs more than the
// rest of a request. The nil memo keeps nothing.
type requirementsMemo struct{ last atomic.Pointer[requirements] }

// read returns what the go.mod gomod returns, if it returns one, requires.
func (m *requirementsMemo) read(gomod func() []byte) *requirements {
	var source []byte
	if gomod != nil {
		source = gomod()
	}
	if m != nil {
		if last := m.last.Load(); last != nil && bytes.Equal(last.source, source) {
			return last
		}
	}
	out := parseRequirements(source)
	if m != nil {
		m.last.Store(out)
	}
	return out
}

// parseRequirements parses source, a go.mod; one that cannot be parsed
// requires nothing.
func parseRequirements(source []byte) *requirements {
	out := &requirements{source: source, indirect: map[string]bool{}}
	f, err := modfile.ParseLax("go.mod", source, nil)
	if err != nil {
		return out
	}
	if f.Module != nil {
		out.module = f.Module.Mod.Path
	}
	for _, r := range f.Require {
		out.indirect[r.Mod.Path] = r.Indirect
	}
	return out
}

// majorVersion returns the major version modulePath names, or 0 if it names
// none.
func majorVersion(modulePath string) float64 {
	_, suffix, _ := module.SplitPathVersion(modulePath)
	n, err := strconv.Atoi(strings.TrimLeft(suffix, "./v"))
	if err != nil {
		return 0
	}
	return float64(n)
}

// startingWith returns the importable packages whose name starts with
// prefix, best first.
func (l *unimportedLookup) startingWith(prefix string) []packageChoice {
	names := map[string]bool{}
	for name := range l.ws.pkgNameIndex {
		names[name] = strings.HasPrefix(name, prefix)
	}
	if l.std != nil {
		for name := range l.std.byName {
			names[name] = strings.HasPrefix(name, prefix)
		}
	}
	var out []packageChoice
	for name, matches := range names {
		if matches {
			out = append(out, l.named(name)...)
		}
	}
	sortChoices(out)
	return out
}

func sortChoices(choices []packageChoice) {
	slices.SortFunc(choices, func(a, b packageChoice) int {
		return cmp.Or(cmp.Compare(a.tier, b.tier), cmp.Compare(a.name, b.name), cmp.Compare(a.path, b.path))
	})
}

// importableFrom reports whether the package from may import path, going by
// the "internal" and "vendor" rules.
func importableFrom(from, path string) bool {
	slashed := "/" + path + "/"
	if strings.Contains(slashed, "/vendor/") {
		return false
	}
	i := strings.LastIndex(slashed, "/internal/")
	if i < 0 {
		return true
	}
	parent := strings.TrimPrefix(slashed[:i], "/")
	return parent != "" && strings.HasPrefix(from+"/", parent+"/")
}

// unimportedStdDoc returns the documentation of label in a standard package
// called name whose source completion has read.
func (s *Server) unimportedStdDoc(ctx context.Context, ws *workspace, name, label string) string {
	index, ok := s.stdIndexOf(ctx, ws, s.stdDeadline(stdIndexWait))
	if !ok {
		return ""
	}
	for _, path := range index.byName[name] {
		if doc := s.stdDoc(path, label); doc != "" {
			return doc
		}
	}
	return ""
}
