package server

// This file answers requests on Go template files. As with gopls, the files of
// a template set are the open templates and, under the workspace, those with a
// templateExtensions extension.

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/modfeat"
	"github.com/sivchari/golance/internal/overlay"
	"github.com/sivchari/golance/internal/tmplfeat"
)

const (
	// templateWalkLimit bounds the entries one listing of templates visits.
	templateWalkLimit = 100_000
	// templateListAge is how long a listing is used when no watched-file
	// event says it changed, as for a client that watches nothing.
	templateListAge = 30 * time.Second
	sourceTemplate  = "template"
)

// templateState caches the template files of a session's workspace.
type templateState struct {
	mu sync.Mutex
	// listed is when paths was listed, and extensions for which setting.
	listed     time.Time
	extensions string
	paths      []string
	parsed     map[string]parsedTemplate
}

// parsedTemplate is a closed template as last read.
type parsedTemplate struct {
	modified time.Time
	size     int64
	file     *tmplfeat.File
}

// forgetTemplates makes the next request list the templates again.
func (s *Server) forgetTemplates() {
	s.templates.mu.Lock()
	defer s.templates.mu.Unlock()
	s.templates.listed = time.Time{}
}

// templateExtensions returns the templateExtensions setting.
func (s *Server) templateExtensions() []string {
	if exts := s.primary().templateExts.Load(); exts != nil {
		return *exts
	}
	return nil
}

// hasTemplateExtension reports whether the templateExtensions setting covers
// path.
func (s *Server) hasTemplateExtension(path string) bool {
	ext := strings.TrimPrefix(filepath.Ext(path), ".")
	return ext != "" && slices.ContainsFunc(s.templateExtensions(), func(e string) bool {
		return strings.TrimPrefix(e, ".") == ext
	})
}

// templateSet returns the parsed templates that names resolve across, waiting
// for the workspace when its files belong to the set.
func (s *Server) templateSet(ctx context.Context) tmplfeat.Set {
	if len(s.templateExtensions()) > 0 {
		s.waitWorkspace(ctx)
	}
	set := make(tmplfeat.Set)
	for _, path := range s.workspaceTemplates() {
		if !s.overlay.IsOpen(path) {
			if f := s.closedTemplate(path); f != nil {
				set[path] = f
			}
		}
	}
	for _, path := range s.overlay.OpenFiles() {
		if s.kindOf(path) != kindTmpl {
			continue
		}
		if text, err := s.overlay.ReadFile(path); err == nil {
			set[path] = tmplfeat.Parse(text)
		}
	}
	return set
}

// workspaceTemplates returns the files under the workspace with a
// templateExtensions extension.
func (s *Server) workspaceTemplates() []string {
	ws := s.workspace()
	extensions := strings.Join(s.templateExtensions(), "\x00")
	if ws == nil || extensions == "" {
		return nil
	}
	s.templates.mu.Lock()
	defer s.templates.mu.Unlock()
	if s.templates.extensions == extensions && time.Since(s.templates.listed) < templateListAge {
		return s.templates.paths
	}
	s.templates.listed, s.templates.extensions, s.templates.paths = time.Now(), extensions, nil
	seen := 0
	// An unreadable directory only means no templates from it.
	_ = filepath.WalkDir(ws.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // skip what cannot be read
		}
		seen++
		if seen > templateWalkLimit {
			return filepath.SkipAll
		}
		name := d.Name()
		if d.IsDir() {
			if path != ws.root && (name == vendorDir || name == "node_modules" || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if s.hasTemplateExtension(path) {
			s.templates.paths = append(s.templates.paths, path)
		}
		return nil
	})
	return s.templates.paths
}

// closedTemplate returns the parse of the template at path, reading it only
// when it changed.
func (s *Server) closedTemplate(path string) *tmplfeat.File {
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	s.templates.mu.Lock()
	defer s.templates.mu.Unlock()
	if p, ok := s.templates.parsed[path]; ok && p.modified.Equal(info.ModTime()) && p.size == info.Size() {
		return p.file
	}
	text, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil
	}
	if s.templates.parsed == nil {
		s.templates.parsed = make(map[string]parsedTemplate)
	}
	p := parsedTemplate{modified: info.ModTime(), size: info.Size(), file: tmplfeat.Parse(text)}
	s.templates.parsed[path] = p
	return p.file
}

// templateDiagnostics reports the parse error of a template.
func templateDiagnostics(text []byte) []modfeat.Diagnostic {
	d, ok := tmplfeat.Parse(text).Diagnostic()
	if !ok {
		return nil
	}
	return []modfeat.Diagnostic{{
		Range:    modfeat.Range(d.Range),
		Severity: modfeat.SeverityError,
		Source:   sourceTemplate,
		Message:  d.Message,
	}}
}

// answerTemplate answers method for a template file.
func (s *Server) answerTemplate(ctx context.Context, method, path string, text []byte, params json.RawMessage) (any, error) {
	switch method {
	case protocol.MethodTextDocumentSemanticTokensFull, protocol.MethodTextDocumentSemanticTokensRange:
		return &protocol.SemanticTokens{Data: s.encodeTokens(text, templateTokens(text))}, nil
	case protocol.MethodTextDocumentDocumentSymbol:
		return s.documentSymbolResult(uri.File(path), templateSymbols(text)), nil
	}
	var p protocol.ReferenceParams
	if err := protocol.Unmarshal(params, &p); err != nil {
		return noResult(method), nil //nolint:nilerr // a request without a position has no answer
	}
	offset, ok := byteOffsetForPosition(text, p.Position)
	if !ok {
		return noResult(method), nil
	}
	switch method {
	case protocol.MethodTextDocumentHover:
		return templateHover(text, offset), nil
	case protocol.MethodTextDocumentDocumentHighlight:
		return templateHighlights(text, offset), nil
	case protocol.MethodTextDocumentDefinition:
		return s.templateLocations(s.templateSet(ctx).Definition(path, offset)), nil
	case protocol.MethodTextDocumentReferences:
		return s.templateLocations(s.templateSet(ctx).References(path, offset, p.Context.IncludeDeclaration)), nil
	case protocol.MethodTextDocumentCompletion:
		return templateCompletion(s.templateSet(ctx).Complete(path, offset)), nil
	}
	return noResult(method), nil
}

func templateHover(text []byte, offset int) any {
	value, at, ok := tmplfeat.Parse(text).Hover(offset)
	if !ok {
		return nil
	}
	rng, ok := offsetRangeToLSP(text, at.Start, at.End)
	if !ok {
		return nil
	}
	return &protocol.Hover{Contents: &protocol.MarkupContent{Kind: protocol.MarkupKindMarkdown, Value: value}, Range: &rng}
}

// convertRange is offsetRangeToLSP for many ranges of one text: in order of
// their offsets, the converter passes over the text once.
func convertRange(c *overlay.UTF16PositionConverter, r tmplfeat.Range) (protocol.Range, bool) {
	start, startOK := c.Position(r.Start)
	end, endOK := c.Position(r.End)
	return protocol.Range{Start: start, End: end}, startOK && endOK
}

func templateHighlights(text []byte, offset int) []protocol.DocumentHighlight {
	var out []protocol.DocumentHighlight
	positions := overlay.NewUTF16PositionConverter(text)
	for _, h := range tmplfeat.Parse(text).Highlight(offset) {
		if rng, ok := convertRange(positions, h.Range); ok {
			out = append(out, protocol.DocumentHighlight{Range: rng, Kind: protocol.DocumentHighlightKind(h.Kind)})
		}
	}
	return out
}

func (s *Server) templateLocations(found []tmplfeat.Location) protocol.LocationSlice {
	var out protocol.LocationSlice
	files := make(map[string]*overlay.UTF16PositionConverter)
	for _, l := range found {
		positions, seen := files[l.Path]
		if !seen {
			text, err := s.overlay.ReadFile(l.Path)
			if err != nil {
				continue
			}
			positions = overlay.NewUTF16PositionConverter(text)
			files[l.Path] = positions
		}
		if rng, ok := convertRange(positions, l.Range); ok {
			out = append(out, protocol.Location{URI: uri.File(l.Path), Range: rng})
		}
	}
	return out
}

// templateSymbolKinds maps each kind gopls lists as a document symbol to its
// LSP kind and gopls's detail. Literals are left out: the protocol forbids
// the empty name gopls gives them.
var templateSymbolKinds = map[tmplfeat.Kind]struct {
	kind   protocol.SymbolKind
	detail string
}{
	tmplfeat.KindField:       {protocol.SymbolKindMethod, "Method"},
	tmplfeat.KindVariable:    {protocol.SymbolKindVariable, "Variable"},
	tmplfeat.KindFunction:    {protocol.SymbolKindFunction, "Function"},
	tmplfeat.KindTemplate:    {protocol.SymbolKindPackage, "Package"},
	tmplfeat.KindTemplateDef: {protocol.SymbolKindNamespace, "Template"},
}

func templateSymbols(text []byte) protocol.DocumentSymbolSlice {
	var out protocol.DocumentSymbolSlice
	positions := overlay.NewUTF16PositionConverter(text)
	for _, sym := range tmplfeat.Parse(text).Symbols() {
		shown, ok := templateSymbolKinds[sym.Kind]
		rng, inText := convertRange(positions, sym.Range)
		if !ok || !inText || sym.Name == "" {
			continue
		}
		detail := shown.detail + "(use)"
		if sym.Def {
			detail = shown.detail + "(def)"
		}
		out = append(out, protocol.DocumentSymbol{Name: sym.Name, Detail: &detail, Kind: shown.kind, Range: rng, SelectionRange: rng})
	}
	return out
}

var templateItemKinds = map[tmplfeat.ItemKind]protocol.CompletionItemKind{
	tmplfeat.ItemField:    protocol.CompletionItemKindMethod,
	tmplfeat.ItemVariable: protocol.CompletionItemKindVariable,
	tmplfeat.ItemBuiltin:  protocol.CompletionItemKindKeyword,
	tmplfeat.ItemFunction: protocol.CompletionItemKindFunction,
	tmplfeat.ItemKeyword:  protocol.CompletionItemKindKeyword,
}

func templateCompletion(items []tmplfeat.Item) *protocol.CompletionList {
	out := &protocol.CompletionList{IsIncomplete: true, Items: make([]protocol.CompletionItem, len(items))}
	for i, item := range items {
		out.Items[i] = protocol.CompletionItem{Label: item.Label, Kind: templateItemKinds[item.Kind], Detail: protocol.NewOptional(item.Detail)}
	}
	return out
}

// templateTokens marks every action as a macro, as gopls does. An action
// spanning lines has a token per line, which every client accepts.
func templateTokens(text []byte) []langfeat.Token {
	var tokens []langfeat.Token
	for _, a := range tmplfeat.Parse(text).Actions() {
		for start := a.Start; start < a.End; {
			end := a.End
			if nl := slices.Index(text[start:a.End], '\n'); nl >= 0 {
				end = start + nl
			}
			if end > start {
				tokens = append(tokens, langfeat.Token{Range: langfeat.Range{StartOffset: start, EndOffset: end}, Kind: langfeat.TokenMacro})
			}
			start = end + 1
		}
	}
	return tokens
}
