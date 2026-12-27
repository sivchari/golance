package golance_test

import (
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"

	"github.com/sivchari/golance/internal/overlay"
)

// completionRankFiles are the sources the ranking comparison types in again:
// golance's own, so that the code is real and needs no fixture.
var completionRankFiles = []string{
	"internal/server/handlers_nav.go",
	"internal/server/workspace.go",
	"internal/graph/graph.go",
	"internal/store/store.go",
	"internal/check/check.go",
	"internal/rpc/server.go",
}

const (
	completionSitesPerFile = 10
	completionTypedRunes   = 2
	// completionRankSlack absorbs the few positions that depend on either
	// server's state rather than on its ranking.
	completionRankSlack = 2
)

// completionSite is one identifier of a source file, as it looks while being
// typed: its first letters, followed by the brackets an editor would have
// closed.
type completionSite struct {
	name    string
	line    int
	typed   string // the line as typed, up to the cursor
	content string
	cursor  protocol.Position
}

type completionScore struct {
	top1, top10, top60 int
	latencies          []time.Duration // the first request after an edit
	warm               []time.Duration // the same request repeated
}

func (s *completionScore) add(rank int, took time.Duration) {
	s.latencies = append(s.latencies, took)
	if rank == 0 {
		s.top1++
	}
	if rank >= 0 && rank < 10 {
		s.top10++
	}
	if rank >= 0 && rank < 60 {
		s.top60++
	}
}

func percentile(took []time.Duration, p int) time.Duration {
	sorted := slices.Clone(took)
	slices.Sort(sorted)
	return sorted[min(len(sorted)*p/100, len(sorted)-1)]
}

// TestE2E_GoplsParity_CompletionRanking retypes identifiers of golance's own
// sources in real golance and real gopls, and checks that golance ranks the
// identifier actually written at least as well.
func TestE2E_GoplsParity_CompletionRanking(t *testing.T) {
	skipUnlessE2E(t)
	if goplsPath() == "" {
		t.Skip("gopls not found on PATH; skipping gopls-parity check")
	}
	root, err := filepath.Abs(".")
	if err != nil {
		t.Fatalf("abs: %v", err)
	}

	gl := startClient(t, root)
	gl.initialize(t, root)
	gl.waitForIndexReady(t)
	gp := startGoplsClient(t, root)
	gp.initialize(t, root)
	for _, c := range []*lspClient{gl, gp} {
		drainNotifications(t, c)
	}

	var golance, gopls completionScore
	total := 0
	for _, rel := range completionRankFiles {
		path := filepath.Join(root, filepath.FromSlash(rel))
		original, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		sites := completionSites(t, path, original, completionSitesPerFile)
		gl.openFile(t, path)
		gp.openFile(t, path)
		warmCompletion(t, gp, path, &sites[0])

		version := int32(1)
		for i := range sites {
			site := &sites[i]
			version++
			gl.changeFile(t, path, version, site.content)
			gp.changeFile(t, path, version, site.content)

			glLabels, glTook := timedCompletion(t, gl, path, site)
			gpLabels, gpTook := timedCompletion(t, gp, path, site)
			// Asking again leaves out the recheck of the edit.
			_, glWarm := timedCompletion(t, gl, path, site)
			_, gpWarm := timedCompletion(t, gp, path, site)
			golance.warm = append(golance.warm, glWarm)
			gopls.warm = append(gopls.warm, gpWarm)
			glRank := slices.Index(glLabels, site.name)
			gpRank := slices.Index(gpLabels, site.name)
			golance.add(glRank, glTook)
			gopls.add(gpRank, gpTook)
			total++
			if glRank != gpRank {
				t.Logf("%s:%d %-18q golance %3d  gopls %3d  %q\n\tgolance %q\n\tgopls   %q", rel, site.line, site.name, glRank, gpRank, site.typed,
					glLabels[:min(len(glLabels), 8)], gpLabels[:min(len(gpLabels), 8)])
			}
		}
		gl.changeFile(t, path, version+1, string(original))
		gp.changeFile(t, path, version+1, string(original))
	}

	for _, r := range []struct {
		name  string
		score *completionScore
	}{{"golance", &golance}, {"gopls", &gopls}} {
		t.Logf("%-8s top-1 %d  top-10 %d  top-60 %d of %d  after an edit p50 %s p95 %s  repeated p50 %s p95 %s",
			r.name, r.score.top1, r.score.top10, r.score.top60, total,
			percentile(r.score.latencies, 50), percentile(r.score.latencies, 95),
			percentile(r.score.warm, 50), percentile(r.score.warm, 95))
	}
	if golance.top1 < gopls.top1-completionRankSlack {
		t.Errorf("golance ranks the written identifier first at %d positions, gopls at %d", golance.top1, gopls.top1)
	}
	if golance.top10 < gopls.top10-completionRankSlack {
		t.Errorf("golance ranks the written identifier in its top 10 at %d positions, gopls at %d", golance.top10, gopls.top10)
	}
	if golance.top60 < gopls.top60-completionRankSlack {
		t.Errorf("golance ranks the written identifier in its top 60 at %d positions, gopls at %d", golance.top60, gopls.top60)
	}
}

// drainNotifications discards what c publishes, which would otherwise fill
// its buffers over the many edits and stop it reading responses.
func drainNotifications(t *testing.T, c *lspClient) {
	t.Helper()
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	go func() {
		for {
			select {
			case <-done:
				return
			case <-c.diagnostics:
			case <-c.progress:
			}
		}
	}()
}

// warmCompletion waits for c to answer completion in path at all: gopls
// loads the workspace after "initialize" returns.
func warmCompletion(t *testing.T, c *lspClient, path string, site *completionSite) {
	t.Helper()
	original, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	c.changeFile(t, path, 1, site.content)
	deadline := time.Now().Add(e2eIndexBudget)
	for len(requestCompletion(t, c, path, site.cursor)) == 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	c.changeFile(t, path, 1, string(original))
}

// timedCompletion returns c's candidates for site, best first, and how long
// it took to produce them.
func timedCompletion(t *testing.T, c *lspClient, path string, site *completionSite) ([]string, time.Duration) {
	t.Helper()
	start := time.Now()
	labels := requestCompletion(t, c, path, site.cursor)
	return labels, time.Since(start)
}

// completionSites picks n identifiers spread over the function bodies of
// the file at path.
func completionSites(t *testing.T, path string, src []byte, n int) []completionSite {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	var all []completionSite
	for _, ident := range usedIdents(file) {
		offset := fset.Position(ident.Pos()).Offset
		if site, ok := typingSite(string(src), offset, ident.Name); ok {
			all = append(all, site)
		}
	}
	if len(all) < n {
		t.Fatalf("%s: only %d usable identifiers", path, len(all))
	}
	out := make([]completionSite, n)
	for i := range out {
		out[i] = all[i*len(all)/n]
	}
	return out
}

// usedIdents returns the identifiers inside function bodies that refer to
// something, rather than introduce it.
func usedIdents(file *ast.File) []*ast.Ident {
	declared := map[*ast.Ident]bool{}
	var out []*ast.Ident
	visit := func(n ast.Node) bool {
		for _, e := range introducedBy(n) {
			if id, ok := e.(*ast.Ident); ok {
				declared[id] = true
			}
		}
		if id, ok := n.(*ast.Ident); ok && !declared[id] && len(id.Name) > completionTypedRunes {
			out = append(out, id)
		}
		return true
	}
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
			ast.Inspect(fn.Body, visit)
		}
	}
	return out
}

// introducedBy returns the names n declares.
func introducedBy(n ast.Node) []ast.Expr {
	switch x := n.(type) {
	case *ast.AssignStmt:
		if x.Tok == token.DEFINE {
			return x.Lhs
		}
	case *ast.RangeStmt:
		if x.Tok == token.DEFINE {
			return []ast.Expr{x.Key, x.Value}
		}
	case *ast.ValueSpec:
		return identExprs(x.Names)
	case *ast.Field:
		return identExprs(x.Names)
	case *ast.TypeSpec:
		return []ast.Expr{x.Name}
	case *ast.LabeledStmt:
		return []ast.Expr{x.Label}
	}
	return nil
}

func identExprs(ids []*ast.Ident) []ast.Expr {
	out := make([]ast.Expr, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}

// typingSite returns src as it looks while the identifier at offset is being
// typed. ok is false where dropping the rest of its line would unbalance the
// lines below.
func typingSite(src string, offset int, name string) (completionSite, bool) {
	end := strings.IndexByte(src[offset:], '\n')
	if end < 0 {
		return completionSite{}, false
	}
	end += offset
	closers, ok := closersFor(src[offset+len(name) : end])
	if !ok {
		return completionSite{}, false
	}
	typed := string([]rune(name)[:completionTypedRunes])
	lineStart := strings.LastIndexByte(src[:offset], '\n') + 1
	content := src[:offset] + typed + closers + src[end:]
	cursor, ok := overlay.UTF16PositionForByteOffset([]byte(content), offset+len(typed))
	if !ok {
		return completionSite{}, false
	}
	return completionSite{
		name:    name,
		line:    strings.Count(src[:offset], "\n") + 1,
		typed:   strings.TrimSpace(src[lineStart:offset] + typed),
		content: content,
		cursor:  cursor,
	}, true
}

// closersFor returns what is left of rest, the text after the cursor on its
// line, once everything but the brackets it must close is gone. A block the
// line opens stays open.
func closersFor(rest string) (string, bool) {
	var s scanner.Scanner
	fset := token.NewFileSet()
	s.Init(fset.AddFile("", -1, len(rest)), []byte(rest), nil, 0)
	var opened []token.Token
	var closers strings.Builder
	last := token.ILLEGAL
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		if tok == token.SEMICOLON && lit == "\n" {
			continue
		}
		last = tok
		switch tok {
		case token.LPAREN, token.LBRACK, token.LBRACE:
			opened = append(opened, tok)
		case token.RPAREN, token.RBRACK, token.RBRACE:
			if len(opened) > 0 {
				opened = opened[:len(opened)-1]
			} else {
				closers.WriteString(tok.String())
			}
		}
	}
	switch {
	case len(opened) == 0:
		return closers.String(), true
	case len(opened) == 1 && last == token.LBRACE:
		return closers.String() + " {", true
	}
	return "", false
}
