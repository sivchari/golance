package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	// editRounds is how many times each kind of edit is measured.
	editRounds = 5
	// fileRounds is how many times each whole-file request is sent per file.
	fileRounds = 2
	// fileCount is how many files the whole-file requests are sent for.
	fileCount = 5
	// pollInterval is the pause between readiness probes.
	pollInterval = 20 * time.Millisecond
	// quietPeriod is how long a server must be idle to count as settled.
	quietPeriod = time.Second
	// exitTimeout bounds the shutdown of a server.
	exitTimeout = 10 * time.Second
	// brokenMarker starts the string constants of the type errors that edits
	// introduce, which is how their diagnostics are recognized.
	brokenMarker = "gbBroken"
)

// positionMethods are the requests sent at every position.
var positionMethods = []string{mHover, mDefinition, mReferences, mImplementation, mHighlight, mCompletion}

var lspMethods = map[string]string{
	mHover:           "textDocument/hover",
	mDefinition:      "textDocument/definition",
	mReferences:      "textDocument/references",
	mImplementation:  "textDocument/implementation",
	mHighlight:       "textDocument/documentHighlight",
	mCompletion:      "textDocument/completion",
	mWorkspaceSymbol: "workspace/symbol",
	mDocumentSymbol:  "textDocument/documentSymbol",
	mSemantic:        "textDocument/semanticTokens/full",
	mCodeAction:      "textDocument/codeAction",
}

// Keys of request parameters that several messages share.
const (
	keyTextDocument = "textDocument"
	keyURI          = "uri"
	keyVersion      = "version"
	keyName         = "name"
	keyRange        = "range"
	keyContext      = "context"
	keyQuery        = "query"
)

var errRunBudget = errors.New("goplsbench: run exceeded its time budget")

// serverSpec is a server under test.
type serverSpec struct {
	name string
	path string
	args []string
}

type runConfig struct {
	root     string
	work     string
	plan     *Plan
	env      goEnv
	settings json.RawMessage

	request time.Duration
	startup time.Duration
	budget  time.Duration
	settle  time.Duration

	// rounds is how often the repeated requests of each group are sent; 0
	// leaves them out. only limits the groups, and dump is the directory
	// their results are written to.
	rounds int
	only   *regexp.Regexp
	dump   string

	log io.Writer
}

// session drives one server process through the scenario.
type session struct {
	cfg     *runConfig
	client  *client
	sampler *rssSampler
	run     *Run
	pid     int
	logPath string
	// open holds the on-disk text of every open document.
	open    map[string]string
	version int
}

// runServer measures one server. mode "cold" starts from an empty home
// directory and any other mode keeps what earlier runs left there.
//
// A failure of the server is recorded in the result, not returned.
func runServer(ctx context.Context, cfg *runConfig, spec *serverSpec, mode string) (run Run, err error) {
	run = Run{Server: spec.name, Mode: mode, Command: strings.Join(append([]string{spec.path}, spec.args...), " ")}
	home := filepath.Join(cfg.work, "home", spec.name)
	if mode == modeCold {
		if err := os.RemoveAll(home); err != nil {
			return run, fmt.Errorf("goplsbench: reset home: %w", err)
		}
	}
	if err := prepareHome(home); err != nil {
		return run, err
	}
	logs := filepath.Join(cfg.work, "logs")
	if err := os.MkdirAll(logs, 0o750); err != nil {
		return run, fmt.Errorf("goplsbench: create log directory: %w", err)
	}
	stderr, err := os.Create(filepath.Clean(filepath.Join(logs, spec.name+"-"+mode+".log")))
	if err != nil {
		return run, fmt.Errorf("goplsbench: create server log: %w", err)
	}
	defer func() { _ = stderr.Close() }()

	ctx, cancel := context.WithTimeoutCause(ctx, cfg.budget, errRunBudget)
	defer cancel()

	//nolint:gosec // G204: running the server the user names is the purpose of this tool.
	cmd := exec.Command(spec.path, spec.args...)
	cmd.Dir = cfg.root
	cmd.Env = serverEnv(os.Environ(), home, &cfg.env)
	if cfg.rounds > 0 {
		cmd.Env = append(cmd.Env, "GODEBUG=gctrace=1")
	}
	cmd.Stderr = stderr
	cmd.WaitDelay = exitTimeout
	ownProcessGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return run, fmt.Errorf("goplsbench: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return run, fmt.Errorf("goplsbench: %w", err)
	}
	started := time.Now()
	if err := cmd.Start(); err != nil {
		return run, fmt.Errorf("goplsbench: start %s: %w", spec.name, err)
	}

	s := &session{
		cfg:     cfg,
		client:  newClient(stdout, stdin, cfg.settings),
		sampler: startSampler(cmd.Process.Pid),
		run:     &run,
		pid:     cmd.Process.Pid,
		logPath: stderr.Name(),
		open:    map[string]string{},
		version: 1,
	}
	if err := s.scenario(ctx, started); err != nil {
		run.Failure = err.Error()
	}
	run.Memory.Peak = s.sampler.stop()
	s.shutdown(cmd)
	run.Seconds = time.Since(started).Seconds()
	return run, nil
}

// shutdown asks the server to exit and then removes whatever it left running.
func (s *session) shutdown(cmd *exec.Cmd) {
	ctx, cancel := context.WithTimeout(context.Background(), exitTimeout)
	defer cancel()
	if s.client.alive() {
		s.client.call(ctx, "shutdown", nil, exitTimeout)
		_ = s.client.notify(ctx, "exit", nil)
	}
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		_ = cmd.Wait()
	}()
	select {
	case <-exited:
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		<-exited
	}
	killProcessGroup(cmd.Process.Pid)
	s.client.close()
	s.client.wait()
}

func (s *session) scenario(ctx context.Context, started time.Time) error {
	for _, step := range []struct {
		name string
		run  func(context.Context) error
	}{
		{sInitialize, func(ctx context.Context) error { return s.initialize(ctx, started) }},
		{"startup", s.startup},
		{"positions", s.positions},
		{"workspace symbols", s.workspaceSymbols},
		{"file requests", s.fileRequests},
		{"edits", s.edits},
		{"completion after edit", s.typedCompletion},
		{"completion after keystroke", s.keystrokeCompletion},
		{"settle", s.finish},
		{"repeated requests", s.repeat},
	} {
		s.logf("%s %s +%.1fs: %s", s.run.Server, s.run.Mode, time.Since(started).Seconds(), step.name)
		err := step.run(ctx)
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		if err == nil && !s.client.alive() {
			err = errServerGone
		}
		if err != nil {
			return fmt.Errorf("%s: %w", step.name, err)
		}
	}
	return nil
}

func (s *session) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(s.cfg.log, format+"\n", args...)
}

func (s *session) path(rel string) string {
	return filepath.Join(s.cfg.root, filepath.FromSlash(rel))
}

func (s *session) document(path string) map[string]any {
	return map[string]any{keyURI: fileURI(path)}
}

func (s *session) at(path string, line, char int) map[string]any {
	return map[string]any{
		keyTextDocument: s.document(path),
		"position":      lspPosition{Line: line, Character: char},
	}
}

func (s *session) openText(ctx context.Context, path, text string) error {
	return s.client.notify(ctx, "textDocument/didOpen", map[string]any{
		keyTextDocument: map[string]any{keyURI: fileURI(path), "languageId": "go", keyVersion: 1, "text": text},
	})
}

// openDocument opens rel with its on-disk content, once.
func (s *session) openDocument(ctx context.Context, rel string) (string, error) {
	path := s.path(rel)
	if _, ok := s.open[path]; ok {
		return path, nil
	}
	text, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	s.open[path] = string(text)
	return path, s.openText(ctx, path, string(text))
}

// change replaces the content of an open document; the file on disk is never written.
func (s *session) change(ctx context.Context, path, text string) error {
	s.version++
	return s.client.notify(ctx, "textDocument/didChange", map[string]any{
		keyTextDocument:  map[string]any{keyURI: fileURI(path), keyVersion: s.version},
		"contentChanges": []any{map[string]any{"text": text}},
	})
}

func (s *session) request(ctx context.Context, method string, params any) reply {
	return s.client.call(ctx, lspMethods[method], params, s.cfg.request)
}

func (s *session) initialize(ctx context.Context, started time.Time) error {
	root := fileURI(s.cfg.root)
	r := s.client.call(ctx, sInitialize, map[string]any{
		"processId":             os.Getpid(),
		"rootUri":               root,
		"workspaceFolders":      []any{map[string]any{keyURI: root, keyName: filepath.Base(s.cfg.root)}},
		"capabilities":          json.RawMessage(clientCapabilities),
		"initializationOptions": s.cfg.settings,
	}, s.cfg.startup)
	s.run.series(sInitialize).add(r.outcome, time.Since(started))
	if r.outcome != outcomeOK {
		return fmt.Errorf("initialize: %w", r.err)
	}
	var result struct {
		ServerInfo struct {
			Version string `json:"version"`
		} `json:"serverInfo"`
	}
	if json.Unmarshal(r.result, &result) == nil {
		s.run.Version = shortVersion(result.ServerInfo.Version)
	}
	return s.client.notify(ctx, "initialized", map[string]any{})
}

// shortVersion returns the module version out of the build information that
// gopls reports as its version, and any other version unchanged.
func shortVersion(v string) string {
	var info struct {
		Version string `json:"Version"`
	}
	if json.Unmarshal([]byte(v), &info) == nil && info.Version != "" {
		return info.Version
	}
	return v
}

// startup opens the edit file with a type error appended and measures, from
// that moment, the first hover, diagnostics and references.
func (s *session) startup(ctx context.Context) error {
	plan := s.cfg.plan
	path := s.path(plan.EditFile)
	text, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return err
	}
	s.open[path] = string(text)
	opened := time.Now()
	deadline := opened.Add(s.cfg.startup)
	if err := s.openText(ctx, path, broken(string(text), 0)); err != nil {
		return err
	}
	position := s.at(s.path(plan.Startup.File), plan.Startup.Line, plan.Startup.Char)

	s.poll(ctx, opened, deadline, sFirstHover, mHover, position, func(r reply) bool { return hasHover(r.result) })

	at, ok := s.client.waitDiagnostics(ctx, path, opened, deadline, hasBroken)
	if ok {
		s.run.series(sFirstDiag).add(outcomeOK, at.Sub(opened))
	} else {
		s.run.series(sFirstDiag).add(outcomeTimeout, 0)
	}

	refs := withDeclaration(position)
	r := s.poll(ctx, opened, deadline, sFirstRefs, mReferences, refs, func(r reply) bool { return listLen(r.result) > 0 })
	s.record(-1, mReferences, r)
	s.run.Memory.Ready, _ = s.sampler.now(ctx)

	return s.timeDiagnostics(ctx, sFirstClear, path, s.open[path], isClean)
}

// poll repeats a request until ready accepts its result, and records the time
// since opened in the series.
func (s *session) poll(ctx context.Context, opened, deadline time.Time, series, method string, params any, ready func(reply) bool) reply {
	for {
		r := s.client.call(ctx, lspMethods[method], params, max(time.Until(deadline), time.Millisecond))
		if r.outcome == outcomeOK && ready(r) {
			s.run.series(series).add(outcomeOK, time.Since(opened))
			return r
		}
		if !s.client.alive() || ctx.Err() != nil || !time.Now().Before(deadline) {
			s.run.series(series).add(outcomeTimeout, 0)
			r.outcome = outcomeTimeout
			return r
		}
		select {
		case <-ctx.Done():
		case <-time.After(pollInterval):
		}
	}
}

// positions sends every request at every position. The method that goes first
// rotates, so that no method always pays for loading a package.
func (s *session) positions(ctx context.Context) error {
	// The startup position's package is loaded already.
	seen := map[string]int{s.cfg.plan.Startup.Package: 1}
	first := map[string]int{s.cfg.plan.Startup.Package: 0}
	packages := 0
	for i := range s.cfg.plan.Positions {
		p := &s.cfg.plan.Positions[i]
		path, err := s.openDocument(ctx, p.File)
		if err != nil {
			return err
		}
		n := seen[p.Package]
		seen[p.Package]++
		if n == 0 {
			first[p.Package] = packages
			packages++
		}
		for k := range positionMethods {
			method := positionMethods[(first[p.Package]+n+k)%len(positionMethods)]
			r := s.request(ctx, method, s.params(method, path, p))
			series := method
			if n == 0 && k == 0 {
				series = firstPrefix + method
			}
			s.run.series(series).add(r.outcome, r.elapsed)
			s.record(i, method, r)
			if ctx.Err() != nil || !s.client.alive() {
				return context.Cause(ctx)
			}
		}
	}
	return nil
}

func (s *session) params(method, path string, p *Position) any {
	switch method {
	case mReferences:
		return withDeclaration(s.at(path, p.Line, p.Char))
	case mCompletion:
		return s.at(path, p.Line, p.Char+utf16Len([]byte(typed(p.Name))))
	default:
		return s.at(path, p.Line, p.Char)
	}
}

// typed returns the two characters completion is asked after.
func typed(name string) string {
	r := []rune(name)
	return string(r[:min(2, len(r))])
}

func withDeclaration(position map[string]any) map[string]any {
	params := map[string]any{keyContext: map[string]any{"includeDeclaration": true}}
	maps.Copy(params, position)
	return params
}

// record keeps the answer to a request at a position.
func (s *session) record(pos int, method string, r reply) {
	a := Answer{Pos: pos, Method: method, Outcome: r.outcome}
	p := &s.cfg.plan.Startup
	if pos >= 0 {
		p = &s.cfg.plan.Positions[pos]
	}
	if r.outcome == outcomeError && r.err != nil {
		a.Error = r.err.Error()
	}
	if r.outcome == outcomeOK {
		switch method {
		case mHover:
			a.Present = hasHover(r.result)
		case mCompletion:
			items := completionItems(r.result)
			a.Count = len(items)
			a.Rank = completionRank(items, typed(p.Name), p.Name)
		default:
			a.Locations = locations(r.result, s.cfg.root, s.path(p.File))
		}
	}
	if method == mCompletion && r.outcome != outcomeOK {
		a.Rank = -1
	}
	s.run.Answers = append(s.run.Answers, a)
}

func (s *session) workspaceSymbols(ctx context.Context) error {
	for _, q := range s.cfg.plan.Symbols {
		r := s.request(ctx, mWorkspaceSymbol, map[string]any{keyQuery: q})
		s.run.series(mWorkspaceSymbol).add(r.outcome, r.elapsed)
		s.run.Answers = append(s.run.Answers, Answer{Pos: -1, Method: mWorkspaceSymbol, Outcome: r.outcome, Count: listLen(r.result)})
	}
	return nil
}

// fileRequests sends the whole-file requests for a few of the open files.
func (s *session) fileRequests(ctx context.Context) error {
	var files []Position
	for i := range s.cfg.plan.Positions {
		p := s.cfg.plan.Positions[i]
		if len(files) < fileCount && !slices.ContainsFunc(files, func(q Position) bool { return q.File == p.File }) {
			files = append(files, p)
		}
	}
	for range fileRounds {
		for i := range files {
			if err := s.fileRequest(ctx, &files[i]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *session) fileRequest(ctx context.Context, p *Position) error {
	path, err := s.openDocument(ctx, p.File)
	if err != nil {
		return err
	}
	cursor := lspPosition{Line: p.Line, Character: p.Char}
	for _, req := range []struct {
		method string
		params map[string]any
	}{
		{mDocumentSymbol, map[string]any{keyTextDocument: s.document(path)}},
		{mSemantic, map[string]any{keyTextDocument: s.document(path)}},
		{mCodeAction, map[string]any{
			keyTextDocument: s.document(path),
			keyRange:        lspRange{Start: cursor, End: cursor},
			"context":       map[string]any{"diagnostics": []any{}},
		}},
	} {
		r := s.request(ctx, req.method, req.params)
		s.run.series(req.method).add(r.outcome, r.elapsed)
		s.run.Answers = append(s.run.Answers, Answer{Pos: -1, Method: req.method, Outcome: r.outcome, Count: listLen(r.result)})
	}
	return nil
}

// broken returns text with a type error that names round.
func broken(text string, round int) string {
	return fmt.Sprintf("%s\nfunc %sFunc%d() int { return \"%s%dz\" }\n", text, brokenMarker, round, brokenMarker, round)
}

func hasBroken(diags []diagnostic) bool {
	return hasMessage(diags, brokenMarker)
}

// isClean reports that no injected error is left.
func isClean(diags []diagnostic) bool {
	return !hasBroken(diags)
}

func hasMessage(diags []diagnostic, substr string) bool {
	return slices.ContainsFunc(diags, func(d diagnostic) bool { return strings.Contains(d.Message, substr) })
}

// peerFunc is the function of the edited file that the peer file refers to.
const peerFunc = "gbPeer"

// peerDecl declares peerFunc returning typ, which is wrong for the peer file
// unless typ is string.
func peerDecl(typ string) string {
	zero := `""`
	if typ != "string" {
		zero = "0"
	}
	return fmt.Sprintf("\nfunc %s() %s { return %s }\n", peerFunc, typ, zero)
}

// edits measures how long a type error takes to be reported and to disappear.
// With a peer file the edit also changes the type of a function the peer uses,
// and the time until the peer shows it is that of the package's diagnostics.
func (s *session) edits(ctx context.Context) error {
	path := s.path(s.cfg.plan.EditFile)
	text := s.open[path]
	base, bad := text, text
	var peer string
	hasPeerError := func(d []diagnostic) bool { return hasMessage(d, peerFunc) }
	noPeerError := func(d []diagnostic) bool { return !hasPeerError(d) }
	if s.cfg.plan.PeerFile != "" {
		var err error
		if peer, err = s.openDocument(ctx, s.cfg.plan.PeerFile); err != nil {
			return err
		}
		base, bad = text+peerDecl("string"), text+peerDecl("int")
		// The peer is wrong until the function is there, which tells when the
		// server has taken in both changes.
		since := time.Now()
		if err := s.change(ctx, peer, s.open[peer]+"\nvar _ string = "+peerFunc+"()\n"); err != nil {
			return err
		}
		s.client.waitDiagnostics(ctx, peer, since, since.Add(s.cfg.request), hasPeerError)
		since = time.Now()
		if err := s.change(ctx, path, base); err != nil {
			return err
		}
		s.client.waitDiagnostics(ctx, peer, since, since.Add(s.cfg.request), noPeerError)
	}
	for i := 1; i <= editRounds; i++ {
		marker := fmt.Sprintf("%s%dz", brokenMarker, i)
		since := time.Now()
		if err := s.timeDiagnostics(ctx, sEditDiag, path, broken(bad, i), func(d []diagnostic) bool { return hasMessage(d, marker) }); err != nil {
			return err
		}
		if peer != "" {
			s.sampleDiagnostics(ctx, sEditPackage, peer, since, hasPeerError)
		}
		since = time.Now()
		if err := s.timeDiagnostics(ctx, sEditClear, path, base, isClean); err != nil {
			return err
		}
		if peer != "" {
			s.client.waitDiagnostics(ctx, peer, since, since.Add(s.cfg.request), noPeerError)
		}
	}
	if peer == "" {
		return nil
	}
	if err := s.change(ctx, path, text); err != nil {
		return err
	}
	return s.change(ctx, peer, s.open[peer])
}

func (s *session) timeDiagnostics(ctx context.Context, series, path, text string, match func([]diagnostic) bool) error {
	since := time.Now()
	if err := s.change(ctx, path, text); err != nil {
		return err
	}
	s.sampleDiagnostics(ctx, series, path, since, match)
	return nil
}

// sampleDiagnostics adds to series the time from since until path has
// diagnostics that match.
func (s *session) sampleDiagnostics(ctx context.Context, series, path string, since time.Time, match func([]diagnostic) bool) {
	at, ok := s.client.waitDiagnostics(ctx, path, since, since.Add(s.cfg.request), match)
	if ok {
		s.run.series(series).add(outcomeOK, at.Sub(since))
	} else {
		s.run.series(series).add(outcomeTimeout, 0)
	}
}

// typedCompletion asks for completion right after an edit that declares a
// function and starts typing its name, which only a server that has seen the
// edit can offer.
func (s *session) typedCompletion(ctx context.Context) error {
	const stem = "gbTyped"
	path := s.path(s.cfg.plan.EditFile)
	text := s.open[path]
	for i := range editRounds {
		name := fmt.Sprintf("%s%dz", stem, i)
		head := fmt.Sprintf("%s\nfunc %s() {\n", text, name)
		if err := s.change(ctx, path, head+"\t"+stem+"\n}\n"); err != nil {
			return err
		}
		r := s.request(ctx, mCompletion, s.at(path, strings.Count(head, "\n"), 1+len(stem)))
		s.run.series(sComplTyped).add(r.outcome, r.elapsed)
		fresh := r.outcome == outcomeOK && completionRank(completionItems(r.result), stem, name) >= 0
		s.run.Answers = append(s.run.Answers, Answer{Pos: -1, Method: sComplTyped, Outcome: r.outcome, Present: fresh})
	}
	// Nothing is timed after this, so there is no diagnostic to wait for.
	return s.change(ctx, path, text)
}

// keystrokeCompletion asks for completion right after a keystroke inside a
// function body, without waiting for the diagnostics of it.
func (s *session) keystrokeCompletion(ctx context.Context) error {
	const (
		local = "gbLocalValue"
		typed = "gbLoc"
		round = "gbRound"
		use   = "\t_ = "
	)
	path := s.path(s.cfg.plan.EditFile)
	text := s.open[path]
	head := fmt.Sprintf("%s\nfunc gbKeystrokes() {\n\tvar %s int\n", text, local)
	// The declaration of a local named for the round, which is never used,
	// makes the diagnostics of each round tell themselves apart.
	body := func(i int, expr string) string {
		return fmt.Sprintf("%s\tvar %s%dz int\n%s%s\n}\n", head, round, i, use, expr)
	}
	await := func(i int, since time.Time) {
		marker := fmt.Sprintf("%s%dz", round, i)
		s.client.waitDiagnostics(ctx, path, since, since.Add(s.cfg.request), func(d []diagnostic) bool { return hasMessage(d, marker) })
	}

	since := time.Now()
	if err := s.change(ctx, path, body(0, "0")); err != nil {
		return err
	}
	await(0, since)
	// The function is new: let the server finish with it, as it has long
	// done with a function being typed in.
	select {
	case <-ctx.Done():
		return nil
	case <-time.After(quietPeriod):
	}

	line := strings.Count(head, "\n") + 1
	for i := 1; i <= editRounds; i++ {
		since := time.Now()
		if err := s.change(ctx, path, body(i, typed)); err != nil {
			return err
		}
		r := s.request(ctx, mCompletion, s.at(path, line, len(use)+len(typed)))
		s.run.series(sComplKey).add(r.outcome, r.elapsed)
		fresh := r.outcome == outcomeOK && completionRank(completionItems(r.result), typed, local) >= 0
		s.run.Answers = append(s.run.Answers, Answer{Pos: -1, Method: sComplKey, Outcome: r.outcome, Present: fresh})
		await(i, since)
	}
	return s.change(ctx, path, text)
}

// finish repeats the startup references query, waits for background work to
// end so that a later warm run starts from complete caches, and samples memory.
func (s *session) finish(ctx context.Context) error {
	plan := s.cfg.plan
	params := withDeclaration(s.at(s.path(plan.Startup.File), plan.Startup.Line, plan.Startup.Char))
	s.record(-1, mReferences, s.request(ctx, mReferences, params))
	s.run.Answers[len(s.run.Answers)-1].Method = aFinalRefs

	deadline := time.Now().Add(s.cfg.settle)
	quietSince := time.Now()
	for time.Since(quietSince) < quietPeriod {
		if time.Now().After(deadline) {
			s.run.Unsettled = true
			break
		}
		select {
		case <-ctx.Done():
			return nil
		case <-s.client.gone:
			return nil
		case <-time.After(rssInterval):
		}
		if _, children := s.sampler.now(ctx); children > 0 || s.client.busy() {
			quietSince = time.Now()
		}
	}
	s.run.Memory.End, _ = s.sampler.now(ctx)
	return nil
}

// clientCapabilities are those of an ordinary editor.
const clientCapabilities = `{
	"textDocument": {
		"completion": {"completionItem": {"snippetSupport": true, "documentationFormat": ["markdown"]}},
		"hover": {"contentFormat": ["markdown"]},
		"codeAction": {
			"codeActionLiteralSupport": {"codeActionKind": {"valueSet": ["quickfix", "refactor", "source"]}},
			"resolveSupport": {"properties": ["edit"]},
			"dataSupport": true
		},
		"publishDiagnostics": {"relatedInformation": true},
		"documentSymbol": {"hierarchicalDocumentSymbolSupport": true},
		"semanticTokens": {
			"requests": {"full": true},
			"tokenTypes": ["namespace", "type", "class", "enum", "interface", "struct", "typeParameter", "parameter",
				"variable", "property", "enumMember", "event", "function", "method", "macro", "keyword", "modifier",
				"comment", "string", "number", "regexp", "operator", "label"],
			"tokenModifiers": ["declaration", "definition", "readonly", "static", "deprecated", "abstract", "async",
				"modification", "documentation", "defaultLibrary"],
			"formats": ["relative"]
		}
	},
	"workspace": {
		"configuration": true,
		"didChangeWatchedFiles": {"dynamicRegistration": true},
		"workspaceFolders": true
	},
	"window": {"workDoneProgress": true}
}`
