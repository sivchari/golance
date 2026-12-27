package depexport

import (
	"go/token"
	"go/types"
	"path/filepath"
	"testing"

	"github.com/sivchari/golance/internal/depcheck"
	"github.com/sivchari/golance/internal/graph"
	"github.com/sivchari/golance/internal/typecheck"
)

// A graph holding two instances of one path writes without error and fails to
// decode, so encode must not hand out its data.
func TestEncode_RefusesSplitDependency(t *testing.T) {
	consumer := types.NewPackage("example.com/consumer", "consumer")
	var imports []*types.Package
	for _, name := range []string{"A", "B"} {
		shared := types.NewPackage("example.com/shared", "shared")
		obj := types.NewTypeName(token.NoPos, shared, "T", nil)
		named := types.NewNamed(obj, types.NewStruct(nil, nil), nil)
		shared.Scope().Insert(obj)
		shared.MarkComplete()
		consumer.Scope().Insert(types.NewVar(token.NoPos, consumer, name, named))
		imports = append(imports, shared)
	}
	consumer.SetImports(imports)
	consumer.MarkComplete()

	blob, err := encode(consumer, token.NewFileSet(), "", func(blob []byte) error {
		_, err := typecheck.ReadExport(blob, token.NewFileSet(), consumer.Path(), typecheck.NewCache())
		return err
	})
	if err == nil {
		t.Errorf("encode() = %d bytes, want an error", len(blob))
	}
}

// TestCache_GenericWrapperFieldRoundTripsThroughWorkspaceImporter checks that
// a parameter of an instantiated generic dependency type, box.Box[payload.Data],
// still has that type once the export data is decoded.
func TestCache_GenericWrapperFieldRoundTripsThroughWorkspaceImporter(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("testdata", "genericclosure"))
	if err != nil {
		t.Fatalf("abs testdata root: %v", err)
	}
	snap, err := graph.Load(graph.Options{Dir: root}, "./consumer/...")
	if err != nil {
		t.Fatalf("graph.Load: %v", err)
	}
	meta := depcheck.NewGraphMetadataSource(snap)
	provider := depcheck.NewProvider(meta, depcheck.Options{})
	cache := NewCache(nil, meta, provider, Options{})

	const target = "example.com/genericclosure/consumer"
	blob, ok, err := cache.ExportData(target)
	if err != nil {
		t.Fatalf("ExportData(%s): %v", target, err)
	}
	if !ok {
		t.Fatalf("ExportData(%s): ok=false", target)
	}
	pkg, err := typecheck.ReadExport(blob, token.NewFileSet(), target, typecheck.NewCache())
	if err != nil {
		t.Fatalf("ReadExport(%s): %v", target, err)
	}
	obj := pkg.Scope().Lookup("F")
	if obj == nil {
		t.Fatal("F not found in decoded consumer package")
	}
	sig, ok := obj.Type().(*types.Signature)
	if !ok || sig.Params().Len() != 1 {
		t.Fatalf("F type = %v, want a 1-parameter *types.Signature", obj.Type())
	}
	paramType := sig.Params().At(0).Type()
	if paramType.String() != "*example.com/genericclosure/box.Box[example.com/genericclosure/payload.Data]" {
		t.Fatalf("F param type = %v, want *box.Box[payload.Data]", paramType)
	}
}
