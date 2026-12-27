package depindex

import (
	"context"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"

	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/index"
	"github.com/sivchari/golance/internal/sigmatch"
)

// buildFixture writes files to a fresh directory and returns the index of
// the dependencies of its packages.
func buildFixture(t *testing.T, files map[string]string, patterns ...string) (*Index, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir: %v", err)
	}
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("mkdir for %s: %v", name, err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	snap, err := graph.Load(graph.Options{Dir: root}, patterns...)
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	x, err := Build(context.Background(), snap, os.ReadFile)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return x, root
}

var embeddingFixture = map[string]string{
	"go.mod":     "module example.com/w\n\ngo 1.23\n\nrequire example.com/dep v0.0.0\n\nreplace example.com/dep => ./dep\n",
	"w.go":       "package w\n\nimport _ \"example.com/dep\"\n",
	"dep/go.mod": "module example.com/dep\n\ngo 1.23\n",
	"dep/dep.go": `package dep

import "example.com/dep/base"

type Namer interface{ Name() string }

type Object interface {
	Namer
	SetName(name string)
}

type Meta struct{ base.Named }

type Pod struct {
	*Meta
	Spec int
}

// Shadowed declares a field that hides the promoted method.
type Shadowed struct {
	Meta
	Name int
}

type Ambiguous struct {
	base.Named
	base.Other
}

type Alias = base.Text

type Spelled struct{}

func (Spelled) Set(_ Alias, b byte) (any, error) { return nil, nil }

type Setter interface {
	Set(text string, n uint8) (v interface{}, err error)
}

type Generic[T any] struct{}

func (Generic[T]) Get() T { var v T; return v }

type Failing struct{ error }

type hidden struct{}

func (hidden) Name() string     { return "" }
func (hidden) SetName(n string) {}
`,
	"dep/base/base.go": `package base

type Text = string

type Named struct{ name string }

func (n *Named) Name() string      { return n.name }
func (n *Named) SetName(v Text)    { n.name = v }

type Other struct{}

func (Other) Name() string { return "" }
`,
}

func names(matches []Match) []string {
	out := make([]string, len(matches))
	for i, m := range matches {
		out[i] = m.PkgPath[strings.LastIndexByte(m.PkgPath, '/')+1:] + "." + m.Name
	}
	slices.Sort(out)
	return out
}

func sig(text string) uint64 { return sigmatch.Fingerprint(text) }

func TestIndex_Queries(t *testing.T) {
	x, _ := buildFixture(t, embeddingFixture, ".")

	object := []Method{{ID: "Name", Signature: sig("()(string)")}, {ID: "SetName", Signature: sig("(string)()")}}
	tests := []struct {
		name string
		got  []Match
		want []string
	}{
		{"subtypes of Object", x.Subtypes(object), []string{"base.Named", "dep.Meta", "dep.Object", "dep.Pod", "dep.hidden"}},
		{"supertypes of a Named", x.Supertypes(object), []string{"dep.Namer", "dep.Object"}},
		{
			"alias, byte and any spellings", x.Subtypes([]Method{{ID: "Set", Signature: sig("(string,uint8)(interface{}," + refMark + "error" + refMark + ")")}}),
			nil,
		},
		{"canonical spellings", x.Subtypes([]Method{{ID: "Set", Signature: sig("(string,uint8)(interface{},error)")}}), []string{"dep.Setter", "dep.Spelled"}},
		{"generic result matches any", x.Subtypes([]Method{{ID: "Get", Signature: sig("()(int)")}}), []string{"dep.Generic"}},
		{"embedded error", x.Subtypes([]Method{{ID: "Error", Signature: sig("()(string)")}}), []string{"builtin.error", "dep.Failing"}},
		{"no methods", x.Subtypes(nil), nil},
	}
	for _, tt := range tests {
		if got := names(tt.got); !slices.Equal(got, tt.want) && len(got)+len(tt.want) > 0 {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
	for _, m := range x.Subtypes(object) {
		if m.Name != "Pod" {
			continue
		}
		// Pod's SetName is promoted from base.Named through Meta.
		if loc := m.Methods["SetName"]; filepath.Base(loc.File) != "base.go" || loc.Line != 8 {
			t.Errorf("Pod SetName at %+v, want base.go:8", loc)
		}
	}
}

// TestIndex_AgreesWithTypeChecker compares, over a slice of the standard
// library, the method sets read from syntax with the type checker's: the
// same methods, and the same canonical signature wherever syntax claims to
// know it.
func TestIndex_AgreesWithTypeChecker(t *testing.T) {
	files := map[string]string{
		"go.mod": "module example.com/w\n\ngo 1.23\n",
		"w.go":   "package w\n\nimport (\n\t_ \"go/types\"\n\t_ \"net/http\"\n\t_ \"database/sql\"\n\t_ \"encoding/json\"\n)\n",
	}
	x, root := buildFixture(t, files, ".")
	loaded, err := packages.Load(&packages.Config{Dir: root, Mode: packages.NeedName | packages.NeedTypes | packages.NeedImports | packages.NeedDeps}, ".")
	if err != nil {
		t.Fatalf("packages.Load: %v", err)
	}
	byPath := make(map[string]*types.Package)
	packages.Visit(loaded, nil, func(p *packages.Package) { byPath[p.PkgPath] = p.Types })

	var compared, unknown int
	for i := range x.types {
		ti := &x.types[i]
		pkg := byPath[ti.pkg]
		if pkg == nil {
			continue
		}
		obj, ok := pkg.Scope().Lookup(ti.name).(*types.TypeName)
		if !ok {
			continue // unexported and absent from export data
		}
		want := checkedMethodSet(t, obj.Type())
		if len(want) != len(ti.methods) {
			t.Errorf("%s.%s: %d methods, type checker has %d", ti.pkg, ti.name, len(ti.methods), len(want))
			continue
		}
		for _, e := range ti.methods {
			compared++
			w, ok := want[x.ids[e.id]]
			switch {
			case !ok:
				t.Errorf("%s.%s: method %s unknown to the type checker", ti.pkg, ti.name, x.ids[e.id])
			case e.sig == 0:
				unknown++
			case e.sig != w:
				t.Errorf("%s.%s: method %s signature differs", ti.pkg, ti.name, x.ids[e.id])
			}
		}
	}
	t.Logf("compared %d methods of %d types, %d with signatures syntax does not determine", compared, len(x.types), unknown)
	if compared < 1000 || unknown*20 > compared {
		t.Errorf("compared %d methods, %d undetermined: want at least 1000, at most 5%% undetermined", compared, unknown)
	}
}

// checkedMethodSet returns the type checker's method set of typ, or of *typ
// when typ is not an interface, as depindex identifies its methods.
func checkedMethodSet(t *testing.T, typ types.Type) map[string]uint64 {
	t.Helper()
	if !types.IsInterface(typ) {
		typ = types.NewPointer(typ)
	}
	want := make(map[string]uint64)
	for m := range types.NewMethodSet(typ).Methods() {
		fn, ok := m.Obj().(*types.Func)
		if !ok {
			t.Fatalf("%s: method set member %s is not a function", typ, m.Obj())
		}
		if fn.Signature().TypeParams().Len() > 0 {
			continue // generic methods take no part in interface satisfaction
		}
		path := ""
		if fn.Pkg() != nil {
			path = fn.Pkg().Path()
		}
		want[MethodID(path, fn.Name())] = index.MethodFingerprint(fn.Signature())
	}
	return want
}
