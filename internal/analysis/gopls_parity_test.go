package analysis

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/uri"
)

// paritySources exercises analyzers of every origin: golance's own, vet's,
// modernize and the SSA-based ones. It compiles under go1.26.
var paritySources = map[string]string{
	"own.go": `package m

import (
	"io/ioutil"
	"maps"
	"strings"
)

type point struct{ x int }

var points = []*point{&point{1}}

var index = map[point]point{point{1}: point{2}}

var table = [1]point{point{3}}

const limit = 1

type spare struct{}

func generic[T any](T) {}

func unused() {}

func half(x, y int) int { return x }

func Own(s []int, m map[int]int) {
	for i, _ := range s {
		println(i)
	}
	_ = s[1:len(s)]
	generic[int](1)
	for k := range maps.Keys(m) {
		println(k)
	}
	_, _ = ioutil.ReadFile("x")
	_ = strings.Title("x")
	half(1, 2)
}
`,
	"vet.go": `package m

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
)

type guarded struct{ mu sync.Mutex }

func copied(g guarded) {}

func Vet(b bool, s []int, p *int) {
	fmt.Printf("%d", "x")
	ctx, _ := context.WithCancel(context.Background())
	_ = ctx
	s = append(s)
	s = s
	fmt.Println(s)
	var target error
	errors.As(target, target)
	strings.ToUpper("x")
	if b && b {
		log.Printf("%s")
	}
	if p == nil {
		println(*p)
	}
	var wg sync.WaitGroup
	go func() {
		wg.Add(1)
		defer wg.Done()
	}()
	wg.Wait()
	copied(guarded{})
	return
	println()
}
`,
	"modernize.go": `package m

import (
	"fmt"
	"sort"
	"strings"
)

type Options struct {
	Nested struct{ A int } ` + "`json:\"nested,omitempty\"`" + `
}

func Modern(a, b int, xs []int, s string) (interface{}, []byte) {
	x := a
	if a < b {
		x = b
	}
	for i := 0; i < 10; i++ {
		println(i, x)
	}
	found := false
	for _, v := range xs {
		if v == a {
			found = true
			break
		}
	}
	println(found)
	sort.Slice(xs, func(i, j int) bool { return xs[i] < xs[j] })
	out := ""
	for _, part := range strings.Split(s, ",") {
		out += part
	}
	if strings.HasPrefix(s, "a") {
		s = strings.TrimPrefix(s, "a")
	}
	i := strings.Index(s, "=")
	if i >= 0 {
		println(s[:i], s[i+1:])
	}
	return out, []byte(fmt.Sprintf("%d", a))
}
`,
}

// parityDiagnostic is the part of a published diagnostic both servers must
// agree on.
type parityDiagnostic struct {
	Range struct {
		Start struct{ Line, Character int }
		End   struct{ Line, Character int }
	}
	Severity        int
	Code            string
	CodeDescription struct{ Href string }
	Source          string
	Message         string
	Tags            []int
}

func (d *parityDiagnostic) String() string {
	tags := slices.Sorted(slices.Values(d.Tags))
	return fmt.Sprintf("%d:%d-%d:%d severity=%d source=%s code=%s href=%s tags=%v %q",
		d.Range.Start.Line+1, d.Range.Start.Character+1, d.Range.End.Line+1, d.Range.End.Character+1,
		d.Severity, d.Source, d.Code, d.CodeDescription.Href, tags, d.Message)
}

// parityOf renders d the way golance publishes it.
func parityOf(d *Diagnostic) string {
	out := parityDiagnostic{Code: d.Code, Source: d.Analyzer, Message: d.Message}
	out.Range.Start.Line, out.Range.Start.Character = int(d.Start.Line), int(d.Start.Col)
	out.Range.End.Line, out.Range.End.Character = int(d.End.Line), int(d.End.Col)
	out.Severity = map[Severity]int{SeverityError: 1, SeverityWarning: 2, SeverityInformation: 3, SeverityHint: 4}[d.Severity]
	out.CodeDescription.Href = d.CodeURL
	for _, tag := range d.Tags {
		out.Tags = append(out.Tags, int(tag))
	}
	return out.String()
}

// gopls's analyzer set as of the version installed may lead golance's
// golang.org/x/tools dependency; its documentation anchors differ only in
// these spellings.
func normalizeParity(line string) string {
	return strings.ReplaceAll(line, "#hdr-Analyzer_", "#")
}

func TestAnalyze_GoplsParity(t *testing.T) {
	if _, err := exec.LookPath("gopls"); err != nil {
		t.Skip("gopls not found on PATH; skipping golance-vs-gopls parity check")
	}
	assertGoplsParity(t, paritySources, map[string]any{"staticcheck": false})
}

// assertGoplsParity compares what golance and gopls publish for sources with
// each of them running its default analyzers under settings.
func assertGoplsParity(t *testing.T, sources map[string]string, settings map[string]any) {
	t.Helper()
	if _, err := exec.LookPath("gopls"); err != nil {
		t.Skip("gopls not found on PATH; skipping golance-vs-gopls parity check")
	}
	f := newFixture(t, sources)
	published := goplsPublished(t, f.root, sources, settings)
	var staticcheck *bool
	if v, ok := settings["staticcheck"].(bool); ok {
		staticcheck = &v
	}

	var names []string
	for _, a := range EnabledWithStaticcheck(nil, staticcheck) {
		names = append(names, a.Name())
	}
	pkg := f.check("")
	if pkg.Broken {
		t.Fatalf("the parity fixture does not type-check: %v", pkg.TypeErrors)
	}
	diags := analyze(t, newTestDriver(t, f), pkg, names...)

	for name := range sources {
		file := filepath.Join(f.root, name)
		var got, want []string
		for i := range diags {
			if diags[i].File == file {
				got = append(got, normalizeParity(parityOf(&diags[i])))
			}
		}
		for i := range published[name] {
			want = append(want, normalizeParity(published[name][i].String()))
		}
		if len(want) == 0 {
			t.Errorf("%s: gopls reported nothing", name)
		}
		slices.Sort(got)
		slices.Sort(want)
		for _, line := range want {
			if !slices.Contains(got, line) {
				t.Errorf("%s: only gopls: %s", name, line)
			}
		}
		for _, line := range got {
			if !slices.Contains(want, line) {
				t.Errorf("%s: only golance: %s", name, line)
			}
		}
	}
}

// goplsQuiet is how long gopls must stay silent before its diagnostics are
// taken as final.
const goplsQuiet = 8 * time.Second

// goplsSession is a `gopls serve` process rooted at a fixture module.
type goplsSession struct {
	t        *testing.T
	root     string
	stdin    io.Writer
	messages chan goplsMessage
	settings map[string]any
	sources  map[string]string
}

// startGopls launches gopls under settings and sends the initialize request.
func startGopls(t *testing.T, root string, sources map[string]string, settings map[string]any) *goplsSession {
	t.Helper()
	cache := t.TempDir()
	cmd := exec.Command("gopls", "serve")
	cmd.Dir = root
	cmd.Env = append(os.Environ(),
		"GOCACHE="+filepath.Join(cache, "gocache"),
		"GOPLSCACHE="+filepath.Join(cache, "goplscache"))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start gopls: %v", err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	g := &goplsSession{
		t: t, root: root, stdin: stdin,
		messages: make(chan goplsMessage, 64),
		settings: settings,
		sources:  sources,
	}
	go readGopls(bufio.NewReader(stdout), g.messages)
	g.send(&goplsMessage{ID: 1, Method: "initialize", Params: g.encode(map[string]any{
		"rootUri":               string(uri.File(root)),
		"initializationOptions": g.settings,
		"capabilities": map[string]any{
			"workspace": map[string]any{"configuration": true},
			"textDocument": map[string]any{"publishDiagnostics": map[string]any{
				"codeDescriptionSupport": true,
				"tagSupport":             map[string]any{"valueSet": []int{1, 2}},
			}},
		},
	})})
	return g
}

func (g *goplsSession) encode(v any) json.RawMessage {
	g.t.Helper()
	body, err := json.Marshal(v)
	if err != nil {
		g.t.Fatalf("marshal: %v", err)
	}
	return body
}

func (g *goplsSession) send(msg *goplsMessage) {
	g.t.Helper()
	msg.JSONRPC = "2.0"
	body := g.encode(msg)
	if _, err := fmt.Fprintf(g.stdin, "Content-Length: %d\r\n\r\n%s", len(body), body); err != nil {
		g.t.Fatalf("write to gopls: %v", err)
	}
}

// answer replies to what gopls asks of its client. The response to
// initialize is what lets the sources be opened.
func (g *goplsSession) answer(msg *goplsMessage) {
	g.t.Helper()
	switch {
	case msg.Method == "workspace/configuration":
		var p struct{ Items []any }
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			g.t.Fatalf("decode configuration request: %v", err)
		}
		result := make([]any, len(p.Items))
		for i := range result {
			result[i] = g.settings
		}
		g.send(&goplsMessage{ID: msg.ID, Result: g.encode(result)})
	case msg.Method != "" && msg.ID != nil:
		g.send(&goplsMessage{ID: msg.ID, Result: g.encode(nil)})
	case msg.Method == "":
		g.open()
	}
}

func (g *goplsSession) open() {
	g.t.Helper()
	g.send(&goplsMessage{Method: "initialized", Params: g.encode(struct{}{})})
	for name, content := range g.sources {
		g.send(&goplsMessage{Method: "textDocument/didOpen", Params: g.encode(map[string]any{
			"textDocument": map[string]any{
				"uri": string(uri.File(filepath.Join(g.root, name))), "languageId": "go",
				"version": 1, "text": content,
			},
		})})
	}
}

// goplsPublished opens every source in gopls and returns the last
// diagnostics it published for each file.
func goplsPublished(t *testing.T, root string, sources map[string]string, settings map[string]any) map[string][]parityDiagnostic {
	t.Helper()
	g := startGopls(t, root, sources, settings)
	out := make(map[string][]parityDiagnostic)
	deadline := time.After(2 * time.Minute)
	quiet := time.NewTimer(time.Minute)
	for {
		select {
		case <-deadline:
			t.Fatal("gopls did not settle")
		case <-quiet.C:
			return out
		case msg, ok := <-g.messages:
			if !ok {
				t.Fatal("gopls closed its output")
			}
			if msg.Method != "textDocument/publishDiagnostics" {
				g.answer(&msg)
				continue
			}
			var p struct {
				URI         string
				Diagnostics []parityDiagnostic
			}
			if err := json.Unmarshal(msg.Params, &p); err != nil {
				t.Fatalf("decode diagnostics: %v", err)
			}
			out[filepath.Base(p.URI)] = p.Diagnostics
			if len(p.Diagnostics) > 0 {
				quiet.Reset(goplsQuiet)
			}
		}
	}
}

type goplsMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
}

// readGopls decodes messages until the stream ends.
func readGopls(r *bufio.Reader, out chan<- goplsMessage) {
	defer close(out)
	for {
		length := 0
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSpace(line)
			if line == "" {
				break
			}
			if v, ok := strings.CutPrefix(line, "Content-Length:"); ok {
				length, _ = strconv.Atoi(strings.TrimSpace(v))
			}
		}
		body := make([]byte, length)
		if _, err := io.ReadFull(r, body); err != nil {
			return
		}
		var msg goplsMessage
		if err := json.Unmarshal(body, &msg); err != nil {
			return
		}
		out <- msg
	}
}
