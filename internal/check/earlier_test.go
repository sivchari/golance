package check

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

const (
	earlierB = "package p\n\nfunc B() int {\n\tn := A()\n\treturn n\n}\n\nfunc C() int {\n\treturn B()\n}\n"
	earlierA = earlyA
)

// TestEngine_Earlier asserts that the last check answers for a place exactly
// while what was edited since cannot say otherwise about it.
func TestEngine_Earlier(t *testing.T) {
	longer := strings.Replace(earlierB, "n := A()", "n := A() + 1", 1)
	lineAbove := strings.Replace(earlierB, "\tn := A()", "\t_ = 0\n\tn := A()", 1)
	tests := []struct {
		name string
		// a and b are the contents of a.go and b.go held at the request.
		a, b string
		// at is the text of b the request is about, its last occurrence.
		at   string
		want bool
	}{
		{"nothing edited", earlierA, earlierB, "A()", true},
		{"before the change in its body", earlierA, longer, "A()", true},
		{"after the change in its body", earlierA, longer, "n\n}", false},
		{"after a line added above it", earlierA, lineAbove, "A()", false},
		{"in the body after the changed one", earlierA, lineAbove, "B()", true},
		{"the changed word", earlierA, strings.Replace(earlierB, "n := A()", "n := Az()", 1), "Az()", false},
		{"another file's body changed", strings.Replace(earlierA, "return 1", "return 100", 1), earlierB, "A()", true},
		{"another file's declaration changed", strings.Replace(earlierA, "A() int", "A() uint", 1), earlierB, "A()", false},
		{"a brace closes the body early", strings.Replace(earlierA, "return 1", "return 2 }; func D() { return 1", 1), earlierB, "A()", false},
		{"a comment takes the brace", strings.Replace(earlierA, "return 1 ", "return 1 // ", 1), earlierB, "A()", false},
		{"an open bracket", strings.Replace(earlierA, "return 1", "return (1", 1), earlierB, "A()", false},
		{"a declaration added", earlierA + "\nfunc D() {}\n", earlierB, "A()", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, ov, _, root := newEarlyEngine(t, Options{})
			a, b := filepath.Join(root, earlyAName), filepath.Join(root, earlyBName)
			openText(ov, b, earlierB)
			if _, err := e.Get(context.Background(), b); err != nil {
				t.Fatalf("Get: %v", err)
			}
			openText(ov, a, tt.a)
			openText(ov, b, tt.b)

			offset := strings.LastIndex(tt.b, tt.at)
			got, ok := e.Earlier(b, []byte(tt.b), offset)
			if ok != tt.want {
				t.Fatalf("Earlier = %v, want %v", ok, tt.want)
			}
			if !ok {
				return
			}
			was, _ := got.Package.FileText(b)
			if name := tt.at[:1]; got.Offset >= len(was) || string(was[got.Offset:got.Offset+1]) != name {
				t.Errorf("Offset = %d, not at %q in the content checked", got.Offset, name)
			}
			from, to, ok := got.CurrentRange(b, got.Offset, got.Offset+1)
			if !ok || tt.b[from:to] != tt.at[:1] {
				t.Errorf("CurrentRange = %d, %d, %v, want the range of %q in the content held", from, to, ok, tt.at[:1])
			}
		})
	}
}
