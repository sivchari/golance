package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"go/build"
	"go/token"
	"go/types"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"

	"github.com/sivchari/golance/internal/analysis"
	"github.com/sivchari/golance/internal/check"
	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/langfeat"
	"github.com/sivchari/golance/internal/typecheck"
)

// analysisQuietPeriod is how long a package must be left alone before
// analyzers run over it, so typing never competes with them.
const analysisQuietPeriod = time.Second

// analyzedUnit is what the scheduler knows about one checked package.
type analyzedUnit struct {
	dir   string
	files []string
	// hash and typed describe the latest complete type-check.
	hash  string
	typed map[string][]protocol.Diagnostic
	// epoch changes when something other than the package's own files
	// makes its findings outdated.
	epoch int

	// findings are the analyzers' results, by file, for doneHash and
	// doneEpoch.
	findings  map[string][]analysis.Diagnostic
	doneHash  string
	doneEpoch int
	// partial marks findings of a run that has not finished: only those of
	// the analyzers that did not have to wait for dependencies.
	partial bool
	// shown marks the files whose latest publish included findings.
	shown map[string]bool

	// seq identifies the latest scheduled run; pending is set until it ends.
	seq          int
	pending      bool
	pendingHash  string
	pendingEpoch int
	timer        *time.Timer
	cancel       context.CancelFunc
}

// analysisJob is one scheduled run over a package.
type analysisJob struct {
	pkgPath string
	seq     int
	files   []string
	hash    string
	epoch   int
}

// analyzerScheduler runs analyzers over the packages with open files once
// they have been quiet, and holds their findings.
type analyzerScheduler struct {
	s     *Server
	quiet time.Duration
	// slots bounds the packages analyzed at once.
	slots    chan struct{}
	settings atomic.Pointer[map[string]bool]
	// staticcheck is the "staticcheck" setting, nil when unset.
	staticcheck atomic.Pointer[bool]

	// publishMu orders publishes: without it a finished analysis could
	// overwrite what a newer type-check published.
	publishMu sync.Mutex

	ctx     context.Context
	cancel  context.CancelFunc
	running sync.WaitGroup

	mu      sync.Mutex
	stopped bool
	units   map[string]*analyzedUnit
	// driver is built for driverDeps' dependency set.
	driver     *analysis.Driver
	driverDeps *depcheck.Provider

	fixed fixAllMemo
}

func newAnalyzerScheduler(s *Server) *analyzerScheduler {
	ctx, cancel := context.WithCancel(context.Background())
	return &analyzerScheduler{
		s:     s,
		quiet: analysisQuietPeriod,
		// A quarter of the processors, so requests are never starved.
		slots:  make(chan struct{}, max(1, min(2, runtime.GOMAXPROCS(0)/4))),
		ctx:    ctx,
		cancel: cancel,
		units:  make(map[string]*analyzedUnit),
	}
}

// SetAnalyses applies the "analyses" setting, which turns analyzers on or
// off by name; analyzers it does not mention keep their default. It applies to
// every module.
func (s *Server) SetAnalyses(settings map[string]bool) {
	copied := maps.Clone(settings)
	s.primary().analyzers.settings.Store(&copied)
	s.rearmAnalyzers()
}

// SetStaticcheck applies the "staticcheck" setting: true runs every
// staticcheck check, false none and nil the default subset. The "analyses"
// setting wins over it for the checks it names. It applies to every module.
func (s *Server) SetStaticcheck(enabled *bool) {
	if enabled != nil {
		value := *enabled
		enabled = &value
	}
	s.primary().analyzers.staticcheck.Store(enabled)
	s.rearmAnalyzers()
}

// rearmAnalyzers runs the analyzers of every module again.
func (s *Server) rearmAnalyzers() {
	for _, session := range s.sessions() {
		session.analyzers.rearm()
	}
}

// rearm runs the analyzers again over every analyzed package.
func (a *analyzerScheduler) rearm() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for pkgPath, u := range a.units {
		u.epoch++
		if u.hash != "" {
			a.armLocked(pkgPath, u)
		}
	}
}

func (a *analyzerScheduler) enabled() []*analysis.Analyzer {
	configured := a.s.primary().analyzers
	var byName map[string]bool
	if settings := configured.settings.Load(); settings != nil {
		byName = *settings
	}
	return analysis.EnabledWithStaticcheck(byName, configured.staticcheck.Load())
}

// hashSources identifies the content of a package's files, "" if one cannot
// be read.
func hashSources(files []string, read func(string) ([]byte, bool)) string {
	h := sha256.New()
	for _, file := range slices.Sorted(slices.Values(files)) {
		text, ok := read(file)
		if !ok {
			return ""
		}
		_, _ = h.Write([]byte(file + "\x00" + strconv.Itoa(len(text)) + "\x00"))
		_, _ = h.Write(text)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// currentHash is hashSources over what the editor holds now.
func (a *analyzerScheduler) currentHash(files []string) string {
	return hashSources(files, func(file string) ([]byte, bool) {
		text, err := a.s.overlay.ReadFile(file)
		return text, err == nil
	})
}

func checkedFiles(cp *check.CheckedPackage) []string {
	out := make([]string, 0, len(cp.Files()))
	for _, f := range cp.Files() {
		if tf := cp.FileSet().File(f.Pos()); tf != nil {
			out = append(out, tf.Name())
		}
	}
	return out
}

func (a *analyzerScheduler) anyOpen(files []string) bool {
	return slices.ContainsFunc(files, a.s.overlay.IsOpen)
}

// checked records a complete type-check's outcome, schedules analysis if its
// findings are out of date, and returns the findings that still describe the
// current content of open files. The caller holds publishMu.
func (a *analyzerScheduler) checked(res *check.Result, typed map[string][]protocol.Diagnostic) map[string][]analysis.Diagnostic {
	open := a.anyOpen(res.Files)
	var hash string
	if open {
		hash = a.currentHash(res.Files)
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stopped {
		return nil
	}
	if !open {
		a.dropLocked(res.PkgPath)
		return nil
	}
	u := a.units[res.PkgPath]
	if u == nil {
		u = &analyzedUnit{}
		a.units[res.PkgPath] = u
	}
	u.dir, u.files, u.hash, u.typed = res.Dir, res.Files, hash, maps.Clone(typed)
	a.scheduleLocked(res.PkgPath, u)
	return a.reusableLocked(u)
}

// superseded cancels the analysis of pkgPath, whose latest check it no longer
// describes. The next complete check schedules it again.
func (a *analyzerScheduler) superseded(pkgPath string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if u := a.units[pkgPath]; u != nil {
		a.cancelLocked(u)
	}
}

// scheduleLocked arms, keeps or cancels u's analysis after a type-check.
func (a *analyzerScheduler) scheduleLocked(pkgPath string, u *analyzedUnit) {
	switch {
	case u.hash == "":
		a.cancelLocked(u)
	case u.doneHash == u.hash && u.doneEpoch == u.epoch && !u.partial:
		a.cancelLocked(u)
	case u.pending && u.pendingHash == u.hash && u.pendingEpoch == u.epoch:
	default:
		a.armLocked(pkgPath, u)
	}
}

// reusableLocked returns the findings to show for u's files if they were
// computed from the content just checked, and notes that they are shown.
func (a *analyzerScheduler) reusableLocked(u *analyzedUnit) map[string][]analysis.Diagnostic {
	u.shown = make(map[string]bool)
	if u.hash == "" || u.doneHash != u.hash {
		return nil
	}
	out := make(map[string][]analysis.Diagnostic)
	for file, found := range u.findings {
		if visible := a.visible(file, found); len(visible) > 0 {
			out[file], u.shown[file] = visible, true
		}
	}
	return out
}

// visible returns those of a file's findings to show: all of them for an open
// one, and as in gopls none of the hints for a closed one.
func (a *analyzerScheduler) visible(file string, found []analysis.Diagnostic) []analysis.Diagnostic {
	if a.s.overlay.IsOpen(file) {
		return found
	}
	return slices.DeleteFunc(slices.Clone(found), func(d analysis.Diagnostic) bool { return d.Severity == analysis.SeverityHint })
}

// cancelLocked abandons u's scheduled or running analysis.
func (a *analyzerScheduler) cancelLocked(u *analyzedUnit) {
	if u.timer != nil {
		u.timer.Stop()
		u.timer = nil
	}
	if u.cancel != nil {
		u.cancel()
		u.cancel = nil
	}
	u.seq++
	u.pending = false
}

// armLocked schedules u's analysis after the quiet period.
func (a *analyzerScheduler) armLocked(pkgPath string, u *analyzedUnit) {
	a.cancelLocked(u)
	u.pending, u.pendingHash, u.pendingEpoch = true, u.hash, u.epoch
	seq := u.seq
	u.timer = time.AfterFunc(a.quiet, func() { a.run(pkgPath, seq) })
}

func (a *analyzerScheduler) dropLocked(pkgPath string) {
	if u := a.units[pkgPath]; u != nil {
		a.cancelLocked(u)
		delete(a.units, pkgPath)
	}
}

// begin claims the run scheduled as seq, if it is still wanted.
func (a *analyzerScheduler) begin(pkgPath string, seq int) (analysisJob, context.Context, context.CancelFunc, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	u := a.units[pkgPath]
	if a.stopped || u == nil || u.seq != seq {
		return analysisJob{}, nil, nil, false
	}
	ctx, cancel := context.WithCancel(a.ctx)
	u.cancel = cancel
	a.running.Add(1)
	return analysisJob{pkgPath: pkgPath, seq: seq, files: u.files, hash: u.hash, epoch: u.epoch}, ctx, cancel, true
}

func (a *analyzerScheduler) run(pkgPath string, seq int) {
	job, ctx, cancel, ok := a.begin(pkgPath, seq)
	if !ok {
		return
	}
	defer a.running.Done()
	defer cancel()
	defer a.settle(job)
	defer func() {
		if r := recover(); r != nil {
			a.s.logger.Printf("server: panic analyzing %s: %v\n%s", job.pkgPath, r, debug.Stack())
		}
	}()

	select {
	case a.slots <- struct{}{}:
		defer func() { <-a.slots }()
	case <-ctx.Done():
		return
	}
	if findings, ok := a.analyze(ctx, job); ok {
		a.record(job, findings, false)
	}
}

// settle marks job's run as over, however it ended.
func (a *analyzerScheduler) settle(job analysisJob) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if u := a.units[job.pkgPath]; u != nil && u.seq == job.seq {
		u.pending = false
	}
}

// analyze runs the enabled analyzers over the content job was scheduled for,
// publishing ahead the findings that are ready before the rest. ok is false if that content is gone or cannot be analyzed.
func (a *analyzerScheduler) analyze(ctx context.Context, job analysisJob) (map[string][]analysis.Diagnostic, bool) {
	ws := a.s.workspace()
	if ws == nil || len(job.files) == 0 {
		return nil, false
	}
	cp, err := ws.engine.Get(ctx, job.files[0])
	if err != nil {
		if ctx.Err() == nil {
			a.s.logger.Printf("server: check %s for analysis: %v", job.pkgPath, err)
		}
		return nil, false
	}
	if hashSources(checkedFiles(cp), cp.FileText) != job.hash {
		return nil, false
	}
	driver, err := a.driverFor(ws)
	if err != nil {
		a.s.logger.Printf("server: %v", err)
		return nil, false
	}
	enabled := a.enabled()
	diags, err := driver.AnalyzeStaged(ctx, a.packageOf(cp), enabled, func(early []analysis.Diagnostic) {
		a.record(job, findingsByFile(early), true)
	})
	if err != nil {
		if ctx.Err() == nil {
			a.s.logger.Printf("server: analyze %s: %v", job.pkgPath, err)
		}
		return nil, false
	}
	a.fixed.analyzed(cp, enabled, diags)
	return findingsByFile(diags), true
}

func findingsByFile(diags []analysis.Diagnostic) map[string][]analysis.Diagnostic {
	out := make(map[string][]analysis.Diagnostic)
	for i := range diags {
		out[diags[i].File] = append(out[diags[i].File], diags[i])
	}
	return out
}

// packageOf describes cp to the analysis driver.
func (a *analyzerScheduler) packageOf(cp *check.CheckedPackage) *analysis.Package {
	return &analysis.Package{
		Path:       cp.PkgPath(),
		Dir:        cp.Dir(),
		Fset:       cp.FileSet(),
		Files:      cp.Files(),
		Types:      cp.Package(),
		Info:       cp.Info(),
		TypeErrors: cp.TypeErrors(),
		// A type error left out of the diagnostics still leaves its code
		// unfit for most analyzers.
		Broken: len(cp.TypeErrors()) > 0 || len(check.Diagnostics(cp, a.s.overlay)) > 0,
		ReadFile: func(file string) ([]byte, error) {
			if text, ok := cp.FileText(file); ok {
				return text, nil
			}
			return a.s.overlay.ReadFile(file)
		},
	}
}

// record stores job's findings, partial while it still runs, and publishes the
// files they change, unless the content moved on while analyzers ran.
func (a *analyzerScheduler) record(job analysisJob, findings map[string][]analysis.Diagnostic, partial bool) {
	a.publishMu.Lock()
	defer a.publishMu.Unlock()
	current := a.currentHash(job.files)

	a.mu.Lock()
	u := a.units[job.pkgPath]
	if u == nil || u.seq != job.seq || u.hash != job.hash || current != job.hash {
		a.mu.Unlock()
		return
	}
	// A partial set must not take away findings already shown for this
	// content.
	if partial && u.doneHash == job.hash {
		a.mu.Unlock()
		return
	}
	u.findings, u.doneHash, u.doneEpoch, u.partial = findings, job.hash, job.epoch, partial
	u.pending = partial

	// A file needs publishing if it gains findings or loses shown ones.
	changed := make(map[string][]protocol.Diagnostic)
	shown := make(map[string]bool)
	for _, file := range u.files {
		visible := a.visible(file, findings[file])
		if len(visible) == 0 && !u.shown[file] {
			continue
		}
		changed[file] = mergeFindings(u.typed[file], visible)
		shown[file] = len(visible) > 0
	}
	u.shown = shown
	a.mu.Unlock()

	a.s.publishFindings(job.pkgPath, changed)
}

// publishFindings publishes each file's merged diagnostics and records which
// files now have any, so a later recheck can clear them.
func (s *Server) publishFindings(pkgPath string, byFile map[string][]protocol.Diagnostic) {
	s.diagMu.Lock()
	files := s.diagFiles[pkgPath]
	if files == nil {
		files = make(map[string]bool)
		s.diagFiles[pkgPath] = files
	}
	for file, diags := range byFile {
		if len(diags) > 0 {
			files[file] = true
		} else {
			delete(files, file)
		}
	}
	s.diagMu.Unlock()

	for file, diags := range byFile {
		s.notifyDiagnostics(file, diags)
	}
}

// sameFinding reports whether finding repeats the type error typed.
func sameFinding(typed *protocol.Diagnostic, finding *analysis.Diagnostic) bool {
	msg, ok := diagnosticMessage(typed)
	return ok && msg == finding.Message && typed.Range.Start.Line == finding.Start.Line
}

// mergeFindings appends findings to a file's type errors. A finding that
// repeats a type error adds nothing but its fix, which code actions serve, and,
// if it is about the same range, its tags, as in gopls.
func mergeFindings(typed []protocol.Diagnostic, findings []analysis.Diagnostic) []protocol.Diagnostic {
	out := slices.Clone(typed)
	for i := range findings {
		f := &findings[i]
		at := slices.IndexFunc(typed, func(d protocol.Diagnostic) bool { return sameFinding(&d, f) })
		if at < 0 {
			out = append(out, protocolFinding(f))
			continue
		}
		if len(f.Tags) > 0 && out[at].Range == protocolRange(f.Start, f.End) {
			out[at].Tags = protocolFinding(f).Tags
		}
	}
	return out
}

func protocolRange(start, end analysis.Position) protocol.Range {
	return protocol.Range{
		Start: protocol.Position{Line: start.Line, Character: start.Col},
		End:   protocol.Position{Line: end.Line, Character: end.Col},
	}
}

func protocolFinding(f *analysis.Diagnostic) protocol.Diagnostic {
	out := protocol.Diagnostic{
		Range:    protocolRange(f.Start, f.End),
		Severity: findingSeverity(f.Severity),
		Code:     protocol.String(f.Code),
		Source:   protocol.NewOptional(f.Analyzer),
		Message:  protocol.String(f.Message),
	}
	if f.CodeURL != "" {
		out.CodeDescription = protocol.CodeDescription{Href: uri.URI(f.CodeURL)}
	}
	var tags []protocol.DiagnosticTag
	for _, t := range f.Tags {
		switch t {
		case analysis.TagUnnecessary:
			tags = append(tags, protocol.DiagnosticTagUnnecessary)
		case analysis.TagDeprecated:
			tags = append(tags, protocol.DiagnosticTagDeprecated)
		}
	}
	if len(tags) > 0 {
		out.Tags = protocol.NewDiagnosticTags(tags...)
	}
	for _, r := range f.Related {
		out.RelatedInformation = append(out.RelatedInformation, protocol.DiagnosticRelatedInformation{
			Location: protocol.Location{URI: uri.File(r.File), Range: protocolRange(r.Start, r.End)},
			Message:  r.Message,
		})
	}
	return out
}

func findingSeverity(s analysis.Severity) protocol.DiagnosticSeverity {
	switch s {
	case analysis.SeverityError:
		return protocol.DiagnosticSeverityError
	case analysis.SeverityInformation:
		return protocol.DiagnosticSeverityInformation
	case analysis.SeverityHint:
		return protocol.DiagnosticSeverityHint
	default:
		return protocol.DiagnosticSeverityWarning
	}
}

// edited abandons analyses of dir's packages, whose content is changing.
func (a *analyzerScheduler) edited(dir string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, u := range a.units {
		if u.dir == dir {
			a.cancelLocked(u)
		}
	}
}

// dependenciesChanged outdates the findings of dirs' packages, whose next
// type-check must analyze them again.
func (a *analyzerScheduler) dependenciesChanged(dirs []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, u := range a.units {
		if slices.Contains(dirs, u.dir) {
			u.epoch++
		}
	}
}

// closed releases the findings of the packages left without an open file, and
// returns the files that no open package speaks for any more: those of the
// released packages, or path alone if no package analyzed has it. It returns
// none while path's package stays open.
func (a *analyzerScheduler) closed(path string) (released []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	known := false
	for pkgPath, u := range a.units {
		if !slices.Contains(u.files, path) {
			continue
		}
		known = true
		if !a.anyOpen(u.files) {
			released = append(released, u.files...)
			a.dropLocked(pkgPath)
		}
	}
	if !known {
		return []string{path}
	}
	return released
}

// reset forgets every package, for a workspace that starts over.
func (a *analyzerScheduler) reset() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for pkgPath := range a.units {
		a.dropLocked(pkgPath)
	}
}

// close stops scheduling and waits for running analyses to end. Like reset,
// it does nothing on a Server that was not built by New.
func (a *analyzerScheduler) close() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.stopped = true
	for pkgPath := range a.units {
		a.dropLocked(pkgPath)
	}
	a.mu.Unlock()
	a.cancel()
	a.running.Wait()
}

func (a *analyzerScheduler) unitCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.units)
}

// idle reports whether no analysis is scheduled or running.
func (a *analyzerScheduler) idle() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, u := range a.units {
		if u.pending {
			return false
		}
	}
	return true
}

// actions returns the quick fixes analyzers suggested for diags, provided the
// content they were computed for is still the current one.
func (a *analyzerScheduler) actions(path string, text []byte, diags []protocol.Diagnostic) []protocol.CodeAction {
	// Telling that the findings are current reads every file of the package.
	if len(diags) == 0 {
		return nil
	}
	var out []protocol.CodeAction
	found := a.findingsFor(path)
	for i := range diags {
		d := &diags[i]
		for j := range found {
			f := &found[j]
			source, _ := d.Source.Get()
			if !sameFinding(d, f) || (source != f.Analyzer && source != check.SourceCompiler) {
				continue
			}
			for _, fix := range f.Fixes {
				if action, ok := fixAction(path, fix); ok {
					out = append(out, a.s.toProtocolCodeAction(path, text, d, action))
				}
			}
		}
	}
	return out
}

func (a *analyzerScheduler) findingsFor(path string) []analysis.Diagnostic {
	a.mu.Lock()
	var (
		files []string
		hash  string
		found []analysis.Diagnostic
	)
	for _, u := range a.units {
		if slices.Contains(u.files, path) {
			files, hash, found = u.files, u.doneHash, u.findings[path]
			break
		}
	}
	a.mu.Unlock()
	if len(found) == 0 || a.currentHash(files) != hash {
		return nil
	}
	return found
}

// fixAction converts a fix confined to path into a code action.
func fixAction(path string, fix analysis.Fix) (langfeat.CodeAction, bool) {
	out := langfeat.CodeAction{Title: fix.Title, Kind: langfeat.ActionQuickFix}
	for _, e := range fix.Edits {
		if e.File != path {
			return out, false
		}
		out.Edits = append(out.Edits, langfeat.Edit{
			Range:   langfeat.Range{StartOffset: e.Start, EndOffset: e.End},
			NewText: e.NewText,
		})
	}
	return out, true
}

// analysisDependencies gives the analysis driver the current workspace's
// import graph and export data.
type analysisDependencies struct{ s *Server }

// Package implements analysis.Dependencies.
func (d analysisDependencies) Package(pkgPath string) (dir string, goFiles, imports []string, ok bool) {
	ws := d.s.workspace()
	if ws == nil {
		return "", nil, nil, false
	}
	return depcheck.NewGraphMetadataSource(ws.graphSrc.Snapshot()).Package(pkgPath)
}

// Importer implements analysis.Dependencies. The importer has a type cache of
// its own, released with the analysis that used it.
func (d analysisDependencies) Importer(fset *token.FileSet) types.ImporterFrom {
	ws := d.s.workspace()
	if ws == nil {
		return typecheck.NewImporter(fset, nil, nil, typecheck.NewCache())
	}
	exports := ws.depCache.exports
	if cold, ok := exports.(coldExportSource); ok && d.s.idx.Load() == nil {
		exports = coldGateSource{cold}
	}
	root := newRootExportSource(ws.graphSrc, d.s.overlay, func() *indexState { return d.s.idx.Load() }, RelativeIndexPaths(ws.root))
	root.outOfDate = d.s.recordOutOfDate
	return typecheck.NewImporter(fset, indexedExports{ctx: d.s.analyzers.ctx, root: root}, exports, typecheck.NewCache())
}

// indexedExports serves workspace packages' export data from the facts index.
type indexedExports struct {
	ctx  context.Context
	root *rootExportSource
}

// ExportData implements typecheck.ExportSource.
func (e indexedExports) ExportData(pkgPath string) ([]byte, bool, error) {
	data, ok := e.root.blob(e.ctx, pkgPath)
	return data, ok, nil
}

// immutableDirs returns the trees, beside the standard library, whose sources
// never change once written.
func immutableDirs() []string {
	modCache := os.Getenv("GOMODCACHE")
	if modCache == "" {
		if paths := filepath.SplitList(build.Default.GOPATH); len(paths) > 0 {
			modCache = filepath.Join(paths[0], "pkg", "mod")
		}
	}
	return []string{modCache}
}

// driverFor returns the analysis driver for ws's dependencies.
func (a *analyzerScheduler) driverFor(ws *workspace) (*analysis.Driver, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.driver != nil && a.driverDeps == ws.depProvider {
		return a.driver, nil
	}
	opts := []analysis.Option{
		analysis.WithDependencies(analysisDependencies{a.s}),
		analysis.WithDependencySource(a.s.overlay.ReadFile),
		analysis.WithLogger(slog.New(slog.NewTextHandler(a.s.logger.Writer(), nil))),
		analysis.WithImmutableDirs(immutableDirs()...),
		analysis.WithBuildContext(ws.snap.BuildFingerprint()),
		analysis.WithArch(ws.snap.BuildContext().GOARCH),
		// What the load found: running the go command again takes longer than
		// analyzing a package.
		analysis.WithGOROOT(ws.snap.Toolchain().GOROOT),
	}
	// Facts share the machine-wide export data store, which is aged out as a
	// whole; a nil *store.CAS must not become a non-nil interface.
	if a.s.depExportCAS != nil {
		opts = append(opts, analysis.WithStore(a.s.depExportCAS))
	}
	driver, err := analysis.NewDriver(opts...)
	if err != nil {
		return nil, err
	}
	a.driver, a.driverDeps = driver, ws.depProvider
	return driver, nil
}
