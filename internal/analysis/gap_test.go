package analysis

import (
	"os"
	"path/filepath"
	"testing"
)

// The sources under testdata/gopls exercise the analyzers gopls keeps to
// itself, in the cases gopls was observed to report and to leave alone.
func TestAnalyze_GoplsOnlyAnalyzersParity(t *testing.T) {
	for _, dir := range []string{"basic", "edge", "conversions"} {
		t.Run(dir, func(t *testing.T) {
			assertGoplsParity(t, readSources(t, filepath.Join("testdata", "gopls", dir)), map[string]any{"staticcheck": false})
		})
	}
}

func readSources(t *testing.T, dir string) map[string]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("Glob(%s) = %v, %v", dir, files, err)
	}
	out := make(map[string]string, len(files))
	for _, file := range files {
		content, err := os.ReadFile(filepath.Clean(file))
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		out[filepath.Base(file)] = string(content)
	}
	return out
}

func TestAnalyze_ErrorsAsTypeShadow(t *testing.T) {
	t.Parallel()
	const header = "package m\n\nimport \"errors\"\n\ntype E struct{}\n\nfunc (*E) Error() string { return \"\" }\n\n"
	runAnalyzerCases(t, []analyzerCase{
		{
			name:     "else if on the failed result",
			analyzer: "errorsastypeshadow",
			src: header + "func F(err error) {\n\tif err, ok := errors.AsType[*E](err); ok {\n\t\tprintln(err)\n" +
				"\t} else if err, ok := errors.AsType[*E](err); ok {\n\t\tprintln(err)\n\t}\n}\n",
			want: []string{"12: err passed to AsType is the zero value of *example.com/m.E from failed prior call to AsType"},
		},
		{
			name:     "in an else block",
			analyzer: "errorsastypeshadow",
			src: header + "func F(err error) {\n\tif err, ok := errors.AsType[*E](err); ok {\n\t\tprintln(err)\n" +
				"\t} else {\n\t\t_, ok = errors.AsType[*E](err)\n\t\tprintln(ok)\n\t}\n}\n",
			want: []string{"13: err passed to AsType is the zero value of *example.com/m.E"},
		},
		{
			name:     "else block",
			analyzer: "errorsastypeshadow",
			src: header + "func F(err error) {\n\tif err, ok := errors.AsType[*E](err); ok {\n\t\tprintln(err)\n" +
				"\t} else {\n\t\tprintln(err)\n\t}\n}\n",
		},
	})
}

func TestAnalyze_RecursiveIter(t *testing.T) {
	t.Parallel()
	const header = "package m\n\nimport \"iter\"\n\n"
	runAnalyzerCases(t, []analyzerCase{
		{
			name:     "range over itself",
			analyzer: "recursiveiter",
			src: header + "func F(n int) iter.Seq[int] {\n\treturn func(yield func(int) bool) {\n" +
				"\t\tfor v := range F(n - 1) {\n\t\t\tif !yield(v) {\n\t\t\t\treturn\n\t\t\t}\n\t\t}\n\t}\n}\n",
			want: []string{"7: inefficient recursion in iterator F"},
		},
		{
			name:     "not an iterator",
			analyzer: "recursiveiter",
			src:      "package m\n\nfunc F(n int) []int {\n\tfor _, v := range F(n - 1) {\n\t\tprintln(v)\n\t}\n\treturn nil\n}\n",
		},
	})
}

func TestAnalyze_WriteString(t *testing.T) {
	t.Parallel()
	const header = "package m\n\nimport \"strings\"\n\nfunc get() *strings.Builder { return nil }\n\n"
	runAnalyzerCases(t, []analyzerCase{
		{
			name:     "split",
			analyzer: "writestring",
			src:      header + "func F(sb *strings.Builder, a, b string) {\n\tsb.WriteString(a + \", \" + b)\n}\n",
			want:     []string{"8: Inefficient string concatenation in call to WriteString"},
			fixed: header + "func F(sb *strings.Builder, a, b string) {\n\tsb.WriteString(a)\n" +
				"\tsb.WriteString(\", \")\n\tsb.WriteString(b)\n}\n",
		},
		{
			name:     "split on the line of its case",
			analyzer: "writestring",
			src:      header + "func F(sb *strings.Builder, a, b string) {\n\tswitch {\n\tcase true: sb.WriteString(a + b)\n\t}\n}\n",
			want:     []string{"9: Inefficient string concatenation"},
			fixed:    header + "func F(sb *strings.Builder, a, b string) {\n\tswitch {\n\tcase true: sb.WriteString(a); sb.WriteString(b)\n\t}\n}\n",
		},
	})
}

// Splitting these calls would change what the program does or not compile, so
// they are reported without a fix.
func TestAnalyze_WriteStringWithoutFix(t *testing.T) {
	t.Parallel()
	const header = "package m\n\nimport \"strings\"\n\nfunc get() *strings.Builder { return nil }\n\n"
	tests := []struct{ name, body string }{
		{"a later operand reads the writer", "sb.WriteString(a + sb.String())"},
		{"init statement of an if", "if sb.WriteString(a + b); true {\n\t}"},
		{"post statement of a for", "for ; a == \"\"; sb.WriteString(a + b) {\n\t}"},
		{"comment inside the call", "sb.WriteString(a + // why\n\t\tb)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, map[string]string{"a.go": header + "func F(sb *strings.Builder, a, b string) {\n\t" + tc.body + "\n}\n"})
			diags := analyze(t, newTestDriver(t, f), f.check(""), "writestring")
			if len(diags) != 1 {
				t.Fatalf("got %q, want one diagnostic", describe(diags))
			}
			if len(diags[0].Fixes) != 0 {
				t.Errorf("got fix %+v, want none", diags[0].Fixes[0])
			}
		})
	}
}

func TestAnalyze_WriteStringReceiverCall(t *testing.T) {
	t.Parallel()
	runAnalyzerCases(t, []analyzerCase{{
		name:     "splitting would call the receiver twice",
		analyzer: "writestring",
		src:      "package m\n\nimport \"strings\"\n\nfunc get() *strings.Builder { return nil }\n\nfunc F(a, b string) {\n\tget().WriteString(a + b)\n}\n",
	}})
}

func TestAnalyze_Yield(t *testing.T) {
	t.Parallel()
	const header = "package m\n\n"
	runAnalyzerCases(t, []analyzerCase{
		{
			name:     "second call after an ignored result",
			analyzer: "yield",
			src:      header + "func F(yield func(int) bool) {\n\tyield(1)\n\tyield(2)\n}\n",
			want:     []string{"4: yield may be called again (on L5) after returning false"},
		},
		{
			name:     "loop",
			analyzer: "yield",
			src:      header + "func F(yield func(int) bool) {\n\tfor {\n\t\tyield(1)\n\t}\n}\n",
			want:     []string{"5: yield may be called again after returning false"},
		},
		{
			// gopls reports this one: it does not follow the comparison.
			name:     "result compared with false",
			analyzer: "yield",
			src:      header + "func F(yield func(int) bool) {\n\tif yield(1) == false {\n\t\treturn\n\t}\n\tyield(2)\n}\n",
		},
		{
			name:     "loop on the result",
			analyzer: "yield",
			src:      header + "func F(yield func(int) bool) {\n\tfor ok := true; ok; {\n\t\tok = yield(1)\n\t}\n}\n",
		},
	})
}

func TestAnalyze_PtrToError(t *testing.T) {
	t.Parallel()
	const header = "package m\n\ntype E struct{}\n\nfunc (E) Error() string { return \"\" }\n"
	runAnalyzerCases(t, []analyzerCase{
		{
			name:     "value and pointer",
			analyzer: "ptrtoerror",
			src:      header + "\nvar (\n\t_ error = E{}\n\t_ error = &E{}\n)\n",
			want: []string{
				"8: E is converted to error both as a value and as a pointer",
				"9: E is converted to error both as a value and as a pointer",
			},
		},
		{
			name:     "declare the intended form",
			analyzer: "ptrtoerror",
			src:      header,
			want:     []string{"3: both E and *E implement the error interface, making the intent ambiguous"},
			fixed:    "package m\n\ntype E struct{}\n\nvar _ error = *new(E)\n\nfunc (E) Error() string { return \"\" }\n",
		},
		{
			// The comment stays with the type it describes.
			name:     "declare after a trailing comment",
			analyzer: "ptrtoerror",
			src:      "package m\n\ntype E struct{} // an error\n\nfunc (E) Error() string { return \"\" }\n",
			want:     []string{"3: both E and *E implement the error interface"},
			fixed:    "package m\n\ntype E struct{} // an error\n\nvar _ error = *new(E)\n\nfunc (E) Error() string { return \"\" }\n",
		},
		{
			name:     "only the pointer implements",
			analyzer: "ptrtoerror",
			src:      "package m\n\ntype E struct{}\n\nfunc (*E) Error() string { return \"\" }\n",
		},
	})
}
