package golance_test

// This file compares the analyzer diagnostics golance and gopls publish for
// the same modules, so that CI's e2e job, the only one with a gopls, sees a
// divergence. internal/analysis has the finer comparisons, which skip there.

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// analyzerFixtures are the directories under internal/analysis/testdata/gopls,
// each one package of a module.
var analyzerFixtures = []string{"suites", "inline", "basic", "edge", "conversions"}

// goplsDifference is one finding on which an older gopls differs from v0.24.0,
// the release golance follows.
type goplsDifference struct {
	// series is the older release, as a prefix of its version.
	series        string
	fixture, file string
	// older is what that gopls publishes and target what v0.24.0 publishes
	// in its place; either is empty for nothing.
	older, target string
}

var goplsDifferences = []goplsDifference{
	// v0.23.0 links to an anchor its documentation does not have.
	{series: v023, fixture: "suites", file: "modernize.go", older: stringsBuilder("stringbuilder"), target: stringsBuilder("stringsbuilder")},
	// v0.23.0 reports a use of strings.Index that v0.24.0 leaves alone.
	{series: v023, fixture: "suites", file: "modernize.go", older: "37:7-37:20 severity=4 source=stringscut code=stringscut href=https://pkg.go.dev/golang.org/x/tools/go/analysis/passes/modernize#stringscut tags=[] \"strings.Index can be simplified using strings.Cut\""},
	// v0.23.0 words the composite literal findings differently.
	compositeLit("11:23-11:29", "slice"),
	compositeLit("13:29-13:34", "map"),
	compositeLit("13:39-13:44", "map"),
	compositeLit("15:22-15:27", "array"),
	// v0.23.0 has no ptrtoerror analyzer.
	ptrToError("basic", "ptr.go", "9:10-9:17", "Mixed is converted to error both as a value and as a pointer"),
	ptrToError("basic", "ptr.go", "11:9-11:17", "Mixed is converted to error both as a value and as a pointer"),
	ptrToError("basic", "ptr.go", "14:6-14:13", "both Neither and *Neither implement the error interface, making the intent ambiguous"),
	ptrToError("basic", "ptr.go", "34:6-34:12", "both hidden and *hidden implement the error interface, making the intent ambiguous"),
	ptrToError("basic", "ptr.go", "38:6-38:12", "both Embeds and *Embeds implement the error interface, making the intent ambiguous"),
	ptrToError("basic", "ptr.go", "42:6-42:9", "both Gen and *Gen implement the error interface, making the intent ambiguous"),
	ptrToError("basic", "ptr.go", "46:6-46:9", "both Str and *Str implement the error interface, making the intent ambiguous"),
	ptrToError("basic", "ptr.go", "50:6-50:14", "both Declared and *Declared implement the error interface, making the intent ambiguous"),
	ptrToError("basic", "ptr.go", "61:12-61:25", "MixedAssign is converted to error both as a value and as a pointer"),
	ptrToError("basic", "ptr.go", "62:12-62:31", "MixedAssign is converted to error both as a value and as a pointer"),
	ptrToError("basic", "ptr.go", "72:8-72:19", "MixedArgs is converted to error both as a value and as a pointer"),
	ptrToError("basic", "ptr.go", "74:8-74:9", "MixedArgs is converted to error both as a value and as a pointer"),
	ptrToError("basic", "ptr.go", "75:14-75:25", "MixedArgs is converted to error both as a value and as a pointer"),
	ptrToError("edge", "ptr.go", "40:6-40:9", "A is converted to error both as a value and as a pointer"),
	ptrToError("edge", "ptr.go", "41:16-41:20", "A is converted to error both as a value and as a pointer"),
	ptrToError("edge", "ptr.go", "43:13-43:16", "B is converted to error both as a value and as a pointer"),
	ptrToError("edge", "ptr.go", "44:23-44:27", "B is converted to error both as a value and as a pointer"),
	ptrToError("edge", "ptr.go", "45:8-45:11", "C is converted to error both as a value and as a pointer"),
	ptrToError("edge", "ptr.go", "46:12-46:16", "C is converted to error both as a value and as a pointer"),
	ptrToError("edge", "ptr.go", "48:7-48:8", "D is converted to error both as a value and as a pointer"),
	ptrToError("edge", "ptr.go", "49:7-49:9", "E is converted to error both as a value and as a pointer"),
	ptrToError("edge", "ptr.go", "51:14-51:16", "D is converted to error both as a value and as a pointer"),
	ptrToError("edge", "ptr.go", "52:16-52:19", "E is converted to error both as a value and as a pointer"),
	ptrToError("edge", "ptr.go", "53:16-53:22", "F is converted to error both as a value and as a pointer"),
	ptrToError("edge", "ptr.go", "54:16-54:19", "F is converted to error both as a value and as a pointer"),
	ptrToError("edge", "ptr.go", "60:2-60:3", "both G and *G implement the error interface, making the intent ambiguous"),
	ptrToError("edge", "ptr.go", "61:2-61:3", "both H and *H implement the error interface, making the intent ambiguous"),
	ptrToError("edge", "ptr.go", "68:6-68:7", "both I and *I implement the error interface, making the intent ambiguous"),
	ptrToError("edge", "ptr.go", "81:7-81:8", "both L and *L implement the error interface, making the intent ambiguous"),
	ptrToError("edge", "ptr.go", "95:33-95:37", "N is converted to error both as a value and as a pointer"),
	ptrToError("edge", "ptr.go", "97:15-97:19", "N is converted to error both as a value and as a pointer"),
	ptrToError("conversions", "calls.go", "28:28-28:36", "B is converted to error both as a value and as a pointer"),
	ptrToError("conversions", "calls.go", "29:14-29:26", "B is converted to error both as a value and as a pointer"),
	ptrToError("conversions", "calls.go", "30:2-30:7", "C is converted to error both as a value and as a pointer"),
	ptrToError("conversions", "calls.go", "31:2-31:7", "C is converted to error both as a value and as a pointer"),
	ptrToError("conversions", "calls.go", "33:21-33:24", "C is converted to error both as a value and as a pointer"),
	ptrToError("conversions", "others.go", "8:6-8:9", "both Cmp and *Cmp implement the error interface, making the intent ambiguous"),
	ptrToError("conversions", "others.go", "16:6-16:9", "both Idx and *Idx implement the error interface, making the intent ambiguous"),
	ptrToError("conversions", "others.go", "24:6-24:8", "both Ch and *Ch implement the error interface, making the intent ambiguous"),
	ptrToError("conversions", "others.go", "28:6-28:9", "both Pan and *Pan implement the error interface, making the intent ambiguous"),
}

const v023 = "v0.23."

func stringsBuilder(anchor string) string {
	return "32:3-32:14 severity=4 source=stringsbuilder code=default href=https://pkg.go.dev/golang.org/x/tools/go/analysis/passes/modernize#" + anchor + " tags=[] \"using string += string in a loop is inefficient\""
}

func compositeLit(span, kind string) goplsDifference {
	line := func(message string) string {
		return span + " severity=3 source=simplifycompositelit code=default href=https://pkg.go.dev/golang.org/x/tools/gopls/internal/analysis/simplifycompositelit tags=[1] " + strconv.Quote(message)
	}
	return goplsDifference{
		series: v023, fixture: "suites", file: "own.go",
		older:  line("redundant type from array, slice, or map composite literal"),
		target: line("redundant type in " + kind + " literal"),
	}
}

func ptrToError(fixture, file, span, message string) goplsDifference {
	return goplsDifference{
		series: v023, fixture: fixture, file: file,
		target: span + " severity=2 source=ptrtoerror code=default href=https://pkg.go.dev/golang.org/x/tools/gopls/internal/analysis/ptrtoerror tags=[] " + strconv.Quote(message),
	}
}

const (
	// goplsSettle is how long gopls must publish nothing before what it has
	// published is taken as final.
	goplsSettle = 10 * time.Second
	// golanceSettle is how long golance must publish nothing after it agrees
	// with gopls.
	golanceSettle = 3 * time.Second
	// golancePatience is how long golance must publish nothing before a
	// disagreement is taken as final: the findings that need the facts of
	// dependencies follow the others.
	golancePatience = time.Minute
	// findingsBudget bounds the wait for either server's findings.
	findingsBudget = 2 * time.Minute
)

// TestE2E_GoplsParity_Analyzers opens each fixture in both servers and
// compares everything they publish, under their default settings.
func TestE2E_GoplsParity_Analyzers(t *testing.T) {
	skipUnlessE2E(t)
	bin := goplsPath()
	if bin == "" {
		t.Skip("gopls not found on PATH; skipping gopls-parity check")
	}
	version := goplsVersion(t, bin)
	for _, fixture := range analyzerFixtures {
		t.Run(fixture, func(t *testing.T) {
			root, files := analyzerModule(t, fixture)

			gopls := startGoplsClient(t, root)
			gopls.initialize(t, root)
			want := publishedFindings(t, gopls, files, goplsSettle, goplsSettle, func(got map[string][]string) bool {
				return len(got) > 0
			})
			if len(want) == 0 {
				t.Fatalf("gopls %s published nothing within %s", version, findingsBudget)
			}
			applyGoplsDifferences(t, version, fixture, root, want)

			golance := startClient(t, root)
			golance.initialize(t, root)
			golance.waitForIndexReady(t)
			got := publishedFindings(t, golance, files, golanceSettle, golancePatience, func(got map[string][]string) bool {
				return !slices.ContainsFunc(files, func(file string) bool { return !slices.Equal(got[file], want[file]) })
			})

			for _, file := range files {
				name := filepath.Base(file)
				for _, line := range without(want[file], got[file]) {
					t.Errorf("%s: only gopls %s: %s", name, version, line)
				}
				for _, line := range without(got[file], want[file]) {
					t.Errorf("%s: only golance: %s", name, line)
				}
			}
		})
	}
}

// goplsVersion returns the release of the gopls at bin, such as "v0.24.0".
func goplsVersion(t *testing.T, bin string) string {
	t.Helper()
	cmd := exec.Command("gopls", "version")
	cmd.Path = bin
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("gopls version: %v", err)
	}
	first, _, _ := strings.Cut(string(out), "\n")
	fields := strings.Fields(first)
	if len(fields) == 0 {
		t.Fatalf("gopls version printed %q", out)
	}
	return fields[len(fields)-1]
}

// analyzerModule writes a fixture into a module of its own and returns its
// root and Go files.
func analyzerModule(t *testing.T, fixture string) (root string, files []string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	sources, err := filepath.Glob(filepath.Join("internal", "analysis", "testdata", "gopls", fixture, "*.go"))
	if err != nil || len(sources) == 0 {
		t.Fatalf("Glob(%s) = %v, %v", fixture, sources, err)
	}
	write := func(name string, content []byte) string {
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		return path
	}
	write("go.mod", []byte("module example.com/m\n\ngo 1.26\n"))
	for _, source := range sources {
		content, err := os.ReadFile(filepath.Clean(source))
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		files = append(files, write(filepath.Base(source), content))
	}
	return root, files
}

// publishedFindings opens files in c and returns, by file, the diagnostics
// last published once nothing else has been for settle and done accepts them,
// or for patience and there are any, or once findingsBudget is spent.
func publishedFindings(t *testing.T, c *lspClient, files []string, settle, patience time.Duration, done func(map[string][]string) bool) map[string][]string {
	t.Helper()
	byURI := make(map[string]string, len(files))
	for _, file := range files {
		byURI[string(uri.File(file))] = file
		c.openFile(t, file)
	}
	got := make(map[string][]string)
	deadline := time.After(findingsBudget)
	last := time.Now()
	quiet := time.NewTimer(settle)
	defer quiet.Stop()
	for {
		select {
		case n := <-c.diagnostics:
			file, ok := byURI[n.uri]
			if !ok {
				continue
			}
			delete(got, file)
			for i := range n.diags {
				got[file] = append(got[file], findingLine(t, &n.diags[i]))
			}
			slices.Sort(got[file])
			last = time.Now()
			quiet.Reset(settle)
		case <-quiet.C:
			if done(got) || (len(got) > 0 && time.Since(last) >= patience) {
				return got
			}
			quiet.Reset(settle)
		case <-deadline:
			return got
		}
	}
}

// findingLine renders the parts of a diagnostic both servers must agree on.
func findingLine(t *testing.T, d *protocol.Diagnostic) string {
	t.Helper()
	raw, err := protocol.Marshal(d)
	if err != nil {
		t.Fatalf("marshal diagnostic: %v", err)
	}
	var v struct {
		Range           protocol.Range
		Severity        int
		Code            any
		CodeDescription struct{ Href string }
		Source          string
		Message         string
		Tags            []int
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("unmarshal diagnostic %s: %v", raw, err)
	}
	slices.Sort(v.Tags)
	// The documentation anchors differ only in this spelling between the
	// releases of golang.org/x/tools.
	href := strings.ReplaceAll(v.CodeDescription.Href, "#hdr-Analyzer_", "#")
	return fmt.Sprintf("%d:%d-%d:%d severity=%d source=%s code=%v href=%s tags=%v %q",
		v.Range.Start.Line+1, v.Range.Start.Character+1, v.Range.End.Line+1, v.Range.End.Character+1,
		v.Severity, v.Source, v.Code, href, v.Tags, v.Message)
}

// applyGoplsDifferences turns what an older gopls published into what v0.24.0
// would have, failing on a listed difference that did not show.
func applyGoplsDifferences(t *testing.T, version, fixture, root string, published map[string][]string) {
	t.Helper()
	for _, d := range goplsDifferences {
		if d.fixture != fixture || !strings.HasPrefix(version, d.series) {
			continue
		}
		file := filepath.Join(root, d.file)
		if d.older != "" {
			i := slices.Index(published[file], d.older)
			if i < 0 {
				t.Errorf("%s: gopls %s was expected to publish: %s", d.file, version, d.older)
				continue
			}
			published[file] = slices.Delete(published[file], i, i+1)
		}
		if d.target != "" {
			published[file] = append(published[file], d.target)
			slices.Sort(published[file])
		}
	}
}

// without returns the lines of a that b does not hold, counting repeats.
func without(a, b []string) []string {
	rest := slices.Clone(b)
	var out []string
	for _, line := range a {
		if i := slices.Index(rest, line); i >= 0 {
			rest = slices.Delete(rest, i, i+1)
			continue
		}
		out = append(out, line)
	}
	return out
}
