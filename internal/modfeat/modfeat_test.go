package modfeat

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/mod/modfile"
)

const sample = `module example.com/m

go 1.26

require (
	example.com/a v1.0.0 // see https://example.com/a/issues/1.
	example.com/b v1.2.0 // indirect
	example.com/local v0.0.0
	example.com/fork v1.0.0
)

replace example.com/local => ./local

replace example.com/fork => example.com/forked v1.1.0
`

func parse(t *testing.T, text string) *modfile.File {
	t.Helper()
	f, diags := ParseMod("go.mod", []byte(text))
	if f == nil {
		t.Fatalf("ParseMod: %v", diags)
	}
	return f
}

// covered returns the text of each range.
func covered(text string, ranges ...Range) []string {
	out := make([]string, len(ranges))
	for i, r := range ranges {
		out[i] = text[r.Start:r.End]
	}
	return out
}

func apply(text string, edits []Edit) string {
	for _, e := range slices.Backward(edits) {
		text = text[:e.Range.Start] + e.New + text[e.Range.End:]
	}
	return text
}

func TestParseMod_SyntaxErrors(t *testing.T) {
	text := "module example.com/m\n\nbogus x\n\nrequire example.com/a\n"
	f, diags := ParseMod("go.mod", []byte(text))
	if f != nil {
		t.Error("file with syntax errors parsed")
	}
	if len(diags) != 2 {
		t.Fatalf("diagnostics = %+v, want 2", diags)
	}
	for i, want := range []struct {
		line, message string
	}{{"bogus", "unknown directive: bogus"}, {"require", "usage: require module/path v1.2.3"}} {
		d := diags[i]
		if d.Source != SourceSyntax || d.Severity != SeverityError || d.Message != want.message {
			t.Errorf("diagnostic %d = %+v, want syntax error %q", i, d, want.message)
		}
		if d.Range.Start != d.Range.End || !strings.HasPrefix(text[d.Range.Start:], want.line) {
			t.Errorf("diagnostic %d at %+v, want the start of the %s line", i, d.Range, want.line)
		}
	}
}

func TestFormat(t *testing.T) {
	tests := []struct {
		name    string
		format  func(string, []byte) ([]byte, error)
		in, out string
	}{
		{"go.mod", FormatMod, "module   example.com/m\ngo 1.26\n", "module example.com/m\n\ngo 1.26\n"},
		{"go.work", FormatWork, "go 1.26\nuse   ./a\n", "go 1.26\n\nuse ./a\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.format(tt.name, []byte(tt.in))
			if err != nil || string(got) != tt.out {
				t.Errorf("format = %q, %v, want %q", got, err, tt.out)
			}
			if _, err := tt.format(tt.name, []byte("bogus")); err == nil {
				t.Error("formatting an unparsable file did not fail")
			}
		})
	}
}

func TestLinks_RequiresReplacementsAndComments(t *testing.T) {
	links := Links("/src", parse(t, sample), []byte(sample), func(path string) bool { return path == "example.com/b" })

	var got []string
	for _, l := range links {
		got = append(got, sample[l.Range.Start:l.Range.End]+" -> "+filepath.ToSlash(l.Target))
	}
	want := []string{
		"example.com/a -> https://pkg.go.dev/mod/example.com/a@v1.0.0",
		"example.com/local -> https://pkg.go.dev/mod/example.com/local@v0.0.0",
		"example.com/fork -> https://pkg.go.dev/mod/example.com/forked@v1.1.0",
		"./local -> /src/local/go.mod",
		"https://example.com/a/issues/1 -> https://example.com/a/issues/1",
	}
	if !slices.Equal(got, want) {
		t.Errorf("links:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestLenses(t *testing.T) {
	var got []string
	for _, l := range Lenses(parse(t, sample)) {
		first, _, _ := strings.Cut(covered(sample, l.Range)[0], "\n")
		got = append(got, l.Command.Title+" @ "+first)
	}
	want := []string{
		"Reset go.mod diagnostics @ module example.com/m",
		"Run govulncheck @ module example.com/m",
		"Run go mod tidy @ module example.com/m",
		"Create vendor directory @ module example.com/m",
		"Check for upgrades @ require (",
		"Upgrade transitive dependencies @ require (",
		"Upgrade direct dependencies @ require (",
	}
	if !slices.Equal(got, want) {
		t.Errorf("lenses:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := len(Lenses(parse(t, "module example.com/m\n"))); got != 3 {
		t.Errorf("lenses without requirements = %d, want 3", got)
	}
}

func TestRequireAt(t *testing.T) {
	f := parse(t, sample)
	tests := []struct {
		name, at string
		want     string
	}{
		{"module path", "example.com/a v1.0.0", "example.com/a"},
		{"version", "v1.2.0", "example.com/b"},
		{"module line", "module", ""},
		{"go line", "go 1.26", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, ok := RequireAt(f, []byte(sample), strings.Index(sample, tt.at))
			got := ""
			if ok {
				got = req.Mod.Path
			}
			if got != tt.want {
				t.Errorf("RequireAt = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHoverText(t *testing.T) {
	f := parse(t, sample)
	req := f.Require[3] // example.com/fork, replaced by example.com/forked
	tests := []struct{ name, why, want string }{
		{"unneeded", "# example.com/fork\n(main module does not need module example.com/fork)",
			"(main module does not need module example.com/fork)"},
		{"imported directly", "# example.com/fork\nexample.com/m\nexample.com/fork/p",
			"This module is necessary because [example.com/fork/p](https://pkg.go.dev/example.com/forked@v1.1.0/p) is imported in `example.com/m`."},
		{"imported indirectly", "# example.com/fork\nexample.com/m\nexample.com/a\nexample.com/fork",
			"This module is necessary because [example.com/fork](https://pkg.go.dev/example.com/forked@v1.1.0) is imported in:\n```text\n- example.com/m\n-- example.com/a\n```"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, want := HoverText(f, req, tt.why, nil), "#### example.com/fork\n\n"+tt.want; got != want {
				t.Errorf("HoverText = %q, want %q", got, want)
			}
		})
	}
}

func TestSplitWhy(t *testing.T) {
	got := SplitWhy("# a\nx\n\n# b\n(none)\n", []string{"a", "b"})
	if got["a"] != "# a\nx" || got["b"] != "# b\n(none)" {
		t.Errorf("SplitWhy = %q", got)
	}
}

const (
	untidy = `module example.com/m

go 1.26

require (
	example.com/direct v1.0.0 // indirect
	example.com/indirect v1.0.0
	example.com/unused v1.0.0
)
`
	tidied = `module example.com/m

go 1.26

require (
	example.com/direct v1.0.0
	example.com/indirect v1.0.0 // indirect
	example.com/new v1.3.0
)
`
)

func TestCompareTidy(t *testing.T) {
	tidy := CompareTidy(parse(t, untidy), parse(t, tidied), []byte(untidy))

	var got []string
	for _, d := range tidy.Diagnostics {
		got = append(got, d.Message+" @ "+covered(untidy, d.Range)[0]+" / "+d.Fixes[0].Title)
	}
	want := []string{
		"example.com/direct should be direct @ // indirect / Change example.com/direct to direct",
		"example.com/indirect should be indirect @ example.com/indirect v1.0.0 / Change example.com/indirect to indirect",
		"example.com/new is not in your go.mod file @ module example.com/m / Add example.com/new to your go.mod file",
		"example.com/unused is not used in this module @ example.com/unused v1.0.0 / Remove dependency: example.com/unused",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("diagnostics:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	direct := apply(untidy, tidy.Diagnostics[0].Fixes[0].Edits)
	if !strings.Contains(direct, "example.com/direct v1.0.0\n") {
		t.Errorf("after the direct fix:\n%s", direct)
	}
	indirect := apply(untidy, tidy.Diagnostics[1].Fixes[0].Edits)
	if !strings.Contains(indirect, "example.com/indirect v1.0.0 // indirect\n") {
		t.Errorf("after the indirect fix:\n%s", indirect)
	}
	if remove := tidy.Diagnostics[3].Fixes[0].Command; remove.Args.ModulePath != "example.com/unused" || remove.Args.OnlyDiagnostic {
		t.Errorf("remove command = %+v", remove.Args)
	}

	d, ok := tidy.ForImport("example.com/new/pkg")
	if !ok || d.Message != "example.com/new is not in your go.mod file" || d.Fixes[0].Command.Args.GoCmdArgs[0] != "example.com/new@v1.3.0" {
		t.Errorf("ForImport = %+v, %t", d, ok)
	}
	for _, path := range []string{"example.com/direct/pkg", "example.com/newer", "fmt"} {
		if _, ok := tidy.ForImport(path); ok {
			t.Errorf("ForImport(%s) reported a missing module", path)
		}
	}
}

func TestDropRequire(t *testing.T) {
	edits, ok := DropRequire([]byte(untidy), "example.com/unused")
	if got := apply(untidy, edits); !ok || strings.Contains(got, "unused") || !strings.Contains(got, "example.com/direct") {
		t.Errorf("DropRequire = %t:\n%s", ok, got)
	}
}

func TestUpgrades(t *testing.T) {
	diags := Upgrades(parse(t, sample), map[string]string{"example.com/a": "v1.1.0", "example.com/b": "v1.2.0"})
	if len(diags) != 1 || diags[0].Message != "example.com/a can be upgraded" || diags[0].Severity != SeverityInformation {
		t.Fatalf("Upgrades = %+v", diags)
	}
	if args := diags[0].Fixes[0].Command.Args.GoCmdArgs; !slices.Equal(args, []string{"-d", "--", "example.com/a@v1.1.0"}) {
		t.Errorf("upgrade args = %v", args)
	}
}

const work = "go 1.26\n\nuse (\n\t./a\n\t./nomod\n)\n"

func TestWorkDiagnosticsAndUseAt(t *testing.T) {
	f, diags := ParseWork("go.work", []byte(work))
	if f == nil {
		t.Fatalf("ParseWork: %v", diags)
	}
	diags = WorkDiagnostics("/w", f, func(dir string) bool { return dir == filepath.FromSlash("/w/a") })
	if len(diags) != 1 || diags[0].Message != "directory ./nomod does not contain a module" || covered(work, diags[0].Range)[0] != "./nomod" {
		t.Errorf("WorkDiagnostics = %+v", diags)
	}

	use, path, ok := UseAt(f, []byte(work), strings.Index(work, "./a")+1)
	if !ok || use.Path != "./a" || covered(work, path)[0] != "./a" {
		t.Errorf("UseAt = %v, %+v, %t", use, path, ok)
	}
	if _, _, ok := UseAt(f, []byte(work), 0); ok {
		t.Error("UseAt found a directive on the go line")
	}
}

func TestUseCompletions(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"a", "b", "deep/c", "empty"} {
		path := filepath.Join(root, filepath.FromSlash(dir))
		if err := os.MkdirAll(path, 0o750); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if dir == "empty" {
			continue
		}
		if err := os.WriteFile(filepath.Join(path, "go.mod"), []byte("module m\n"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	tests := []struct {
		typed string
		want  []string
	}{
		{"", []string{"./a", "./b", "./deep/c"}},
		{".", []string{"/a", "/b", "/deep/c"}},
		{"./", []string{"a", "b", "deep/c"}},
		{"./de", []string{"ep/c"}},
		{"./deep/", []string{"c"}},
		{"./a", nil},
		{"./missing/", nil},
	}
	for _, tt := range tests {
		t.Run(tt.typed, func(t *testing.T) {
			if got := UseCompletions(root, tt.typed); !slices.Equal(got, tt.want) {
				t.Errorf("UseCompletions(%q) = %q, want %q", tt.typed, got, tt.want)
			}
		})
	}
}
