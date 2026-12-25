package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// repeatPrefix marks the series of the repeated requests.
const repeatPrefix = "repeat/"

// commonQueries are workspace/symbol queries that match many symbols, as the
// first keystrokes of a search do.
var commonQueries = []string{"New", "Get", "Option", "Error", "Config"}

// Cost is what a server spent on the repeated requests of one group.
type Cost struct {
	Requests int `json:"requests"`
	// CPUMillis is the processor time of the server and its children per
	// request.
	CPUMillis float64 `json:"cpu_ms"`
	// AllocKB is what the server's Go heap grew by between collections, per
	// request, from GODEBUG=gctrace=1. It is 0 if no collection ran.
	AllocKB float64 `json:"alloc_kb"`
}

// group is one kind of request and every instance of it that is repeated.
type group struct {
	name   string
	method string
	params []any
}

// repeat measures every group by itself, after the server has settled: all of
// its requests once unmeasured, then cfg.rounds times.
func (s *session) repeat(ctx context.Context) error {
	if s.cfg.rounds == 0 {
		return nil
	}
	groups, err := s.groups(ctx)
	if err != nil {
		return err
	}
	for i := range groups {
		g := &groups[i]
		if s.cfg.only != nil && !s.cfg.only.MatchString(g.name) {
			continue
		}
		if err := s.repeatGroup(ctx, g); err != nil {
			return fmt.Errorf("%s: %w", g.name, err)
		}
	}
	return nil
}

func (s *session) repeatGroup(ctx context.Context, g *group) error {
	if len(g.params) == 0 {
		return nil
	}
	var dump bytes.Buffer
	for i, params := range g.params {
		r := s.client.call(ctx, g.method, params, s.cfg.request)
		if err := dumpReply(&dump, s.cfg.root, i, &r); err != nil {
			return err
		}
	}
	if s.cfg.dump != "" {
		name := filepath.Join(s.cfg.dump, s.run.Server+"-"+g.name+".jsonl")
		if err := os.WriteFile(filepath.Clean(name), dump.Bytes(), 0o600); err != nil {
			return err
		}
	}
	s.quiet(ctx)

	cpu, allocated, err := s.spent(ctx)
	if err != nil {
		return err
	}
	series := s.run.series(repeatPrefix + g.name)
	requests := 0
	for range s.cfg.rounds {
		for _, params := range g.params {
			r := s.client.call(ctx, g.method, params, s.cfg.request)
			series.add(r.outcome, r.elapsed)
			requests++
			if ctx.Err() != nil || !s.client.alive() {
				return context.Cause(ctx)
			}
		}
	}
	cpuAfter, allocatedAfter, err := s.spent(ctx)
	if err != nil {
		return err
	}
	if s.run.Costs == nil {
		s.run.Costs = map[string]Cost{}
	}
	s.run.Costs[g.name] = Cost{
		Requests:  requests,
		CPUMillis: (cpuAfter - cpu) * 1000 / float64(requests),
		AllocKB:   (allocatedAfter - allocated) * 1024 / float64(requests),
	}
	return nil
}

// quiet waits until the server has no child process and no progress for
// quietPeriod, or cfg.settle has passed.
func (s *session) quiet(ctx context.Context) {
	deadline := time.Now().Add(s.cfg.settle)
	since := time.Now()
	for time.Since(since) < quietPeriod && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return
		case <-s.client.gone:
			return
		case <-time.After(rssInterval):
		}
		if _, children := s.sampler.now(ctx); children > 0 || s.client.busy() {
			since = time.Now()
		}
	}
}

// spent returns the processor seconds and the heap allocation in MB that the
// server has used so far.
func (s *session) spent(ctx context.Context) (cpu, allocated float64, err error) {
	cpu, err = treeCPU(ctx, s.pid)
	if err != nil {
		return 0, 0, err
	}
	log, err := os.ReadFile(filepath.Clean(s.logPath))
	if err != nil {
		return 0, 0, err
	}
	return cpu, gcAllocated(log), nil
}

var gcLine = regexp.MustCompile(`(?m)^gc \d+ @.*? (\d+)->(\d+)->(\d+) MB,`)

// gcAllocated sums, over the collections a GODEBUG=gctrace=1 log records, the
// heap growth since the collection before.
func gcAllocated(log []byte) float64 {
	total, live := 0.0, 0.0
	for _, m := range gcLine.FindAllSubmatch(log, -1) {
		end, err1 := strconv.ParseFloat(string(m[2]), 64)
		after, err2 := strconv.ParseFloat(string(m[3]), 64)
		if err1 != nil || err2 != nil {
			continue
		}
		total += max(end-live, 0)
		live = after
	}
	return total
}

// dumpReply appends a reply in a form that two runs can be compared by.
func dumpReply(w *bytes.Buffer, root string, index int, r *reply) error {
	var result any
	if r.outcome == outcomeOK && len(r.result) > 0 {
		if err := json.Unmarshal(r.result, &result); err != nil {
			return fmt.Errorf("goplsbench: decode result: %w", err)
		}
	}
	// A semantic tokens result is numbered anew by every server process.
	if object, ok := result.(map[string]any); ok {
		delete(object, "resultId")
	}
	line, err := json.Marshal(struct {
		Index   int     `json:"index"`
		Outcome outcome `json:"outcome"`
		Result  any     `json:"result"`
	}{index, r.outcome, result})
	if err != nil {
		return err
	}
	w.WriteString(strings.ReplaceAll(string(line), root, "$ROOT"))
	w.WriteByte('\n')
	return nil
}

// groups opens every document the repeated requests are about, and returns
// the requests.
func (s *session) groups(ctx context.Context) ([]group, error) {
	plan := s.cfg.plan
	at := func(name, method string, positions []Position, params func(path string, p *Position) any) (group, error) {
		g := group{name: name, method: method}
		for i := range positions {
			path, err := s.openDocument(ctx, positions[i].File)
			if err != nil {
				return g, err
			}
			g.params = append(g.params, params(path, &positions[i]))
		}
		return g, nil
	}
	plain := func(path string, p *Position) any { return s.at(path, p.Line, p.Char) }
	references := func(path string, p *Position) any { return withDeclaration(s.at(path, p.Line, p.Char)) }
	var files, large []Position
	for i := range plan.Positions {
		p := plan.Positions[i]
		if len(files) < fileCount && !slices.ContainsFunc(files, func(q Position) bool { return q.File == p.File }) {
			files = append(files, p)
		}
	}
	for _, f := range plan.Large {
		large = append(large, Position{File: f.File, Line: f.Line})
	}
	files = append(files, large...)

	document := func(path string, _ *Position) any {
		return map[string]any{keyTextDocument: s.document(path)}
	}
	codeAction := func(start, end func(*Position) lspPosition) func(string, *Position) any {
		return func(path string, p *Position) any {
			return map[string]any{
				keyTextDocument: s.document(path),
				"range":         lspRange{Start: start(p), End: end(p)},
				"context":       map[string]any{"diagnostics": []any{}},
			}
		}
	}
	cursor := func(p *Position) lspPosition { return lspPosition{Line: p.Line, Character: p.Char} }
	below := func(p *Position) lspPosition { return lspPosition{Line: p.Line + 3} }
	start := func(p *Position) lspPosition { return lspPosition{Line: p.Line} }
	wholeFile := func(path string, p *Position) any {
		lines := strings.Count(s.open[path], "\n")
		return map[string]any{
			keyTextDocument: s.document(path),
			"range":         lspRange{End: lspPosition{Line: lines}},
		}
	}

	var out []group
	for _, spec := range []struct {
		name, method string
		positions    []Position
		params       func(string, *Position) any
	}{
		{mHover, "textDocument/hover", plan.Positions, plain},
		{mDefinition, "textDocument/definition", plan.Positions, plain},
		{"type_definition", "textDocument/typeDefinition", plan.Positions, plain},
		{mReferences, "textDocument/references", plan.Positions, references},
		{"references_common", "textDocument/references", plan.Common, references},
		{mImplementation, "textDocument/implementation", plan.Positions, plain},
		{mHighlight, "textDocument/documentHighlight", plan.Positions, plain},
		{"prepare_rename", "textDocument/prepareRename", plan.Positions, plain},
		{mCompletion, "textDocument/completion", plan.Positions, func(path string, p *Position) any {
			return s.at(path, p.Line, p.Char+utf16Len([]byte(typed(p.Name))))
		}},
		{"completion_dot", "textDocument/completion", plan.Dots, plain},
		{"signature_help", "textDocument/signatureHelp", plan.Calls, plain},
		{mDocumentSymbol, "textDocument/documentSymbol", files, document},
		{mSemantic, "textDocument/semanticTokens/full", files, document},
		{mSemantic + "_large", "textDocument/semanticTokens/full", large, document},
		{mCodeAction, "textDocument/codeAction", plan.Positions, codeAction(cursor, cursor)},
		{"code_action_selection", "textDocument/codeAction", plan.Positions, codeAction(start, below)},
		{"inlay_hint", "textDocument/inlayHint", files, wholeFile},
		{"folding_range", "textDocument/foldingRange", files, document},
		{"code_lens", "textDocument/codeLens", files, document},
		{"document_link", "textDocument/documentLink", files, document},
	} {
		g, err := at(spec.name, spec.method, spec.positions, spec.params)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	symbols := group{name: mWorkspaceSymbol, method: "workspace/symbol"}
	for _, q := range plan.Symbols {
		symbols.params = append(symbols.params, map[string]any{"query": q})
	}
	common := group{name: mWorkspaceSymbol + "_common", method: "workspace/symbol"}
	for _, q := range commonQueries {
		common.params = append(common.params, map[string]any{"query": q})
	}
	return append(out, symbols, common), nil
}
