package depcheck

import (
	"context"
	"go/types"
	"os"
	"path/filepath"
	"testing"

	"github.com/sivchari/golance/internal/graph"
)

// loadIdentityGraph loads a module in which "c" uses types of "a" both
// directly and through "b".
func loadIdentityGraph(t *testing.T) MetadataSource {
	t.Helper()
	root := t.TempDir()
	for name, content := range map[string]string{
		"go.mod": "module example.com/identity\n\ngo 1.25\n",
		"a/a.go": "package a\n\ntype Key struct{}\n\ntype Ctx interface{ Value() Key }\n\ntype Base struct{}\n\nfunc (Base) Value() Key { return Key{} }\n",
		"b/b.go": "package b\n\nimport \"example.com/identity/a\"\n\nfunc New() a.Base { return a.Base{} }\n\nfunc Wrap[T a.Ctx](t T) T { return t }\n",
		"c/c.go": "package c\n\nimport (\n\t\"example.com/identity/a\"\n\t\"example.com/identity/b\"\n)\n\nvar Held a.Ctx = b.New()\n\nfunc F(x a.Ctx) {\n\twrapped := b.Wrap(x)\n\t_ = wrapped\n}\n",
	} {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := graph.Load(graph.Options{Dir: root}, "./...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	return NewGraphMetadataSource(snap)
}

// A check must see one instance of each package, however the packages it
// imports came to the provider.
func TestProvider_PackageWithBodies_SeesOneInstanceOfAnImport(t *testing.T) {
	const aPath, bPath, cPath = "example.com/identity/a", "example.com/identity/b", "example.com/identity/c"
	source := func(p *Provider, path string) error {
		_, err := p.Package(context.Background(), path)
		return err
	}
	withBodies := func(p *Provider, path string) error {
		_, err := p.PackageWithBodies(context.Background(), path)
		return err
	}
	type asked struct {
		how  func(*Provider, string) error
		path string
	}
	tests := []struct {
		name   string
		before []asked
	}{
		{"nothing read before", nil},
		{"an import read before", []asked{{source, aPath}}},
		{"an import opened before", []asked{{withBodies, aPath}}},
		{"an importer read before its import", []asked{{source, bPath}, {source, aPath}}},
	}
	meta := loadIdentityGraph(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// As the server does, the export data is made by a second Provider,
			// which reads every import from source.
			p := NewProvider(meta, Options{})
			p.SetExportSource(newFakeExportSource(NewProvider(meta, Options{})))
			for _, b := range tt.before {
				if err := b.how(p, b.path); err != nil {
					t.Fatalf("reading %s: %v", b.path, err)
				}
			}
			cp, err := p.PackageWithBodies(context.Background(), cPath)
			if err != nil {
				t.Fatalf("PackageWithBodies(c): %v", err)
			}
			if cp.Incomplete() {
				t.Errorf("c is incomplete: %s", cp.FirstError())
			}
			for id, obj := range cp.Info().Defs {
				if id.Name == "wrapped" && obj.Type() == types.Typ[types.Invalid] {
					t.Error("the type of wrapped is invalid")
				}
			}
		})
	}
}
