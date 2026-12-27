package server

// This file serves textDocument/rename and prepareRename from
// internal/rename, over every session that has the files involved, and the
// reference queries the index cannot answer because build constraints exclude
// their file.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"slices"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/rename"
	"github.com/sivchari/golance/internal/rpc"
	"github.com/sivchari/golance/internal/xref"
)

// handlePrepareRename answers textDocument/prepareRename: whether the
// identifier at the cursor can be renamed, and if so, its current range.
//
// It judges from the declaration alone, which the open file's check has
// already resolved. What depends on the uses or the new name is left to
// rename, which reads the packages involved.
func (s *Server) handlePrepareRename(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.PrepareRenameParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	path := p.TextDocument.URI.FsPath()
	if text, err := s.overlay.ReadFile(path); err == nil {
		if rng, ok := packageClauseAt(text, p.Position); ok {
			return s.preparePackageRename(path, rng)
		}
	}
	cf := s.identifierAt(ctx, p.TextDocument.URI, p.Position)
	if !cf.ok {
		return nil, nil
	}
	r, err := langfeat.PrepareRename(cf.cp, cf.path, cf.offset)
	if err != nil {
		s.logger.Printf("server: prepare rename %s: %v", cf.path, err)
		return nil, nil
	}
	if r == nil {
		return nil, nil
	}
	rng, ok := offsetRangeToLSP(cf.text, r.StartOffset, r.EndOffset)
	if !ok {
		return nil, nil
	}
	if err := s.awaitRenameIndex(ctx); err != nil {
		return nil, err
	}
	obj, err := langfeat.ObjectAt(cf.cp, cf.path, cf.offset)
	if err != nil {
		s.logger.Printf("server: prepare rename %s: %v", cf.path, err)
		return nil, nil
	}
	if err := s.renameable(cf.path, obj); err != nil {
		if errors.Is(err, rename.ErrNoIdentifier) {
			return nil, nil
		}
		return nil, s.renameError(cf.path, err)
	}
	return &rng, nil
}

// awaitRenameIndex holds a rename until every module's uses can be told,
// reporting why s's cannot.
func (s *Server) awaitRenameIndex(ctx context.Context) error {
	// Current: an edit that misses a use breaks the code.
	if err := s.awaitIndexes(ctx, needCurrent); err != nil {
		return err
	}
	if _, ok := s.resolverFor(ctx, needOpened); !ok {
		return s.indexUnavailableError(ctx, "rename")
	}
	return nil
}

// renameable reports why obj, named in file, cannot be renamed as far as its
// declaration tells.
func (s *Server) renameable(file string, obj types.Object) error {
	err := s.ownedRenameable(file, obj)
	if err == nil || s.set == nil || len(s.sessions()) == 1 {
		return err
	}
	// The package refused as foreign may be of a module not yet loaded.
	if err := s.set.completeForRename(); err != nil {
		return err
	}
	return s.ownedRenameable(file, obj)
}

func (s *Server) ownedRenameable(file string, obj types.Object) error {
	ws := s.workspace()
	if ws == nil {
		return rename.ErrNoIdentifier
	}
	var others map[string]bool // directories of every session's own packages
	if sessions := s.sessions(); len(sessions) > 1 {
		others = ownedDirs(sessions)
	}
	owned := func(importPath string) bool {
		p, ok := ws.snap.Package(importPath)
		return ok && (p.Root || others[p.Dir])
	}
	dir := filepath.Dir(file)
	for path, p := range ws.snap.Packages {
		if p.Dir == dir && owned(path) {
			// A name an import gives is the file's own, whatever declares
			// the package.
			if _, ok := obj.(*types.PkgName); ok {
				return nil
			}
			return rename.Renameable(obj, owned)
		}
	}
	// Build constraints can leave a directory of the workspace without a
	// package: what its files declare is renamed among them.
	if rel, err := filepath.Rel(ws.root, dir); err == nil && filepath.IsLocal(rel) &&
		obj != nil && obj.Pkg() != nil && check.Unlisted(obj.Pkg().Path()) {
		return rename.Renameable(obj, check.Unlisted)
	}
	return &rename.RefusalError{Reason: "cannot rename in " + dir + ": it is not a package of the workspace"}
}

// handleRename answers textDocument/rename with every edit the rename takes,
// or refuses it with the reason: never with a partial edit.
func (s *Server) handleRename(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.RenameParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	if err := s.awaitRenameIndex(ctx); err != nil {
		return nil, err
	}
	path := p.TextDocument.URI.FsPath()
	text, err := s.overlay.ReadFile(path)
	if err != nil {
		s.logger.Printf("server: rename: read %s: %v", path, err)
		return nil, nil
	}
	offset, ok := byteOffsetForPosition(text, p.Position)
	if !ok {
		return nil, rpc.NewError(int32(protocol.ErrorCodesInvalidRequest), "golance: no renameable symbol at this position")
	}
	if p.NewName == "" {
		return nil, refusal("golance: cannot rename to an empty name")
	}
	if _, ok := packageClauseAt(text, p.Position); ok {
		return s.renamePackage(ctx, path, p.NewName)
	}
	computed, ok, err := s.renameImportName(ctx, p.TextDocument.URI, p.Position, p.NewName)
	if !ok {
		computed, ok = s.renameChecked(ctx, p.TextDocument.URI, p.Position, p.NewName)
	}
	if !ok {
		computed, err = s.computeRename(ctx, rename.Position{File: path, Offset: offset}, p.NewName)
	}
	if errors.Is(err, rename.ErrNoIdentifier) {
		return nil, nil
	}
	if err != nil {
		return nil, s.renameError(path, err)
	}

	changes := make(map[uri.URI][]protocol.TextEdit, len(computed.edits))
	for file, edits := range computed.edits {
		out, err := renameTextEdits(file, computed.content[file], edits)
		if err != nil {
			return nil, err
		}
		changes[uri.File(file)] = out
	}
	return &protocol.WorkspaceEdit{Changes: changes}, nil
}

// renameTextEdits converts the edits of file, which apply to content, failing
// rather than dropping any: a partial edit would leave the code broken.
func renameTextEdits(file string, content []byte, edits []rename.Edit) ([]protocol.TextEdit, error) {
	positions := overlay.NewUTF16PositionConverter(content)
	out := make([]protocol.TextEdit, 0, len(edits))
	for _, e := range edits {
		start, startOK := positions.Position(e.Start)
		end, endOK := positions.Position(e.End)
		if !startOK || !endOK {
			return nil, refusal("golance: cannot rename: an edit of " + file + " could not be resolved against its contents")
		}
		out = append(out, protocol.TextEdit{Range: protocol.Range{Start: start, End: end}, NewText: e.NewText})
	}
	return out, nil
}

// renameError turns why a rename was not computed into the error answered:
// the client shows it to the user.
func (s *Server) renameError(path string, err error) error {
	s.logger.Printf("server: rename in %s: %v", path, err)
	var refused *rename.RefusalError
	var rpcErr *rpc.Error
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.As(err, &rpcErr):
		return rpcErr
	case errors.As(err, &refused):
		if ws := s.workspace(); ws != nil && refused.Dependency != "" && ws.depsInMutableDirs()[refused.Dependency] {
			return refusal("golance: cannot rename: the module declaring " + refused.Dependency + " is not loaded; open one of its files and retry")
		}
		return refusal("golance: " + refused.Reason)
	default:
		return refusal("golance: cannot rename: " + err.Error())
	}
}

// computedRename is a rename's edits in every session.
type computedRename struct {
	edits   map[string][]rename.Edit
	content map[string][]byte
}

// computeRename computes and verifies the rename of the identifier at seed.
func (s *Server) computeRename(ctx context.Context, seed rename.Position, newName string) (computedRename, error) {
	analyses, err := s.analyzeRename(ctx, seed, newName)
	if err != nil {
		return computedRename{}, err
	}
	out := mergeRename(analyses)
	for _, a := range analyses {
		if err := a.Verify(ctx, out.edits); err != nil {
			return computedRename{}, err
		}
	}
	return out, nil
}

// renameImportName computes the rename of an imported package's name, which
// only its file can use. ok is false if pos is not on one.
func (s *Server) renameImportName(ctx context.Context, u uri.URI, pos protocol.Position, newName string) (computedRename, bool, error) {
	cf := s.identifierAt(ctx, u, pos)
	if !cf.ok {
		return computedRename{}, false, nil
	}
	obj, err := langfeat.ObjectAt(cf.cp, cf.path, cf.offset)
	if err != nil {
		return computedRename{}, false, nil //nolint:nilerr // the full rename reports what is wrong with the position
	}
	name, ok := obj.(*types.PkgName)
	if !ok {
		return computedRename{}, false, nil
	}
	if err := s.renameable(cf.path, obj); err != nil {
		return computedRename{}, true, err
	}
	if cf.cp.Partial() || !cf.cp.Sound() {
		return computedRename{}, true, refusal("golance: cannot rename: the package of " + cf.path + " has errors, so the uses of " + name.Name() + " could not be resolved")
	}
	direct, err := rename.ImportName(checkedForRename(cf.cp), name, newName)
	return computedRename{edits: direct.Edits, content: direct.Content}, true, err
}

// checkedForRename is cp as a rename reads it.
func checkedForRename(cp *check.CheckedPackage) *rename.Checked {
	return &rename.Checked{
		Dir: cp.Dir(), Fset: cp.FileSet(), Files: cp.Files(),
		Package: cp.Package(), Info: cp.Info(), Content: cp.FileText,
	}
}

// renameChecked computes the rename from the open file's checked package
// alone, which answers for what no other package can name. ok is false if
// that is not enough.
func (s *Server) renameChecked(ctx context.Context, u uri.URI, pos protocol.Position, newName string) (computedRename, bool) {
	cf := s.identifierAt(ctx, u, pos)
	ws := s.workspace()
	if !cf.ok || ws == nil || cf.cp.Partial() || !cf.cp.Sound() || ws.graphSrc.FileExcluded(cf.path, s.overlay.ReadFile, s.overlay.IsOpen(cf.path)) {
		return computedRename{}, false
	}
	obj, err := langfeat.ObjectAt(cf.cp, cf.path, cf.offset)
	if err != nil || s.renameable(cf.path, obj) != nil {
		return computedRename{}, false
	}
	direct, ok := rename.FromChecked(s.renameSource(ctx, ws, nil), checkedForRename(cf.cp), rename.Position{File: cf.path, Offset: cf.offset}, newName)
	return computedRename{edits: direct.Edits, content: direct.Content}, ok
}

// analyzeRename analyzes the rename in every session having a file of a
// renamed declaration, until none of them finds a further declaration.
func (s *Server) analyzeRename(ctx context.Context, seed rename.Position, newName string) (map[*Server]*rename.Analysis, error) {
	sessions := s.sessions()
	var owned map[string]bool // directories of every session's own packages
	if len(sessions) > 1 {
		if err := s.set.completeForRename(); err != nil {
			return nil, err
		}
		owned = ownedDirs(sessions)
	}
	seeds := []rename.Position{seed}
	sources := make(map[*Server]*rename.Source)
	analyses := make(map[*Server]*rename.Analysis)
	for grown := true; grown; {
		grown = false
		for _, session := range sessions {
			ws := session.workspace()
			if ws == nil {
				continue
			}
			local := seedsIn(ws.snap, seeds)
			if len(local) == 0 {
				continue
			}
			if sources[session] == nil {
				sources[session] = session.renameSource(ctx, ws, owned)
			}
			a, err := rename.Analyze(ctx, sources[session], local, newName)
			if err != nil {
				return nil, err
			}
			analyses[session] = a
			for _, t := range a.Targets {
				if !slices.Contains(seeds, t) {
					seeds = append(seeds, t)
					grown = len(sessions) > 1
				}
			}
		}
	}
	if len(analyses) == 0 {
		return nil, rename.ErrNoIdentifier
	}
	return analyses, nil
}

// mergeRename unites the edits of every session's analysis.
func mergeRename(analyses map[*Server]*rename.Analysis) computedRename {
	out := computedRename{edits: make(map[string][]rename.Edit), content: make(map[string][]byte)}
	for _, a := range analyses {
		for file, edits := range a.Edits {
			out.edits[file] = append(out.edits[file], edits...)
			out.content[file] = a.Content[file]
		}
	}
	for file, edits := range out.edits {
		slices.SortFunc(edits, func(a, b rename.Edit) int { return cmp.Compare(a.Start, b.Start) })
		out.edits[file] = slices.Compact(edits)
	}
	return out
}

// ownedDirs returns the directories of the packages the sessions loaded as
// their own.
func ownedDirs(sessions []*Server) map[string]bool {
	out := make(map[string]bool)
	for _, s := range sessions {
		if ws := s.workspace(); ws != nil {
			for _, p := range ws.snap.Packages {
				if p.Root {
					out[p.Dir] = true
				}
			}
		}
	}
	return out
}

// seedsIn returns the seeds in a directory of one of snap's packages.
func seedsIn(snap *graph.Snapshot, seeds []rename.Position) []rename.Position {
	dirs := make(map[string]bool, len(snap.Packages))
	for _, p := range snap.Packages {
		dirs[p.Dir] = true
	}
	var out []rename.Position
	for _, seed := range seeds {
		if dirs[filepath.Dir(seed.File)] {
			out = append(out, seed)
		}
	}
	return out
}

// renameSource returns ws as a rename reads it. owned, if not nil, has the
// directories a rename may edit beyond ws's own root packages.
func (s *Server) renameSource(ctx context.Context, ws *workspace, owned map[string]bool) *rename.Source {
	src := &rename.Source{
		Snapshot:  ws.snap,
		ReadFile:  s.overlay.ReadFile,
		OpenFiles: s.overlay.OpenFiles(),
		Importer:  ws.imports(ctx),
		Cache:     &s.renames,
		GoVersion: s.moduleVersions.GoVersion,
		Platform: func(ctx context.Context, target *build.Context, paths []string) (types.ImporterFrom, error) {
			return s.platformImporter(ctx, ws, target, paths)
		},
	}
	if owned != nil {
		src.Owned = func(path string) bool {
			p, ok := ws.snap.Package(path)
			return ok && (p.Root || owned[p.Dir])
		}
	}
	return src
}

// excludedReferences answers a reference query at pos of path, a file build
// constraints exclude, which the index has nothing of. ok is false for any
// other file and if nothing could be resolved.
func (s *Server) excludedReferences(ctx context.Context, path string, pos protocol.Position, includeDecl bool) ([]xref.Location, bool) {
	ws := s.workspace()
	if ws == nil || !ws.graphSrc.FileExcluded(path, s.overlay.ReadFile, s.overlay.IsOpen(path)) {
		return nil, false
	}
	source, err := s.overlay.ReadFile(path)
	if err != nil {
		return nil, false
	}
	offset, ok := byteOffsetForPosition(source, pos)
	if !ok {
		return nil, false
	}
	refs, err := rename.References(ctx, s.renameSource(ctx, ws, nil), rename.Position{File: path, Offset: offset})
	if err != nil {
		if !errors.Is(err, rename.ErrNoIdentifier) {
			s.logger.Printf("server: references in excluded file %s: %v", path, err)
		}
		return nil, false
	}
	var out []xref.Location
	texts := make(map[string][]byte)
	for _, r := range refs {
		if r.Declaration && !includeDecl {
			continue
		}
		text, ok := texts[r.File]
		if !ok {
			if text, err = s.overlay.ReadFile(r.File); err != nil {
				s.logger.Printf("server: references in excluded file %s: %v", path, err)
				continue
			}
			texts[r.File] = text
		}
		line, col := lineColForByteOffset(text, r.Offset)
		out = append(out, xref.Location{File: r.File, Line: line, Col: col, EndCol: col + uint32(r.Length)}) //nolint:gosec // an identifier's length
	}
	return sortedLocations(out), true
}

// excludedIncomingCalls folds excludedReferences' answer into the calls of
// the functions they are in.
func (s *Server) excludedIncomingCalls(ctx context.Context, path string, pos protocol.Position) ([]protocol.CallHierarchyIncomingCall, bool) {
	locs, ok := s.excludedReferences(ctx, path, pos, false)
	if !ok {
		return nil, false
	}
	var out []protocol.CallHierarchyIncomingCall
	index := make(map[protocol.Location]int)
	for _, loc := range locs {
		text, err := s.overlay.ReadFile(loc.File)
		if err != nil {
			continue
		}
		fset := token.NewFileSet()
		file, _ := parser.ParseFile(fset, loc.File, text, parser.SkipObjectResolution)
		if file == nil {
			continue
		}
		at, atOK := byteOffsetForLineCol(text, loc.Line, loc.Col)
		end, endOK := byteOffsetForLineCol(text, loc.Line, loc.EndCol)
		rng, ok := offsetRangeToLSP(text, at, end)
		if !atOK || !endOK || !ok {
			continue
		}
		pkgPath, _ := s.pkgPathForFile(loc.File)
		item, ok := enclosingCallItem(fset, file, text, loc.File, pkgPath, at)
		if !ok {
			continue
		}
		key := protocol.Location{URI: item.URI, Range: item.Range}
		i, seen := index[key]
		if !seen {
			i = len(out)
			index[key] = i
			out = append(out, protocol.CallHierarchyIncomingCall{From: item})
		}
		out[i].FromRanges = append(out[i].FromRanges, rng)
	}
	return out, true
}
