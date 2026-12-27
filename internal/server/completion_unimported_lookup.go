package server

import (
	"cmp"
	"context"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/langfeat"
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
	// declared, if set, reports the names not to offer a package under (see
	// langfeat.UnimportedContext).
	declared func(name string) bool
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
// there are more.
func (l *unimportedLookup) packagesStartingWith(prefix string) (candidates []langfeat.UnimportedPackageCandidate, more bool) {
	choices := l.startingWith(prefix)
	// Such a name takes no place among the few.
	if l.declared != nil {
		choices = slices.DeleteFunc(choices, func(c packageChoice) bool { return l.declared(c.name) })
	}
	more = len(choices) > maxUnimportedPackages
	for _, c := range choices[:min(len(choices), maxUnimportedPackages)] {
		candidates = append(candidates, langfeat.UnimportedPackageCandidate{Name: c.name, ImportPath: c.path})
	}
	return candidates, more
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
