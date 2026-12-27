package server

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.lsp.dev/protocol"
)

// described renders each diagnostic as "range source message", sorted.
func described(p protocol.PublishDiagnosticsParams) []string {
	out := make([]string, len(p.Diagnostics))
	for i := range p.Diagnostics {
		d := &p.Diagnostics[i]
		source, _ := d.Source.Get()
		message, _ := d.Message.(protocol.String)
		out[i] = fmt.Sprintf("%d:%d-%d:%d %s %s", d.Range.Start.Line, d.Range.Start.Character, d.Range.End.Line, d.Range.End.Character, source, message)
	}
	slices.Sort(out)
	return out
}

func describedAs(want ...string) func(protocol.PublishDiagnosticsParams) bool {
	return func(p protocol.PublishDiagnosticsParams) bool { return slices.Equal(described(p), want) }
}

// blankImport is a file of package pkg whose only statement imports path, on
// line 2 and from column 9.
func blankImport(pkg, path string) string {
	return "package " + pkg + "\n\nimport _ \"" + path + "\"\n"
}

// brokenImport is the diagnostic of a blankImport of path that failed for
// reason.
func brokenImport(path, reason string) string {
	return fmt.Sprintf("2:9-2:%d compiler could not import %s (%s)", 11+len(path), path, reason)
}

func notProvided(path string) string {
	return brokenImport(path, fmt.Sprintf("no required module provides package %q", path))
}

// TestImportErrors_SayWhatGoplsSays covers the causes of a failed import.
// The expected diagnostics are those of gopls v0.24.0.
func TestImportErrors_SayWhatGoplsSays(t *testing.T) {
	tests := []struct {
		name, file string
		want       []string
	}{
		{name: "no module provides it", file: "noreq/a.go", want: []string{notProvided("example.org/nothing/pkg")}},
		{name: "not in the standard library", file: "nostd/a.go", want: []string{notProvided("fmtx")}},
		{name: "no such directory", file: "nodir/a.go", want: []string{notProvided("example.com/m/nosuchdir")}},
		{name: "directory without Go files", file: "useempty/a.go", want: []string{notProvided("example.com/m/emptydir")}},
		{name: "directory with test files only", file: "usetestonly/a.go", want: []string{notProvided("example.com/m/testonly")}},
		{name: "build constraints exclude every file", file: "useexcluded/a.go"},
		{name: "import of itself", file: "self/a.go"},
		{name: "import cycle", file: "cyc1/a.go"},
		{name: "a package with type errors of its own", file: "usetypeerr/a.go", want: []string{}},
		{name: "a package with a syntax error", file: "usesynerr/a.go", want: []string{}},
	}
	files := map[string]string{
		"emptydir/README":    "no Go files\n",
		"testonly/x_test.go": "package testonly\n",
		"excluded/x.go":      "//go:build ignore\n\npackage excluded\n",
		"cyc1/a.go":          blankImport("cyc1", "example.com/m/cyc2"),
		"cyc2/a.go":          blankImport("cyc2", "example.com/m/cyc1"),
		"self/a.go":          blankImport("self", "example.com/m/self"),
		"typeerr/a.go":       "package typeerr\n\nvar Bad int = \"x\"\n",
		"synerr/a.go":        "package synerr\n\nfunc (\n",
		"noreq/a.go":         blankImport("noreq", "example.org/nothing/pkg"),
		"nostd/a.go":         blankImport("nostd", "fmtx"),
		"nodir/a.go":         blankImport("nodir", "example.com/m/nosuchdir"),
		"useempty/a.go":      blankImport("useempty", "example.com/m/emptydir"),
		"usetestonly/a.go":   blankImport("usetestonly", "example.com/m/testonly"),
		"useexcluded/a.go":   blankImport("useexcluded", "example.com/m/excluded"),
		"usetypeerr/a.go":    blankImport("usetypeerr", "example.com/m/typeerr"),
		"usesynerr/a.go":     blankImport("usesynerr", "example.com/m/synerr"),
	}
	s, log, root := newAnalysisServer(t, files)
	excluded := "example.com/m/excluded"
	tests[5].want = []string{
		fmt.Sprintf("2:7-2:%d compiler error while importing %s: build constraints exclude all Go files in %s", 11+len(excluded), excluded, filepath.Join(root, "excluded")),
		notProvided(excluded),
	}
	cycle := func(path string) []string {
		return []string{
			fmt.Sprintf("2:7-2:%d go list import cycle not allowed", 11+len(path)),
			brokenImport(path, fmt.Sprintf("missing metadata for import of %q", path)),
		}
	}
	tests[6].want = cycle("example.com/m/self")
	tests[7].want = cycle("example.com/m/cyc2")
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(root, filepath.FromSlash(tt.file))
			didOpenFile(t, s, path, files[tt.file])
			slices.Sort(tt.want)
			log.await(t, path, "with "+strings.Join(tt.want, "; "), describedAs(tt.want...))
		})
	}
}
