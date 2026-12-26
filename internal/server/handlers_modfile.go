package server

// This file answers requests on go.mod files and offers the quick fixes of
// module diagnostics.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"

	"github.com/sivchari/golance/internal/modfeat"
)

// modRequest is a position or whole-document request on a go.mod or go.work.
type modRequest struct {
	path   string
	text   []byte
	params json.RawMessage
}

// offset returns the byte offset of the request's position.
func (r *modRequest) offset() (int, bool) {
	var p protocol.TextDocumentPositionParams
	if err := protocol.Unmarshal(r.params, &p); err != nil {
		return 0, false
	}
	return byteOffsetForPosition(r.text, p.Position)
}

// answerMod answers method for a go.mod. Methods gopls has nothing for, such
// as definition and completion, answer nothing.
func (s *Server) answerMod(ctx context.Context, method string, r *modRequest) (any, error) {
	switch method {
	case protocol.MethodTextDocumentHover:
		return s.modHover(ctx, r)
	case protocol.MethodTextDocumentDocumentLink:
		return s.modLinks(ctx, r), nil
	case protocol.MethodTextDocumentFormatting:
		return formatted(r, modfeat.FormatMod)
	case protocol.MethodTextDocumentCodeLens:
		return s.modLenses(r), nil
	case protocol.MethodTextDocumentCodeAction:
		return s.moduleActions(r)
	case protocol.MethodTextDocumentReferences:
		return s.modReferences(r), nil
	}
	return noResult(method), nil
}

// formatted returns the edits format makes to r's document.
func formatted(r *modRequest, format func(string, []byte) ([]byte, error)) (any, error) {
	out, err := format(r.path, r.text)
	if err != nil {
		return nil, fmt.Errorf("server: %w", err)
	}
	edits, ok := formattingTextEdits(r.text, out)
	if !ok {
		return nil, nil
	}
	return edits, nil
}

// whyResult is `go mod why -m` for a go.mod's requirements.
type whyResult struct {
	key     [sha256.Size]byte
	modules map[string]string
}

func (s *Server) modHover(ctx context.Context, r *modRequest) (any, error) {
	f, _ := modfeat.ParseMod(r.path, r.text)
	offset, ok := r.offset()
	if f == nil || !ok {
		return nil, nil
	}
	req, ok := modfeat.RequireAt(f, r.text, offset)
	if !ok {
		return nil, nil
	}
	why, err := s.modWhy(ctx, r, f)
	if err != nil {
		return nil, err
	}
	value := modfeat.HoverText(f, req, why[req.Mod.Path], s.isPrivate)
	rng, ok := offsetRangeToLSP(r.text, offset, offset)
	if value == "" || !ok {
		return nil, nil
	}
	return &protocol.Hover{
		Contents: &protocol.MarkupContent{Kind: protocol.MarkupKindMarkdown, Value: value},
		Range:    &rng,
	}, nil
}

// modWhy returns why each requirement of f is needed, running go only when
// the go.mod or a saved Go file changed since the last answer.
func (s *Server) modWhy(ctx context.Context, r *modRequest, f *modfile.File) (map[string]string, error) {
	s.modules.mu.Lock()
	last, saves := s.modules.why[r.path], s.modules.saves
	s.modules.mu.Unlock()
	key := sha256.Sum256(fmt.Appendf(nil, "%q %d", r.text, saves))
	if last != nil && last.key == key {
		return last.modules, nil
	}
	runner, err := s.moduleRunner(filepath.Dir(r.path), false)
	if err != nil {
		return nil, err
	}
	paths := make([]string, len(f.Require))
	for i, req := range f.Require {
		paths[i] = req.Mod.Path
	}
	ctx, cancel := context.WithTimeout(ctx, goToolTimeout)
	defer cancel()
	out, err := runner.Why(ctx, paths)
	if err != nil {
		return nil, fmt.Errorf("server: %w", err)
	}
	result := &whyResult{key: key, modules: modfeat.SplitWhy(out, paths)}
	s.modules.mu.Lock()
	defer s.modules.mu.Unlock()
	if s.modules.why == nil {
		s.modules.why = make(map[string]*whyResult)
	}
	s.modules.why[r.path] = result
	return result.modules, nil
}

// isPrivate reports whether GOPRIVATE covers path, which then must not be
// sent to a public documentation site.
func (s *Server) isPrivate(path string) bool {
	return module.MatchPrefixPatterns(s.goPrivate(), path)
}

func (s *Server) goPrivate() string {
	if v := s.goEnv()["GOPRIVATE"]; v != "" {
		return v
	}
	return s.primary().goPrivateDefault()
}

func (s *Server) modLinks(_ context.Context, r *modRequest) []protocol.DocumentLink {
	f, _ := modfeat.ParseMod(r.path, r.text)
	if f == nil {
		return nil
	}
	var out []protocol.DocumentLink
	for _, l := range modfeat.Links(filepath.Dir(r.path), f, r.text, s.isPrivate) {
		rng, ok := offsetRangeToLSP(r.text, l.Range.Start, l.Range.End)
		if !ok {
			continue
		}
		target := uri.URI(l.Target)
		if l.File {
			target = uri.File(l.Target)
		}
		out = append(out, protocol.DocumentLink{Range: rng, Target: &target})
	}
	return out
}

// lensSources are the codelenses setting's names for the go.mod commands.
var lensSources = map[modfeat.Action]codeLensSource{
	modfeat.ActionReset:         codeLensUpgradeDependency,
	modfeat.ActionCheckUpgrades: codeLensUpgradeDependency,
	modfeat.ActionUpgrade:       codeLensUpgradeDependency,
	modfeat.ActionTidy:          codeLensTidy,
	modfeat.ActionVendor:        codeLensVendor,
	modfeat.ActionVulncheck:     codeLensRunGovulncheck,
}

func (s *Server) modLenses(r *modRequest) []protocol.CodeLens {
	f, _ := modfeat.ParseMod(r.path, r.text)
	if f == nil {
		return nil
	}
	var out []protocol.CodeLens
	lenses := modfeat.Lenses(f)
	for i := range lenses {
		l := &lenses[i]
		if !s.codeLensEnabled(lensSources[l.Command.Action]) {
			continue
		}
		rng, ok := offsetRangeToLSP(r.text, l.Range.Start, l.Range.End)
		if !ok {
			continue
		}
		out = append(out, protocol.CodeLens{Range: rng, Command: moduleCommand(&l.Command, uri.File(r.path))})
	}
	return out
}

// moduleCommand is c as an LSP command on the file u.
func moduleCommand(c *modfeat.Command, u uri.URI) protocol.Command {
	args := c.Args
	if c.Action == modfeat.ActionTidy {
		args.URIs = []string{string(u)}
	} else {
		args.URI = string(u)
	}
	return protocol.Command{Title: c.Title, Command: commandPrefix + string(c.Action), Arguments: commandArgs(args)}
}

// modReferences returns, for the requirement at the position, the imports of
// its packages in the module's Go files and, when asked for, the module line
// of its own go.mod.
func (s *Server) modReferences(r *modRequest) []protocol.Location {
	f, _ := modfeat.ParseMod(r.path, r.text)
	offset, ok := r.offset()
	ws := s.workspace()
	if f == nil || !ok || ws == nil {
		return nil
	}
	req, ok := modfeat.RequireAt(f, r.text, offset)
	if !ok {
		return nil
	}
	var p protocol.ReferenceParams
	if err := protocol.Unmarshal(r.params, &p); err != nil {
		return nil
	}
	want := req.Mod.Path
	dir := filepath.Dir(r.path)

	var out []protocol.Location
	seen := make(map[string]bool)
	for _, pkgPath := range slices.Sorted(maps.Keys(ws.snap.Packages)) {
		pkg := ws.snap.Packages[pkgPath]
		if !pkg.Root || nearestDirWith(pkg.Dir, goModFile) != dir {
			continue
		}
		for _, file := range pkg.GoFiles {
			if seen[file] {
				continue
			}
			seen[file] = true
			out = append(out, s.importsOfModule(file, want, f)...)
		}
	}
	if p.Context.IncludeDeclaration {
		out = append(out, s.moduleDeclaration(dir, f, req.Mod)...)
	}
	return out
}

// importsOfModule locates the imports in file of packages of the module want.
// A module nested below want that f also requires claims its own.
func (s *Server) importsOfModule(file, want string, f *modfile.File) []protocol.Location {
	text, err := s.overlay.ReadFile(file)
	if err != nil {
		return nil
	}
	var out []protocol.Location
	for _, imp := range parseImports(file, text) {
		owner := ""
		for _, req := range f.Require {
			p := req.Mod.Path
			if (imp.path == p || strings.HasPrefix(imp.path, p+"/")) && len(p) > len(owner) {
				owner = p
			}
		}
		if owner != want {
			continue
		}
		if rng, ok := offsetRangeToLSP(text, imp.at.Start, imp.at.End); ok {
			out = append(out, protocol.Location{URI: uri.File(file), Range: rng})
		}
	}
	return out
}

// moduleDeclaration locates the module line of the go.mod of the required
// module, in its replacement directory or in the module cache.
func (s *Server) moduleDeclaration(dir string, f *modfile.File, req module.Version) []protocol.Location {
	target, ok := s.moduleSource(dir, modfeat.Replaced(f, req))
	if !ok {
		return nil
	}
	modPath := filepath.Join(target, goModFile)
	text, err := os.ReadFile(filepath.Clean(modPath))
	if err != nil {
		return nil
	}
	dep, _ := modfeat.ParseMod(modPath, text)
	if dep == nil || dep.Module == nil {
		return nil
	}
	rng, ok := offsetRangeToLSP(text, dep.Module.Syntax.Start.Byte, dep.Module.Syntax.End.Byte)
	if !ok {
		return nil
	}
	return []protocol.Location{{URI: uri.File(modPath), Range: rng}}
}

// moduleSource returns the directory holding mod, a directory replacement of
// the module in dir or a downloaded version.
func (s *Server) moduleSource(dir string, mod module.Version) (string, bool) {
	if mod.Version == "" {
		target := filepath.FromSlash(mod.Path)
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, target)
		}
		return target, true
	}
	cache := s.goEnv()[envGOMODCACHE]
	if dirs := goDirs(); cache == "" && len(dirs) == 2 {
		cache = dirs[1]
	}
	path, pathErr := module.EscapePath(mod.Path)
	version, versionErr := module.EscapeVersion(mod.Version)
	if cache == "" || pathErr != nil || versionErr != nil {
		return "", false
	}
	return filepath.Join(cache, filepath.FromSlash(path)+"@"+version), true
}

// moduleActions returns the quick fixes of the module diagnostics of r's
// document that its range touches.
func (s *Server) moduleActions(r *modRequest) (any, error) {
	var p protocol.CodeActionParams
	if err := protocol.Unmarshal(r.params, &p); err != nil {
		return nil, err
	}
	if !kindRequested(p.Context.Only, protocol.CodeActionKindQuickFix) {
		return nil, nil
	}
	_, diags := s.moduleDiagnostics(r.path)
	return s.fixActions(r.path, r.text, p.Range, diags), nil
}

// fixActions returns a code action per fix of the diagnostics of path that
// rng touches.
func (s *Server) fixActions(path string, text []byte, rng protocol.Range, diags []modfeat.Diagnostic) []protocol.CodeAction {
	start, ok1 := byteOffsetForPosition(text, rng.Start)
	end, ok2 := byteOffsetForPosition(text, rng.End)
	if !ok1 || !ok2 || len(diags) == 0 {
		return nil
	}
	modPath := filepath.Join(nearestDirWith(filepath.Dir(path), goModFile), goModFile)
	kind := protocol.CodeActionKindQuickFix
	var out []protocol.CodeAction
	for _, d := range diags {
		if end < d.Range.Start || start > d.Range.End {
			continue
		}
		reported, ok := toLSPDiagnostic(text, &d)
		if !ok {
			continue
		}
		for _, fix := range d.Fixes {
			action := protocol.CodeAction{Title: fix.Title, Kind: &kind, Diagnostics: []protocol.Diagnostic{reported}}
			if fix.Command != nil {
				action.Command = moduleCommand(fix.Command, uri.File(modPath))
			} else {
				edits, ok := textEdits(text, fix.Edits)
				if !ok {
					continue
				}
				action.Edit = &protocol.WorkspaceEdit{Changes: map[uri.URI][]protocol.TextEdit{uri.File(path): edits}}
			}
			out = append(out, action)
		}
	}
	return out
}

func textEdits(text []byte, edits []modfeat.Edit) ([]protocol.TextEdit, bool) {
	out := make([]protocol.TextEdit, len(edits))
	for i, e := range edits {
		rng, ok := offsetRangeToLSP(text, e.Range.Start, e.Range.End)
		if !ok {
			return nil, false
		}
		out[i] = protocol.TextEdit{Range: rng, NewText: e.New}
	}
	return out, true
}

// goGetActions offers to `go get` the packages of the "could not import"
// diagnostics of a Go file that no required module provides.
func (s *Server) goGetActions(path string, diags []protocol.Diagnostic) []protocol.CodeAction {
	// go.mod is not read for the usual request, which has no such diagnostic.
	if !slices.ContainsFunc(diags, func(d protocol.Diagnostic) bool {
		msg, ok := diagnosticMessage(&d)
		return ok && strings.HasPrefix(msg, "could not import ")
	}) {
		return nil
	}
	dir := nearestDirWith(filepath.Dir(path), goModFile)
	if dir == "" {
		return nil
	}
	modPath := filepath.Join(dir, goModFile)
	text, err := s.overlay.ReadFile(modPath)
	if err != nil {
		return nil
	}
	f, _ := modfeat.ParseMod(modPath, text)
	if f == nil {
		return nil
	}
	kind := protocol.CodeActionKindQuickFix
	var out []protocol.CodeAction
	for i := range diags {
		msg, ok := diagnosticMessage(&diags[i])
		if !ok {
			continue
		}
		rest, ok := strings.CutPrefix(msg, "could not import ")
		if !ok {
			continue
		}
		pkg, _, _ := strings.Cut(rest, " ")
		if covered(f, pkg) || module.CheckImportPath(pkg) != nil || token.IsKeyword(pkg) {
			continue
		}
		title := "go get package " + pkg
		out = append(out, protocol.CodeAction{
			Title:       title,
			Kind:        &kind,
			Diagnostics: []protocol.Diagnostic{diags[i]},
			Command: moduleCommand(&modfeat.Command{
				Action: modfeat.ActionGoGetPackage,
				Title:  title,
				Args:   modfeat.Args{Pkg: pkg, AddRequire: true},
			}, uri.File(path)),
		})
	}
	return out
}
