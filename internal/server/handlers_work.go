package server

// This file answers requests on go.work files.

import (
	"path/filepath"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/modfeat"
)

// answerWork answers method for a go.work: hover, completion and formatting,
// which is all gopls has for one beside diagnostics.
func (s *Server) answerWork(method string, r *modRequest) (any, error) {
	switch method {
	case protocol.MethodTextDocumentFormatting:
		return formatted(r, modfeat.FormatWork)
	case protocol.MethodTextDocumentHover:
		return s.workHover(r), nil
	case protocol.MethodTextDocumentCompletion:
		return workCompletion(r), nil
	}
	return noResult(method), nil
}

// workHover names the module of the use directive at the position.
func (s *Server) workHover(r *modRequest) any {
	f, _ := modfeat.ParseWork(r.path, r.text)
	offset, ok := r.offset()
	if f == nil || !ok {
		return nil
	}
	use, at, ok := modfeat.UseAt(f, r.text, offset)
	if !ok {
		return nil
	}
	modPath := filepath.Join(modfeat.UseDir(filepath.Dir(r.path), use), goModFile)
	text, err := s.overlay.ReadFile(modPath)
	if err != nil {
		return nil
	}
	mod, _ := modfeat.ParseMod(modPath, text)
	rng, ok := offsetRangeToLSP(r.text, at.Start, at.End)
	if mod == nil || mod.Module == nil || !ok {
		return nil
	}
	return &protocol.Hover{
		Contents: &protocol.MarkupContent{Kind: protocol.MarkupKindMarkdown, Value: mod.Module.Mod.Path},
		Range:    &rng,
	}
}

// workCompletion offers module directories for the use path being typed.
func workCompletion(r *modRequest) *protocol.CompletionList {
	out := &protocol.CompletionList{Items: []protocol.CompletionItem{}}
	f, _ := modfeat.ParseWork(r.path, r.text)
	offset, ok := r.offset()
	if f == nil || !ok {
		return out
	}
	use, at, ok := modfeat.UseAt(f, r.text, offset)
	if !ok {
		return out
	}
	for _, suffix := range modfeat.UseCompletions(filepath.Dir(r.path), use.Path[:offset-at.Start]) {
		out.Items = append(out.Items, protocol.CompletionItem{Label: suffix, InsertText: protocol.NewOptional(suffix)})
	}
	return out
}
