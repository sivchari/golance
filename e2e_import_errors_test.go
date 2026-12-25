package golance_test

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.lsp.dev/protocol"
	"go.lsp.dev/uri"
)

// diagnosticLines renders each diagnostic as everything an editor shows of
// it, sorted.
func diagnosticLines(diags []protocol.Diagnostic) []string {
	out := make([]string, len(diags))
	for i := range diags {
		d := &diags[i]
		source, _ := d.Source.Get()
		out[i] = fmt.Sprintf("%d:%d-%d:%d severity=%v source=%s code=%v %s",
			d.Range.Start.Line, d.Range.Start.Character, d.Range.End.Line, d.Range.End.Character,
			d.Severity, source, d.Code, diagnosticMessage(d.Message))
	}
	slices.Sort(out)
	return out
}

// awaitLines returns the first diagnostics published for path that ok
// accepts.
func (c *lspClient) awaitLines(t *testing.T, path, who string, ok func(lines []string) bool) []string {
	t.Helper()
	want := string(uri.File(path))
	deadline := time.After(e2eIndexBudget)
	var last []string
	for {
		select {
		case n := <-c.diagnostics:
			if n.uri != want {
				continue
			}
			if last = diagnosticLines(n.diags); ok(last) {
				return last
			}
		case <-deadline:
			t.Fatalf("%s: %s published %q last", path, who, last)
			return nil
		}
	}
}

// TestE2E_GoplsParity_ImportErrors compares what golance and gopls say about
// an import that cannot be used, whatever the cause, and about one an edit
// adds of a package nothing imported before.
func TestE2E_GoplsParity_ImportErrors(t *testing.T) {
	skipUnlessE2E(t)
	// The required module that is not in the module cache stays that way.
	t.Setenv("GOPROXY", "off")

	root := t.TempDir()
	importing := func(pkg, path string) string {
		return "package " + pkg + "\n\nimport _ \"" + path + "\"\n"
	}
	const sum = "h1:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU="
	writeFiles(t, root, map[string]string{
		"go.mod":             "module example.com/m\n\ngo 1.26\n\nrequire example.org/gone v1.0.0\n",
		"go.sum":             "example.org/gone v1.0.0 " + sum + "\nexample.org/gone v1.0.0/go.mod " + sum + "\n",
		"noreq/a.go":         importing("noreq", "example.org/nothing/pkg"),
		"nostd/a.go":         importing("nostd", "fmtx"),
		"notdownloaded/a.go": importing("notdownloaded", "example.org/gone/pkg"),
		"nodir/a.go":         importing("nodir", "example.com/m/nosuchdir"),
		"emptydir/README":    "no Go files\n",
		"useempty/a.go":      importing("useempty", "example.com/m/emptydir"),
		"testonly/x_test.go": "package testonly\n",
		"usetestonly/a.go":   importing("usetestonly", "example.com/m/testonly"),
		"excluded/x.go":      "//go:build ignore\n\npackage excluded\n",
		"useexcluded/a.go":   importing("useexcluded", "example.com/m/excluded"),
		"self/a.go":          importing("self", "example.com/m/self"),
		"cyc1/a.go":          importing("cyc1", "example.com/m/cyc2"),
		"cyc2/a.go":          importing("cyc2", "example.com/m/cyc1"),
		"typeerr/a.go":       "package typeerr\n\nconst Fine = 1\n\nvar Bad int = \"x\"\n",
		"usetypeerr/a.go":    "package usetypeerr\n\nimport \"example.com/m/typeerr\"\n\nvar _ string = typeerr.Fine\n",
		"synerr/a.go":        "package synerr\n\nconst Fine = 1\n\nfunc (\n",
		"usesynerr/a.go":     "package usesynerr\n\nimport \"example.com/m/synerr\"\n\nvar _ string = synerr.Fine\n",
		"edit/a.go":          "package edit\n",
		"lib/lib.go":         "package lib\n\nconst Name = \"lib\"\n",
	})
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}

	gl := startClient(t, root)
	gl.initialize(t, root)
	gl.waitForIndexReady(t)
	gp := startGoplsClient(t, root)
	gp.initialize(t, root)

	compare := func(t *testing.T, path string, count int) {
		t.Helper()
		want := gp.awaitLines(t, path, "gopls", func(lines []string) bool { return len(lines) == count })
		gl.awaitLines(t, path, "golance, for gopls's "+strings.Join(want, "; "), func(lines []string) bool {
			return slices.Equal(lines, want)
		})
	}
	// The number of diagnostics tells when gopls has finished with a file.
	for _, tt := range []struct {
		file  string
		count int
	}{
		{file: "noreq/a.go", count: 1},
		{file: "nostd/a.go", count: 1},
		{file: "notdownloaded/a.go", count: 1},
		{file: "nodir/a.go", count: 1},
		{file: "useempty/a.go", count: 1},
		{file: "usetestonly/a.go", count: 1},
		{file: "useexcluded/a.go", count: 2},
		{file: "self/a.go", count: 2},
		{file: "cyc1/a.go", count: 2},
		{file: "usetypeerr/a.go", count: 1},
		{file: "usesynerr/a.go", count: 1},
	} {
		t.Run(filepath.Dir(tt.file), func(t *testing.T) {
			path := filepath.Join(root, filepath.FromSlash(tt.file))
			gl.openFile(t, path)
			gp.openFile(t, path)
			compare(t, path, tt.count)
		})
	}

	path := filepath.Join(root, "edit", "a.go")
	gl.openFile(t, path)
	gp.openFile(t, path)
	version := int32(1)
	for _, edit := range []struct{ name, text string }{
		{name: "added standard library import", text: "import \"sync\"\n\nvar _ int = sync.Mutex{}\n"},
		{name: "added workspace import", text: "import \"example.com/m/lib\"\n\nvar _ int = lib.Name\n"},
		{name: "added import of nothing", text: "import _ \"example.org/half/typed\"\n"},
	} {
		t.Run(edit.name, func(t *testing.T) {
			text := "package edit\n\n" + edit.text
			version++
			gl.changeFile(t, path, version, text)
			gp.changeFile(t, path, version, text)
			compare(t, path, 1)
		})
	}
}
