package server

import (
	"context"
	"encoding/json"
	"weak"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/rpc"
)

// registerSemanticHandlers registers textDocument/semanticTokens/full and
// textDocument/semanticTokens/range on s.rpc. Both run on the Interactive
// pool: like hover and completion, each operates on a single already-open
// document, not a workspace-wide query.
func (s *Server) registerSemanticHandlers() {
	s.rpc.Handle(protocol.MethodTextDocumentSemanticTokensFull, rpc.Interactive, s.forDocument(protocol.MethodTextDocumentSemanticTokensFull, (*Server).handleSemanticTokensFull))
	s.rpc.Handle(protocol.MethodTextDocumentSemanticTokensRange, rpc.Interactive, s.forDocument(protocol.MethodTextDocumentSemanticTokensRange, (*Server).handleSemanticTokensRange))
}

// semanticCheck returns the check path's semantic tokens are classified from
// and the content it checked, which is read from the check so that a
// concurrent edit cannot leave the two disagreeing. Both are nil if there is
// nothing to classify: the workspace did not load before ctx ended, or path is
// not part of a known package.
func (s *Server) semanticCheck(ctx context.Context, path string) (*check.CheckedPackage, []byte) {
	ws := s.waitWorkspace(ctx)
	if ws == nil {
		return nil, nil
	}
	cp, err := s.resolveFile(ctx, ws, path)
	if err != nil {
		s.logger.Printf("server: checked package for %s: %v", path, err)
		return nil, nil
	}
	text, ok := cp.FileText(path)
	if !ok {
		return nil, nil
	}
	return cp, text
}

// classifyTokens returns path's semantic tokens in cp, sorted by offset. ok is
// false if they could not be computed, which is logged.
func (s *Server) classifyTokens(cp *check.CheckedPackage, path string, text []byte) ([]langfeat.Token, bool) {
	if cp == nil {
		return nil, false
	}
	toks, err := langfeat.SemanticTokens(cp, path, text)
	if err != nil {
		s.logger.Printf("server: semantic tokens %s: %v", path, err)
		return nil, false
	}
	return toks, true
}

func (s *Server) handleSemanticTokensFull(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.SemanticTokensParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	path := p.TextDocument.URI.FsPath()
	cp, text := s.semanticCheck(ctx, path)
	from := answerSource{check: weak.Make(cp)}
	if kept, ok := s.answers.load(path, answerSemanticTokens, &from); ok {
		return kept, nil
	}
	toks, ok := s.classifyTokens(cp, path, text)
	result := &protocol.SemanticTokens{Data: s.encodeTokens(text, toks)}
	if ok {
		s.answers.store(path, answerSemanticTokens, &keptAnswer{from: from, result: result, size: 4 * len(result.Data)}, s.overlay.IsOpen)
	}
	return result, nil
}

func (s *Server) handleSemanticTokensRange(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.SemanticTokensRangeParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	path := p.TextDocument.URI.FsPath()
	cp, text := s.semanticCheck(ctx, path)
	toks, _ := s.classifyTokens(cp, path, text)
	return &protocol.SemanticTokens{Data: s.encodeTokens(text, tokensInRange(text, toks, p.Range))}, nil
}

// encodeTokens is Encode of what the client reads.
func (s *Server) encodeTokens(text []byte, toks []langfeat.Token) []uint32 {
	if filter := s.primary().tokenFilter.Load(); filter != nil {
		return langfeat.Encode(text, toks, *filter)
	}
	return langfeat.Encode(text, toks)
}

// tokensInRange returns the subset of toks (sorted by Range.StartOffset)
// that intersects rng, converting rng's LSP (UTF-16) positions to byte
// offsets against text. A position that does not resolve (rng comes from
// a stale client view of the document) falls back to the corresponding
// end of the file, so the request degrades to "everything from/to here"
// rather than silently returning nothing.
func tokensInRange(text []byte, toks []langfeat.Token, rng protocol.Range) []langfeat.Token {
	start, ok := byteOffsetForPosition(text, rng.Start)
	if !ok {
		start = 0
	}
	end, ok := byteOffsetForPosition(text, rng.End)
	if !ok {
		end = len(text)
	}
	out := make([]langfeat.Token, 0, len(toks))
	for _, t := range toks {
		if t.Range.StartOffset < end && t.Range.EndOffset > start {
			out = append(out, t)
		}
	}
	return out
}
