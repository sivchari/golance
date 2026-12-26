package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/analysis"
	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/rpc"
)

// codeActionClient is what the client can take back from a code action.
type codeActionClient struct {
	// resolve means an action's edit may be left to codeAction/resolve.
	resolve bool
	// documentChanges and createFile describe the workspace edits it takes.
	documentChanges, createFile, renameFile, deleteFile bool
	// showDocument means it opens a document the server names.
	showDocument bool
}

func codeActionClientFrom(p *protocol.InitializeParams) *codeActionClient {
	out := &codeActionClient{}
	if td := p.Capabilities.TextDocument; td != nil && td.CodeAction != nil {
		data := td.CodeAction.DataSupport
		out.resolve = data != nil && *data && slices.Contains(td.CodeAction.ResolveSupport.Properties, "edit")
	}
	if ws := p.Capabilities.Workspace; ws != nil && ws.WorkspaceEdit != nil {
		out.documentChanges = ws.WorkspaceEdit.DocumentChanges != nil && *ws.WorkspaceEdit.DocumentChanges
		out.createFile = out.documentChanges && slices.Contains(ws.WorkspaceEdit.ResourceOperations, protocol.ResourceOperationKindCreate)
		out.renameFile = out.documentChanges && slices.Contains(ws.WorkspaceEdit.ResourceOperations, protocol.ResourceOperationKindRename)
		out.deleteFile = out.documentChanges && slices.Contains(ws.WorkspaceEdit.ResourceOperations, protocol.ResourceOperationKindDelete)
	}
	if w := p.Capabilities.Window; w != nil && w.ShowDocument != nil {
		out.showDocument = w.ShowDocument.Support
	}
	return out
}

func (s *Server) codeActionClient() codeActionClient {
	// Only the primary session sees "initialize".
	if c := s.primary().actionClient.Load(); c != nil {
		return *c
	}
	return codeActionClient{}
}

// codeActionData is what a client returns to have an action's edit computed.
type codeActionData struct {
	URI   uri.URI `json:"uri"`
	Kind  string  `json:"kind"`
	Title string  `json:"title"`
	Start int     `json:"start"`
	End   int     `json:"end"`
	// Hash identifies the content Start and End refer to.
	Hash        string                      `json:"hash"`
	Diagnostics []langfeat.ActionDiagnostic `json:"diagnostics,omitempty"`
}

func contentHash(text []byte) string {
	sum := sha256.Sum256(text)
	return hex.EncodeToString(sum[:])
}

// actionSite is a file checked for refactoring.
type actionSite struct {
	ws   *workspace
	cp   *check.CheckedPackage
	path string
	text []byte
}

// actionSite returns the checked package holding path. ok is false when ws is
// nil, there is no such package, or the file is not the user's to edit.
func (s *Server) actionSite(ctx context.Context, ws *workspace, path string) (actionSite, bool) {
	if ws == nil {
		return actionSite{}, false
	}
	if _, dependency := ws.nonWorkspacePackageForFile(path); dependency {
		return actionSite{}, false
	}
	cp, err := s.resolveCheckedPackage(ctx, ws, path)
	if err != nil {
		s.logger.Printf("server: code action package for %s: %v", path, err)
		return actionSite{}, false
	}
	text, ok := cp.FileText(path)
	return actionSite{ws: ws, cp: cp, path: path, text: text}, ok
}

// siteLookup resolves the actionSite of one request's document once. Several
// groups of actions need it, and resolving it reads every file of the package
// to see that its check is current.
type siteLookup struct {
	s    *Server
	path string

	done bool
	ws   *workspace
	site actionSite
	ok   bool
}

// in returns the site in ws, as actionSite does.
func (l *siteLookup) in(ctx context.Context, ws *workspace) (actionSite, bool) {
	if !l.done || l.ws != ws {
		l.done, l.ws = true, ws
		l.site, l.ok = l.s.actionSite(ctx, ws, l.path)
	}
	return l.site, l.ok
}

func (s *Server) refactorings(ctx context.Context, site *actionSite, q *langfeat.ActionQuery, wait time.Duration) []langfeat.Refactoring {
	q.Package, q.File, q.Context = site.cp, site.path, ctx
	q.Workspace = &actionWorkspace{s: s, ws: site.ws, wait: wait}
	// The check has just been found current, so what it holds of a file is
	// that file's content.
	q.ReadFile = func(path string) ([]byte, error) {
		if text, ok := site.cp.FileText(path); ok {
			return text, nil
		}
		return s.overlay.ReadFile(path)
	}
	if pkg := site.cp.Package(); pkg != nil {
		q.GoVersion = pkg.GoVersion()
	}
	if q.GoVersion == "" {
		q.GoVersion = analysis.ModuleGoVersion(filepath.Dir(site.path))
	}
	out, err := s.planRefactorings(q)
	if err != nil {
		s.logger.Printf("server: code actions for %s: %v", site.path, err)
	}
	return out
}

// importsNeedOrganizing reports whether organizing the imports of sites'
// document could change them, assuming so when that cannot be told cheaply.
func (s *Server) importsNeedOrganizing(ctx context.Context, sites *siteLookup) bool {
	site, ok := sites.in(ctx, s.workspace())
	return !ok || langfeat.ImportsNeedOrganizing(site.cp, sites.path)
}

// needsPlanning reports whether a request can be offered anything computed
// from the type-checked package. Quick fixes answer diagnostics, so
// organizing imports on save or a cursor move over correct code must not
// check the package.
func needsPlanning(wants func(string) bool, diagnostics int) bool {
	return slices.ContainsFunc(langfeat.RefactorKinds, func(kind string) bool {
		return wants(kind) && (kind != langfeat.KindQuickFix || diagnostics > 0)
	})
}

// refactorActions returns the actions of the kinds only allows that are
// computed from the type-checked package.
func (s *Server) refactorActions(ctx context.Context, p *protocol.CodeActionParams, only []protocol.CodeActionKind, sites *siteLookup) []protocol.CodeAction {
	wants := func(kind string) bool { return kindRequested(only, protocol.CodeActionKind(kind)) }
	if !needsPlanning(wants, len(p.Context.Diagnostics)) {
		return nil
	}
	automatic := p.Context.TriggerKind == protocol.CodeActionTriggerKindAutomatic
	ws := s.workspace()
	// Only a request the user made is worth holding until the workspace has
	// loaded: an automatic one would delay the quick fixes beside it.
	if ws == nil && !automatic {
		ws = s.waitWorkspace(ctx)
	}
	site, ok := sites.in(ctx, ws)
	if !ok {
		return nil
	}
	start, startOK := byteOffsetForPosition(site.text, p.Range.Start)
	end, endOK := byteOffsetForPosition(site.text, p.Range.End)
	if !startOK || !endOK {
		return nil
	}
	diags, origin := actionDiagnosticsFor(site.text, p.Context.Diagnostics)
	actions := s.refactorings(ctx, &site, &langfeat.ActionQuery{
		Start: start, End: end, Wants: wants, Diagnostics: diags,
		Automatic: automatic,
	}, s.listingWait(only))

	client := s.codeActionClient()
	var out []protocol.CodeAction
	for _, a := range actions {
		if a.CreatesFile && !client.createFile {
			continue
		}
		kind := protocol.CodeActionKind(a.Kind)
		action := protocol.CodeAction{Title: a.Title, Kind: &kind}
		if a.Diagnostic >= 0 && a.Diagnostic < len(origin) {
			action.Diagnostics = []protocol.Diagnostic{p.Context.Diagnostics[origin[a.Diagnostic]]}
		}
		var err error
		if client.resolve {
			action.Data, err = json.Marshal(codeActionData{
				URI: p.TextDocument.URI, Kind: a.Kind, Title: a.Title, Start: start, End: end,
				Hash: contentHash(site.text), Diagnostics: diags,
			})
		} else {
			action.Edit, err = s.actionEdit(ctx, a)
		}
		if err != nil {
			// An action that turns out unsafe is left out.
			if !errors.Is(err, langfeat.ErrUnsafeRefactoring) {
				s.logger.Printf("server: code action %q for %s: %v", a.Title, site.path, err)
			}
			continue
		}
		out = append(out, action)
	}
	return out
}

// listingWait returns how long listing the kinds only allows waits for
// another package to be checked: someone asking for inlining by name is
// waiting for just that, 0; any other list is not held for it.
func (s *Server) listingWait(only []protocol.CodeActionKind) time.Duration {
	if slices.ContainsFunc(only, func(k protocol.CodeActionKind) bool { return strings.HasPrefix(string(k), "refactor.inline") }) {
		return 0
	}
	return s.calleeWait
}

// actionDiagnosticsFor converts diags to byte offsets into text; origin maps
// each result back to its index in diags.
func actionDiagnosticsFor(text []byte, diags []protocol.Diagnostic) (out []langfeat.ActionDiagnostic, origin []int) {
	for i := range diags {
		start, startOK := byteOffsetForPosition(text, diags[i].Range.Start)
		end, endOK := byteOffsetForPosition(text, diags[i].Range.End)
		msg, ok := diagnosticMessage(&diags[i])
		if startOK && endOK && ok {
			out = append(out, langfeat.ActionDiagnostic{Start: start, End: end, Message: msg})
			origin = append(origin, i)
		}
	}
	return out, origin
}

// handleCodeActionResolve answers codeAction/resolve by computing the edit of
// an action offered without one.
func (s *Server) handleCodeActionResolve(ctx context.Context, params json.RawMessage) (any, error) {
	var action protocol.CodeAction
	if err := protocol.Unmarshal(params, &action); err != nil {
		return nil, err
	}
	if action.Edit != nil || len(action.Data) == 0 {
		return &action, nil
	}
	var data codeActionData
	if err := json.Unmarshal(action.Data, &data); err != nil {
		return nil, rpc.NewError(int32(protocol.ErrorCodesInvalidParams), "golance: unreadable code action data")
	}
	failed := func(reason string) error {
		return rpc.NewError(int32(protocol.LSPErrorCodesRequestFailed), "golance: "+data.Title+": "+reason)
	}
	site, ok := s.actionSite(ctx, s.waitWorkspace(ctx), data.URI.FsPath())
	if !ok || contentHash(site.text) != data.Hash {
		return nil, failed("the file has changed")
	}
	actions := s.refactorings(ctx, &site, &langfeat.ActionQuery{
		Start: data.Start, End: data.End, Diagnostics: data.Diagnostics,
		Wants: func(kind string) bool { return kind == data.Kind },
	}, 0)
	i := slices.IndexFunc(actions, func(a langfeat.Refactoring) bool { return a.Title == data.Title })
	if i < 0 {
		return nil, failed("the action is no longer available")
	}
	edit, err := s.actionEdit(ctx, actions[i])
	if err != nil {
		s.logger.Printf("server: resolve %q for %s: %v", data.Title, site.path, err)
		return nil, failed(strings.TrimPrefix(err.Error(), "langfeat: "))
	}
	action.Edit = edit
	return &action, nil
}

// actionEdit computes a's changes as a workspace edit.
func (s *Server) actionEdit(ctx context.Context, a langfeat.Refactoring) (*protocol.WorkspaceEdit, error) {
	changes, err := a.Apply(ctx)
	if err != nil {
		return nil, err
	}
	return s.workspaceEdit(changes)
}

// workspaceEdit converts changes, naming the version of each open document so
// that the client rejects the edit if it has moved on.
func (s *Server) workspaceEdit(changes []langfeat.FileChange) (*protocol.WorkspaceEdit, error) {
	client := s.codeActionClient()
	out := &protocol.WorkspaceEdit{}
	for _, change := range changes {
		u := uri.File(change.File)
		// Read before the content is compared: a later edit of the document
		// then leaves this version behind.
		_, version, _, open := s.overlay.Get(u)
		edits, err := s.textEdits(&change)
		if err != nil {
			return nil, err
		}
		if change.Create {
			out.DocumentChanges = append(out.DocumentChanges, &protocol.CreateFile{Kind: "create", URI: u})
		}
		if !client.documentChanges {
			if out.Changes == nil {
				out.Changes = map[uri.URI][]protocol.TextEdit{}
			}
			out.Changes[u] = edits
			continue
		}
		doc := &protocol.TextDocumentEdit{}
		doc.TextDocument.URI = u
		if open {
			doc.TextDocument.Version = &version
		}
		for i := range edits {
			doc.Edits = append(doc.Edits, &edits[i])
		}
		out.DocumentChanges = append(out.DocumentChanges, doc)
	}
	return out, nil
}

// textEdits converts the edits of change, failing rather than dropping any:
// a partial workspace edit would leave the code broken.
func (s *Server) textEdits(change *langfeat.FileChange) ([]protocol.TextEdit, error) {
	before := change.Before
	if change.Create {
		if _, err := os.Stat(change.File); !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%s already exists", change.File)
		}
	} else {
		current, err := s.overlay.ReadFile(change.File)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(current, before) {
			return nil, fmt.Errorf("%s changed while the edit was computed", change.File)
		}
	}
	edits := make([]protocol.TextEdit, 0, len(change.Edits))
	for _, e := range change.Edits {
		rng, ok := offsetRangeToLSP(before, e.Range.StartOffset, e.Range.EndOffset)
		if !ok {
			return nil, fmt.Errorf("an edit falls outside %s", change.File)
		}
		edits = append(edits, protocol.TextEdit{Range: rng, NewText: e.NewText})
	}
	return edits, nil
}

// defaultCalleeWait is how long listing code actions waits for another
// package to be checked. Small packages make it; a large one is offered on
// a later request, when its check has finished.
const defaultCalleeWait = 20 * time.Millisecond

// actionWorkspace serves the workspace's packages to refactorings.
type actionWorkspace struct {
	s  *Server
	ws *workspace
	// wait bounds Package; 0 leaves it to the context.
	wait time.Duration
}

// Contains implements langfeat.Workspace.
func (w *actionWorkspace) Contains(pkgPath string) bool {
	pkg, ok := w.ws.snap.Package(pkgPath)
	return ok && (pkg.Root || isExternalTestOfRoot(w.ws.snap, pkg))
}

// Package implements langfeat.Workspace. A package not checked within w.wait
// is reported missing while its check goes on, for the next request to find.
func (w *actionWorkspace) Package(ctx context.Context, pkgPath string) (*check.CheckedPackage, error) {
	return w.within(ctx, pkgPath, func(ctx context.Context) (*check.CheckedPackage, error) {
		return w.s.loadPackage(ctx, w.ws, pkgPath)
	})
}

// within returns what load does for the package at pkgPath, leaving it to
// finish on its own if it takes longer than w.wait.
func (w *actionWorkspace) within(ctx context.Context, pkgPath string, load func(context.Context) (*check.CheckedPackage, error)) (*check.CheckedPackage, error) {
	if w.wait <= 0 {
		return load(ctx)
	}
	type checked struct {
		cp  *check.CheckedPackage
		err error
	}
	// Buffered: the check is reported even when nobody waits for it any more.
	done := make(chan checked, 1)
	go func() {
		cp, err := load(context.WithoutCancel(ctx))
		done <- checked{cp, err}
	}()
	timer := time.NewTimer(w.wait)
	defer timer.Stop()
	select {
	case r := <-done:
		return r.cp, r.err
	case <-timer.C:
		return nil, fmt.Errorf("server: %s is still being checked", pkgPath)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func enginePackage(ctx context.Context, ws *workspace, pkgPath string) (*check.CheckedPackage, error) {
	return ws.engine.GetPackage(ctx, pkgPath)
}

// Referrers implements langfeat.Workspace. It searches the importers of the
// package rather than the facts index, which lags behind unsaved and newly
// saved edits: a reference it missed would be left broken.
func (w *actionWorkspace) Referrers(ctx context.Context, file string, offset int) ([]*check.CheckedPackage, error) {
	pkgPath, ok := w.s.pkgPathForFile(file)
	if !ok {
		return nil, fmt.Errorf("%w: the package of %s is unknown", langfeat.ErrUnsafeRefactoring, file)
	}
	text, err := w.s.overlay.ReadFile(file)
	if err != nil {
		return nil, err
	}
	name := identifierAt(text, offset)
	if len(name) == 0 {
		return nil, fmt.Errorf("%w: no identifier to search for", langfeat.ErrUnsafeRefactoring)
	}

	var out []*check.CheckedPackage
	seen := map[string]bool{}
	for _, candidate := range w.importerFiles(pkgPath) {
		content, err := w.s.overlay.ReadFile(candidate)
		if err != nil {
			return nil, err
		}
		if !bytes.Contains(content, name) {
			continue
		}
		cp, err := w.s.resolveCheckedPackage(ctx, w.ws, candidate)
		if err != nil {
			// An unchecked referrer could not be kept building.
			return nil, fmt.Errorf("%w: cannot check %s: %w", langfeat.ErrUnsafeRefactoring, candidate, err)
		}
		if !seen[cp.PkgPath()] {
			seen[cp.PkgPath()] = true
			out = append(out, cp)
		}
	}
	return out, nil
}

// importerFiles returns the Go files that may refer to pkgPath: those of the
// workspace packages importing it, and the open ones naming its path, which
// an unsaved edit may have just done.
func (w *actionWorkspace) importerFiles(pkgPath string) []string {
	files := map[string]bool{}
	dirs := map[string]bool{}
	for path, pkg := range w.ws.snap.Packages {
		if !w.Contains(path) || dirs[pkg.Dir] {
			continue
		}
		if !slices.Contains(pkg.Imports, pkgPath) && !slices.Contains(pkg.TestImports, pkgPath) {
			continue
		}
		dirs[pkg.Dir] = true
		for _, f := range w.goFiles(pkg.Dir) {
			files[f] = true
		}
	}
	quoted := []byte(`"` + pkgPath + `"`)
	for _, path := range w.s.overlay.OpenFiles() {
		if !strings.HasSuffix(path, ".go") {
			continue
		}
		if content, err := w.s.overlay.ReadFile(path); err == nil && bytes.Contains(content, quoted) {
			files[path] = true
		}
	}
	out := make([]string, 0, len(files))
	for f := range files {
		out = append(out, f)
	}
	slices.Sort(out)
	return out
}

// goFiles lists the Go files of dir, including those a build would leave
// out, which the checker reads too.
func (w *actionWorkspace) goFiles(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		w.s.logger.Printf("server: read %s: %v", dir, err)
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") && !strings.HasPrefix(e.Name(), "_") {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

// identifierAt returns the identifier starting at offset in text.
func identifierAt(text []byte, offset int) []byte {
	if offset < 0 || offset >= len(text) {
		return nil
	}
	end := offset
	for end < len(text) && (text[end] == '_' || text[end] >= 0x80 ||
		'a' <= text[end] && text[end] <= 'z' || 'A' <= text[end] && text[end] <= 'Z' || '0' <= text[end] && text[end] <= '9') {
		end++
	}
	return text[offset:end]
}
