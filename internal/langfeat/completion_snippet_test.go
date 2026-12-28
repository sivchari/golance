package langfeat_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

var snippetOpts = langfeat.CompletionOptions{Snippets: true, Placeholders: true, Postfix: true}

func TestCompletion_Keywords(t *testing.T) {
	runCompletionCases(t, []completionCase{
		{
			name:   "statement start",
			src:    scHeader + "func f() {\n\t<>\n}\n",
			want:   []string{"return", "if", "for", "switch", "var", "defer", "go", "select"},
			absent: []string{"case", "default", "break", "continue", "import", "else", "fallthrough", "package"},
		},
		{
			name:  "keyword prefix",
			src:   scHeader + "func f() {\n\tret<>\n}\n",
			first: []string{"return"},
		},
		{
			name: "inside a loop",
			src:  scHeader + "func f() {\n\tfor {\n\t\t<>\n\t}\n}\n",
			want: []string{"break", "continue"},
		},
		{
			name: "inside a case clause",
			src:  scHeader + "func f(x int) {\n\tswitch x {\n\tcase 1:\n\t\t<>\n\tcase 2:\n\t}\n}\n",
			want: []string{"case", "default", "break", "fallthrough"},
		},
		{
			name:   "no fallthrough in the last clause and no second default",
			src:    scHeader + "func f(x int) {\n\tswitch x {\n\tdefault:\n\tcase 2:\n\t\t<>\n\t}\n}\n",
			want:   []string{"case", "break"},
			absent: []string{"fallthrough", "default"},
		},
		{
			name:  "empty switch",
			src:   scHeader + "func f(x int) {\n\tswitch x {\n\t<>\n\t}\n}\n",
			first: []string{"case", "default"},
		},
		{
			name: "else after if",
			src:  scHeader + "func f(x int) {\n\tif x > 0 {\n\t} el<>\n}\n",
			want: []string{"else"},
		},
		{
			name:   "top level",
			src:    scHeader + "<>\n",
			want:   []string{"func", "type", "var", "const"},
			absent: []string{"return", "if", "Level", "import"},
		},
		{
			name: "type expression",
			src:  scHeader + "var x <>\n",
			want: []string{"func", "map", "chan", "struct", "interface"},
		},
		{
			name:   "no keywords in an expression",
			src:    scHeader + "func f(x int) {\n\t_ = x + <>\n}\n",
			absent: []string{"return", "for", "switch"},
		},
		{
			name: "range in a for clause",
			src:  scHeader + "func f(x []int) {\n\tfor i := ra<> {\n\t}\n}\n",
			want: []string{"range"},
		},
	})
}

// acceptCase completes src, accepts the item labeled label and compares the
// resulting file from the line holding the cursor onward.
type acceptCase struct {
	name  string
	src   string
	label string
	want  string // substring expected in the edited file
	opts  langfeat.CompletionOptions
}

func runAcceptCases(t *testing.T, cases []acceptCase) {
	t.Helper()
	for i := range cases {
		tc := &cases[i]
		t.Run(tc.name, func(t *testing.T) {
			f := newCompletionFixture(t, tc.src)
			list := f.complete(t, tc.opts)
			item, ok := findItem(list, tc.label)
			if !ok {
				t.Fatalf("no item %q in %q", tc.label, completionLabels(list)[:min(len(list.Items), 40)])
			}
			if got := f.accept(list, &item); !strings.Contains(got, tc.want) {
				t.Errorf("accepting %q gave:\n%s\nwant it to contain:\n%s", tc.label, strings.TrimPrefix(got, scHeader), tc.want)
			}
		})
	}
}

func TestCompletion_Snippets(t *testing.T) {
	runAcceptCases(t, []acceptCase{
		{
			name:  "call with placeholders",
			src:   scHeader + "func f() {\n\ttakesC<>\n}\n",
			label: "takesContext",
			want:  "takesContext(${1:ctx context.Context}, ${2:n int})",
			opts:  snippetOpts,
		},
		{
			name:  "call without placeholders",
			src:   scHeader + "func f() {\n\ttakesC<>\n}\n",
			label: "takesContext",
			want:  "takesContext(${1:})",
			opts:  langfeat.CompletionOptions{Snippets: true},
		},
		{
			name:  "no-argument call",
			src:   scHeader + "func f() {\n\tnewSh<>\n}\n",
			label: "newShape",
			want:  "\tnewShape()\n",
			opts:  snippetOpts,
		},
		{
			name:  "plain text without snippet support",
			src:   scHeader + "func f() {\n\ttakesC<>\n}\n",
			label: "takesContext",
			want:  "\ttakesContext\n",
		},
		{
			name:  "no parentheses before an existing call",
			src:   scHeader + "func f() {\n\ttakesC<>(nil, 1)\n}\n",
			label: "takesContext",
			want:  "\ttakesContext(nil, 1)\n",
			opts:  snippetOpts,
		},
		{
			name:  "function value stays uncalled",
			src:   scHeader + "func f() {\n\tvar fn func(context.Context, int) = takesC<>\n}\n",
			label: "takesContext",
			want:  "func(context.Context, int) = takesContext\n",
			opts:  snippetOpts,
		},
		{
			name:  "cursor inside an identifier replaces only the prefix",
			src:   scHeader + "func f(count int) {\n\t_ = co<>xx\n}\n",
			label: "count",
			want:  "_ = countxx\n",
			opts:  snippetOpts,
		},
		{
			name:  "address of composite literal",
			src:   scHeader + "func f() *Outer {\n\treturn Out<>\n}\n",
			label: "&Outer{}",
			want:  "return &Outer{${1:}}\n",
			opts:  snippetOpts,
		},
		{
			name:  "slice literal",
			src:   scHeader + "func f() {\n\tvar s []string = <>\n}\n",
			label: "[]string{}",
			want:  "var s []string = []string{${1:}}\n",
			opts:  snippetOpts,
		},
		{
			name:  "make",
			src:   scHeader + "func f() {\n\tvar m map[string]int = mak<>\n}\n",
			label: "make(map[string]int)",
			want:  "var m map[string]int = make(map[string]int)\n",
			opts:  snippetOpts,
		},
		{
			name:  "function literal",
			src:   scHeader + "func f() {\n\tdep.Register(fun<>)\n}\n",
			label: "func(name string) error {}",
			want:  "dep.Register(func(name string) error {${1:}})",
			opts:  snippetOpts,
		},
		{
			name:  "go takes the call",
			src:   scHeader + "func work() {}\n\nfunc f() {\n\tgo wor<>\n}\n",
			label: "work",
			want:  "\tgo work()\n",
			opts:  snippetOpts,
		},
		{
			name:  "defer calls a function value",
			src:   scHeader + "func f(stop context.CancelFunc) {\n\tdefer sto<>\n}\n",
			label: "stop",
			want:  "\tdefer stop()\n",
			opts:  snippetOpts,
		},
		{
			name:  "defer without completeFunctionCalls",
			src:   scHeader + "func f(stop context.CancelFunc) {\n\tdefer sto<>\n}\n",
			label: "stop",
			want:  "\tdefer stop\n",
			opts:  langfeat.CompletionOptions{Snippets: true, BareCalls: true},
		},
		{
			name:  "field key",
			src:   scHeader + "var _ = dep.Config{Na<>}\n",
			label: "Name",
			want:  "dep.Config{Name: ${1:string}}\n",
			opts:  snippetOpts,
		},
		{
			name:  "field key on a line of its own",
			src:   scHeader + "var _ = dep.Config{\n\tNa<>\n}\n",
			label: "Name",
			want:  "\tName: ${1:},\n",
			opts:  langfeat.CompletionOptions{Snippets: true},
		},
		{
			name:  "field key before a comma",
			src:   scHeader + "var _ = dep.Config{\n\tNa<>,\n}\n",
			label: "Name",
			want:  "\tName: ${1:},\n",
			opts:  langfeat.CompletionOptions{Snippets: true},
		},
		{
			name:  "field key before its colon",
			src:   scHeader + "var _ = dep.Config{Na<>: \"\"}\n",
			label: "Name",
			want:  "dep.Config{Name: \"\"}\n",
			opts:  snippetOpts,
		},
		{
			name:  "field key without snippet support",
			src:   scHeader + "var _ = dep.Config{Na<>}\n",
			label: "Name",
			want:  "dep.Config{Name}\n",
		},
		{
			name:  "literal of an unimported type adds the import",
			src:   "package sc\n\nfunc f() {\n\ttakesContext(nil, 0)\n\tnewShape()\n\tvar o *Outer\n\to.Validate()\n}\n\nfunc g(o *Outer) {\n\to.Config = Conf<>\n}\n",
			label: "&dep.Config{}",
			want:  "\"example.com/completionmod/dep\"",
			opts:  snippetOpts,
		},
	})
}

func TestCompletion_ReplaceRange(t *testing.T) {
	f := newCompletionFixture(t, scHeader+"func f(count int) {\n\t_ = co<>unt\n}\n")
	list := f.complete(t, snippetOpts)
	if got := list.Replace.EndOffset - list.Replace.StartOffset; got != len("count") {
		t.Errorf("replace range length = %d, want %d", got, len("count"))
	}
	if got := list.Insert.EndOffset - list.Insert.StartOffset; got != len("co") {
		t.Errorf("insert range length = %d, want %d", got, len("co"))
	}
}

func TestCompletion_Deep(t *testing.T) {
	runCompletionCases(t, []completionCase{
		{
			name: "field of a field",
			src:  scHeader + "func f(s *Server) {\n\tvar addr string = <>\n}\n",
			want: []string{"s.options.address"},
		},
		{
			name: "zero-argument method",
			src:  scHeader + "func f(l *Logger) {\n\tvar addr string = <>\n}\n",
			want: []string{"l.Prefix"},
		},
		{
			name: "below a selector",
			src:  scHeader + "func f(s *Server) {\n\tvar port int = s.<>\n}\n",
			want: []string{"options.port"},
		},
		{
			name: "package constant",
			src:  scHeader + "func f() {\n\ttime.Sleep(<>)\n}\n",
			want: []string{"time.Second"},
		},
		{
			name:   "none without an expected type",
			src:    scHeader + "func f(s *Server) {\n\t<>\n}\n",
			absent: []string{"s.options", "s.options.port"},
		},
		{
			name:  "direct candidates rank first",
			src:   scHeader + "func f(s *Server, port int) {\n\tvar p int = <>\n}\n",
			first: []string{"port"},
		},
	})
}

// The answer does not depend on how long the scope takes to search.
func TestCompletion_DeepInALargeScope(t *testing.T) {
	var src strings.Builder
	src.WriteString("package sc\n\ntype leaf struct{ n int }\n\ntype big struct {\n")
	for i := range 80 {
		fmt.Fprintf(&src, "\tf%02d leaf\n", i)
	}
	src.WriteString("}\n\ntype holder struct{ inner struct{ want string } }\n\nfunc f(")
	for i := range 100 {
		fmt.Fprintf(&src, "v%02d, ", i)
	}
	// zz sorts last, so what it holds two levels down is reached last.
	src.WriteString("v100 big, zz holder) {\n\tvar s string = <>\n}\n")
	runCompletionCases(t, []completionCase{{name: "last reached", src: src.String(), want: []string{"zz.inner.want"}}})
}

func TestCompletion_Postfix(t *testing.T) {
	runAcceptCases(t, []acceptCase{
		{
			name:  "append",
			src:   scHeader + "func f(items []string) {\n\titems.app<>\n}\n",
			label: "append!",
			want:  "\titems = append(items, ${1:})\n",
			opts:  snippetOpts,
		},
		{
			name:  "for over a slice",
			src:   scHeader + "func f(items []string) {\n\titems.for<>\n}\n",
			label: "for!",
			want:  "\tfor ${1:i} := range items {\n\t${2:}\n}\n",
			opts:  snippetOpts,
		},
		{
			name:  "range over a map",
			src:   scHeader + "func f(m map[string]int) {\n\tm.ran<>\n}\n",
			label: "range!",
			want:  "\tfor ${1:k}, ${2:v} := range m {\n\t${3:}\n}\n",
			opts:  snippetOpts,
		},
		{
			name:  "if error",
			src:   scHeader + "func f() error {\n\tvar err error\n\terr.ifn<>\n\treturn nil\n}\n",
			label: "ifnotnil!",
			want:  "\tif err != nil {\n\t${1:}\n}\n",
			opts:  snippetOpts,
		},
		{
			name:  "print imports fmt",
			src:   scHeader + "func f(n int) {\n\tn.pri<>\n}\n",
			label: "print!",
			want:  "fmt.Printf(\"n: %v\\\\n\", n)",
			opts:  snippetOpts,
		},
		{
			name:  "length",
			src:   scHeader + "func f(items []string) {\n\t_ = items.le<>\n}\n",
			label: "len!",
			want:  "_ = len(items)\n",
			opts:  snippetOpts,
		},
	})
}

func TestCompletion_PostfixNeedsSnippets(t *testing.T) {
	f := newCompletionFixture(t, scHeader+"func f(items []string) {\n\titems.app<>\n}\n")
	list := f.complete(t, langfeat.CompletionOptions{Postfix: true})
	if len(list.Items) != 0 {
		t.Errorf("labels = %q, want none without snippet support", completionLabels(list))
	}
}

func TestCompletion_Statements(t *testing.T) {
	runAcceptCases(t, []acceptCase{
		{
			name:  "error check",
			src:   scHeader + "func f() (int, string, error) {\n\tn, err := twoValues()\n\t<>\n\treturn n, \"\", err\n}\n",
			label: "if err != nil { return err }",
			want:  "\tif err != nil {\n\treturn 0, \"\", ${1:err}\n}\n",
			opts:  snippetOpts,
		},
		{
			name:  "error check after typing if",
			src:   scHeader + "func f() error {\n\t_, err := twoValues()\n\tif<>\n\treturn nil\n}\n",
			label: "if err != nil { return err }",
			want:  "\tif err != nil {\n\treturn ${1:err}\n}\n",
			opts:  snippetOpts,
		},
		{
			name:  "return zero values",
			src:   scHeader + "func f() (int, error) {\n\tret<>\n}\n",
			label: "return 0, nil",
			want:  "\treturn ${1:0}, ${2:nil}\n",
			opts:  snippetOpts,
		},
		{
			name:  "append assignment",
			src:   scHeader + "func f(items []string) {\n\titems = appe<>\n}\n",
			label: "append(items, )",
			want:  "items = append(items, ${1:})\n",
			opts:  snippetOpts,
		},
	})
}

func TestCompletion_ImportPath(t *testing.T) {
	f := newCompletionFixture(t, "package sc\n\nimport \"example.com/com<>\"\n")
	list := f.complete(t, langfeat.CompletionOptions{ImportPaths: func() []string {
		return []string{"fmt", "example.com/completionmod/dep", "example.com/completionmod/sc"}
	}})
	if got := completionLabels(list); !slices.Equal(got, []string{"example.com/completionmod/dep"}) {
		t.Fatalf("labels = %q, want only the dep package (not the file's own)", got)
	}
	if got := f.accept(list, &list.Items[0]); got != "package sc\n\nimport \"example.com/completionmod/dep\"\n" {
		t.Errorf("accepted = %q", got)
	}
}

func TestCompletion_Cancelled(t *testing.T) {
	f := newCompletionFixture(t, scHeader+"func f() {\n\t<>\n}\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := langfeat.CompletionWithOptions(ctx, f.cp, f.text, f.path, f.offset, langfeat.CompletionOptions{})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestCompletion_Truncated(t *testing.T) {
	f := newCompletionFixture(t, scHeader+"func f() {\n\t<>\n}\n")
	list := f.complete(t, langfeat.CompletionOptions{MaxItems: 3})
	if len(list.Items) != 3 || !list.IsIncomplete {
		t.Errorf("got %d items, incomplete=%v; want 3 and true", len(list.Items), list.IsIncomplete)
	}
}

func TestCompletion_MalformedSourceDoesNotPanic(t *testing.T) {
	for _, body := range []string{
		"func f( {\n\t<>\n",
		"func f() {\n\tif x.<>\n",
		"func f() {\n\tfoo(a, <>\n}\n",
		"func f() {\n\tfor _, v := range <>\n}\n",
		"type T struct {\n\t<>\n",
		"func f() {\n\tx := map[<>\n}\n",
		"func (s *Server) <>\n",
		"func f() {\n\t}}}}<>\n}\n",
		"func f() {\n\t_ = `raw\nfunc <>\n",
		"<>",
	} {
		f := newCompletionFixture(t, "package sc\n\n"+body)
		f.complete(t, snippetOpts)
	}
	// A file that is all placeholder may not belong to the package at all,
	// which is an error rather than a panic.
	for _, body := range []string{"package sc<>", "package <>"} {
		f := newCompletionFixture(t, body+"\n")
		if _, err := langfeat.CompletionWithOptions(context.Background(), f.cp, f.text, f.path, f.offset, snippetOpts); err != nil {
			t.Logf("%q: %v", body, err)
		}
	}
}
