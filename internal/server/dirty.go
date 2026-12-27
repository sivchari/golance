package server

import (
	"crypto/sha256"
	"os"
	"path/filepath"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/diff"
)

// diskReadFile reads path's on-disk content directly, bypassing the
// overlay. Documents in an LSP session are always addressed by a
// client-provided URI naming a file the client itself is editing, the same
// trust boundary os.ReadFile-based file reading elsewhere in this server
// (and in overlay.Overlay.ReadFile) already relies on.
func diskReadFile(path string) ([]byte, error) {
	return os.ReadFile(filepath.Clean(path))
}

// dirtyLines returns path's on-disk (saved) and editor-buffer (overlay)
// content if path is currently open with unsaved changes. ok is false if
// path is not open, its saved content cannot be read, or its saved and
// overlay content are identical, returning neither content: [diff.LineMap]
// then keeps every line number.
func (s *Server) dirtyLines(path string) (saved, dirty []byte, ok bool) {
	text, _, hash, open := s.overlay.Get(uri.File(path))
	if !open {
		return nil, nil, false
	}
	disk, err := diskReadFile(path)
	if err != nil {
		return nil, nil, false
	}
	if sha256.Sum256(disk) == hash {
		return nil, nil, false
	}
	return disk, text, true
}

// correctQueryLine maps line — a 1-based line number against path's
// current editor buffer — back to the on-disk line the facts index was
// built from, if path has unsaved changes.
func (s *Server) correctQueryLine(path string, line uint32) uint32 {
	saved, dirty, _ := s.dirtyLines(path)
	return diff.LineMap(dirty, saved)(line)
}

// correctResultRange converts a facts-index (on-disk) span in file — a
// 1-based line and a [col, endCol) 1-based byte-column range on it — into
// an LSP Range against file's current editor-buffer content, first
// correcting the line number for unsaved edits if file has any.
func (s *Server) correctResultRange(file string, line, col, endCol uint32) (protocol.Range, bool) {
	saved, dirty, _ := s.dirtyLines(file)
	text, err := s.overlay.ReadFile(file)
	if err != nil {
		return protocol.Range{}, false
	}
	return xrefRangeToLSP(text, diff.LineMap(saved, dirty)(line), col, endCol)
}
