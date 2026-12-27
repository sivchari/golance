package langfeat

import (
	"go/parser"
	"testing"
)

// TestDeclaresScope_FunctionTypes guards the checked package, which every
// request shares: completion must not type-check an expression that would
// add a scope to it.
func TestDeclaresScope_FunctionTypes(t *testing.T) {
	cases := []struct {
		src  string
		want bool
	}{
		{"a.b(1)[2]", false},
		{"map[string]struct{ a int }{}", false},
		{"func() {}", true},
		{"f(func(n int) int { return n })", true},
		{"[]func(){nil}", true},
	}
	for _, tc := range cases {
		e, err := parser.ParseExpr(tc.src)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.src, err)
		}
		if got := declaresScope(e); got != tc.want {
			t.Errorf("declaresScope(%q) = %v, want %v", tc.src, got, tc.want)
		}
	}
}
