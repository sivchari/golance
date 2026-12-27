package langfeat_test

import "testing"

// TestCompletion_Usage covers the order of candidates that fit equally well:
// what the code is likely to name next comes first.
func TestCompletion_Usage(t *testing.T) {
	runCompletionCases(t, []completionCase{
		{
			name: "the more used function",
			src: scHeader + "func pickA() {}\n\nfunc pickB() {}\n\n" +
				"func g() {\n\tpickB()\n\tpickB()\n}\n\nfunc f() {\n\tpick<>\n}\n",
			first: []string{"pickB", "pickA"},
		},
		{
			name: "the more used member",
			src: scHeader + "type box struct{ alpha, beta int }\n\n" +
				"func g(b box) int {\n\treturn b.beta + b.beta\n}\n\nfunc f(b box) {\n\tb.<>\n}\n",
			first: []string{"beta", "alpha"},
		},
		{
			name: "the member used through the same base",
			src: scHeader + "type pair struct{ alpha, beta int }\n\n" +
				"func g(other, p pair) int {\n\treturn other.alpha + other.alpha + other.alpha + p.beta\n}\n\n" +
				"func f(p pair) {\n\tp.<>\n}\n",
			first: []string{"beta", "alpha"},
		},
		{
			name: "a package before what it declares while its name is typed",
			src:  scHeader + "func f() {\n\ttime.Sleep(tim<>)\n}\n",
			// The constants of the expected type follow.
			first: []string{"time"},
			want:  []string{"time.Second"},
		},
		{
			name:  "a package the file refers to before a predeclared type",
			src:   scHeader + "func f(a context.Context, b context.CancelFunc) {\n\tvar v co<>\n}\n",
			first: []string{"context"},
		},
		{
			name: "the name in the typed case before one in another",
			src: scHeader + "type Config struct{}\n\nfunc configure() {}\n\n" +
				"func f() {\n\t_ = Co<>\n}\n",
			first: []string{"Config"},
		},
	})
}
