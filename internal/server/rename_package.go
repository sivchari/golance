package server

// This file serves textDocument/rename on a package clause, which renames the
// package and moves its directory.

import (
	"cmp"
	"context"
	"errors"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"slices"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/rename"
)

// packageClauseAt returns the range of the package clause's name of src if pos
// is on it.
func packageClauseAt(src []byte, pos protocol.Position) (protocol.Range, bool) {
	offset, ok := byteOffsetForPosition(src, pos)
	if !ok {
		return protocol.Range{}, false
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", src, parser.PackageClauseOnly)
	if err != nil {
		return protocol.Range{}, false
	}
	start := fset.PositionFor(file.Name.Pos(), false).Offset
	if offset < start || offset > start+len(file.Name.Name) {
		return protocol.Range{}, false
	}
	return offsetRangeToLSP(src, start, start+len(file.Name.Name))
}

// preparePackageRename answers textDocument/prepareRename on the package
// clause of path: the client is offered the package's path to edit.
func (s *Server) preparePackageRename(path string, rng protocol.Range) (any, error) {
	ws := s.workspace()
	if ws == nil {
		return nil, nil
	}
	pkgPath, ok := s.pkgPathForFile(path)
	if !ok {
		return nil, nil
	}
	if !s.codeActionClient().renameFile {
		return nil, refusal("golance: cannot rename the package: the client does not support renaming files")
	}
	return &protocol.PrepareRenamePlaceholder{Range: rng, Placeholder: pkgPath}, nil
}

// renamePackage renames the package of path's directory to newName in every
// session that has it or imports it.
func (s *Server) renamePackage(ctx context.Context, path, newName string) (*protocol.WorkspaceEdit, error) {
	if !s.codeActionClient().renameFile {
		return nil, refusal("golance: cannot rename the package: the client does not support renaming files")
	}
	sessions := s.sessions()
	var owned map[string]bool
	if len(sessions) > 1 {
		if err := s.set.completeForRename(); err != nil {
			return nil, err
		}
		owned = ownedDirs(sessions)
	}
	var moved *rename.PackageMove
	edits := make(map[*Server]*rename.PackageMove)
	for _, session := range sessions {
		ws := session.workspace()
		if ws == nil {
			continue
		}
		m, err := rename.Package(ctx, session.renameSource(ctx, ws, owned), filepath.Dir(path), newName)
		if errors.Is(err, rename.ErrNoIdentifier) {
			continue
		}
		if err != nil {
			return nil, s.renameError(path, err)
		}
		edits[session] = &m
		moved = &m
	}
	if moved == nil {
		return nil, s.renameError(path, &rename.RefusalError{Reason: "cannot rename in " + filepath.Dir(path) + ": it is not a package of the workspace"})
	}
	return s.packageEdit(moved, edits)
}

// packageEdit is the workspace edit of a package's move: the sessions' edits
// united, then the files' renaming.
func (s *Server) packageEdit(moved *rename.PackageMove, sessions map[*Server]*rename.PackageMove) (*protocol.WorkspaceEdit, error) {
	content := make(map[string][]byte)
	all := make(map[string][]rename.Edit)
	for _, m := range sessions {
		for file, es := range m.Edits {
			for _, e := range es {
				if !slices.Contains(all[file], e) {
					all[file] = append(all[file], e)
				}
			}
			content[file] = m.Content[file]
		}
	}
	out := &protocol.WorkspaceEdit{}
	for _, file := range slices.Sorted(maps.Keys(all)) {
		es := all[file]
		slices.SortFunc(es, func(a, b rename.Edit) int { return cmp.Or(cmp.Compare(a.Start, b.Start), cmp.Compare(a.End, b.End)) })
		// Read before the edits are converted: a later change of the document
		// then leaves this version behind.
		_, version, _, open := s.overlay.Get(uri.File(file))
		textEdits, err := renameTextEdits(file, content[file], es)
		if err != nil {
			return nil, err
		}
		doc := &protocol.TextDocumentEdit{}
		doc.TextDocument.URI = uri.File(file)
		if open {
			doc.TextDocument.Version = &version
		}
		for i := range textEdits {
			doc.Edits = append(doc.Edits, &textEdits[i])
		}
		out.DocumentChanges = append(out.DocumentChanges, doc)
	}
	for _, name := range moved.Moved {
		out.DocumentChanges = append(out.DocumentChanges, &protocol.RenameFile{
			Kind:   "rename",
			OldURI: uri.File(filepath.Join(moved.OldDir, name)),
			NewURI: uri.File(filepath.Join(moved.NewDir, name)),
		})
	}
	// Left empty, the directory is no package either.
	if moved.RemoveDir && s.codeActionClient().deleteFile {
		out.DocumentChanges = append(out.DocumentChanges, &protocol.DeleteFile{Kind: "delete", URI: uri.File(moved.OldDir)})
	}
	return out, nil
}
