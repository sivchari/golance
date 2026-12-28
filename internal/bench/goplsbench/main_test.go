package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// fakeServer is the argument that makes the test binary act as an LSP server,
// followed by how it misbehaves.
const (
	fakeServer = "fake-lsp"
	fakeGood   = "good"
	fakeWorse  = "worse"
	fakeCrash  = "crash"
	fakeMute   = "mute"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == fakeServer {
		serveFake(os.Args[2], os.Stdin, os.Stdout)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

var (
	wordPattern   = regexp.MustCompile(`[\p{L}_][\p{L}\p{N}_]*`)
	brokenPattern = regexp.MustCompile(`return "(` + brokenMarker + `\d+z)"`)
	roundPattern  = regexp.MustCompile(`var (gbRound\d+z) int`)
	peerPattern   = regexp.MustCompile(`func ` + peerFunc + `\(\) (\w+)`)
)

type fake struct {
	behavior string
	out      io.Writer
	docs     map[string]string
}

// serveFake answers requests from the text of the open documents.
//
// The worse behavior loses definitions and never answers highlights, crash
// exits after initialize, and mute never answers anything.
func serveFake(behavior string, in io.Reader, out io.Writer) {
	f := &fake{behavior: behavior, out: out, docs: map[string]string{}}
	r := bufio.NewReader(in)
	for {
		body, err := readMessage(r)
		if err != nil {
			return
		}
		var msg message
		if json.Unmarshal(body, &msg) != nil || msg.Method == "exit" {
			return
		}
		if behavior == fakeMute {
			// It only gives up at shutdown, so that tests need not wait out exitTimeout.
			if msg.Method == "shutdown" {
				return
			}
			continue
		}
		if !f.handle(&msg) {
			return
		}
	}
}

func (f *fake) send(v map[string]any) {
	v["jsonrpc"] = "2.0"
	body, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	_ = writeMessage(f.out, body)
}

func (f *fake) handle(msg *message) bool {
	var params struct {
		TextDocument struct {
			URI  string `json:"uri"`
			Text string `json:"text"`
		} `json:"textDocument"`
		ContentChanges []struct {
			Text string `json:"text"`
		} `json:"contentChanges"`
		Position lspPosition `json:"position"`
	}
	_ = json.Unmarshal(msg.Params, &params)
	uri := params.TextDocument.URI
	switch msg.Method {
	case "textDocument/didOpen":
		f.publish(uri, params.TextDocument.Text)
	case "textDocument/didChange":
		f.publish(uri, params.ContentChanges[0].Text)
	}
	if len(msg.ID) == 0 || msg.Method == "" {
		return true
	}
	if f.behavior == fakeWorse && msg.Method == lspMethods[mHighlight] {
		return true
	}
	if msg.Method == "textDocument/implementation" {
		f.send(map[string]any{"id": msg.ID, "error": map[string]any{"code": -32603, "message": "not an interface"}})
		return true
	}
	f.send(map[string]any{"id": msg.ID, "result": f.result(msg.Method, uri, params.Position)})
	if msg.Method == "initialize" {
		if f.behavior == fakeCrash {
			return false
		}
		f.send(map[string]any{"id": "cfg", "method": "workspace/configuration", "params": map[string]any{"items": []any{map[string]any{}}}})
		f.progress("begin")
		f.progress("end")
	}
	return true
}

func (f *fake) progress(kind string) {
	f.send(map[string]any{"method": "$/progress", "params": map[string]any{"token": "index", "value": map[string]any{"kind": kind}}})
}

// publish diagnoses uri, holding text, and every document that refers to
// peerFunc, which another may declare.
func (f *fake) publish(uri, text string) {
	f.docs[uri] = text
	f.diagnose(uri)
	for other, t := range f.docs {
		if other != uri && strings.Contains(t, "= "+peerFunc+"()") {
			f.diagnose(other)
		}
	}
}

func (f *fake) diagnose(uri string) {
	diags := []any{}
	report := func(message string) { diags = append(diags, map[string]any{"message": message}) }
	for _, m := range brokenPattern.FindAllStringSubmatch(f.docs[uri], -1) {
		report(fmt.Sprintf("cannot use %q as int value", m[1]))
	}
	for _, m := range roundPattern.FindAllStringSubmatch(f.docs[uri], -1) {
		report("declared and not used: " + m[1])
	}
	if strings.Contains(f.docs[uri], "= "+peerFunc+"()") {
		typ := ""
		for _, t := range f.docs {
			if m := peerPattern.FindStringSubmatch(t); m != nil {
				typ = m[1]
			}
		}
		switch typ {
		case "":
			report("undefined: " + peerFunc)
		case "string":
		default:
			report("cannot use " + peerFunc + "() (value of type " + typ + ") as string value")
		}
	}
	f.send(map[string]any{"method": "textDocument/publishDiagnostics", "params": map[string]any{"uri": uri, "diagnostics": diags}})
}

func (f *fake) result(method, uri string, pos lspPosition) any {
	at := func(line int) map[string]any {
		return map[string]any{"uri": uri, "range": lspRange{Start: lspPosition{Line: line, Character: pos.Character}}}
	}
	switch method {
	case "initialize":
		return map[string]any{"serverInfo": map[string]any{"name": "fake", "version": "v0"}, "capabilities": map[string]any{}}
	case "textDocument/hover":
		return map[string]any{"contents": map[string]any{"kind": "markdown", "value": "hover text"}}
	case "textDocument/definition":
		if f.behavior == fakeWorse {
			return nil
		}
		return []any{at(pos.Line)}
	case "textDocument/references":
		return []any{at(pos.Line), at(pos.Line + 1)}
	case "textDocument/documentHighlight":
		return []any{at(pos.Line)}
	case "textDocument/completion":
		items := []any{}
		for _, word := range wordPattern.FindAllString(f.docs[uri], -1) {
			items = append(items, map[string]any{"label": word})
		}
		return map[string]any{"items": items}
	case "workspace/symbol", "textDocument/documentSymbol":
		return []any{map[string]any{"name": "symbol"}}
	case "textDocument/semanticTokens/full":
		return map[string]any{"data": []int{0, 0, 1, 0, 0}}
	case "textDocument/codeAction":
		return []any{}
	}
	return nil
}

func fakeSpec(name, behavior string) []string {
	return []string{"-server", name + "=" + os.Args[0] + " " + fakeServer + " " + behavior}
}

// runBench runs the command against fake servers and returns its exit code and results.
func runBench(t *testing.T, args ...string) (code int, report *Report, stdout string) {
	t.Helper()
	// The fake server has no background work to wait for on exit.
	t.Setenv("GORACE", os.Getenv("GORACE")+" atexit_sleep_ms=0")
	out := filepath.Join(t.TempDir(), "results.json")
	var so, se strings.Builder
	code = run(t.Context(), append([]string{
		// A failed run keeps a temporary work directory, so tests name one.
		"-work", t.TempDir(), "-out", out, "-positions", "6", "-per-package", "2", "-settle", "5s",
		// Timings of a fake server under the race detector say nothing.
		"-tolerance", "1000", "-slack-ms", "60000", "-rss-tolerance", "1000", "-rss-slack-mb", "100000",
	}, args...), &so, &se)
	report, err := loadReports([]string{out})
	if err != nil {
		t.Fatalf("exit %d: %v\n%s\n%s", code, err, so.String(), se.String())
	}
	return code, report, so.String()
}

func TestRun_AgainstFakeServers(t *testing.T) {
	root := writeCorpus(t)
	before := readTree(t, root)
	args := append([]string{"-corpus", root, "-check"}, fakeSpec("gopls", fakeGood)...)
	code, report, stdout := runBench(t, append(args, fakeSpec("golance", fakeGood)...)...)
	if code != exitOK {
		t.Fatalf("exit %d, want %d:\n%s", code, exitOK, stdout)
	}
	if !maps.Equal(before, readTree(t, root)) {
		t.Error("the run changed the corpus")
	}
	var order []string
	for i := range report.Runs {
		order = append(order, report.Runs[i].Server+" "+report.Runs[i].Mode)
	}
	if want := []string{"gopls cold", "golance cold", "gopls warm", "golance warm"}; !slices.Equal(order, want) {
		t.Fatalf("runs = %v, want %v", order, want)
	}
	checkFakeRun(t, &report.Plan, &report.Runs[0])
}

func checkFakeRun(t *testing.T, plan *Plan, r *Run) {
	t.Helper()
	if r.Failure != "" || r.Unsettled || r.Version != "v0" {
		t.Errorf("failure %q, unsettled %v, version %q", r.Failure, r.Unsettled, r.Version)
	}
	checkFakeSamples(t, plan, r)
	if s := r.lookup(mImplementation); s == nil || len(s.Samples) != 0 || s.Errors == 0 {
		t.Errorf("implementation = %+v, want only errors", s)
	}
	if fresh, n := freshCompletions(r); fresh != 2*editRounds || n != 2*editRounds {
		t.Errorf("fresh completions = %d of %d", fresh, n)
	}
	if rank := ranking(plan, r); rank.Found != rank.N || rank.N == 0 {
		t.Errorf("ranking = %+v", rank)
	}
	if r.Memory.Ready <= 0 || r.Memory.End <= 0 || r.Memory.Peak < r.Memory.Ready {
		t.Errorf("memory = %+v", r.Memory)
	}
}

func checkFakeSamples(t *testing.T, plan *Plan, r *Run) {
	t.Helper()
	samples := map[string]int{
		sInitialize: 1, sFirstHover: 1, sFirstDiag: 1, sFirstRefs: 1, sFirstClear: 1,
		sEditDiag: editRounds, sEditClear: editRounds, sComplTyped: editRounds, sComplKey: editRounds,
		mWorkspaceSymbol: len(plan.Symbols),
	}
	if plan.PeerFile == "" {
		t.Error("the plan has no peer file")
	}
	samples[sEditPackage] = editRounds
	for name, want := range samples {
		if s := r.lookup(name); s == nil || len(s.Samples) != want || s.Timeouts != 0 {
			t.Errorf("series %s = %+v, want %d samples", name, s, want)
		}
	}
	// Each package's first request is kept apart from the other five, except
	// for the package that startup has already loaded.
	packages := map[string]bool{}
	for _, p := range plan.Positions {
		if p.Package != plan.Startup.Package {
			packages[p.Package] = true
		}
	}
	first := r.lookup(sFirstInPackage)
	if first == nil || len(first.Samples)+first.Errors != len(packages) {
		t.Errorf("first in package = %+v, want %d requests", first, len(packages))
	}
	hovers := len(r.lookup(mHover).Samples)
	if s := r.lookup(firstPrefix + mHover); s != nil {
		hovers += len(s.Samples)
	}
	if hovers != len(plan.Positions) {
		t.Errorf("%d hovers, want %d", hovers, len(plan.Positions))
	}
}

func TestRun_CheckFailsOnWorseServer(t *testing.T) {
	// Every position exercises both the missing definition and the highlight timeout.
	args := append([]string{"-corpus", writeCorpus(t), "-check", "-modes", "cold", "-positions", "1", "-timeout", "300ms"}, fakeSpec("gopls", fakeGood)...)
	code, report, stdout := runBench(t, append(args, fakeSpec("golance", fakeWorse)...)...)
	if code != exitWorse {
		t.Fatalf("exit %d, want %d:\n%s", code, exitWorse, stdout)
	}
	for _, want := range []string{"WORSE cold definition: 1 of 1 baseline results missing", "WORSE cold highlight: 1 timeouts, baseline 0"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, stdout)
		}
	}
	worse := findRun(report, "golance", modeCold)
	if s := worse.lookup(mHighlight); s == nil || s.Timeouts != 1 || len(s.Samples) != 0 {
		t.Errorf("highlight = %+v, want one timeout and no samples", s)
	}
}

func TestRun_BrokenServers(t *testing.T) {
	for _, behavior := range []string{fakeCrash, fakeMute} {
		t.Run(behavior, func(t *testing.T) {
			args := []string{"-corpus", writeCorpus(t), "-modes", "cold", "-startup-timeout", "500ms", "-timeout", "300ms"}
			code, report, stdout := runBench(t, append(args, fakeSpec("golance", behavior)...)...)
			if code != exitFailed || report.Runs[0].Failure == "" {
				t.Errorf("exit %d, failure %q:\n%s", code, report.Runs[0].Failure, stdout)
			}
		})
	}
}

func TestRun_Usage(t *testing.T) {
	root := t.TempDir()
	tests := map[string][]string{
		"no corpus":          {},
		"warm without cold":  {"-corpus", root, "-modes", "warm"},
		"unknown mode":       {"-corpus", root, "-modes", "tepid"},
		"bad server":         {"-corpus", root, "-server", "gopls"},
		"bad server name":    {"-corpus", root, "-server", "../x=gopls"},
		"duplicate server":   {"-corpus", root, "-server", "a=x", "-server", "a=y"},
		"bad settings":       {"-corpus", root, "-settings", "{"},
		"compare nothing":    {"-compare"},
		"stray argument":     {"-corpus", root, "extra"},
		"no positions":       {"-corpus", root, "-positions", "0"},
		"missing results":    {"-compare", filepath.Join(root, "none.json")},
		"missing executable": {"-corpus", root, "-server", "a=" + filepath.Join(root, "none")},
	}
	for name, args := range tests {
		t.Run(name, func(t *testing.T) {
			var out strings.Builder
			if code := run(t.Context(), args, &out, &out); code != exitFailed {
				t.Errorf("run(%v) = %d, want %d: %s", args, code, exitFailed, out.String())
			}
		})
	}
}
