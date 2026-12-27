package langfeat_test

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/sivchari/golance/internal/langfeat"
)

// highlightCase is one marked source: the cursor position and the exact
// text of every range DocumentHighlight must report, as "line:text".
type highlightCase struct {
	name string
	src  string
	want []string
}

func highlightCases() []highlightCase {
	return []highlightCase{
		{
			name: "return operand",
			src: `package p

func f() (int, error) {
	if true {
		return 1, nil
	}
	return ‸2, nil
}
`,
			want: []string{"3:int", "5:1", "7:2"},
		},
		{
			name: "result parameter",
			src: `package p

func f() (n int, err ‸error) {
	if n > 0 {
		return n, err
	}
	return 0, nil
}
`,
			want: []string{"3:err error", "3:error", "5:err", "7:nil"},
		},
		{
			name: "func keyword",
			src: `package p

f‸unc f() int {
	g := func() int { return 9 }
	if g() > 0 {
		return 1
	}
	return 2
}
`,
			want: []string{"3:func", "6:return 1", "8:return 2"},
		},
		{
			name: "return keyword",
			src: `package p

func f() int {
	if true {
		r‸eturn 1
	}
	return 2
}
`,
			want: []string{"3:func", "5:return 1", "7:return 2"},
		},
		{
			name: "printf verb",
			src: `package p

import "fmt"

func f(a, b int) {
	fmt.Printf("x=%d y=%‸s\n", a, b)
}
`,
			want: []string{"6:%s", "6:b"},
		},
		{
			name: "printf argument through wrapper",
			src: `package p

type logger struct{}

func (logger) Infof(format string, args ...any) {}

func f(log logger, name string) {
	log.Infof("hi\t%q and %[1]v", na‸me)
}
`,
			want: []string{"7:name", "8:%q", "8:%[1]v", "8:name"},
		},
		{
			name: "printf star width",
			src: `package p

import "fmt"

func f(w, v int) {
	fmt.Printf("%*d", ‸w, v)
}
`,
			want: []string{"5:w", "6:*", "6:w"},
		},
		{
			name: "import name",
			src: `package p

import f‸t "fmt"

func f() {
	ft.Println()
}
`,
			want: []string{"3:ft", "6:ft"},
		},
		{
			name: "package use highlights import",
			src: `package p

import "fmt"

func f() {
	f‸mt.Println()
}
`,
			want: []string{`3:"fmt"`, "6:fmt"},
		},
		{
			name: "import path",
			src: `package p

import "f‸mt"

func f() {
	fmt.Println()
}
`,
			want: []string{`3:"fmt"`, "6:fmt"},
		},
		{
			name: "loop keyword",
			src: `package p

func f() {
	f‸or i := range 3 {
		switch i {
		case 1:
			break
		case 2:
			continue
		}
		if i > 0 {
			break
		}
	}
}
`,
			want: []string{"4:for", "9:continue", "12:break"},
		},
		{
			name: "break in switch",
			src: `package p

func f(i int) {
	for {
		switch i {
		case 1:
			br‸eak
		}
	}
}
`,
			want: []string{"5:switch", "7:break"},
		},
		{
			name: "labeled continue",
			src: `package p

func f() {
outer:
	for {
		for {
			cont‸inue outer
		}
	}
}
`,
			want: []string{"5:for", "7:continue outer"},
		},
		{
			name: "select",
			src: `package p

func f(c chan int) {
	for {
		se‸lect {
		case <-c:
			break
		}
	}
}
`,
			want: []string{"5:select", "7:break"},
		},
		{
			name: "goto",
			src: `package p

func f(i int) {
retry:
	i++
	if i < 3 {
		go‸to retry
	}
}
`,
			want: []string{"4:retry", "7:goto retry"},
		},
		{
			name: "type switch symbol",
			src: `package p

func f(v any) {
	switch x := v.(type) {
	case int:
		_ = ‸x
	case string:
		_ = x
	}
}
`,
			want: []string{"4:x", "6:x", "8:x"},
		},
		{
			name: "cursor after identifier",
			src: `package p

func f() {
	abc‸ := 1
	_ = abc
}
`,
			want: []string{"4:abc", "5:abc"},
		},
		{
			name: "switch keyword",
			src: `package p

func f(i int) {
	s‸witch i {
	case 1:
		for {
			break
		}
	case 2:
		break
	}
}
`,
			want: []string{"4:switch", "10:break"},
		},
		{
			name: "struct field",
			src: `package p

type T struct{ count int }

func f() {
	t := T{count: 1}
	t.co‸unt++
	print(t.count)
}
`,
			want: []string{"3:count", "6:count", "7:count", "8:count"},
		},
		{
			name: "type name",
			src: `package p

type T‸ struct{}

func (t T) f() (T, error) {
	return T{}, nil
}
`,
			want: []string{"3:T", "5:T", "5:T", "6:T"},
		},
		{
			name: "named result through naked return",
			src: `package p

func f() (total‸ int) {
	total = 1
	func() {
		total++
	}()
	return
}
`,
			want: []string{"3:total", "4:total", "6:total"},
		},
		{
			name: "return inside call argument",
			src: `package p

func f() int {
	g := func(int) {}
	g(‸1)
	return 2
}
`,
			want: nil,
		},
	}
}

// describeHighlights renders each highlight as "line:text".
func describeHighlights(text string, hs []langfeat.Highlight) []string {
	out := make([]string, 0, len(hs))
	for _, h := range hs {
		line, _ := lineCol([]byte(text), h.Range.StartOffset)
		out = append(out, fmt.Sprintf("%d:%s", line, text[h.Range.StartOffset:h.Range.EndOffset]))
	}
	return out
}

func TestDocumentHighlight_Flow(t *testing.T) {
	for _, tc := range highlightCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src, offset, end, ok := unmark(tc.src)
			if !ok || end != offset {
				t.Fatal("a highlight case takes a cursor marker")
			}
			root := writeModule(t, map[string]string{"p/p.go": src})
			path := filepath.Join(root, "p", "p.go")
			cp := checkModuleFile(t, moduleEngine(t, root), path)

			hs, err := langfeat.DocumentHighlight(cp, path, offset)
			if err != nil {
				t.Fatalf("DocumentHighlight: %v", err)
			}
			got := describeHighlights(src, hs)
			want := append([]string(nil), tc.want...)
			sort.Strings(got)
			sort.Strings(want)
			if strings.Join(got, "|") != strings.Join(want, "|") {
				t.Errorf("highlights = %q, want %q", got, want)
			}
		})
	}
}

var goplsHighlightRE = regexp.MustCompile(`:(\d+):(\d+)-(?:(\d+):)?(\d+)$`)

// goplsHighlights runs "gopls highlight" at offset and renders its ranges
// the way describeHighlights does.
func goplsHighlights(t *testing.T, root, path, text string, offset int) []string {
	t.Helper()
	cmd := exec.Command("gopls", "highlight", path+":#"+strconv.Itoa(offset)) //nolint:gosec // a test running gopls on its own temporary files
	cmd.Dir = root
	raw, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("gopls highlight: %v\n%s", err, raw)
	}
	lines := strings.Split(text, "\n")
	var out []string
	for l := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		m := goplsHighlightRE.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		line := atoi(t, m[1])
		endLine := line
		if m[3] != "" {
			endLine = atoi(t, m[3])
		}
		if endLine != line {
			t.Fatalf("multi-line highlight: %s", l)
		}
		out = append(out, fmt.Sprintf("%d:%s", line, lines[line-1][atoi(t, m[2])-1:atoi(t, m[4])-1]))
	}
	return out
}

func atoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatalf("atoi %q: %v", s, err)
	}
	return n
}

// goplsLacks names the cases where golance deliberately reports more than
// gopls.
var goplsLacks = map[string]bool{"select": true, "goto": true, "type switch symbol": true}

// TestDocumentHighlight_GoplsParity asserts golance reports the same ranges
// gopls does.
func TestDocumentHighlight_GoplsParity(t *testing.T) {
	if _, err := exec.LookPath("gopls"); err != nil {
		t.Skip("gopls not on PATH")
	}
	for _, tc := range highlightCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src, offset, _, _ := unmark(tc.src)
			root := writeModule(t, map[string]string{"p/p.go": src})
			path := filepath.Join(root, "p", "p.go")
			cp := checkModuleFile(t, moduleEngine(t, root), path)
			hs, err := langfeat.DocumentHighlight(cp, path, offset)
			if err != nil {
				t.Fatalf("DocumentHighlight: %v", err)
			}
			got := make(map[string]int)
			for _, s := range describeHighlights(src, hs) {
				got[s]++
			}
			for _, s := range goplsHighlights(t, root, path, src, offset) {
				if got[s] == 0 {
					t.Errorf("gopls highlights %q, golance does not (golance: %v)", s, describeHighlights(src, hs))
					continue
				}
				got[s]--
			}
			for s, n := range got {
				if n > 0 && !goplsLacks[tc.name] {
					t.Errorf("golance highlights %q, gopls does not", s)
				}
			}
		})
	}
}
