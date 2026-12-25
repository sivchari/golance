package check

import (
	"strings"
	"testing"
)

func TestDelimiterEnd_SpansTheFirstTokenWhole(t *testing.T) {
	for _, tc := range []struct {
		name string
		// text starts where the error is.
		text string
		want string
	}{
		{"an import path with slashes", "\"example.com/m/a-b\"\n", `"example.com/m/a-b"`},
		{"an import path of one element", "\"fmt\"\n", `"fmt"`},
		{"a selector", "pkg.Name + 1", "pkg.Name"},
		{"a keyword", "func() {}", "func"},
		{"an operator, up to its own delimiter", "<-ch)", "<"},
		{"a delimiter", "(x)", ""},
		{"a semicolon", "; x", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := "_ = " + tc.text
			offset := strings.Index(text, tc.text)
			if got := text[offset:delimiterEnd([]byte(text), offset)]; got != tc.want {
				t.Errorf("delimiterEnd spans %q of %q, want %q", got, tc.text, tc.want)
			}
		})
	}
}
