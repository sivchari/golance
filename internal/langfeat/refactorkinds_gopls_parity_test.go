package langfeat_test

import (
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

var goplsActionRE = regexp.MustCompile(`(?m)^(?:command|edit)\t".*" \[(.+)\]$`)

// inlineStdlib marks a place inside a call to the standard library, which
// golance does not inline: the body it would copy is not the user's to
// keep in step with.
var inlineStdlib = []string{"refactor.inline.call"}

// offeredKinds keeps the sorted, distinct kinds golance knows how to offer.
func offeredKinds(kinds []string) []string {
	var out []string
	for _, k := range kinds {
		if slices.Contains(langfeat.RefactorKinds, k) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// goplsKinds runs "gopls codeaction" on the selection, returning the kinds
// and the listing they came from.
func goplsKinds(t *testing.T, root, path string, start, end int) (kinds []string, listing string) {
	t.Helper()
	span := path + ":#" + strconv.Itoa(start)
	if end > start {
		span += "-#" + strconv.Itoa(end)
	}
	cmd := exec.Command("gopls", "codeaction", span) //nolint:gosec // a test running gopls on its own temporary files
	cmd.Dir = root
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("gopls codeaction: %v\n%s", err, raw)
	}
	var out []string
	for _, m := range goplsActionRE.FindAllStringSubmatch(string(raw), -1) {
		out = append(out, m[1])
	}
	return offeredKinds(out), string(raw)
}

// kindCase is a cursor or selection, with the kinds only one server offers
// there on purpose.
type kindCase struct {
	name string
	src  string
	// only lists kinds golance offers and gopls does not, lacks the reverse.
	only, lacks []string
}

func kindCases() []kindCase {
	const head = "package p\n\nimport \"fmt\"\n\ntype T struct{ A, B int }\n\nfunc (t T) Sum(k int) int {\n\tn := t.A + k\n\treturn n\n}\n\n"
	return []kindCase{
		{name: "expression", src: head + "func Show(a int) {\n\ttotal := «a * 2»\n\tfmt.Println(total)\n}\n"},
		{name: "statements", src: head + "func Show(a int) {\n\t«total := a * 2\n\tfmt.Println(total)»\n}\n"},
		{name: "method statements", src: head + "func (t T) Show() {\n\t«fmt.Println(t.A)\n\tfmt.Println(t.B)»\n}\n"},
		{name: "literal", src: head + "func Show() {\n\tfmt.Println(«\"hello\"», 1)\n}\n", lacks: inlineStdlib},
		{name: "if with else", src: head + "func Show(a int) {\n\t‸if a > 1 {\n\t\tfmt.Println()\n\t} else {\n\t\tfmt.Println(a)\n\t}\n}\n"},
		{name: "call", src: head + "func twice(a int) int { return a * 2 }\n\nfunc Show() {\n\tfmt.Println(tw‸ice(3))\n}\n"},
		{name: "local variable use", src: head + "func Show(a int) {\n\tb := a\n\tfmt.Println(‸b, b)\n}\n", lacks: inlineStdlib},
		{name: "unused parameter", src: head + "func Show(a int, unu‸sed string) {\n\tfmt.Println(a)\n}\n"},
		{name: "function name", src: head + "func Sh‸ow() {\n\tfmt.Println()\n}\n"},
		{name: "struct literal", src: head + "func Show() {\n\tfmt.Println(T{‸})\n}\n", lacks: inlineStdlib},
		{name: "type switch", src: head + "func Show(v any) {\n\tswitch v.(type) {\n\t‸}\n}\n"},
		{name: "struct type", src: "package p\n\ntype U struct {\n\tName‸ string\n}\n"},
		{name: "raw string", src: "package p\n\nvar S = `a‸b`\n"},
		{name: "composite elements", src: "package p\n\nvar S = []int{1, ‸2, 3}\n"},
		{name: "undeclared name", src: head + "func Show() {\n\tfmt.Println(coun‸t)\n}\n", lacks: inlineStdlib},
		{name: "missing results", src: head + "func Show() (int, error) {\n\treturn‸\n}\n"},
		{name: "unused variable", src: head + "func Show() {\n\tx‸ := 1\n}\n"},
	}
}

// selection strips the markers of src, "‸" for a cursor or "«»" around a
// selection.
func selection(t *testing.T, src string) (content string, start, end int) {
	t.Helper()
	if i := strings.Index(src, "‸"); i >= 0 {
		return src[:i] + src[i+len("‸"):], i, i
	}
	start = strings.Index(src, "«")
	end = strings.Index(src, "»") - len("«")
	if start < 0 || end < start {
		t.Fatalf("no marker in %q", src)
	}
	return strings.NewReplacer("«", "", "»", "").Replace(src), start, end
}

// TestRefactorings_GoplsKindParity asserts golance offers the kinds of
// action gopls does, at the same places.
func TestRefactorings_GoplsKindParity(t *testing.T) {
	if _, err := exec.LookPath("gopls"); err != nil {
		t.Skip("gopls not on PATH")
	}
	for _, tc := range kindCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			content, start, end := selection(t, tc.src)
			root := writeModule(t, map[string]string{"p/p.go": content})
			path := filepath.Join(root, "p", "p.go")
			engine := moduleEngine(t, root)
			cp := checkModuleFile(t, engine, path)
			actions, err := langfeat.Refactorings(&langfeat.ActionQuery{
				Package: cp, File: path, Start: start, End: end,
				Wants:       func(string) bool { return true },
				Diagnostics: actionDiagnostics(cp, path, []byte(content), start, end),
				Workspace:   testWorkspace{t: t, engine: engine, root: root},
			})
			if err != nil {
				t.Fatalf("Refactorings: %v", err)
			}
			var kinds []string
			for _, a := range actions {
				kinds = append(kinds, a.Kind)
			}
			got := offeredKinds(kinds)
			theirs, listing := goplsKinds(t, root, path, start, end)
			want := offeredKinds(append(slices.DeleteFunc(slices.Clone(theirs), func(k string) bool {
				return slices.Contains(tc.lacks, k)
			}), tc.only...))
			if !slices.Equal(got, want) {
				t.Errorf("golance offers %v\ngopls offers %v\nwant golance to offer %v\ngopls listed:\n%s", got, theirs, want, listing)
			}
		})
	}
}
