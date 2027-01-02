package server

import (
	"cmp"
	"context"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"strings"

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
	namedPackage
	name string
	tier int
	// importers is how many packages of the workspace import it.
	importers int
}

// unimportedLookup gathers, for one request, the packages of the workspace's
// import graph, of the standard library and of the required modules that the
// file at the cursor could import.
type unimportedLookup struct {
	s   *Server
	ctx context.Context
	ws  *workspace
	cp  *check.CheckedPackage
	cf  checkedFileResult

	own      string        // the import path of the file's package
	trees    []*sourceTree // those listed
	unlisted bool          // some are not yet
	sibling  map[string]bool
	// used is, by import path, how many packages of the workspace import each
	// package that is one of the workspace's or imported by it.
	used     map[string]int
	imported map[string]bool // by the file itself
	// declared, if set, reports the names not to offer a package under (see
	// langfeat.UnimportedContext).
	declared func(name string) bool
}

// graphLookup returns a lookup over the import graph of ws alone.
func graphLookup(ws *workspace, cp *check.CheckedPackage) *unimportedLookup {
	l := rankingLookup(ws, cp.PkgPath(), importedPackagePaths(cp))
	l.cp, l.imported = cp, importedPackagePaths(cp)
	return l
}

// rankingLookup returns a lookup over the import graph of ws for a file of the
// package own, whose files import sibling.
func rankingLookup(ws *workspace, own string, sibling map[string]bool) *unimportedLookup {
	l := &unimportedLookup{ws: ws, own: own, sibling: sibling, used: map[string]int{}}
	if ws.snap == nil {
		return l
	}
	for path, pkg := range ws.snap.Packages {
		if !pkg.Root {
			continue
		}
		l.used[path] += 0 // the workspace's own, imported or not
		imports := slices.Concat(pkg.Imports, pkg.TestImports)
		slices.Sort(imports)
		for _, p := range slices.Compact(imports) {
			l.used[p]++
		}
	}
	return l
}

// newUnimportedLookup returns the lookup of one completion request, over
// the source trees too as far as they have been listed.
func (s *Server) newUnimportedLookup(ctx context.Context, ws *workspace, cf checkedFileResult, readyOnly bool) *unimportedLookup {
	l := graphLookup(ws, cf.cp)
	l.s, l.ctx, l.cf = s, ctx, cf
	trees, all := s.completionTreesFor(ctx, ws, readyOnly)
	l.trees, l.unlisted = trees, !all
	// Only the file's own imports need no offering: one of another file's is
	// the likeliest to be wanted here. A file too broken to parse them keeps
	// the package's.
	if imported := importsOf(cf.path, cf.text); imported != nil {
		l.imported = imported
	}
	return l
}

// importsOf returns the paths that the file at path, whose text is src,
// imports, or nil if it is too broken to tell.
func importsOf(path string, src []byte) map[string]bool {
	f, _ := parser.ParseFile(token.NewFileSet(), path, src, parser.ImportsOnly)
	if f == nil {
		return nil
	}
	imported := map[string]bool{}
	for _, spec := range f.Imports {
		if p, err := strconv.Unquote(spec.Path.Value); err == nil {
			imported[p] = true
		}
	}
	return imported
}

// named returns the importable packages called name, best first.
func (l *unimportedLookup) named(name string) []packageChoice {
	var out []packageChoice
	for _, p := range packagesNamed(l.ws, name, l.trees) {
		if p.path == l.own || l.imported[p.path] || !importableFrom(l.own, p.path) {
			continue
		}
		importers, used := l.used[p.path]
		c := packageChoice{namedPackage: p, name: name, tier: tierDependency, importers: importers}
		switch {
		case l.sibling[p.path]:
			c.tier = tierSamePackage
		case used:
			c.tier = tierWorkspace
		case p.tree != nil && p.tree.key.module == "":
			c.tier = tierStandard
		}
		out = append(out, c)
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
	for _, tree := range l.trees {
		for name := range tree.byName {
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

// sortChoices sorts choices by tier and name, and those of one name by how
// much of the workspace imports them: of "sigs.k8s.io/yaml" and another
// "yaml", a workspace that mostly writes the former means it.
func sortChoices(choices []packageChoice) {
	slices.SortFunc(choices, func(a, b packageChoice) int {
		return cmp.Or(cmp.Compare(a.tier, b.tier), cmp.Compare(a.name, b.name),
			cmp.Compare(b.importers, a.importers), cmp.Compare(a.path, b.path))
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

// unimportedSourceDoc returns the documentation of label in a package called
// name whose source completion has read.
func (s *Server) unimportedSourceDoc(ctx context.Context, ws *workspace, name, label string) string {
	trees, _ := s.completionTrees(ctx, ws)
	for _, p := range packagesNamed(ws, name, trees) {
		if p.tree == nil {
			continue
		}
		if doc := sourceDoc(p.tree, p.path, label); doc != "" {
			return doc
		}
	}
	return ""
}
