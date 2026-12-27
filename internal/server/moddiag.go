package server

// This file publishes the diagnostics the check engine does not produce: the
// ones of go.mod and go.work, and on Go imports the ones `go mod tidy` implies.
// A publish replaces a file's whole list, so each is the check engine's last
// answer for the file together with these.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
	"golang.org/x/mod/modfile"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/modcmd"
	"github.com/sivchari/golance/internal/modfeat"
)

const (
	// tidyDelay is how long edits must settle before a tidy pass.
	tidyDelay = 300 * time.Millisecond
	// goToolTimeout bounds the go runs that no command asked for.
	goToolTimeout = 2 * time.Minute
)

// moduleState is what a session knows about its documents' modules.
type moduleState struct {
	// send orders the publishes of a file's combined list.
	send sync.Mutex
	// pass serializes tidy passes.
	pass sync.Mutex

	mu    sync.Mutex
	timer *time.Timer
	// running counts the scheduled passes under way.
	running sync.WaitGroup
	// stopped is set once the session stops scheduling passes.
	stopped bool
	// checked is what the check engine last reported per Go file.
	checked map[string][]protocol.Diagnostic
	// reported is the files last published with diagnostics of this file's.
	reported map[string]bool
	// clauses is what was last said about each file's package clause, of
	// those something was said of.
	clauses map[string]string
	// tidy is the last pass per module directory.
	tidy map[string]*tidyResult
	// upgrades and vulns are keyed by go.mod path.
	upgrades map[string]map[string]string
	vulns    map[string][]modfeat.Vulnerability
	why      map[string]*whyResult
	// saves counts saved Go files, which may change what a module imports.
	saves int

	commandSeq     atomic.Int64
	goPrivateOnce  sync.Once
	goPrivateValue string
}

// tidyResult is what `go mod tidy` made of a module.
type tidyResult struct {
	key [sha256.Size]byte
	// mod is the go.mod the comparison is of.
	mod  []byte
	tidy modfeat.Tidy
}

// notifyDiagnostics publishes diags, the check engine's for file, together
// with the module diagnostics of file.
func (s *Server) notifyDiagnostics(file string, diags []protocol.Diagnostic) {
	// A file's diagnostics come from the session it is open in only.
	if s.ownedElsewhere(file) {
		return
	}
	s.modules.send.Lock()
	defer s.modules.send.Unlock()
	// The findings about package clauses of a closed file are among diags, and
	// among extra once it is open.
	kept := withoutClauseDiagnostics(diags)
	s.modules.mu.Lock()
	if len(kept) == 0 {
		delete(s.modules.checked, file)
	} else {
		if s.modules.checked == nil {
			s.modules.checked = make(map[string][]protocol.Diagnostic)
		}
		s.modules.checked[file] = kept
	}
	s.modules.mu.Unlock()

	extra := s.publishableModuleDiagnostics(file)
	s.setReported(file, len(extra) > 0)
	s.sendDiagnostics(file, slices.Concat(diags, extra))
}

// republishDiagnostics publishes file's list after its module diagnostics may
// have changed. A file with none, before or now, is left alone.
func (s *Server) republishDiagnostics(file string) {
	if s.ownedElsewhere(file) {
		return
	}
	s.modules.send.Lock()
	defer s.modules.send.Unlock()
	extra := s.publishableModuleDiagnostics(file)
	if !s.setReported(file, len(extra) > 0) && len(extra) == 0 {
		return
	}
	s.modules.mu.Lock()
	checked := s.modules.checked[file]
	s.modules.mu.Unlock()
	s.sendDiagnostics(file, slices.Concat(checked, extra))
}

// setReported records whether file now has module diagnostics, returning
// whether it had.
func (s *Server) setReported(file string, has bool) (had bool) {
	s.modules.mu.Lock()
	defer s.modules.mu.Unlock()
	had = s.modules.reported[file]
	if !has {
		delete(s.modules.reported, file)
		return had
	}
	if s.modules.reported == nil {
		s.modules.reported = make(map[string]bool)
	}
	s.modules.reported[file] = true
	return had
}

// reportedFiles returns the files published with module diagnostics.
func (s *Server) reportedFiles() []string {
	s.modules.mu.Lock()
	defer s.modules.mu.Unlock()
	return slices.Collect(maps.Keys(s.modules.reported))
}

func (s *Server) publishableModuleDiagnostics(file string) []protocol.Diagnostic {
	text, diags := s.moduleDiagnostics(file)
	out := make([]protocol.Diagnostic, 0, len(diags))
	for _, d := range diags {
		if converted, ok := toLSPDiagnostic(text, &d); ok {
			out = append(out, converted)
		}
	}
	return append(out, s.packageClauseDiagnostics(file)...)
}

func toLSPDiagnostic(text []byte, d *modfeat.Diagnostic) (protocol.Diagnostic, bool) {
	rng, ok := offsetRangeToLSP(text, d.Range.Start, d.Range.End)
	return protocol.Diagnostic{
		Range:    rng,
		Severity: protocol.DiagnosticSeverity(d.Severity),
		Source:   protocol.NewOptional(d.Source),
		Message:  protocol.String(d.Message),
	}, ok
}

// moduleDiagnostics returns the module diagnostics of the open document at
// path and the content they are positioned in.
func (s *Server) moduleDiagnostics(path string) (text []byte, diags []modfeat.Diagnostic) {
	if s.overlay == nil {
		return nil, nil
	}
	text, _, _, open := s.overlay.Get(uri.File(path))
	if !open {
		return nil, nil
	}
	switch s.kindOf(path) {
	case kindMod:
		return text, s.modDiagnostics(path, text)
	case kindWork:
		return text, s.workDiagnostics(path, text)
	case kindTmpl:
		return text, templateDiagnostics(text)
	case kindGo:
		return text, s.importDiagnostics(path, text)
	}
	return nil, nil
}

func (s *Server) modDiagnostics(path string, text []byte) []modfeat.Diagnostic {
	f, diags := modfeat.ParseMod(path, text)
	if f == nil {
		return diags
	}
	dir := filepath.Dir(path)
	s.modules.mu.Lock()
	result, latest, found := s.modules.tidy[dir], s.modules.upgrades[path], s.modules.vulns[path]
	s.modules.mu.Unlock()
	if result != nil && bytes.Equal(result.mod, text) {
		diags = append(diags, result.tidy.Diagnostics...)
	}
	diags = append(diags, s.consistencyDiagnostics(dir, f)...)
	diags = append(diags, modfeat.Upgrades(f, latest)...)
	return append(diags, modfeat.VulnDiagnostics(f, found)...)
}

// consistencyDiagnostics reports a go.sum or vendor directory out of step with
// f, the go.mod of a module in dir.
func (s *Server) consistencyDiagnostics(dir string, f *modfile.File) []modfeat.Diagnostic {
	if isToolchainOrModCache(dir, s.goEnv()) {
		return nil
	}
	// A vendored build reads no go.sum.
	if txt, err := s.overlay.ReadFile(filepath.Join(dir, vendorDir, "modules.txt")); err == nil {
		return modfeat.VendorDiagnostics(f, txt)
	}
	// In a workspace go.work.sum may hold what go.sum lacks.
	if gowork := s.goworkSetting(); !s.key.ignoreWork && graph.FindWorkFile(dir, gowork) != "" {
		return nil
	}
	sum, err := s.overlay.ReadFile(filepath.Join(dir, goSumFile))
	if err != nil && !os.IsNotExist(err) {
		return nil
	}
	return modfeat.SumDiagnostics(f, sum)
}

func (s *Server) workDiagnostics(path string, text []byte) []modfeat.Diagnostic {
	f, diags := modfeat.ParseWork(path, text)
	if f == nil {
		return diags
	}
	return modfeat.WorkDiagnostics(filepath.Dir(path), f, func(dir string) bool {
		_, err := s.overlay.ReadFile(filepath.Join(dir, goModFile))
		return err == nil
	})
}

// importDiagnostics reports the imports of the Go file at path whose module
// tidy would add to the go.mod.
func (s *Server) importDiagnostics(path string, text []byte) []modfeat.Diagnostic {
	s.modules.mu.Lock()
	none := len(s.modules.tidy) == 0
	s.modules.mu.Unlock()
	if none {
		return nil
	}
	dir := nearestDirWith(filepath.Dir(path), goModFile)
	s.modules.mu.Lock()
	result := s.modules.tidy[dir]
	s.modules.mu.Unlock()
	if result == nil || !result.tidy.Missing() {
		return nil
	}
	var diags []modfeat.Diagnostic
	for _, imp := range parseImports(path, text) {
		if d, ok := result.tidy.ForImport(imp.path); ok {
			d.Range = imp.at
			diags = append(diags, d)
		}
	}
	return diags
}

// importSpec is one import of a Go file.
type importSpec struct {
	path string
	at   modfeat.Range
}

// parseImports returns the imports of a Go file, those before any syntax error
// included.
func parseImports(path string, text []byte) []importSpec {
	fset := token.NewFileSet()
	f, _ := parser.ParseFile(fset, path, text, parser.ImportsOnly)
	if f == nil {
		return nil
	}
	out := make([]importSpec, 0, len(f.Imports))
	for _, spec := range f.Imports {
		p, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		out = append(out, importSpec{path: p, at: modfeat.Range{
			Start: fset.Position(spec.Path.Pos()).Offset,
			End:   fset.Position(spec.Path.End()).Offset,
		}})
	}
	return out
}

// goEnv is the env setting go commands run with.
func (s *Server) goEnv() map[string]string {
	return s.configured(graph.Options{}).Env
}

// scheduleModuleDiagnostics runs a tidy pass once edits settle.
func (s *Server) scheduleModuleDiagnostics() {
	if s.rpc == nil {
		return
	}
	s.modules.mu.Lock()
	defer s.modules.mu.Unlock()
	switch {
	case s.modules.stopped:
	case s.modules.timer == nil:
		s.modules.timer = time.AfterFunc(tidyDelay, s.runModulePass)
	default:
		s.modules.timer.Reset(tidyDelay)
	}
}

// runModulePass runs a scheduled pass unless diagnostics have been stopped.
//
// It does not go through spawn: the timer can fire after the connection has
// drained its background goroutines. stopModuleDiagnostics waits for it
// instead.
func (s *Server) runModulePass() {
	s.modules.mu.Lock()
	if s.modules.stopped {
		s.modules.mu.Unlock()
		return
	}
	s.modules.running.Add(1)
	s.modules.mu.Unlock()
	defer s.modules.running.Done()
	s.tidyModules(s.context())
}

// stopModuleDiagnostics cancels any scheduled pass, for good, and waits for one
// already running. The session's context must be canceled first for that to
// be quick.
func (s *Server) stopModuleDiagnostics() {
	s.modules.mu.Lock()
	s.modules.stopped = true
	if s.modules.timer != nil {
		s.modules.timer.Stop()
	}
	s.modules.mu.Unlock()
	s.modules.running.Wait()
}

// openModule is the open documents of one module.
type openModule struct {
	modFile bool
	goFiles []string
}

// openModules groups s's open go.mod and Go files by module directory, those
// of the toolchain and module cache left out.
func (s *Server) openModules() map[string]*openModule {
	modules := make(map[string]*openModule)
	env := s.goEnv()
	for _, path := range s.openFiles() {
		kind := s.kindOf(path)
		if kind != kindGo && kind != kindMod {
			continue
		}
		dir := nearestDirWith(vendoringDir(filepath.Dir(path)), goModFile)
		if dir == "" || isToolchainOrModCache(dir, env) {
			continue
		}
		m := modules[dir]
		if m == nil {
			m = &openModule{}
			modules[dir] = m
		}
		if kind == kindMod {
			m.modFile = true
		} else {
			m.goFiles = append(m.goFiles, path)
		}
	}
	return modules
}

// tidyModules compares each open module's go.mod with its tidied form, where
// that could show something, and republishes what it affects.
func (s *Server) tidyModules(ctx context.Context) {
	s.modules.pass.Lock()
	defer s.modules.pass.Unlock()
	ws := s.workspace()
	if ws == nil {
		return
	}
	for dir, open := range s.openModules() {
		if ctx.Err() != nil {
			return
		}
		bounded, cancel := context.WithTimeout(ctx, goToolTimeout)
		changed := s.tidyModule(bounded, ws, dir, open)
		cancel()
		if changed {
			s.republishModule(dir, open)
		}
	}
}

func (s *Server) republishModule(dir string, open *openModule) {
	if open.modFile {
		s.republishDiagnostics(filepath.Join(dir, goModFile))
	}
	for _, path := range open.goFiles {
		s.republishDiagnostics(path)
	}
}

// tidyModule updates dir's tidy result, reporting whether it changed. It runs
// go only if the go.mod is open, a result is shown, or an open file imports a
// module the go.mod does not require.
func (s *Server) tidyModule(ctx context.Context, ws *workspace, dir string, open *openModule) bool {
	modPath := filepath.Join(dir, goModFile)
	text, err := s.overlay.ReadFile(modPath)
	if err != nil {
		return false
	}
	f, _ := modfeat.ParseMod(modPath, text)
	if f == nil {
		return false
	}
	imports, uncovered := s.openImports(f, open.goFiles)
	s.modules.mu.Lock()
	last := s.modules.tidy[dir]
	saves := s.modules.saves
	s.modules.mu.Unlock()
	if !open.modFile && !uncovered && (last == nil || len(last.tidy.Diagnostics) == 0) {
		return false
	}
	sum, _ := s.overlay.ReadFile(filepath.Join(dir, goSumFile))
	key := sha256.Sum256(fmt.Appendf(nil, "%q %q %q %d %p", text, sum, imports, saves, ws.snap))
	if last != nil && last.key == key {
		// Opening a file of an unchanged module shows what is known.
		return true
	}

	result := &tidyResult{key: key, mod: text}
	tidied, err := s.tidied(ctx, dir)
	switch {
	case ctx.Err() != nil:
		return false
	case err != nil:
		// Code that does not resolve cannot be compared, as with gopls.
		s.logger.Printf("golance: go mod tidy for diagnostics of module %s: %v", dir, err)
	default:
		if wanted, _ := modfeat.ParseMod(modPath, tidied); wanted != nil {
			result.tidy = modfeat.CompareTidy(f, wanted, text)
		}
	}
	s.modules.mu.Lock()
	defer s.modules.mu.Unlock()
	if s.modules.tidy == nil {
		s.modules.tidy = make(map[string]*tidyResult)
	}
	s.modules.tidy[dir] = result
	return true
}

// openImports returns the imports of files and whether any needs a module f
// does not require.
func (s *Server) openImports(f *modfile.File, files []string) (imports []string, uncovered bool) {
	for _, path := range files {
		text, err := s.overlay.ReadFile(path)
		if err != nil {
			continue
		}
		for _, imp := range parseImports(path, text) {
			imports = append(imports, imp.path)
			uncovered = uncovered || !covered(f, imp.path)
		}
	}
	slices.Sort(imports)
	return slices.Compact(imports), uncovered
}

// covered reports whether importing path needs nothing f lacks: it is in the
// standard library, the module itself or a required module.
func covered(f *modfile.File, path string) bool {
	if first, _, _ := strings.Cut(path, "/"); !strings.Contains(first, ".") {
		return true
	}
	within := func(mod string) bool { return path == mod || strings.HasPrefix(path, mod+"/") }
	if f.Module != nil && within(f.Module.Mod.Path) {
		return true
	}
	return slices.ContainsFunc(f.Require, func(r *modfile.Require) bool { return within(r.Mod.Path) })
}

// tidied returns the go.mod `go mod tidy` would leave in dir, from what the
// editor shows and without the network.
func (s *Server) tidied(ctx context.Context, dir string) ([]byte, error) {
	runner, err := s.moduleRunner(dir, false)
	if err != nil {
		return nil, err
	}
	files, err := runner.Modify(ctx, modcmd.Command{Sub: []string{goModSub, tidyVerb}})
	return files.Mod, err
}

// moduleRunner runs go commands on the module in dir with the session's env
// and the editor's unsaved files.
func (s *Server) moduleRunner(dir string, network bool) (*modcmd.Runner, error) {
	config := s.configured(graph.Options{})
	opts := []modcmd.Option{modcmd.WithEnv(config.Env), modcmd.WithBuildFlags(config.BuildFlags), modcmd.WithUnsaved(s.unsavedUnder(dir))}
	if network && !s.opts.Offline {
		opts = append(opts, modcmd.WithNetwork())
	}
	return modcmd.New(dir, opts...)
}

// unsavedUnder returns the content of the open documents under dir that
// differs from disk.
func (s *Server) unsavedUnder(dir string) map[string][]byte {
	unsaved := make(map[string][]byte)
	for _, path := range s.overlay.OpenFiles() {
		if !graph.Within(dir, path) {
			continue
		}
		text, _, hash, open := s.overlay.Get(uri.File(path))
		if open && differsFromDisk(path, hash) {
			unsaved[path] = text
		}
	}
	return unsaved
}
