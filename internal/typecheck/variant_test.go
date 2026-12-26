package typecheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

func TestExtendsAPI(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want bool
	}{
		{"test functions only", "func TestA() {}\nfunc BenchmarkA() {}\nfunc FuzzA() {}\nfunc ExampleA() {}", false},
		{"unexported declarations", "type fake struct{}\nvar hidden = 1\nfunc helper() {}", false},
		{"exported func", "func Helper() {}", true},
		{"exported var", "var Hidden = 1", true},
		{"exported const", "const Limit = 1", true},
		{"exported type", "type Fake struct{}", true},
		{"exported method on an unexported type", "type fake struct{}\nfunc (fake) Do() {}", true},
		{"method named like a test", "type fake struct{}\nfunc (fake) Testable() {}", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := parser.ParseFile(token.NewFileSet(), "a_test.go", "package p\n"+tt.src, 0)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if got := extendsAPI([]*ast.File{f}); got != tt.want {
				t.Errorf("extendsAPI = %v, want %v", got, tt.want)
			}
		})
	}
}
