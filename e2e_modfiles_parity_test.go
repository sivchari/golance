package golance_test

// This file compares golance's go.mod, go.work and template answers with
// gopls's on the same files, over the LSP wire. It is skipped if gopls is not
// on PATH.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

var parityModuleFiles = map[string]string{
	"go.mod":         "module example.com/app\n\ngo 1.26\n\nreplace (\n\texample.com/dep => ./dep\n\texample.com/spare => ./spare\n)\n\nrequire example.com/spare v0.0.0\n",
	"main.go":        "package main\n\nimport \"example.com/dep\"\n\nfunc main() { dep.F() }\n",
	"dep/go.mod":     "module example.com/dep\n\ngo 1.26\n",
	"dep/dep.go":     "package dep\n\n// F does nothing.\nfunc F() {}\n",
	"spare/go.mod":   "module example.com/spare\n\ngo 1.26\n",
	"spare/spare.go": "package spare\n",
	"page.gotmpl":    "{{define \"row\"}}<td>{{.Name}}</td>{{end}}\n{{range $i, $v := .Items}}\n  {{template \"row\" $v}} {{printf \"%d\" $i}}\n{{end}}\n",
	"bad.gotmpl":     "<p>\n{{if}}\n</p>\n",
}

var parityWorkFiles = map[string]string{
	"go.work":  "go 1.26\n\nuse (\n\t./a\n\t./nomod\n)\n",
	"a/go.mod": "module example.com/a\n\ngo 1.26\n",
	"a/a.go":   "package a\n",
}

func writeParityFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	for rel, content := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	return root
}

// paritySession is one server with the parity documents open and what it has
// published last for each.
type paritySession struct {
	c         *lspClient
	root      string
	files     map[string]string
	published map[string][]protocol.Diagnostic
}

func startParity(t *testing.T, c *lspClient, root string, files, open map[string]string) *paritySession {
	t.Helper()
	c.initialize(t, root)
	c.notify(t, protocol.MethodInitialized, &protocol.InitializedParams{})
	for rel, languageID := range open {
		path := filepath.Join(root, filepath.FromSlash(rel))
		c.notify(t, protocol.MethodTextDocumentDidOpen, &protocol.DidOpenTextDocumentParams{
			TextDocument: protocol.TextDocumentItem{URI: uri.File(path), LanguageID: protocol.LanguageKind(languageID), Version: 1, Text: files[rel]},
		})
	}
	return &paritySession{c: c, root: root, files: files, published: map[string][]protocol.Diagnostic{}}
}

// diagnostics returns those of rel once one of them contains want, as sorted
// "severity source line:column-line:column message" lines, keeping those of
// sources.
func (s *paritySession) diagnostics(t *testing.T, rel, want string, sources ...string) []string {
	t.Helper()
	key := string(uri.File(filepath.Join(s.root, filepath.FromSlash(rel))))
	deadline := time.After(e2eIndexBudget)
	for {
		var out []string
		found := false
		for i := range s.published[key] {
			d := &s.published[key][i]
			message := fmt.Sprint(d.Message)
			source, _ := d.Source.Get()
			if !slices.Contains(sources, source) {
				continue
			}
			found = found || strings.Contains(message, want)
			r := d.Range
			out = append(out, fmt.Sprintf("%d %s %d:%d-%d:%d %s", d.Severity, source, r.Start.Line, r.Start.Character, r.End.Line, r.End.Character, message))
		}
		if found {
			slices.Sort(out)
			return out
		}
		select {
		case n := <-s.c.diagnostics:
			s.published[n.uri] = n.diags
		case <-deadline:
			t.Fatalf("no diagnostic containing %q for %s; last %v", want, rel, s.published[key])
		}
	}
}

// ask sends a position request at the first occurrence of at in rel.
func (s *paritySession) ask(t *testing.T, method, rel, at string, skip int) json.RawMessage {
	t.Helper()
	text := s.files[rel]
	offset := strings.Index(text, at) + skip
	before := text[:offset]
	position := protocol.Position{
		Line:      uint32(strings.Count(before, "\n")),                           //nolint:gosec // a test fixture is small
		Character: uint32(len(before) - strings.LastIndexByte(before, '\n') - 1), //nolint:gosec // a test fixture is small
	}
	resp := s.c.call(t, method, &protocol.HoverParams{TextDocumentPositionParams: protocol.TextDocumentPositionParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri.File(filepath.Join(s.root, filepath.FromSlash(rel)))},
		Position:     position,
	}}, e2eRequestBudget)
	if len(resp.Error) > 0 {
		t.Fatalf("%s failed: %s", method, resp.Error)
	}
	return resp.Result
}

// pick decodes a result and renders each of its elements with render, sorted.
func pick[T any](t *testing.T, raw json.RawMessage, render func(T) string) []string {
	t.Helper()
	var list []T
	if err := json.Unmarshal(raw, &list); err != nil {
		var wrapped struct{ Items []T }
		if err := json.Unmarshal(raw, &wrapped); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
		list = wrapped.Items
	}
	var out []string
	for _, v := range list {
		if line := render(v); line != "" {
			out = append(out, line)
		}
	}
	slices.Sort(out)
	return out
}

type parityRange struct {
	Start, End struct{ Line, Character int }
}

func (r parityRange) String() string {
	return fmt.Sprintf("%d:%d-%d:%d", r.Start.Line, r.Start.Character, r.End.Line, r.End.Character)
}

type parityItem struct {
	Label   string
	Detail  string
	Kind    int
	Name    string
	Range   parityRange
	Target  string
	URI     string
	Command struct{ Title string }
	// Location carries the range of a document symbol sent as
	// SymbolInformation.
	Location struct{ Range parityRange }
}

// parityHover is the text and range of a hover.
func parityHover(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var h struct {
		Contents struct{ Value string }
		Range    parityRange
	}
	if string(raw) != "null" {
		if err := json.Unmarshal(raw, &h); err != nil {
			t.Fatalf("decode hover %s: %v", raw, err)
		}
	}
	return fmt.Sprintf("%q %s", h.Contents.Value, h.Range)
}

func compareParity[T any](t *testing.T, what string, golance, gopls []T) {
	t.Helper()
	if g, p := fmt.Sprintf("%v", golance), fmt.Sprintf("%v", gopls); g != p {
		t.Errorf("%s differs\ngolance: %s\ngopls:   %s", what, g, p)
	}
}

func parityPair(t *testing.T, files, open map[string]string) (golance, gopls *paritySession) {
	t.Helper()
	skipUnlessE2E(t)
	goplsRoot := writeParityFiles(t, files)
	p := startGoplsClient(t, goplsRoot)
	golanceRoot := writeParityFiles(t, files)
	g := startClient(t, golanceRoot)
	return startParity(t, g, golanceRoot, files, open), startParity(t, p, goplsRoot, files, open)
}

// withoutClauseRepeat returns the go mod tidy lines of main.go without those on
// its package clause that repeat the message of a line elsewhere.
//
// gopls v0.23.0 publishes a missing require there as well as on the import;
// v0.24.0 publishes only the one on the import.
func withoutClauseRepeat(lines []string) []string {
	const clause = "0:0-0:22"
	split := func(line string) (at, message string) {
		_, rest, _ := strings.Cut(line, "go mod tidy ")
		at, message, _ = strings.Cut(rest, " ")
		return at, message
	}
	var out []string
	for _, line := range lines {
		at, message := split(line)
		repeated := at == clause && slices.ContainsFunc(lines, func(other string) bool {
			otherAt, otherMessage := split(other)
			return otherAt != clause && otherMessage == message
		})
		if !repeated {
			out = append(out, line)
		}
	}
	return out
}

func TestE2EGoplsParity_GoMod(t *testing.T) {
	golance, gopls := parityPair(t, parityModuleFiles, map[string]string{"go.mod": "go.mod", "main.go": "go"})

	compareParity(t, "go.mod diagnostics",
		golance.diagnostics(t, "go.mod", "is not used", "go mod tidy"),
		gopls.diagnostics(t, "go.mod", "is not used", "go mod tidy"))
	own := golance.diagnostics(t, "main.go", "is not in your go.mod", "go mod tidy")
	if want := []string{"1 go mod tidy 2:7-2:24 example.com/dep is not in your go.mod file"}; !slices.Equal(own, want) {
		t.Errorf("main.go tidy diagnostics: golance = %q, want %q", own, want)
	}
	compareParity(t, "main.go tidy diagnostics", own,
		withoutClauseRepeat(gopls.diagnostics(t, "main.go", "is not in your go.mod", "go mod tidy")))

	lens := func(i parityItem) string { return fmt.Sprintf("%d %s", i.Range.Start.Line, i.Command.Title) }
	compareParity(t, "code lenses",
		pick(t, golance.ask(t, protocol.MethodTextDocumentCodeLens, "go.mod", "module", 0), lens),
		pick(t, gopls.ask(t, protocol.MethodTextDocumentCodeLens, "go.mod", "module", 0), lens))
	link := func(i parityItem) string {
		target := strings.TrimPrefix(i.Target, "file://")
		if at := strings.Index(target, "/dep/go.mod"); at >= 0 {
			target = target[at:]
		} else if at := strings.Index(target, "/spare/go.mod"); at >= 0 {
			target = target[at:]
		}
		return i.Range.String() + " " + target
	}
	compareParity(t, "document links",
		pick(t, golance.ask(t, protocol.MethodTextDocumentDocumentLink, "go.mod", "module", 0), link),
		pick(t, gopls.ask(t, protocol.MethodTextDocumentDocumentLink, "go.mod", "module", 0), link))
	compareParity(t, "require hover",
		[]string{parityHover(t, golance.ask(t, protocol.MethodTextDocumentHover, "go.mod", "example.com/spare v0", 2))},
		[]string{parityHover(t, gopls.ask(t, protocol.MethodTextDocumentHover, "go.mod", "example.com/spare v0", 2))})
}

func TestE2EGoplsParity_Templates(t *testing.T) {
	golance, gopls := parityPair(t, parityModuleFiles, map[string]string{"page.gotmpl": "gotmpl", "bad.gotmpl": "gotmpl"})

	// gopls ends the range of a parse error at the end of the file rather
	// than of its line, so only the start and message are compared.
	start := func(lines []string) []string {
		for i, l := range lines {
			head, rest, _ := strings.Cut(l, "-")
			_, message, _ := strings.Cut(rest, " ")
			lines[i] = head + " " + message
		}
		return lines
	}
	compareParity(t, "diagnostics",
		start(golance.diagnostics(t, "bad.gotmpl", "if", "template")),
		start(gopls.diagnostics(t, "bad.gotmpl", "if", "template")))

	for _, at := range []string{"row\" $v", "row\"}}", ".Items", "printf", "\"%d\""} {
		compareParity(t, "hover on "+at,
			[]string{parityHover(t, golance.ask(t, protocol.MethodTextDocumentHover, "page.gotmpl", at, 1))},
			[]string{parityHover(t, gopls.ask(t, protocol.MethodTextDocumentHover, "page.gotmpl", at, 1))})
	}
	// gopls places a variable one byte to the right, so only the text of its
	// hover is compared.
	variable := func(s *paritySession) string {
		value, _, _ := strings.Cut(parityHover(t, s.ask(t, protocol.MethodTextDocumentHover, "page.gotmpl", "$v}}", 1)), " 2:")
		return value
	}
	compareParity(t, "hover on a variable", []string{variable(golance)}, []string{variable(gopls)})
	location := func(i parityItem) string { return filepath.Base(i.URI) + " " + i.Range.String() }
	compareParity(t, "definition",
		pick(t, golance.ask(t, protocol.MethodTextDocumentDefinition, "page.gotmpl", "row\" $v", 1), location),
		pick(t, gopls.ask(t, protocol.MethodTextDocumentDefinition, "page.gotmpl", "row\" $v", 1), location))
	// gopls answers this client, which declares no hierarchy support, with
	// SymbolInformation; names, kinds and lines are what both forms carry.
	symbol := func(i parityItem) string {
		// golance leaves out the literals gopls lists with an empty name.
		if i.Name == "" {
			return ""
		}
		r := i.Range
		if i.Location.Range != (parityRange{}) {
			r = i.Location.Range
		}
		return fmt.Sprintf("%s %d line %d", i.Name, i.Kind, r.Start.Line)
	}
	compareParity(t, "document symbols",
		pick(t, golance.ask(t, protocol.MethodTextDocumentDocumentSymbol, "page.gotmpl", "define", 0), symbol),
		pick(t, gopls.ask(t, protocol.MethodTextDocumentDocumentSymbol, "page.gotmpl", "define", 0), symbol))
	// gopls offers a builtin the file already calls twice.
	item := func(i parityItem) string { return i.Label + " " + i.Detail }
	for _, tt := range []struct {
		at   string
		skip int
	}{{".Items", 2}, {"printf", 2}, {"$v}}", 1}} {
		compareParity(t, "completion in "+tt.at,
			slices.Compact(pick(t, golance.ask(t, protocol.MethodTextDocumentCompletion, "page.gotmpl", tt.at, tt.skip), item)),
			slices.Compact(pick(t, gopls.ask(t, protocol.MethodTextDocumentCompletion, "page.gotmpl", tt.at, tt.skip), item)))
	}
}

func TestE2EGoplsParity_GoWork(t *testing.T) {
	golance, gopls := parityPair(t, parityWorkFiles, map[string]string{"go.work": "go.work", "a/a.go": "go"})

	compareParity(t, "diagnostics",
		golance.diagnostics(t, "go.work", "does not contain", "go.work file"),
		gopls.diagnostics(t, "go.work", "does not contain", "go.work file"))
	compareParity(t, "hover",
		[]string{parityHover(t, golance.ask(t, protocol.MethodTextDocumentHover, "go.work", "./a", 1))},
		[]string{parityHover(t, gopls.ask(t, protocol.MethodTextDocumentHover, "go.work", "./a", 1))})
	item := func(i parityItem) string { return i.Label }
	compareParity(t, "completion",
		pick(t, golance.ask(t, protocol.MethodTextDocumentCompletion, "go.work", "./a", 2), item),
		pick(t, gopls.ask(t, protocol.MethodTextDocumentCompletion, "go.work", "./a", 2), item))
}
