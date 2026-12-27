package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/rpc"
)

// The "source" kinds that show a document about the code instead of editing
// it, spelled as gopls spells them.
const (
	kindSourceDoc      protocol.CodeActionKind = "source.doc"
	kindSourceAssembly protocol.CodeActionKind = "source.assembly"
)

const (
	commandBrowseDoc      = "golance.browse_doc"
	commandBrowseAssembly = "golance.browse_assembly"
)

// browseArgs is the argument of the browse commands.
type browseArgs struct {
	URI      uri.URI           `json:"uri"`
	Position protocol.Position `json:"position"`
}

// browseFiles owns the temporary directory holding the documents the editor
// is asked to show. The directory is created on first use.
type browseFiles struct {
	mu     sync.Mutex
	dir    string
	closed bool
}

var errBrowseClosed = errors.New("server: shutting down")

func (b *browseFiles) directory() (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return "", errBrowseClosed
	}
	if b.dir == "" {
		dir, err := os.MkdirTemp("", "golance-browse-*")
		if err != nil {
			return "", fmt.Errorf("server: create the document directory: %w", err)
		}
		b.dir = dir
	}
	return b.dir, nil
}

// write stores content under a name derived from parts, replacing what an
// earlier request for the same thing left.
func (b *browseFiles) write(content []byte, ext string, parts ...string) (string, error) {
	dir, err := b.directory()
	if err != nil {
		return "", err
	}
	name := strings.Map(func(r rune) rune {
		if r == '-' || r == '.' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return r
		}
		return '_'
	}, strings.Join(parts, "-"))
	path := filepath.Join(dir, name+ext)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		return "", fmt.Errorf("server: write a document: %w", err)
	}
	return path, nil
}

// close removes the directory and everything in it.
func (b *browseFiles) close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	if b.dir == "" {
		return nil
	}
	return os.RemoveAll(b.dir)
}

// browseActions returns the actions that show something about the code at
// p's range.
func (s *Server) browseActions(site *actionSite, p *protocol.CodeActionParams, only []protocol.CodeActionKind) []protocol.CodeAction {
	offset, ok := byteOffsetForPosition(site.text, p.Range.Start)
	if !ok {
		return nil
	}
	var out []protocol.CodeAction
	add := func(kind protocol.CodeActionKind, title, command string) {
		out = append(out, protocol.CodeAction{Title: title, Kind: &kind, Command: protocol.Command{
			Title:     title,
			Command:   command,
			Arguments: commandArgs(browseArgs{URI: p.TextDocument.URI, Position: p.Range.Start}),
		}})
	}
	if kindRequested(only, kindSourceDoc) {
		if target, err := langfeat.DocTargetAt(site.cp, site.path, offset); err == nil {
			add(kindSourceDoc, "Browse documentation for "+target.Title, commandBrowseDoc)
		}
	}
	if kindRequested(only, kindSourceAssembly) {
		if target, ok := langfeat.AssemblyTargetAt(site.cp, site.path, offset); ok {
			add(kindSourceAssembly, fmt.Sprintf("Browse %s assembly for %s", s.goarch(), target.Name), commandBrowseAssembly)
		}
	}
	return out
}

// goarch returns the architecture the workspace's go commands build for: the
// one its "env" setting names, else the process's.
func (s *Server) goarch() string {
	arch := os.Getenv("GOARCH")
	if ws := s.workspace(); ws != nil {
		if set, ok := ws.snap.LoadOptions().Env["GOARCH"]; ok {
			arch = set
		}
	}
	return cmp.Or(arch, runtime.GOARCH)
}

// browseSite resolves a browse command's argument to the checked file and the
// offset it names.
func (s *Server) browseSite(ctx context.Context, raw []protocol.LSPAny) (actionSite, int, error) {
	var args browseArgs
	if err := decodeCommandArg(raw, &args); err != nil {
		return actionSite{}, 0, err
	}
	// The file must be the user's: a build runs in its directory.
	if _, err := s.resolveWorkspaceDir(ctx, args.URI, false); err != nil {
		return actionSite{}, 0, err
	}
	site, ok := s.actionSite(ctx, s.workspace(), args.URI.FsPath())
	if !ok {
		return actionSite{}, 0, browseError("%s is not part of a package of the workspace", args.URI.FsPath())
	}
	offset, ok := byteOffsetForPosition(site.text, args.Position)
	if !ok {
		return actionSite{}, 0, browseError("the position is outside the file")
	}
	return site, offset, nil
}

func browseError(format string, args ...any) error {
	return rpc.NewError(int32(protocol.LSPErrorCodesRequestFailed), "golance: "+fmt.Sprintf(format, args...))
}

// execBrowseDoc shows the documentation of what is at the position, as
// Markdown.
func (s *Server) execBrowseDoc(ctx context.Context, raw []protocol.LSPAny) error {
	site, offset, err := s.browseSite(ctx, raw)
	if err != nil {
		return err
	}
	target, err := langfeat.DocTargetAt(site.cp, site.path, offset)
	if err != nil {
		return err
	}
	files, err := s.documentedFiles(&site, target.PkgPath)
	if err != nil {
		return err
	}
	markdown, line, err := langfeat.RenderDoc(target.PkgPath, files, target.Symbol)
	if err != nil {
		return err
	}
	path, err := s.browse.write(markdown, ".md", "doc", target.PkgPath)
	if err != nil {
		return err
	}
	return s.showDocument(ctx, path, line)
}

// documentedFiles returns the source of the package at pkgPath as the editor
// holds it, test files left out.
func (s *Server) documentedFiles(site *actionSite, pkgPath string) ([]langfeat.SourceFile, error) {
	var names []string
	if pkgPath == site.cp.PkgPath() {
		// The checked package knows files not yet saved.
		for _, f := range site.cp.Files() {
			names = append(names, site.cp.FileSet().File(f.FileStart).Name())
		}
	} else if pkg, ok := site.ws.snap.Package(pkgPath); ok {
		names = slices.Clone(pkg.GoFiles)
	}
	slices.Sort(names)
	var files []langfeat.SourceFile
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		content, err := s.overlay.ReadFile(name)
		if err != nil {
			return nil, err
		}
		files = append(files, langfeat.SourceFile{Name: name, Content: content})
	}
	if len(files) == 0 {
		return nil, browseError("the source of package %s is not available", pkgPath)
	}
	return files, nil
}

// execBrowseAssembly compiles the package and shows the assembly of the
// declaration at the position.
func (s *Server) execBrowseAssembly(ctx context.Context, raw []protocol.LSPAny) error {
	site, offset, err := s.browseSite(ctx, raw)
	if err != nil {
		return err
	}
	target, ok := langfeat.AssemblyTargetAt(site.cp, site.path, offset)
	if !ok {
		return browseError("there is no code to list here")
	}
	output, err := s.compileListing(ctx, site.path)
	if err != nil {
		return err
	}
	listing := langfeat.FilterAssembly(output, &target)
	if len(listing) == 0 {
		return browseError("the compiler emitted no code for %s; the build may leave this file out", target.Name)
	}
	header := fmt.Sprintf("// %s assembly for %s in %s\n\n", s.goarch(), target.Name, site.cp.PkgPath())
	path, err := s.browse.write(append([]byte(header), listing...), ".s", "asm", site.cp.PkgPath(), target.Name)
	if err != nil {
		return err
	}
	return s.showDocument(ctx, path, 0)
}

// compileListing builds the package of file, unsaved edits included, and
// returns the compiler's assembly listing. A test file takes a test build:
// a plain one leaves it out.
func (s *Server) compileListing(ctx context.Context, file string) ([]byte, error) {
	dir := filepath.Dir(file)
	root, err := s.browse.directory()
	if err != nil {
		return nil, err
	}
	scratch, err := os.MkdirTemp(root, "build-*")
	if err != nil {
		return nil, fmt.Errorf("server: create a build directory: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(scratch); err != nil {
			s.logger.Printf("server: remove %s: %v", scratch, err)
		}
	}()
	overlay, err := s.buildOverlay(scratch)
	if err != nil {
		return nil, err
	}
	// Only the literal "go" is passed to CommandContext; the arguments are
	// golance's own paths.
	cmd := exec.CommandContext(ctx, "go")
	subcommand, args := "build", []string{"-gcflags=-S", "-o", os.DevNull}
	if strings.HasSuffix(file, "_test.go") {
		subcommand, args = "test", append(args, "-c")
	}
	if overlay != "" {
		args = append(args, "-overlay="+overlay)
	}
	s.configureGoCommand(cmd, subcommand, append(args, ".")...)
	cmd.Dir = dir
	if s.opts.Offline || cmd.Env != nil {
		// The go command resolves symlinked directories through PWD.
		overrides := []string{"PWD=" + dir}
		if s.opts.Offline {
			overrides = append(overrides, "GOPROXY=off")
		}
		cmd.Env = graph.MergeEnv(cmd.Environ(), overrides)
	}
	output, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, browseError("go %s failed: %s", subcommand, truncateOutput(output))
	}
	return output, nil
}

// buildOverlay writes the unsaved Go files into dir and returns the go
// command's overlay file naming them, "" if there are none.
func (s *Server) buildOverlay(dir string) (string, error) {
	replace := map[string]string{}
	for i, path := range s.overlay.OpenFiles() {
		if !strings.HasSuffix(path, ".go") {
			continue
		}
		content, err := s.overlay.ReadFile(path)
		if err != nil {
			return "", err
		}
		if saved, err := os.ReadFile(filepath.Clean(path)); err == nil && bytes.Equal(saved, content) {
			continue
		}
		copied := filepath.Join(dir, fmt.Sprintf("%d.go", i))
		if err := os.WriteFile(copied, content, 0o600); err != nil {
			return "", fmt.Errorf("server: write the overlay: %w", err)
		}
		replace[path] = copied
	}
	if len(replace) == 0 {
		return "", nil
	}
	data, err := json.Marshal(struct{ Replace map[string]string }{replace})
	if err != nil {
		return "", err
	}
	name := filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(name, data, 0o600); err != nil {
		return "", fmt.Errorf("server: write the overlay: %w", err)
	}
	return name, nil
}

// showDocument asks the client to open path with the cursor on line.
func (s *Server) showDocument(ctx context.Context, path string, line int) error {
	at := protocol.Position{Line: uint32(max(line, 0))} //nolint:gosec // a line of a document golance rendered
	focus := true
	raw, err := s.rpc.Request(ctx, protocol.MethodWindowShowDocument, &protocol.ShowDocumentParams{
		URI: uri.File(path), TakeFocus: &focus, Selection: &protocol.Range{Start: at, End: at},
	})
	if err != nil {
		return fmt.Errorf("server: show %s: %w", path, err)
	}
	var result protocol.ShowDocumentResult
	if err := protocol.Unmarshal(raw, &result); err != nil || !result.Success {
		return browseError("the editor did not show %s", path)
	}
	return nil
}
