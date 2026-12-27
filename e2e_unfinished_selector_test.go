package golance_test

import (
	"errors"
	"fmt"
	"go/parser"
	"go/scanner"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// diagnosticsQuiet is how long a server must publish nothing for what it last
// published to count as its answer: gopls says nothing about diagnostics that
// an edit leaves as they were.
const diagnosticsQuiet = 2 * time.Second

// settle records in shown the diagnostics c publishes until it is quiet.
func (c *lspClient) settle(t *testing.T, shown map[string][]string) {
	t.Helper()
	for {
		select {
		case n := <-c.diagnostics:
			shown[n.uri] = diagnosticLines(n.diags)
		case <-c.progress:
		case <-time.After(diagnosticsQuiet):
			return
		}
	}
}

// TestE2E_GoplsParity_UnfinishedSelector types a selector in front of what
// the parser would take for its name, and compares completion and diagnostics
// with gopls after every keystroke.
func TestE2E_GoplsParity_UnfinishedSelector(t *testing.T) {
	skipUnlessE2E(t)

	const head = "package p\n\nfunc Use(sq Square) int {\n\ttotal := 0\n"
	// typedLine is the line after head.
	const typedLine = 4
	const tail = "\nfunc After() int { return Use(Square{}) }\n"
	tests := []struct {
		name string
		rest string // what follows the line being typed
	}{
		{name: "return", rest: "\treturn total\n}\n" + tail},
		{name: "if", rest: "\tif total > 0 {\n\t}\n\treturn total\n}\n" + tail},
		{name: "for", rest: "\tfor range total {\n\t}\n\treturn total\n}\n" + tail},
		{name: "closing brace", rest: "}\n" + tail},
		{name: "const declaration", rest: "\tconst limit = 3\n\treturn total + limit\n}\n" + tail},
		{name: "end of file", rest: ""},
	}

	root := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.26\n",
		"square.go": "package p\n\ntype Square struct{ Side, Depth int }\n\nfunc (s Square) Area() int { return s.Side * s.Side }\n\n" +
			"func Volume() int { return After() * Square{}.Area() }\n",
	}
	for i := range tests {
		// Every case is a package of its own.
		dir := fmt.Sprintf("c%d/", i)
		files[dir+"square.go"] = files["square.go"]
		files[dir+"a.go"] = head + "\treturn total\n}\n" + tail
	}
	delete(files, "square.go")
	writeFiles(t, root, files)
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}

	gl := startClient(t, root)
	gl.initialize(t, root)
	gl.waitForIndexReady(t)
	gp := startGoplsClient(t, root)
	gp.initialize(t, root)

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(root, fmt.Sprintf("c%d", i), "a.go")
			shownByGolance, shownByGopls := map[string][]string{}, map[string][]string{}
			gl.openFile(t, path)
			gp.openFile(t, path)
			gp.settle(t, shownByGopls)
			gl.settle(t, shownByGolance)

			version := int32(1)
			const typed = "sq.Ar"
			for n := uint32(1); int(n) <= len(typed); n++ {
				prefix := typed[:n]
				version++
				text := head + "\t" + prefix + "\n" + tt.rest
				gl.changeFile(t, path, version, text)
				gp.changeFile(t, path, version, text)

				at := protocol.Position{Line: typedLine, Character: n + 1}
				got, want := requestCompletion(t, gl, path, at), requestCompletion(t, gp, path, at)
				// After the dot the members are offered; before it, the
				// variable comes first.
				members := 3 // Area, Depth and Side
				switch {
				case n < 3:
					members = 1
				case n > 3:
					members = 1 // Area
				}
				if g, w := first(got, members), first(want, members); !slices.Equal(g, w) {
					t.Errorf("after %q: completion = %q, gopls %q", prefix, g, w)
				}

				gp.settle(t, shownByGopls)
				gl.settle(t, shownByGolance)
				// The other file of the package shows what is lost of this one.
				for _, file := range []string{path, filepath.Join(filepath.Dir(path), "square.go")} {
					key := string(uri.File(file))
					g, w := unplacedSyntax(shownByGolance[key]), unplacedSyntax(shownByGopls[key])
					if !slices.Equal(g, w) {
						t.Errorf("after %q: diagnostics of %s =\n\t%s\ngopls\n\t%s", prefix, filepath.Base(file), strings.Join(g, "\n\t"), strings.Join(w, "\n\t"))
					}
				}
				checkSyntaxPlace(t, text, shownByGolance[string(uri.File(path))])
			}
		})
	}
}

// first returns the first n of labels, sorted.
func first(labels []string, n int) []string {
	out := slices.Clone(labels[:min(n, len(labels))])
	slices.Sort(out)
	return out
}

// unplacedSyntax returns lines with the ranges of syntax errors left out.
// gopls puts such an error at the offset it has in the content held, counted
// in the content gopls repaired, a column before the token it is about;
// golance keeps it where it is in the content held (see checkSyntaxPlace).
func unplacedSyntax(lines []string) []string {
	out := slices.Clone(lines)
	for i, line := range out {
		if _, rest, ok := strings.Cut(line, " "); ok && strings.Contains(line, "source=syntax") {
			out[i] = rest
		}
	}
	return out
}

// checkSyntaxPlace asserts that the syntax error of lines, if there is one,
// is where the parser finds it in text.
func checkSyntaxPlace(t *testing.T, text string, lines []string) {
	t.Helper()
	_, err := parser.ParseFile(token.NewFileSet(), "a.go", text, parser.AllErrors)
	list, ok := errors.AsType[scanner.ErrorList](err)
	for _, line := range lines {
		if !strings.Contains(line, "source=syntax") {
			continue
		}
		if !ok {
			t.Errorf("syntax error %q in content that parses", line)
			continue
		}
		// The end of a file that ends a line is on the line after it, which a
		// token.Position does not say.
		before := text[:list[0].Pos.Offset]
		at := fmt.Sprintf("%d:%d-", strings.Count(before, "\n"), len(before)-strings.LastIndexByte(before, '\n')-1)
		if !strings.HasPrefix(line, at) {
			t.Errorf("syntax error %q, want it at %s", line, at)
		}
	}
}
