package server

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/stdversion"
)

// maxUnimportedPackages bounds how many shape-1 (bare package-name prefix)
// unimported candidates a completion response computes an import edit for
// — mirrors gopls's own maxUnimportedPackageNames. Matching workspace.
// pkgNameIndex against the typed prefix is cheap (a map scan), but turning
// each match into a CompletionItem parses, edits, and reformats the whole
// file (see langfeat.importInsertEdit), and a completion list cluttered
// with dozens of "import this and finish typing" entries is not useful
// anyway.
const maxUnimportedPackages = 5

// appendUnimported extends list with candidates from packages the file does
// not import, if any apply at cf's cursor — see langfeat.Unimported for how
// the position decides between shape 1 (a bare package-name prefix) and
// shape 2 (a qualified "pkg.Member" selector whose pkg is not imported). It
// marks list incomplete if it leaves out some that a later request, or a
// longer prefix, would offer.
func (s *Server) appendUnimported(ctx context.Context, cf checkedFileResult, list *langfeat.CompletionList) {
	ws := s.workspace()
	if ws == nil {
		list.IsIncomplete = true
		return
	}
	uctx, ok := langfeat.Unimported(cf.cp, cf.text, cf.path, cf.offset)
	if !ok {
		return
	}
	var items []langfeat.CompletionItem
	var incomplete bool
	if uctx.Selector == "" {
		items, incomplete = s.unimportedPackages(ctx, ws, cf, uctx.Prefix, list.Items)
	} else {
		// The import below waits for an index being opened.
		if s.warmOpen.wait(ctx) != nil {
			return
		}
		items, incomplete = s.unimportedMembers(ctx, ws, cf, uctx)
	}
	list.IsIncomplete = list.IsIncomplete || incomplete
	if len(items) > 0 {
		list.Items = langfeat.MergeUnimported(list.Items, items)
	}
}

// unimportedPackages returns, for a shape-1 lookup, the packages whose name
// starts with prefix and is not that of a candidate already offered.
func (s *Server) unimportedPackages(ctx context.Context, ws *workspace, cf checkedFileResult, prefix string, offered []langfeat.CompletionItem) (items []langfeat.CompletionItem, incomplete bool) {
	l := s.newUnimportedLookup(ctx, ws, cf)
	// Such a name is not offered again, so it takes no place among the few.
	labels := make(map[string]bool, len(offered))
	for i := range offered {
		labels[offered[i].Label] = true
	}
	declared := langfeat.NamesInScope(cf.cp, cf.path, cf.offset-len(prefix))
	l.taken = func(name string) bool { return labels[name] || declared(name) }
	candidates, more := l.packagesStartingWith(prefix)
	incomplete = l.std == nil || more
	if len(candidates) == 0 {
		return nil, incomplete
	}
	return langfeat.UnimportedPackageItems(cf.path, cf.text, prefix, candidates), incomplete
}

// unimportedPackageCandidates returns the packages of ws's import graph to
// offer for a bare name starting with prefix, in cp.
func unimportedPackageCandidates(ws *workspace, cp *check.CheckedPackage, prefix string) []langfeat.UnimportedPackageCandidate {
	candidates, _ := graphLookup(ws, cp).packagesStartingWith(prefix)
	return candidates
}

// unimportedMemberItems returns the candidates of a shape-2 "pkg.Prefix"
// lookup.
func (s *Server) unimportedMemberItems(ws *workspace, cf checkedFileResult, uctx langfeat.UnimportedContext) []langfeat.CompletionItem {
	items, _ := s.unimportedMembers(context.Background(), ws, cf, uctx)
	return items
}

// unimportedMembers resolves a shape-2 "pkg.Prefix" lookup: among the
// packages called uctx.Selector, it offers the matching members of every one
// of the first tier having any, as gopls does.
func (s *Server) unimportedMembers(ctx context.Context, ws *workspace, cf checkedFileResult, uctx langfeat.UnimportedContext) (items []langfeat.CompletionItem, incomplete bool) {
	l := s.newUnimportedLookup(ctx, ws, cf)
	choices := l.named(uctx.Selector)
	incomplete = l.std == nil

	var importErrs []string
	var groups [][]langfeat.CompletionItem // of the packages whose members matched
	for i, c := range choices {
		if len(groups) > 0 && c.tier != choices[i-1].tier {
			// A longer prefix may match none of these and some of those.
			incomplete = true
			break
		}
		members, pending, err := l.members(c, uctx.Prefix)
		if err != nil {
			importErrs = append(importErrs, fmt.Sprintf("%s: %v", c.path, err))
		}
		incomplete = incomplete || pending
		if len(members) > 0 {
			groups = append(groups, members)
		}
	}
	for _, group := range groups {
		items = append(items, group...)
	}
	// Logged only when nothing was found: one unusable package among several
	// of a name is ordinary.
	if len(items) == 0 && len(importErrs) > 0 {
		s.logger.Printf("server: unimported-member completion for %s.%s: %d candidate package(s) failed to import: %s",
			uctx.Selector, uctx.Prefix, len(importErrs), strings.Join(importErrs, "; "))
	}
	slices.SortStableFunc(items, func(a, b langfeat.CompletionItem) int { return strings.Compare(a.SortText, b.SortText) })
	return items, incomplete
}

// members returns the members of c matching prefix: from its types if the
// import graph has it and they can be loaded, and from its source if it is
// of the standard library. pending is true if a later request may find more.
func (l *unimportedLookup) members(c packageChoice, prefix string) (items []langfeat.CompletionItem, pending bool, err error) {
	candidate := langfeat.UnimportedPackageCandidate{Name: c.name, ImportPath: c.path}
	opts := l.s.completionSnippetOptions()
	if c.inGraph {
		pkg, err := l.ws.depCache.importer().ImportFrom(c.path, "", 0)
		if err == nil {
			items = langfeat.UnimportedMemberItems(l.cf.path, l.cf.text, prefix, candidate, pkg)
			items = l.availableMembers(c.path, items)
			langfeat.SnippetUnimportedCalls(items, pkg, l.cf.text, l.cf.offset, opts)
			return items, false, nil
		}
		// Export data is missing while the workspace is first indexed.
		if l.std == nil || !l.std.has[c.path] {
			return nil, true, err
		}
	}
	source, ok := l.s.stdPackageOf(l.ctx, l.std, c.path, l.deadline)
	if !ok {
		return nil, true, nil
	}
	items = langfeat.UnimportedSymbolItems(l.cf.path, l.cf.text, l.cf.offset, prefix, candidate, source.symbols, opts)
	return l.availableMembers(c.path, items), false, nil
}

// availableMembers drops the members of the package path that the Go version
// of the file does not have.
func (l *unimportedLookup) availableMembers(path string, items []langfeat.CompletionItem) []langfeat.CompletionItem {
	minor := langfeat.FileGoMinor(l.cp, l.cf.path)
	if minor == 0 {
		return items
	}
	return slices.DeleteFunc(items, func(item langfeat.CompletionItem) bool {
		return stdversion.Since(path, item.Label) > minor
	})
}

// importedPackagePaths returns the import path of every package any file of
// cp's package imports.
func importedPackagePaths(cp *check.CheckedPackage) map[string]bool {
	imports := cp.Package().Imports()
	out := make(map[string]bool, len(imports))
	for _, imp := range imports {
		out[imp.Path()] = true
	}
	return out
}
