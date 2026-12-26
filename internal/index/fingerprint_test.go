package index

import (
	"go/token"
	"go/types"
	"testing"
)

const fingerprintFixture = `package p

type A = string

type I interface {
	Names(version, flavor string) (n int, err error)
	Spellings(a any, b byte, r rune, s A)
	Nested(f func(x int) string, s struct{ a, B int }, m map[string]chan<- []*int)
	Variadic(xs ...int)
}

type T struct{}

func (T) Names(_, flavor string) (int, error)                                  { return 0, nil }
func (T) Spellings(x interface{}, y uint8, z int32, w string)                  {}
func (T) Nested(g func(int) string, s struct{ a, B int }, m map[string]chan<- []*int) {}
func (T) Variadic(xs []int)                                                    {}
`

// TestMethodFingerprint_IdenticalSignatures requires equal fingerprints for
// signatures go/types considers identical, however they are spelled: the
// names of parameters and results, and aliases, are not part of a method's
// identity.
func TestMethodFingerprint_IdenticalSignatures(t *testing.T) {
	pkg, _ := checkFixture(t, token.NewFileSet(), fingerprintFixture, "p", &staticImporter{})
	iface, ok := pkg.Scope().Lookup("I").Type().Underlying().(*types.Interface)
	if !ok {
		t.Fatal("I is not an interface")
	}
	named, ok := pkg.Scope().Lookup("T").Type().(*types.Named)
	if !ok {
		t.Fatal("T is not a named type")
	}

	for name, identical := range map[string]bool{"Names": true, "Spellings": true, "Nested": true, "Variadic": false} {
		want, ok := methodSignature(iface, name)
		if !ok {
			t.Fatalf("I has no method %s", name)
		}
		got, ok := concreteMethodSignature(named, name)
		if !ok {
			t.Fatalf("T has no method %s", name)
		}
		if equal := MethodFingerprint(want) == MethodFingerprint(got); equal != identical {
			t.Errorf("%s: fingerprints equal = %v, want %v (I: %s, T: %s)", name, equal, identical, want, got)
		}
	}
}
